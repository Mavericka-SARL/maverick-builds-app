package gateway

// The AI Advisor's insights (docs/ADVISOR_FORECASTING_PLAN.md, stage 7d;
// UX-02): findings the Advisor keeps for one person, linked to the metrics and
// members they are about, so the Insights widget of a dashboard showing those
// lists them. Each is the person's own. Whether they may still see what an
// insight is about is checked every time it is shown: one about a metric or
// member now hidden from them is not shown (SEC-01).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mavericks-engine/mavericks/internal/aiassistant/providers"
)

var insightKinds = map[string]bool{"fact": true, "forecast": true, "hypothesis": true, "recommendation": true, "risk": true}

// insightKindsHelp is what each kind means, as people read it too (owner,
// 2027-01-01: "tell me about each type … it should be easily understood";
// the AI was told only what a hypothesis is, and called a value read from the
// Forecast scenario a forecast). Kept in step with web/src/consoles/insightKinds.ts.
const insightKindsHelp = "fact: already true in the data (an actual, a plan value, a change someone made; a value read from a Forecast scenario is a fact). " +
	"forecast: what a forecast you ran in this conversation expects to happen (run_forecast or forecast_result), with its accuracy. " +
	"hypothesis: what may be so, with the evidence and what would confirm or rule it out. " +
	"risk: something that could go wrong against the plan or a goal, and by how much. " +
	"recommendation: something to do, often with a proposal to approve."

// withInsight adds the finding a question was asked about ("Ask about it"
// names it by insight_id) to what the question was opened with: its kind,
// title, text and date, so the AI starts from what the finding says, not
// only from its title (owner's demo, 2027-01-01). Only the person's own
// finding of this model; any other id is dropped.
func (h *handler) withInsight(ctx context.Context, opened json.RawMessage, userID, modelID string) json.RawMessage {
	if len(opened) == 0 || string(opened) == "null" {
		return opened
	}
	var m map[string]any
	if json.Unmarshal(opened, &m) != nil {
		return opened
	}
	id, _ := m["insight_id"].(string)
	if id == "" {
		return opened
	}
	delete(m, "insight_id")
	if _, err := uuid.Parse(id); err == nil {
		var kind, title, body string
		var asOf time.Time
		if h.db.QueryRow(ctx, `SELECT kind, title, body, as_of FROM service.advisor_insight WHERE id = $1::uuid AND user_id = $2::uuid AND model_id = $3::uuid`,
			id, userID, modelID).Scan(&kind, &title, &body, &asOf) == nil {
			m["insight"] = map[string]any{"kind": kind, "title": title, "text": body, "as_of": asOf.UTC().Format(time.RFC3339)}
		}
	}
	out, err := json.Marshal(m)
	if err != nil {
		return opened
	}
	return out
}

func init() {
	advisorTools = append(advisorTools[:len(advisorTools)-2:len(advisorTools)-2], append([]advisorTool{
		{def: providers.ToolDef{Name: "record_insight",
			Description: "Keeps a finding for this person on their dashboards: the Insights widgets showing the metrics it names list it. A finding is a conclusion or a hypothesis, never a topic or a summary: its title says what is so, or may be so, with the figure and what it is compared with (last year, the plan, the baseline), and its implication what that means for their plan and what to check or do. A forecast is kept for what it shows against the plan or last year, not as a summary of it. Its figures must come from results you read or calculated; link the metrics and members it is about, and the proposal it leads to, if any.",
			Parameters: schema(`"kind":{"type":"string","enum":["fact","forecast","hypothesis","recommendation","risk"],"description":"`+insightKindsHelp+`"},`+
				`"title":{"type":"string","description":"the conclusion or hypothesis in one sentence, with its figure and comparison: 'Frozen food 6% above last year in June (8,197 vs 7,794)', never 'Frozen food forecast January–June'"},`+
				`"implication":{"type":"string","description":"what it means for this person's plan, and what to check or do next, in one or two sentences"},`+
				`"body":{"type":"string","description":"the evidence: the figures read or calculated, and, for a hypothesis, what would confirm or rule it out"},`+
				`"metric_ids":{"type":"array","items":{"type":"string"},"description":"the metrics it is about (at least one): it shows where they are shown"},`+
				`"members":{"type":"object","additionalProperties":{"type":"array","items":{"type":"string"}},"description":"dimension id to the member codes it is about"},`+
				`"proposal_id":{"type":"string"},`+
				`"sources":{"type":"array","items":{"type":"string"},"description":"links of research findings it rests on"},`+
				`"mapping":{"type":"object","properties":{"external":{"type":"string","description":"the outside name, as research gave it"},"sure":{"type":"boolean"},"members":{"type":"object","additionalProperties":{"type":"array","items":{"type":"string"}},"description":"dimension id to the codes of the members the outside name means or competes with (usually one product), from members; the person is asked about these only"}},"required":["external","sure","members"],"additionalProperties":false,"description":"for a finding about an outside name (a competitor's product, a retailer's item): which of our members it means or competes with, and whether you are sure"}`,
				"kind", "title", "implication", "body")},
			run: func(ctx context.Context, t *advisorTurn, args json.RawMessage) (any, error) {
				return t.recordInsight(ctx, args)
			}},
	}, advisorTools[len(advisorTools)-2:]...)...)
}

// recordInsight is the record_insight tool.
func (t *advisorTurn) recordInsight(ctx context.Context, args json.RawMessage) (any, error) {
	h := t.s.h
	var in struct {
		Kind        string              `json:"kind"`
		Title       string              `json:"title"`
		Implication string              `json:"implication"`
		Body        string              `json:"body"`
		MetricIDs   []string            `json:"metric_ids"`
		Members     map[string][]string `json:"members"`
		ProposalID  string              `json:"proposal_id"`
		Sources     []string            `json:"sources"`
		Mapping     *struct {
			External string              `json:"external"`
			Sure     bool                `json:"sure"`
			Members  map[string][]string `json:"members"`
		} `json:"mapping"`
	}
	if err := decodeArgs(args, &in); err != nil {
		return nil, err
	}
	in.Title = strings.TrimSpace(wholeFromThousand(in.Title))
	in.Body, in.Implication = wholeFromThousand(in.Body), wholeFromThousand(in.Implication)
	if !insightKinds[in.Kind] || in.Title == "" {
		return nil, errors.New("invalid_request: an insight needs a kind (fact, forecast, hypothesis, recommendation, risk) and a title")
	}
	// A finding says what it means (owner, 2027-01-01: "I do not understand
	// these insights"): its implication leads its text, and the list shows it
	// under the title.
	in.Implication = strings.TrimSpace(in.Implication)
	if in.Implication == "" {
		return nil, errors.New("invalid_request: say what the finding means for this person's plan and what to check or do (implication)")
	}
	in.Body = strings.TrimSpace(in.Implication + "\n\n" + strings.TrimSpace(in.Body))
	// A forecast is what a forecast run expects: without one, it is a fact
	// about the values read (a Forecast scenario's value is a stored one).
	if in.Kind == "forecast" {
		var ran bool
		if err := h.db.QueryRow(ctx, `
			SELECT EXISTS (SELECT 1 FROM service.advisor_evidence
			               WHERE (job_id = $1::uuid OR conversation_id = NULLIF($2, '')::uuid)
			                 AND tool IN ('run_forecast', 'forecast_result') AND result IS NOT NULL)`,
			t.hj.job.ID, t.input.ConversationID).Scan(&ran); err != nil {
			return nil, err
		}
		if !ran {
			return nil, errors.New("invalid_request: kind forecast is for what a forecast you ran expects (run_forecast or forecast_result); values read from the grids, a Forecast scenario's included, are a fact")
		}
	}
	// A finding shows on the dashboards that show its metrics: one about no
	// metric would show nowhere (a market finding kept so, 2027-01-01).
	if len(in.MetricIDs) == 0 {
		return nil, errors.New("invalid_request: name the metrics the finding is about (metric_ids): it shows where they are shown")
	}
	// Unsure which of our members an outside name means: the person is asked
	// about those members only, which must be among the finding's.
	reviewMembers := map[string][]string{}
	if in.Mapping != nil && !in.Mapping.Sure && strings.TrimSpace(in.Mapping.External) != "" {
		for dim, codes := range in.Mapping.Members {
			for _, c := range codes {
				if !slices.Contains(in.Members[dim], c) {
					return nil, fmt.Errorf("invalid_request: mapping.members names %q, which is not among the finding's members: name, from members, the member or members the outside name means or competes with", c)
				}
				reviewMembers[dim] = append(reviewMembers[dim], c)
			}
		}
		if len(reviewMembers) == 0 {
			return nil, errors.New("invalid_request: mapping.members names, from members, the member or members the outside name means or competes with (usually one product)")
		}
	}
	// SEC-01: a finding is kept for this person only about what they may
	// see. One about a metric or member hidden from them is refused, as a
	// developer's own insight is never given to such a person (D31): an
	// investigation run for everyone of a role keeps nothing for those it is
	// not about.
	if len(in.MetricIDs) > 0 || len(in.Members) > 0 {
		// The live revision, else the one this turn read, else the newest.
		var live string
		if err := h.db.QueryRow(ctx, `
			SELECT COALESCE(m.active_revision_id::text, NULLIF($2, ''),
			       (SELECT r.id::text FROM model.revision r WHERE r.model_id = m.id ORDER BY r.created_at DESC LIMIT 1), '')
			FROM core.model m WHERE m.id = $1::uuid`, t.hj.job.ModelID, t.hj.job.RevisionID).Scan(&live); err != nil {
			return nil, err
		}
		if live == "" {
			return nil, errors.New("invalid_request: the model has no revision to check this finding against")
		}
		target, err := h.liveInsightTarget(ctx, t.hj.job.ModelID, live, in.MetricIDs, in.Members)
		if err != nil {
			return nil, fmt.Errorf("invalid_request: %v", err)
		}
		ok, why, err := h.seesInsight(ctx, t.person, t.hj.job.ModelID, live, target)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("not_permitted: this person %s: keep nothing about it for them", why)
		}
	}
	ev, err := t.advisorEvidenceOf()
	if err != nil {
		return nil, err
	}
	if missing := ev.Unsupported(in.Title + "\n" + in.Body); len(missing) > 0 {
		var figs []string
		for _, f := range missing {
			figs = append(figs, f.Text)
		}
		return nil, fmt.Errorf("unsupported: these figures are in no result you read or calculated: %s", strings.Join(figs, ", "))
	}
	for _, id := range in.MetricIDs {
		var ok bool
		if _, err := uuid.Parse(id); err != nil {
			return nil, fmt.Errorf("invalid_request: %q is not a metric id", id)
		}
		if err := h.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM model.metric_def WHERE id = $1::uuid AND model_id = $2::uuid)`,
			id, t.hj.job.ModelID).Scan(&ok); err != nil || !ok {
			return nil, fmt.Errorf("invalid_request: %s is not a metric of this model", id)
		}
	}
	if in.ProposalID != "" {
		var ok bool
		if err := h.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM service.advisor_proposal WHERE id = $1::uuid AND user_id = $2::uuid AND job_id = $3::uuid)`,
			in.ProposalID, t.person.UserID, t.hj.job.ID).Scan(&ok); err != nil || !ok {
			return nil, errors.New("invalid_request: proposal_id is not a proposal of this answer")
		}
	}
	// Sources are links research returned in this investigation, kept with
	// their dates (EXT-02: provenance, never the pages).
	type insightSource struct {
		Source    string `json:"source"`
		Title     string `json:"title,omitempty"`
		Published string `json:"published,omitempty"`
	}
	sources := []insightSource{}
	if len(in.Sources) > 0 {
		found, err := t.researchSources(ctx)
		if err != nil {
			return nil, err
		}
		for _, link := range in.Sources {
			f, ok := found[sourceKey(link)]
			if !ok {
				return nil, fmt.Errorf("invalid_request: %s is not a link your research returned", cutText(link, 200))
			}
			sources = append(sources, insightSource{Source: f.Source, Title: f.Title, Published: f.Published})
		}
	}
	sourcesJSON, _ := json.Marshal(sources)
	needsReview := ""
	if in.Mapping != nil && !in.Mapping.Sure {
		needsReview = cutText(strings.TrimSpace(in.Mapping.External), 200)
	}
	// What the person confirmed already is not asked again.
	if needsReview != "" && len(reviewMembers) > 0 {
		asked := false
		for dim, codes := range reviewMembers {
			for _, code := range codes {
				var known bool
				_ = h.db.QueryRow(ctx, `
					SELECT EXISTS (SELECT 1 FROM service.advisor_mapping m JOIN model.dimension_def d ON d.lineage_id = m.dimension_lineage
					               WHERE d.id::text = $1 AND m.model_id = $2::uuid AND m.user_id = $3::uuid AND lower(m.external) = lower($4)
					                 AND m.member_code = $5 AND m.status = 'confirmed')`,
					dim, t.hj.job.ModelID, t.person.UserID, needsReview, code).Scan(&known)
				asked = asked || !known
			}
		}
		if !asked {
			needsReview = ""
		}
	}
	if in.Members == nil {
		in.Members = map[string][]string{}
	}
	members, _ := json.Marshal(in.Members)
	evidence, _ := json.Marshal([]map[string]string{{"job_id": t.hj.job.ID}})
	if in.MetricIDs == nil {
		in.MetricIDs = []string{}
	}
	source, ruleID := "chat", ""
	if t.hj.job.Kind == advisorInvestigationKind {
		var inv struct {
			RuleID string `json:"rule_id"`
		}
		_ = json.Unmarshal(t.hj.job.Input, &inv)
		source, ruleID = "investigation", inv.RuleID
	}
	if len(sources) > 0 {
		source = "research"
	}
	if needsReview == "" {
		reviewMembers = map[string][]string{}
	}
	reviewJSON, _ := json.Marshal(reviewMembers)
	key := insightKey(in.Kind, in.Title, in.MetricIDs, in.Members)
	// ROL-03: an equivalent finding the person still has open is the same
	// insight, brought up to date, not a second one; never across people.
	// A developer's own finding, or one a developer corrected, keeps the
	// developer's words (D31).
	var id string
	var developers bool
	err = h.db.QueryRow(ctx, `
		UPDATE service.advisor_insight SET evidence = evidence || $6::jsonb, as_of = now(), updated_at = now(),
		    title = CASE WHEN corrected_by IS NULL AND source <> 'developer' THEN $4 ELSE title END,
		    body = CASE WHEN corrected_by IS NULL AND source <> 'developer' THEN $5 ELSE body END,
		    sources = CASE WHEN jsonb_array_length($7::jsonb) > 0 AND corrected_by IS NULL AND source <> 'developer' THEN $7::jsonb ELSE sources END,
		    needs_review = CASE WHEN $8 <> '' AND corrected_by IS NULL AND source <> 'developer' THEN $8 ELSE needs_review END,
		    review_members = CASE WHEN $8 <> '' AND corrected_by IS NULL AND source <> 'developer' THEN $9::jsonb ELSE review_members END
		WHERE id = (SELECT id FROM service.advisor_insight WHERE model_id = $1::uuid AND user_id = $2::uuid AND dedupe_key = $3
		            AND status IN ('new', 'read', 'acknowledged') ORDER BY created_at DESC LIMIT 1)
		RETURNING id::text, (corrected_by IS NOT NULL OR source = 'developer')`, t.hj.job.ModelID, t.person.UserID, key, cutText(in.Title, 300),
		cutText(in.Body, 8000), evidence, sourcesJSON, needsReview, reviewJSON).Scan(&id, &developers)
	if err == nil {
		if developers {
			return map[string]any{"insight_id": id, "updated": true, "note": "The person has this finding already, in a developer's words: they stand, unchanged."}, nil
		}
		return map[string]any{"insight_id": id, "updated": true, "note": "The person had this finding already: it was brought up to date, not repeated."}, nil
	}
	var withdrawn bool
	if err := h.db.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM service.advisor_insight WHERE model_id = $1::uuid AND user_id = $2::uuid AND dedupe_key = $3 AND status = 'withdrawn')`,
		t.hj.job.ModelID, t.person.UserID, key).Scan(&withdrawn); err != nil {
		return nil, err
	}
	if withdrawn {
		return nil, errors.New("withdrawn: a developer withdrew this finding for this person; do not keep it again")
	}
	err = h.db.QueryRow(ctx, `
		INSERT INTO service.advisor_insight (application_id, model_id, user_id, kind, title, body, metric_ids, members, evidence,
		    proposal_id, conversation_id, dedupe_key, source, rule_id, sources, needs_review, review_members)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5, $6, $7::uuid[], $8, $9, NULLIF($10, '')::uuid, NULLIF($11, '')::uuid, $12, $13,
		    NULLIF($14, '')::uuid, $15, $16, $17::jsonb) RETURNING id::text`,
		t.hj.job.ApplicationID, t.hj.job.ModelID, t.person.UserID, in.Kind, cutText(in.Title, 300), cutText(in.Body, 8000),
		in.MetricIDs, members, evidence, in.ProposalID, t.input.ConversationID, key, source, ruleID, sourcesJSON, needsReview, reviewJSON).Scan(&id)
	if err != nil {
		return nil, err
	}
	return map[string]any{"insight_id": id, "note": "Shown on the person's dashboards in Insights widgets about these metrics."}, nil
}

// insightKey is what makes two findings the same: their kind, their title
// with its figures left out, their metrics and members.
func insightKey(kind, title string, metricIDs []string, members map[string][]string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(title) {
		switch {
		case r >= '0' && r <= '9', r == ',', r == '.', r == '%':
			b.WriteByte('#')
		case r == ' ' || r == '\t':
			if !strings.HasSuffix(b.String(), " ") {
				b.WriteByte(' ')
			}
		default:
			b.WriteRune(r)
		}
	}
	ids := append([]string(nil), metricIDs...)
	slices.Sort(ids)
	dims := make([]string, 0, len(members))
	for d, codes := range members {
		c := append([]string(nil), codes...)
		slices.Sort(c)
		dims = append(dims, d+"="+strings.Join(c, ","))
	}
	slices.Sort(dims)
	return kind + "|" + strings.Join(strings.Fields(b.String()), " ") + "|" + strings.Join(ids, ",") + "|" + strings.Join(dims, ";")
}

type advisorInsight struct {
	ID        string              `json:"id"`
	Kind      string              `json:"kind"`
	Title     string              `json:"title"`
	Body      string              `json:"body"`
	MetricIDs []string            `json:"metric_ids"`
	Members   map[string][]string `json:"members"`
	Status    string              `json:"status"`
	AsOf      time.Time           `json:"as_of"`
	CreatedAt time.Time           `json:"created_at"`
	Proposal  *advisorProposal    `json:"proposal,omitempty"`
	// Sources: where a finding from research is from (links and dates).
	Sources json.RawMessage `json:"sources"`
	// NeedsReview: the outside name whose members the Advisor was not sure
	// of, for the person to confirm or reject (EXT-02); "" when sure.
	NeedsReview string `json:"needs_review,omitempty"`
	// ReviewMembers: the members the person is asked about (empty on a
	// finding kept before 2027-01-01: then all its members).
	ReviewMembers map[string][]string `json:"review_members,omitempty"`
	// MemberNames: the names of the members it is about, by code.
	MemberNames map[string]string `json:"member_names,omitempty"`
	// AddedBy and CorrectedBy: the developer who wrote it, or corrected it
	// last (D31); "" for the Advisor's own words.
	AddedBy     string     `json:"added_by,omitempty"`
	CorrectedBy string     `json:"corrected_by,omitempty"`
	CorrectedAt *time.Time `json:"corrected_at,omitempty"`
	proposalID  string
	lineages    []string
}

// advisorInsights answers GET /api/advisor/insights?model_id=&metric_ids=&filters=&closed=:
// the caller's insights for an Insights widget: those about its metrics (all,
// when it names none) and the dashboard's chosen members, still visible to
// them, newest first.
func (h *handler) advisorInsights(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	modelID := q.Get("model_id")
	a, _, ok := h.advisorPerson(w, r, modelID)
	if !ok {
		return
	}
	ctx := r.Context()
	var widgetMetrics []string
	for _, id := range strings.Split(q.Get("metric_ids"), ",") {
		if _, err := uuid.Parse(strings.TrimSpace(id)); err == nil {
			widgetMetrics = append(widgetMetrics, strings.TrimSpace(id))
		}
	}
	chosen := map[string]string{}
	if f := q.Get("filters"); f != "" {
		if err := json.Unmarshal([]byte(f), &chosen); err != nil {
			jsonErr(w, errors.New("filters is a JSON object of dimension id to member code"), http.StatusBadRequest)
			return
		}
	}
	statuses := []string{"new", "read", "acknowledged"}
	if q.Get("closed") == "1" {
		statuses = append(statuses, "dismissed", "resolved")
	}
	list, err := h.visibleInsights(ctx, a, modelID, statuses)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	// The widget's metrics, by lineage: an insight kept in an earlier
	// revision is about the same metric in this one.
	want := map[string]bool{}
	if len(widgetMetrics) > 0 {
		rows, err := h.db.Query(ctx, `SELECT COALESCE(lineage_id, id)::text FROM model.metric_def WHERE id = ANY($1::uuid[])`, widgetMetrics)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		for rows.Next() {
			var l string
			if rows.Scan(&l) == nil {
				want[l] = true
			}
		}
		rows.Close()
	}
	// A finding about a member shows where the dashboard has chosen it, a
	// member above it or one below it: Bev 3's finding is about Bev too.
	chosenDims := make([]string, 0, len(chosen))
	for dim := range chosen {
		chosenDims = append(chosenDims, dim)
	}
	parents, err := h.memberParents(ctx, chosenDims)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	out := []*advisorInsight{}
	for _, in := range list {
		if len(want) > 0 {
			hit := false
			for _, l := range in.lineages {
				hit = hit || want[l]
			}
			if !hit {
				continue
			}
		}
		fits := true
		for dim, code := range chosen {
			codes, ok := in.Members[dim]
			if !ok || len(codes) == 0 {
				continue
			}
			hit := false
			for _, c := range codes {
				hit = hit || sameBranch(parents[dim], c, code)
			}
			fits = fits && hit
		}
		if fits {
			out = append(out, in)
		}
	}
	// The members' names, for a finding that asks about them.
	for _, in := range out {
		if in.NeedsReview == "" {
			continue
		}
		in.MemberNames = map[string]string{}
		for dim, codes := range in.Members {
			nrows, err := h.db.Query(ctx, `SELECT code, label FROM model.dimension_member WHERE dimension_id = $1::uuid AND code = ANY($2)`, dim, codes)
			if err != nil {
				continue
			}
			for nrows.Next() {
				var code, label string
				if nrows.Scan(&code, &label) == nil {
					in.MemberNames[code] = label
				}
			}
			nrows.Close()
		}
	}
	var props []string
	for _, in := range out {
		if in.proposalID != "" {
			props = append(props, in.proposalID)
		}
	}
	if len(props) > 0 {
		rows, err := h.db.Query(ctx, `SELECT `+proposalColumns+` FROM service.advisor_proposal WHERE id = ANY($1::uuid[]) AND user_id = $2::uuid`, props, a.UserID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		byID := map[string]*advisorProposal{}
		for rows.Next() {
			if p, err := scanProposal(rows); err == nil {
				byID[p.ID] = p
			}
		}
		rows.Close()
		for _, in := range out {
			in.Proposal = byID[in.proposalID]
		}
	}
	jsonOK(w, map[string]any{"insights": out})
}

// visibleInsights is the caller's insights of the given statuses that are
// about nothing now hidden from them.
func (h *handler) visibleInsights(ctx context.Context, a *actor, modelID string, statuses []string) ([]*advisorInsight, error) {
	var live string
	if err := h.db.QueryRow(ctx, `SELECT COALESCE(active_revision_id::text, '') FROM core.model WHERE id = $1::uuid`, modelID).Scan(&live); err != nil {
		return nil, err
	}
	hiddenByDim, metricRules, err := h.hiddenMemberFilter(ctx, a, modelID, live)
	if err != nil {
		return nil, err
	}
	// Metrics hidden from them now, by lineage.
	hiddenLineage := map[string]bool{}
	if len(metricRules) > 0 {
		rows, err := h.db.Query(ctx, `SELECT id::text, COALESCE(lineage_id, id)::text FROM model.metric_def WHERE model_id = $1::uuid AND revision_id = $2::uuid`, modelID, live)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, l string
			if rows.Scan(&id, &l) == nil && metricRules[id] == "hidden" {
				hiddenLineage[l] = true
			}
		}
		rows.Close()
	}
	rows, err := h.db.Query(ctx, `
		SELECT i.id::text, i.kind, i.title, i.body, i.members, i.status, i.as_of, i.created_at, COALESCE(i.proposal_id::text, ''),
		       COALESCE((SELECT array_agg(COALESCE(m.lineage_id, m.id)::text) FROM model.metric_def m WHERE m.id = ANY(i.metric_ids)), '{}'),
		       i.metric_ids::text[], i.sources, i.needs_review, i.review_members,
		       COALESCE(NULLIF(ab.display_name, ''), ab.email, ''), COALESCE(NULLIF(cb.display_name, ''), cb.email, ''), i.corrected_at
		FROM service.advisor_insight i
		LEFT JOIN identity.user ab ON ab.id = i.added_by
		LEFT JOIN identity.user cb ON cb.id = i.corrected_by
		WHERE i.model_id = $1::uuid AND i.user_id = $2::uuid AND i.status = ANY($3)
		ORDER BY i.created_at DESC LIMIT 300`, modelID, a.UserID, statuses)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*advisorInsight
	for rows.Next() {
		var in advisorInsight
		var members, reviewRaw []byte
		var sources []byte
		if err := rows.Scan(&in.ID, &in.Kind, &in.Title, &in.Body, &members, &in.Status, &in.AsOf, &in.CreatedAt, &in.proposalID,
			&in.lineages, &in.MetricIDs, &sources, &in.NeedsReview, &reviewRaw, &in.AddedBy, &in.CorrectedBy, &in.CorrectedAt); err != nil {
			return nil, err
		}
		// Shown with its figures of 1,000 and more whole, as it is kept
		// since 2027-01-01 (see wholeFromThousand): a finding kept before
		// reads the same.
		in.Title, in.Body = wholeFromThousand(in.Title), wholeFromThousand(in.Body)
		_ = json.Unmarshal(members, &in.Members)
		if _ = json.Unmarshal(reviewRaw, &in.ReviewMembers); len(in.ReviewMembers) == 0 {
			in.ReviewMembers = nil
		}
		in.Sources = json.RawMessage(sources)
		visible := true
		for _, l := range in.lineages {
			if hiddenLineage[l] {
				visible = false
			}
		}
		for dim, codes := range in.Members {
			for _, c := range codes {
				if hiddenByDim[dim][c] {
					visible = false
				}
			}
		}
		if visible {
			out = append(out, &in)
		}
	}
	return out, rows.Err()
}

// advisorInsightAct answers POST /api/advisor/insights/{id}/{act}: the caller
// reads, acknowledges, dismisses, resolves or reopens one of theirs.
func (h *handler) advisorInsightAct(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, errors.New("unauthorized"), http.StatusUnauthorized)
		return
	}
	next, ok := map[string]string{"read": "read", "acknowledge": "acknowledged", "dismiss": "dismissed", "resolve": "resolved", "reopen": "new"}[r.PathValue("act")]
	if !ok {
		jsonErr(w, errors.New("act is read, acknowledge, dismiss, resolve or reopen"), http.StatusBadRequest)
		return
	}
	id := r.PathValue("id")
	if _, err := uuid.Parse(id); err != nil {
		jsonErr(w, errors.New("insight not found"), http.StatusNotFound)
		return
	}
	reason, err := optionalReason(r)
	if err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	// "read" only moves a new one on; the others set what the person chose.
	var status, modelID, title, source string
	err = h.db.QueryRow(ctx, `
		UPDATE service.advisor_insight SET status = CASE WHEN $3 = 'read' AND status <> 'new' THEN status ELSE $3 END, updated_at = now()
		WHERE id = $1::uuid AND user_id = $2::uuid AND status <> 'withdrawn' RETURNING status, model_id::text, title, source`, id, a.UserID, next).
		Scan(&status, &modelID, &title, &source)
	if errors.Is(err, pgx.ErrNoRows) {
		jsonErr(w, errors.New("insight not found"), http.StatusNotFound)
		return
	}
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	// What they did with the Advisor's finding, kept for their later advice
	// (MEM-02); a developer's own finding is not the Advisor's advice.
	switch {
	case source == "developer":
	case next == "acknowledged" || next == "dismissed" || next == "resolved":
		if _, err := h.keepFeedback(ctx, modelID, a.UserID, "insight", id, next, reason, "", title); err != nil {
			h.log.Warn().Err(err).Str("insight", id).Msg("a finding's feedback was not kept")
		}
	case next == "new":
		_, _ = h.db.Exec(ctx, `DELETE FROM service.advisor_feedback WHERE insight_id = $1::uuid AND user_id = $2::uuid`, id, a.UserID)
	}
	jsonOK(w, map[string]any{"status": status})
}

// memberParents is, for each dimension named, its members' parents by code
// ("" for a member at the top).
func (h *handler) memberParents(ctx context.Context, dimIDs []string) (map[string]map[string]string, error) {
	out := map[string]map[string]string{}
	if len(dimIDs) == 0 {
		return out, nil
	}
	rows, err := h.db.Query(ctx, `
		SELECT m.dimension_id::text, m.code, COALESCE(p.code, '') FROM model.dimension_member m
		LEFT JOIN model.dimension_member p ON p.id = m.parent_member_id
		WHERE m.dimension_id = ANY($1::uuid[])`, dimIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var dim, code, parent string
		if err := rows.Scan(&dim, &code, &parent); err != nil {
			return nil, err
		}
		if out[dim] == nil {
			out[dim] = map[string]string{}
		}
		out[dim][code] = parent
	}
	return out, rows.Err()
}

// lineOf is a member and the members above it, nearest first.
func lineOf(parents map[string]string, code string) []string {
	line := []string{code}
	for i := 0; i < 64; i++ {
		p := parents[code]
		if p == "" || slices.Contains(line, p) {
			break
		}
		line = append(line, p)
		code = p
	}
	return line
}

// sameBranch says whether one member is the other or above or below it.
func sameBranch(parents map[string]string, a, b string) bool {
	return slices.Contains(lineOf(parents, a), b) || slices.Contains(lineOf(parents, b), a)
}
