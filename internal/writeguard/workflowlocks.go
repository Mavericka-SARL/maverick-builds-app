package writeguard

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/mavericks-engine/mavericks/internal/readmem"
)

// A workflow instance locks the crossing of its "Dimension member" fields,
// not each of them alone: a budget approval for Region = Europe and Version
// = Budget locks Europe's budget. Until 2026-10-25 the fields were OR-ed, so
// approving Europe's budget also refused every actual written for France
// or Germany, and a Version field locked that version in every region. A
// field left empty does not narrow the scope; a field whose dimension the
// write does not have does not either — a France driver with no version is
// part of Europe's budget — but at least one field's dimension must be in
// the write, so a model-wide value stays outside every regional lock.

// workflowLock is one workflow instance of an application as a lock.
type workflowLock struct {
	bindings    []lockBinding   // its Dimension member fields with a value, in the schema's order
	metricNames map[string]bool // lowercased names from its Metric fields; empty = every metric
	// metricLineages are the lineages (metric_def.lineage_id) of the metrics
	// its Metric fields name, in any revision of the application's models.
	// A rename keeps a metric's lineage, so a lock follows it: by name only,
	// renaming a metric under approval opened its cells (2026-11-09).
	metricLineages map[string]bool
	locked         bool // awaiting an approval, or approved
}

// lockBinding is one Dimension member field's value. lineage is its
// dimension's lineage_id, shared with the dimension's copy in every revision
// of the model: a round approved in one revision keeps its members locked
// in a revision copied from it — a promoted revision keeps approved numbers
// frozen (owner decision 2026-11-09). By dimension id only, the copy, whose
// ids are new, was open.
type lockBinding struct{ dimID, lineage, code string }

// scopeKey identifies the member scope: a newer instance of the same scope
// supersedes an older one for the metrics it covers.
func (l workflowLock) scopeKey() string {
	parts := make([]string, len(l.bindings))
	for i, b := range l.bindings {
		parts[i] = b.key() + "=" + b.code
	}
	sort.Strings(parts)
	return strings.Join(parts, "\x1f")
}

// key is what a binding's dimension is matched by: its lineage, else (a
// dimension gone since) its id.
func (b lockBinding) key() string {
	if b.lineage != "" {
		return b.lineage
	}
	return b.dimID
}

// covers reports whether a write is inside l's member scope. covered is the
// write's members and their ancestors: dimension lineage → codes.
func (l workflowLock) covers(covered map[string]map[string]bool) bool {
	present := false
	for _, b := range l.bindings {
		codes, ok := covered[b.key()]
		if !ok {
			continue
		}
		present = true
		if !codes[b.code] {
			return false
		}
	}
	return present
}

// coversMetric reports whether l locks the metric named name (lowercased)
// of lineage lineage ("" for both = the metric is not known, which every
// lock covers).
func (l workflowLock) coversMetric(name, lineage string) bool {
	return len(l.metricNames) == 0 || (name == "" && lineage == "") || l.metricNames[name] || (lineage != "" && l.metricLineages[lineage])
}

// LastApprovalJoinSQL joins ws.decision onto workflow_instance wi and
// workflow_def wd: the decision that says whether a run stands approved.
const LastApprovalJoinSQL = `
		-- The decision of the last APPROVAL step decided. A notification,
		-- task or condition step after it records a decision of its own
		-- (sent, done, a branch), and reading that one released the agreed
		-- numbers as soon as "approve, then tell the requester" sent its
		-- mail (decided 2026-10-06: an approved instance stays locked
		-- whatever follows). A step its definition no longer names (edited
		-- since, with no snapshot) counts when it recorded an approval's
		-- decision.
		LEFT JOIN LATERAL (
			SELECT s.decision FROM workflow.workflow_step s
			LEFT JOIN LATERAL (
				SELECT lower(d->>'type') AS type
				FROM jsonb_array_elements(CASE WHEN jsonb_typeof(COALESCE(wi.steps_snapshot, wd.steps)) = 'array'
				                               THEN COALESCE(wi.steps_snapshot, wd.steps) ELSE '[]'::jsonb END) d
				WHERE d->>'id' = s.step_def_id LIMIT 1
			) sd ON true
			WHERE s.instance_id = wi.id AND s.decision IS NOT NULL AND s.completed_at IS NOT NULL
			  AND (sd.type IN ('approval', 'step_type_approval', '2')
			       OR (sd.type IS NULL AND s.decision IN ('approve', 'approved', 'reject', 'rejected')))
			ORDER BY s.completed_at DESC LIMIT 1
		) ws ON true
`

// ReopenableSQL is true for a run an administrator may reopen, given
// LastApprovalJoinSQL: finished, with its last approval approved, and not
// superseded by a later approved run of its workflow and scope (migration
// 201). It is the run that locks its scope for good (see the
// terminalApproved rule below).
const ReopenableSQL = `COALESCE(wi.status::text = 'completed' AND ws.decision = 'approve' AND wi.superseded_by IS NULL, false)`

type decidingRunKey struct{}

// WithDecidingRun marks ctx as the work of run instanceID deciding the
// record it is about: that run's own lock does not refuse, or keep out, the
// record's move to the status it decides. A run whose Dimension member field
// names the item its record posts into (a deferral request naming its
// payment) locks that item while its approval is open; the approval's check
// that the record can post as approved, and the posting itself, used to be
// refused by that lock — the run could never be approved (2026-11-20). Every
// other run's lock still refuses.
func WithDecidingRun(ctx context.Context, instanceID string) context.Context {
	if instanceID == "" {
		return ctx
	}
	return context.WithValue(ctx, decidingRunKey{}, instanceID)
}

// DecidingRun is the run WithDecidingRun named, "" when none.
func DecidingRun(ctx context.Context) string {
	id, _ := ctx.Value(decidingRunKey{}).(string)
	return id
}

type rebuiltPostingsKey struct{}

// WithRebuiltPostings marks ctx as rebuilding the postings of a revision
// made wholesale — imported from a package, or copied from another
// revision — which arrives with its records and the totals they posted but
// not the postings (recordpost.RebuildPostings). The totals already hold
// what those records post, and the approvals that came with them (carried
// by the package, or following the copied revision) lock some of those very
// cells; their locks do not refuse the postings that put the values there.
// They used to: a record approved into a locked cell — a deferral request
// approved into its payment — got no posting, and the first later change to
// its table (a save, a Sync) rebuilt the cell without it, so the approved
// value vanished from a locked cell (2026-11-21, 13-week cash flow
// publication). Access rules still apply.
func WithRebuiltPostings(ctx context.Context) context.Context {
	return context.WithValue(ctx, rebuiltPostingsKey{}, true)
}

// RebuiltPostings is true for ctx marked by WithRebuiltPostings.
func RebuiltPostings(ctx context.Context) bool {
	v, _ := ctx.Value(rebuiltPostingsKey{}).(bool)
	return v
}

// loadWorkflowLocks reads the workflow instances of modelID's application,
// newest first, as locks — but for the run ctx is deciding for
// (WithDecidingRun).
func loadWorkflowLocks(ctx context.Context, pool ReadDB, modelID string) ([]workflowLock, error) {
	appID, err := memoDef(ctx, "application\x1f"+modelID, func() (string, error) {
		var appID string
		err := pool.QueryRow(ctx, `SELECT application_id::text FROM core.model WHERE id=$1::uuid`, modelID).Scan(&appID)
		return appID, err
	})
	if err != nil {
		return nil, err
	}
	deciding, err := loadDecidingScope(ctx, pool, DecidingRun(ctx))
	if err != nil {
		return nil, err
	}
	// awaiting_approval: an approval step of the instance is open, read
	// from the definition the instance started with (steps_snapshot, else
	// the definition's steps). A step's type is spelled as the workflow
	// store reads it (workflowStepTypeFromJSON): "approval",
	// "STEP_TYPE_APPROVAL", or the enum's number, 2.
	rows, err := pool.Query(ctx, `
		SELECT wi.context, wd.context_schema, wi.status::text, ws.decision,
		       wi.superseded_by IS NOT NULL, wd.name, wi.started_at,
		       EXISTS (
		           SELECT 1 FROM workflow.workflow_step s,
		                jsonb_array_elements(CASE WHEN jsonb_typeof(COALESCE(wi.steps_snapshot, wd.steps)) = 'array'
		                                          THEN COALESCE(wi.steps_snapshot, wd.steps) ELSE '[]'::jsonb END) d
		           WHERE s.instance_id = wi.id AND s.status = 'in_progress'
		             AND d->>'id' = s.step_def_id AND lower(d->>'type') IN ('approval', 'step_type_approval', '2')
		       ) AS awaiting_approval
		FROM workflow.workflow_instance wi
		JOIN workflow.workflow_def wd ON wd.id = wi.workflow_def_id
	`+LastApprovalJoinSQL+`
		WHERE wd.application_id = $1::uuid
		  AND ($2 = '' OR wi.id::text <> $2)
		ORDER BY wi.started_at DESC
	`, appID, DecidingRun(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var locks []workflowLock
	// Metric context values may be ids — collected for one batched id→name
	// resolution below.
	metricValueIsRaw := map[string]bool{}
	for rows.Next() {
		var ctxJSON, schemaJSON []byte
		var status string
		var decision *string
		var awaitingApproval, superseded bool
		var wfName string
		var startedAt time.Time
		if err := rows.Scan(&ctxJSON, &schemaJSON, &status, &decision, &superseded, &wfName, &startedAt, &awaitingApproval); err != nil {
			return nil, fmt.Errorf("scan workflow instance: %w", err)
		}
		var values map[string]string
		_ = json.Unmarshal(ctxJSON, &values)
		var vars []contextVarDef
		_ = json.Unmarshal(schemaJSON, &vars)
		l := workflowLock{metricNames: map[string]bool{}, metricLineages: map[string]bool{}}
		for _, v := range vars {
			if v.DataType == "Dimension member" && v.DimensionID != "" && values[v.Key] != "" {
				l.bindings = append(l.bindings, lockBinding{dimID: v.DimensionID, code: values[v.Key]})
			}
			if v.DataType == "Metric" {
				if raw := strings.TrimSpace(values[v.Key]); raw != "" {
					l.metricNames[strings.ToLower(raw)] = true
					metricValueIsRaw[raw] = true
				}
			}
		}
		// A running instance locks its scope only while one of its approval
		// steps is open: the approver decides on numbers that cannot move
		// under them, while its tasks — a correction round's "enter
		// regional corrections" — can change the data they are about. Until
		// 2026-10-05 a running instance locked for its whole run, so a round
		// scoped to a region refused every correction its own tasks asked
		// for. A terminal instance is locked only if its last decision was
		// approve AND it wasn't later cancelled/failed: an admin cancelling
		// an already-approved instance left the approve decision on the
		// step, and the lock persisted forever (found live).
		terminalApproved := status != "running" && status != "cancelled" && status != "failed" && decision != nil && *decision == "approve"
		// A run a later approved run superseded locks nothing (migration
		// 201); an approved run of the deciding run's workflow and scope,
		// started before it, does not keep that run's own work out — the
		// second budget revision freezes over the first — while it still
		// locks for everyone else until the deciding run is approved.
		if superseded || (terminalApproved && deciding != nil && deciding.supersedes(wfName, startedAt, values, vars)) {
			terminalApproved = false
		}
		l.locked = (status == "running" && awaitingApproval) || terminalApproved
		locks = append(locks, l)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Each binding's dimension by its lineage.
	var dimIDs []string
	for _, l := range locks {
		for _, b := range l.bindings {
			dimIDs = append(dimIDs, b.dimID)
		}
	}
	if len(dimIDs) > 0 {
		lineages, err := dimensionLineages(ctx, pool, dimIDs)
		if err != nil {
			return nil, err
		}
		for i := range locks {
			for j := range locks[i].bindings {
				locks[i].bindings[j].lineage = lineages[locks[i].bindings[j].dimID]
			}
		}
	}

	// Id-shaped metric context values resolve to names, so every scope is
	// name-keyed whatever the start path stored; and every value, an id or a
	// name, to the lineages of the metrics it names in the application's
	// models, so a scope also follows its metrics through a rename.
	if len(metricValueIsRaw) > 0 {
		rawVals := make([]string, 0, len(metricValueIsRaw))
		lowerVals := make([]string, 0, len(metricValueIsRaw))
		for v := range metricValueIsRaw {
			rawVals = append(rawVals, v)
			lowerVals = append(lowerVals, strings.ToLower(v))
		}
		found, err := pool.Query(ctx, `
			SELECT m.id::text, lower(m.name), m.lineage_id::text FROM model.metric_def m
			JOIN core.model cm ON cm.id = m.model_id
			WHERE cm.application_id = $1::uuid AND (m.id::text = ANY($2) OR lower(m.name) = ANY($3))`, appID, rawVals, lowerVals)
		if err != nil {
			return nil, fmt.Errorf("resolve workflow lock metrics: %w", err)
		}
		idName := map[string]string{}
		lineagesOf := map[string][]string{} // lowercased value (id or name) → lineages
		for found.Next() {
			var id, name, lineage string
			if err := found.Scan(&id, &name, &lineage); err != nil {
				found.Close()
				return nil, err
			}
			id = strings.ToLower(id)
			idName[id] = name
			lineagesOf[id] = append(lineagesOf[id], lineage)
			lineagesOf[name] = append(lineagesOf[name], lineage)
		}
		found.Close()
		if err := found.Err(); err != nil {
			return nil, err
		}
		for i := range locks {
			for key := range locks[i].metricNames {
				for _, lineage := range lineagesOf[key] {
					locks[i].metricLineages[lineage] = true
				}
				if name, ok := idName[key]; ok {
					delete(locks[i].metricNames, key)
					locks[i].metricNames[name] = true
				}
			}
		}
	}
	return locks, nil
}

// dimensionLineages is the lineage of each of dimIDs that still exists.
func dimensionLineages(ctx context.Context, pool ReadDB, dimIDs []string) (map[string]string, error) {
	ids := slices.Clone(dimIDs)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	return memoDef(ctx, "dimension lineages\x1f"+strings.Join(ids, ","), func() (map[string]string, error) {
		out := map[string]string{}
		rows, err := pool.Query(ctx, `SELECT id::text, lineage_id::text FROM model.dimension_def WHERE id::text = ANY($1)`, ids)
		if err != nil {
			return nil, fmt.Errorf("resolve dimension lineages: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var id, lineage string
			if err := rows.Scan(&id, &lineage); err != nil {
				return nil, err
			}
			out[id] = lineage
		}
		return out, rows.Err()
	})
}

// metricLineages is the lineage of each of metricIDs.
func metricLineages(ctx context.Context, pool ReadDB, metricIDs []string) (map[string]string, error) {
	out := map[string]string{}
	if len(metricIDs) == 0 {
		return out, nil
	}
	rows, err := pool.Query(ctx, `SELECT id::text, lineage_id::text FROM model.metric_def WHERE id::text = ANY($1)`, metricIDs)
	if err != nil {
		return nil, fmt.Errorf("resolve metric lineages: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, lineage string
		if err := rows.Scan(&id, &lineage); err != nil {
			return nil, err
		}
		out[id] = lineage
	}
	return out, rows.Err()
}

// lockReason says what l locks, by the members' labels: "Europe · Budget
// is locked: …", and the metric when l is scoped to metrics.
func lockReason(ctx context.Context, pool ReadDB, l workflowLock, metric string) string {
	parts := make([]string, 0, len(l.bindings)+1)
	for _, b := range l.bindings {
		label := b.code
		var stored string
		if pool.QueryRow(ctx, `SELECT label FROM model.dimension_member WHERE dimension_id = $1::uuid AND code = $2`, b.dimID, b.code).Scan(&stored) == nil && stored != "" {
			label = stored
		}
		parts = append(parts, label)
	}
	if len(l.metricNames) > 0 && metric != "" {
		parts = append(parts, metric)
	}
	return strings.Join(parts, " · ") + " is locked: a workflow about it is awaiting approval or was approved"
}

// LockScope is a workflow lock in force over some of a grid's metrics, for
// the grid to draw the cells it covers read-only.
type LockScope struct {
	// Fields are the instance's Dimension member fields: for each, the
	// member codes it covers by dimension ID — the named member and every
	// member under it, in any dimension. A cell is inside when, for every
	// field whose dimensions the cell has, its member on one of them is
	// covered, and at least one field's are in the cell.
	Fields []map[string][]string `json:"fields"`
	// MetricIDs are the grid's metrics it locks.
	MetricIDs []string `json:"metric_ids"`
	Reason    string   `json:"reason"`
}

// LockMetric is a metric a grid shows, for WorkflowLockScopes.
type LockMetric struct{ ID, Name string }

// WorkflowLockScopes is the workflow locks in force over metrics of
// modelID, as the writes of those metrics would meet them
// (WorkflowLockReasonForMetrics): for each metric, the newest instance of
// each member scope that covers it decides, and only locked ones are
// returned.
//
// A read keeps them in memory (internal/readmem) while the model's
// definitions and workflows are unchanged and no member was added, deleted,
// renamed or moved: 17 statements of a dashboard's KPI read (2026-12-16).
func WorkflowLockScopes(ctx context.Context, pool ReadDB, modelID string, metrics []LockMetric) ([]LockScope, error) {
	args := make([]string, 0, 2*len(metrics)+1)
	args = append(args, DecidingRun(ctx))
	for _, m := range metrics {
		args = append(args, m.ID, m.Name)
	}
	return readmem.Shape(ctx, pool, modelID, nil, "workflow lock scopes", args, func() ([]LockScope, error) {
		return workflowLockScopes(ctx, pool, modelID, metrics)
	}, cloneLockScopes)
}

func cloneLockScopes(in []LockScope) []LockScope {
	if in == nil {
		return nil
	}
	out := make([]LockScope, len(in))
	for i, s := range in {
		out[i] = LockScope{MetricIDs: slices.Clone(s.MetricIDs), Reason: s.Reason}
		if s.Fields != nil {
			out[i].Fields = make([]map[string][]string, len(s.Fields))
			for j, f := range s.Fields {
				if f == nil {
					continue
				}
				c := make(map[string][]string, len(f))
				for k, v := range f {
					c[k] = slices.Clone(v)
				}
				out[i].Fields[j] = c
			}
		}
	}
	return out
}

func workflowLockScopes(ctx context.Context, pool ReadDB, modelID string, metrics []LockMetric) ([]LockScope, error) {
	locks, err := loadWorkflowLocks(ctx, pool, modelID)
	if err != nil || len(locks) == 0 {
		return nil, err
	}
	ids := make([]string, len(metrics))
	for i, m := range metrics {
		ids[i] = m.ID
	}
	lineages, err := metricLineages(ctx, pool, ids)
	if err != nil {
		return nil, err
	}
	lockedMetrics := map[int][]string{}
	for _, m := range metrics {
		name := strings.ToLower(m.Name)
		seen := map[string]bool{}
		for i, l := range locks {
			if len(l.bindings) == 0 || !l.coversMetric(name, lineages[m.ID]) {
				continue
			}
			key := l.scopeKey()
			if seen[key] {
				continue
			}
			seen[key] = true
			if l.locked {
				lockedMetrics[i] = append(lockedMetrics[i], m.ID)
			}
		}
	}
	if len(lockedMetrics) == 0 {
		return nil, nil
	}
	order := make([]int, 0, len(lockedMetrics))
	for i := range lockedMetrics {
		order = append(order, i)
	}
	sort.Ints(order)
	out := make([]LockScope, 0, len(order))
	// The grid's own revision (its metrics'): a scope bound to another
	// revision's dimensions is drawn on this revision's copies of them.
	var gridRevision string
	if len(ids) > 0 {
		_ = pool.QueryRow(ctx, `SELECT COALESCE(revision_id::text, '') FROM model.metric_def WHERE id::text = $1`, ids[0]).Scan(&gridRevision)
	}
	for _, i := range order {
		l := locks[i]
		scope := LockScope{MetricIDs: lockedMetrics[i], Reason: lockReason(ctx, pool, l, "")}
		for _, b := range l.bindings {
			covered, err := memberSubtree(ctx, pool, b)
			if err != nil {
				return nil, err
			}
			if gridRevision != "" {
				if covered, err = inRevision(ctx, pool, covered, gridRevision); err != nil {
					return nil, err
				}
			}
			scope.Fields = append(scope.Fields, covered)
		}
		out = append(out, scope)
	}
	return out, nil
}

// inRevision re-keys covered (dimension ID → codes) onto the dimensions of
// revisionID with the same lineage; a dimension with no copy there keeps its
// id.
func inRevision(ctx context.Context, pool ReadDB, covered map[string][]string, revisionID string) (map[string][]string, error) {
	ids := make([]string, 0, len(covered))
	for id := range covered {
		ids = append(ids, id)
	}
	rows, err := pool.Query(ctx, `
		SELECT s.id::text, c.id::text FROM model.dimension_def s
		JOIN model.dimension_def c ON c.lineage_id = s.lineage_id AND c.model_id = s.model_id AND c.revision_id = $2::uuid
		WHERE s.id::text = ANY($1)`, ids, revisionID)
	if err != nil {
		return nil, fmt.Errorf("map lock scope onto the revision: %w", err)
	}
	defer rows.Close()
	out := make(map[string][]string, len(covered))
	mapped := map[string]bool{}
	for rows.Next() {
		var src, dst string
		if err := rows.Scan(&src, &dst); err != nil {
			return nil, err
		}
		out[dst] = covered[src]
		mapped[src] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for id, codes := range covered {
		if !mapped[id] {
			out[id] = codes
		}
	}
	return out, nil
}

// memberSubtree is b's member and every member under it (parent_member_id,
// across dimensions), as dimension ID → codes.
func memberSubtree(ctx context.Context, pool ReadDB, b lockBinding) (map[string][]string, error) {
	rows, err := pool.Query(ctx, `
		WITH RECURSIVE sub AS (
		    SELECT id, dimension_id, code FROM model.dimension_member WHERE dimension_id = $1::uuid AND code = $2
		    UNION
		    SELECT m.id, m.dimension_id, m.code FROM model.dimension_member m JOIN sub ON m.parent_member_id = sub.id
		)
		SELECT dimension_id::text, code FROM sub ORDER BY dimension_id, code`, b.dimID, b.code)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]string{b.dimID: {}}
	for rows.Next() {
		var dimID, code string
		if err := rows.Scan(&dimID, &code); err != nil {
			return nil, err
		}
		out[dimID] = append(out[dimID], code)
	}
	if len(out[b.dimID]) == 0 {
		out[b.dimID] = []string{b.code} // the member is gone: its code still names the scope
	}
	return out, rows.Err()
}
