package gateway

// Investigations (docs/ADVISOR_FORECASTING_PLAN.md, stage 8; TRG-01, TRG-02,
// ROL-03, RUN-01): an automation rule asks the AI Advisor to investigate, and
// each person of the roles it names gets an investigation of their own, run
// as them, with their objectives and access. Before any AI, a check: may they
// see what fired it? A change to cells they cannot see starts nothing for
// them (the France-only planner gets nothing about Germany). Each person's
// checkpoint moves only when their investigation succeeds.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mavericks-engine/mavericks/internal/services"
	"github.com/mavericks-engine/mavericks/internal/workflow"
)

const advisorInvestigationKind = "investigation"

// advisorRuleSettings are an "advisor" rule's: whom it investigates for, the
// brief, and whether it may research the web and notify. FollowUp makes it a
// follow-up (TRG-01): it runs only for people with something open (findings,
// proposals waiting for them, follow-ups they asked for) and reviews it.
type advisorRuleSettings struct {
	RoleIDs  []string `json:"role_ids"`
	Brief    string   `json:"brief"`
	Research bool     `json:"research"`
	Notify   bool     `json:"notify"`
	FollowUp bool     `json:"follow_up"`
}

// checkAdvisorRuleSettings checks an "advisor" rule's settings against the
// application's workspace.
func (h *handler) checkAdvisorRuleSettings(ctx context.Context, appID string, raw json.RawMessage) (*advisorRuleSettings, error) {
	var s advisorRuleSettings
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if len(raw) == 0 || dec.Decode(&s) != nil {
		return nil, &statusError{status: http.StatusBadRequest, msg: "advisor is {role_ids, brief, research, notify, follow_up}"}
	}
	s.Brief = strings.TrimSpace(s.Brief)
	if s.Brief == "" || utf8.RuneCountInString(s.Brief) > 2000 {
		return nil, &statusError{status: http.StatusBadRequest, msg: "the brief says what to look into: 1 to 2,000 characters"}
	}
	if len(s.RoleIDs) == 0 {
		return nil, &statusError{status: http.StatusBadRequest, msg: "name at least one business role whose people it investigates for"}
	}
	for _, id := range s.RoleIDs {
		var ok bool
		if _, err := uuid.Parse(id); err != nil {
			return nil, &statusError{status: http.StatusBadRequest, msg: fmt.Sprintf("%q is not a role id", id)}
		}
		if err := h.db.QueryRow(ctx, `
			SELECT EXISTS (SELECT 1 FROM identity.business_role br JOIN core.application a ON a.id = $2::uuid
			               WHERE br.id = $1::uuid AND (br.workspace_id = a.workspace_id
			                   OR (a.workspace_id IS NULL AND br.workspace_id IN (SELECT w.id FROM core.workspace w WHERE w.customer_id = a.customer_id))))`,
			id, appID).Scan(&ok); err != nil || !ok {
			return nil, &statusError{status: http.StatusBadRequest, msg: "a role is not one of this application's workspace"}
		}
	}
	return &s, nil
}

// eventKey is what makes one firing of a rule one investigation per person:
// the rule and what fired it.
func eventKey(ruleID string, payload map[string]string) string {
	keys := make([]string, 0, len(payload))
	for k := range payload {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	h.Write([]byte(ruleID))
	for _, k := range keys {
		h.Write([]byte("\x00" + k + "=" + payload[k]))
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}

// seesChange is the check before any AI: whether a can see what a grid
// change touched (its metric, and at least one changed member of each
// dimension named). A firing that names nothing passes.
func (h *handler) seesChange(ctx context.Context, a *actor, modelID, revisionID string, payload map[string]string) (bool, error) {
	metric, members := payload["metric_id"], payload["members"]
	if metric == "" && members == "" {
		return true, nil
	}
	hiddenByDim, metricRules, err := h.hiddenMemberFilter(ctx, a, modelID, revisionID)
	if err != nil {
		return false, err
	}
	if metric != "" && metricRules[metric] == "hidden" {
		return false, nil
	}
	var changed map[string][]string
	if members != "" && json.Unmarshal([]byte(members), &changed) == nil {
		for dim, codes := range changed {
			visible := false
			for _, c := range codes {
				visible = visible || !hiddenByDim[dim][c]
			}
			if len(codes) > 0 && !visible {
				return false, nil
			}
		}
	}
	return true, nil
}

// startInvestigations is the workflow package's AdvisorStarter: one
// investigation for each person of the rule's roles who may see what fired
// it, queued as them.
func (h *handler) startInvestigations(ctx context.Context, pool *pgxpool.Pool, req workflow.AdvisorStart) (int, string, error) {
	ctx = h.scopeFor(ctx, pool)
	if h.services == nil || !h.services.Installed(services.Advisor) {
		return 0, "", errors.New("the AI Advisor is not installed on this server: no investigation was started")
	}
	var s advisorRuleSettings
	if err := json.Unmarshal(req.Settings, &s); err != nil || len(s.RoleIDs) == 0 {
		return 0, "", errors.New("the rule has no investigation settings")
	}
	if st := h.services.Status(ctx, services.Advisor); st.State != "running" {
		return 0, "", errors.New("the AI Advisor is not running on this server: no investigation was started")
	}
	var modelID string
	if err := h.db.QueryRow(ctx, `SELECT model_id::text FROM model.revision WHERE id = $1::uuid`, req.RevisionID).Scan(&modelID); err != nil {
		return 0, "", fmt.Errorf("the rule's revision: %w", err)
	}
	if key, err := h.chooseAdvisorKey(ctx, h.customerOfApplication(ctx, req.ApplicationID), req.ApplicationID); err != nil {
		return 0, "", fmt.Errorf("no investigation was started: %w", err)
	} else if key.Source == "none" {
		return 0, "", errors.New("no AI key is set for the AI Advisor: no investigation was started")
	}
	rows, err := h.db.Query(ctx, `SELECT DISTINCT brm.user_id::text FROM identity.business_role_member brm WHERE brm.role_id = ANY($1::uuid[])`, s.RoleIDs)
	if err != nil {
		return 0, "", err
	}
	var people []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			people = append(people, id)
		}
	}
	rows.Close()
	// One firing, one investigation per person: a schedule's tick names it,
	// so a retried tick queues nothing twice; an event is fired once, so
	// each firing is its own.
	key := eventKey(req.RuleID, req.Payload)
	if req.Payload["schedule_tick"] == "" {
		key += "." + strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	payload, _ := json.Marshal(req.Payload)
	queued, unseen, nothingOpen := 0, 0, 0
	for _, userID := range people {
		a, err := h.actorByUserID(ctx, userID)
		if err != nil || a == nil {
			continue
		}
		if ok, err := h.actorCanAccessModel(ctx, a, modelID); err != nil || !ok {
			continue
		}
		if mode, _, err := h.advisorPolicyFor(ctx, a.UserID, modelID, "read_analyse"); err != nil || mode == policyOff {
			continue
		}
		if ok, err := h.seesChange(ctx, a, modelID, req.RevisionID, req.Payload); err != nil || !ok {
			unseen++
			continue
		}
		// A follow-up is for people with something open, and about it.
		openItems := ""
		if s.FollowUp {
			if openItems = h.advisorOpenItems(ctx, a, modelID); openItems == "" {
				nothingOpen++
				continue
			}
		}
		input, _ := json.Marshal(map[string]any{"rule_id": req.RuleID, "rule_name": req.RuleName, "trigger": req.TriggerType,
			"caller": req.Caller, "payload": json.RawMessage(payload), "brief": s.Brief, "research": s.Research, "notify": s.Notify,
			"open_items": openItems})
		job, err := h.services.Enqueue(ctx, a, services.NewJob{Service: services.Advisor, Kind: advisorInvestigationKind,
			ApplicationID: req.ApplicationID, ModelID: modelID, TriggerType: "investigation", Input: input, MaxAttempts: 1,
			IdempotencyKey: "inv." + key}, false)
		if err != nil {
			h.log.Warn().Err(err).Str("rule", req.RuleID).Str("user", userID).Msg("an investigation could not be queued")
			continue
		}
		queued++
		_, _ = h.db.Exec(ctx, `
			INSERT INTO service.advisor_checkpoint (rule_id, user_id, last_attempt_at, last_status, last_job_id)
			VALUES ($1::uuid, $2::uuid, now(), 'queued', $3::uuid)
			ON CONFLICT (rule_id, user_id) DO UPDATE SET last_attempt_at = now(), last_status = 'queued', last_job_id = EXCLUDED.last_job_id`,
			req.RuleID, userID, job.ID)
	}
	note := countOf(queued, "investigation", "investigations") + " queued"
	if unseen > 0 {
		note += "; " + countOf(unseen, "person", "people") + " could not see what changed, so none was started for them"
	}
	if nothingOpen > 0 {
		note += "; " + countOf(nothingOpen, "person", "people") + " had nothing open to follow up"
	}
	return queued, note, nil
}

// settleCheckpoint moves a person's checkpoint for an investigation's rule:
// its success time only when it succeeded (TRG-02).
func (h *handler) settleCheckpoint(ctx context.Context, job *services.Job, ok bool) {
	var in struct {
		RuleID string `json:"rule_id"`
	}
	if json.Unmarshal(job.Input, &in) != nil || in.RuleID == "" {
		return
	}
	status := "succeeded"
	if !ok {
		status = "failed"
	}
	_, _ = h.db.Exec(ctx, `
		UPDATE service.advisor_checkpoint SET last_status = $3,
		    last_success_at = CASE WHEN $3 = 'succeeded' THEN now() ELSE last_success_at END
		WHERE rule_id = $1::uuid AND user_id = $2::uuid`, in.RuleID, job.RequestedBy, status)
}

// advisorOpenItems is what a person has open in a model, for a follow-up:
// their findings not yet closed that they may still see, the AI Advisor's
// proposals waiting for them, and the follow-ups they asked it to keep; ""
// when nothing is open.
func (h *handler) advisorOpenItems(ctx context.Context, a *actor, modelID string) string {
	var lines []string
	if open, err := h.visibleInsights(ctx, a, modelID, []string{"new", "read", "acknowledged"}); err == nil {
		for i, in := range open {
			if i == 10 {
				lines = append(lines, fmt.Sprintf("and %d more findings", len(open)-10))
				break
			}
			lines = append(lines, fmt.Sprintf("finding %s (%s, kept %s, %s): %s", in.ID, in.Kind, in.CreatedAt.Format("2 Jan"), in.Status, in.Title))
		}
	}
	if rows, err := h.db.Query(ctx, `
		SELECT id::text, title, created_at FROM service.advisor_proposal
		WHERE model_id = $1::uuid AND user_id = $2::uuid AND status = 'proposed' ORDER BY created_at DESC LIMIT 10`, modelID, a.UserID); err == nil {
		for rows.Next() {
			var id, title string
			var at time.Time
			if rows.Scan(&id, &title, &at) == nil {
				lines = append(lines, fmt.Sprintf("proposal %s waiting for their decision since %s: %s", id, at.Format("2 Jan"), title))
			}
		}
		rows.Close()
	}
	if rows, err := h.db.Query(ctx, `
		SELECT text FROM service.advisor_memory WHERE model_id = $1::uuid AND user_id = $2::uuid AND kind = 'follow_up' AND state = 'active'
		ORDER BY created_at LIMIT 10`, modelID, a.UserID); err == nil {
		for rows.Next() {
			var text string
			if rows.Scan(&text) == nil {
				lines = append(lines, "follow-up they asked for: "+text)
			}
		}
		rows.Close()
	}
	return strings.Join(lines, "\n")
}

// describeGridChange says in words what a grid change that fired an
// investigation was (owner's demo, 2027-01-01): the event carries only ids,
// so each investigation had to find the change itself, and one concluded
// "nothing material" without seeing it. For one cell: its metric and
// members by name, the value before and after, who entered it and when; for
// several, their metric and members. "" when the payload names no change.
func (h *handler) describeGridChange(ctx context.Context, payload map[string]string) string {
	metricID, raw := payload["metric_id"], payload["members"]
	if _, err := uuid.Parse(metricID); err != nil || raw == "" {
		return ""
	}
	var members map[string][]string
	if json.Unmarshal([]byte(raw), &members) != nil || len(members) == 0 {
		return ""
	}
	var metric string
	_ = h.db.QueryRow(ctx, `SELECT COALESCE(NULLIF(label, ''), name) FROM model.metric_def WHERE id = $1::uuid`, metricID).Scan(&metric)
	dims := make([]string, 0, len(members))
	for d := range members {
		dims = append(dims, d)
	}
	sort.Strings(dims)
	single := true
	parts := make([]string, 0, len(dims))
	cell := map[string]string{}
	for _, d := range dims {
		codes := members[d]
		if len(codes) != 1 {
			single = false
		}
		var dimName string
		_ = h.db.QueryRow(ctx, `SELECT COALESCE(NULLIF(label, ''), name) FROM model.dimension_def WHERE id = $1::uuid`, d).Scan(&dimName)
		names := make([]string, 0, len(codes))
		for i, c := range codes {
			if i == 8 {
				names = append(names, fmt.Sprintf("and %d more", len(codes)-8))
				break
			}
			var label string
			if h.db.QueryRow(ctx, `SELECT COALESCE(NULLIF(label, ''), code) FROM model.dimension_member WHERE dimension_id = $1::uuid AND code = $2`, d, c).Scan(&label) != nil {
				label = c
			}
			names = append(names, fmt.Sprintf("%s (%s)", label, c))
		}
		if len(codes) == 1 {
			cell[d] = codes[0]
		}
		parts = append(parts, firstNonEmpty(dimName, "a dimension")+" "+strings.Join(names, ", "))
	}
	what := firstNonEmpty(metric, "a metric") + " for " + strings.Join(parts, " · ")
	if !single {
		return "What changed: " + what + " (several cells); read them as this person with query_grid."
	}
	key, _ := json.Marshal(cell)
	rows, err := h.db.Query(ctx, `
		SELECT value, COALESCE(entered_by::text, ''), entered_at FROM runtime.fact_input
		WHERE metric_id = $1::uuid AND dim_members = $2::jsonb AND revision_id = NULLIF($3, '')::uuid AND source_ref IS NULL
		ORDER BY entered_at DESC LIMIT 2`, metricID, string(key), payload["revision_id"])
	if err != nil {
		return "What changed: " + what + "."
	}
	type entry struct {
		v  *float64
		by string
		at time.Time
	}
	var got []entry
	for rows.Next() {
		var e entry
		if rows.Scan(&e.v, &e.by, &e.at) == nil {
			got = append(got, e)
		}
	}
	rows.Close()
	if len(got) == 0 {
		return "What changed: " + what + "."
	}
	num := func(v *float64) string {
		if v == nil {
			return "blank"
		}
		return strconv.FormatFloat(*v, 'f', -1, 64)
	}
	before := "blank"
	if len(got) > 1 {
		before = num(got[1].v)
	}
	out := fmt.Sprintf("What changed: %s, from %s to %s", what, before, num(got[0].v))
	if got[0].by != "" {
		out += ", by " + firstNonEmpty(h.personName(ctx, got[0].by), "someone")
	}
	return out + ", at " + got[0].at.UTC().Format("2006-01-02 15:04 UTC") + "."
}
