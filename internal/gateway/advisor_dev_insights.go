package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mavericks-engine/mavericks/internal/notification"
	"github.com/mavericks-engine/mavericks/pkg/auditlog"
)

// Developer › AI Advisor › Insights (stage 9 of the AI Advisor plan, D31): a
// developer adds the Advisor's insights by hand, for roles or people,
// corrects or withdraws those it made, and tells people of them. Each person
// still gets only what they may see, and what they see says it was added or
// corrected by the developer. Findings a person kept from their own chat stay
// theirs: they are not listed here.

// asBusinessRoute is ctx with no builder or developer route marked: a check
// of another person's reach, made on a developer's request, asks what the
// business console opens for them (as form_record_access does).
func asBusinessRoute(ctx context.Context) context.Context {
	ctx = context.WithValue(ctx, builderRouteKey{}, false)
	return context.WithValue(ctx, developerRouteKey{}, false)
}

// insightTarget is what an insight is about, in the live revision, which
// business dashboards read.
type insightTarget struct {
	MetricIDs []string
	Members   map[string][]string
}

// same reports whether t and o are about the same metrics and members.
func (t insightTarget) same(o insightTarget) bool {
	return insightKey("", "", t.MetricIDs, t.Members) == insightKey("", "", o.MetricIDs, o.Members)
}

// liveInsightTarget maps metrics and dimensions of any revision of the model
// to the live revision's, by lineage. One the live revision lacks, or a
// member its dimension lacks, is refused.
func (h *handler) liveInsightTarget(ctx context.Context, modelID, live string, metricIDs []string, members map[string][]string) (insightTarget, error) {
	t := insightTarget{MetricIDs: []string{}, Members: map[string][]string{}}
	for _, id := range metricIDs {
		if _, err := uuid.Parse(id); err != nil {
			return t, fmt.Errorf("%q is not a metric id", id)
		}
		var liveID, label string
		err := h.db.QueryRow(ctx, `
			SELECT COALESCE(l.id::text, ''), COALESCE(NULLIF(m.label, ''), initcap(replace(m.name, '_', ' '))) FROM model.metric_def m
			LEFT JOIN model.metric_def l ON l.model_id = m.model_id AND l.revision_id = $3::uuid
			     AND COALESCE(l.lineage_id, l.id) = COALESCE(m.lineage_id, m.id)
			WHERE m.id = $1::uuid AND m.model_id = $2::uuid`, id, modelID, live).Scan(&liveID, &label)
		if errors.Is(err, pgx.ErrNoRows) {
			return t, fmt.Errorf("%s is not a metric of this model", id)
		}
		if err != nil {
			return t, err
		}
		if liveID == "" {
			return t, fmt.Errorf("%s is not in the live revision yet", label)
		}
		if !slices.Contains(t.MetricIDs, liveID) {
			t.MetricIDs = append(t.MetricIDs, liveID)
		}
	}
	for dim, codes := range members {
		if len(codes) == 0 {
			continue
		}
		if _, err := uuid.Parse(dim); err != nil {
			return t, fmt.Errorf("%q is not a dimension id", dim)
		}
		var liveDim, label string
		err := h.db.QueryRow(ctx, `
			SELECT COALESCE(l.id::text, ''), COALESCE(NULLIF(d.label, ''), d.name) FROM model.dimension_def d
			LEFT JOIN model.dimension_def l ON l.model_id = d.model_id AND l.revision_id = $3::uuid
			     AND COALESCE(l.lineage_id, l.id) = COALESCE(d.lineage_id, d.id)
			WHERE d.id = $1::uuid AND d.model_id = $2::uuid`, dim, modelID, live).Scan(&liveDim, &label)
		if errors.Is(err, pgx.ErrNoRows) {
			return t, fmt.Errorf("%s is not a dimension of this model", dim)
		}
		if err != nil {
			return t, err
		}
		if liveDim == "" {
			return t, fmt.Errorf("%s is not in the live revision yet", label)
		}
		want := slices.Compact(slices.Sorted(slices.Values(codes)))
		rows, err := h.db.Query(ctx, `SELECT code FROM model.dimension_member WHERE dimension_id = $1::uuid AND code = ANY($2)`, liveDim, want)
		if err != nil {
			return t, err
		}
		have := map[string]bool{}
		for rows.Next() {
			var c string
			if rows.Scan(&c) == nil {
				have[c] = true
			}
		}
		rows.Close()
		for _, c := range want {
			if !have[c] {
				return t, fmt.Errorf("%s has no member %s in the live revision", label, c)
			}
		}
		t.Members[liveDim] = slices.Compact(slices.Sorted(slices.Values(append(t.Members[liveDim], want...))))
	}
	return t, nil
}

// seesInsight reports whether a person may see an insight about t, and if
// not, why, in words for the developer.
func (h *handler) seesInsight(ctx context.Context, a *actor, modelID, live string, t insightTarget) (bool, string, error) {
	ctx = asBusinessRoute(ctx)
	if ok, err := h.actorCanAccessModel(ctx, a, modelID); err != nil || !ok {
		return false, "cannot open the model", err
	}
	hiddenByDim, metricRules, err := h.hiddenMemberFilter(ctx, a, modelID, live)
	if err != nil {
		return false, "", err
	}
	for _, id := range t.MetricIDs {
		if metricRules[id] == "hidden" {
			return false, "cannot see a metric it is about", nil
		}
	}
	for dim, codes := range t.Members {
		for _, c := range codes {
			if hiddenByDim[dim][c] {
				return false, "cannot see a member it is about", nil
			}
		}
	}
	return true, "", nil
}

// personName is how a person is shown: their name, else their e-mail.
func (h *handler) personName(ctx context.Context, userID string) string {
	var n string
	_ = h.db.QueryRow(ctx, `SELECT COALESCE(NULLIF(display_name, ''), email, '') FROM identity.user WHERE id = $1::uuid`, userID).Scan(&n)
	return n
}

// insightNotice is one notification of one person's insight.
type insightNotice struct {
	ApplicationID, ModelID, UserID, InsightID, DedupeKey string
	// JobID and RuleID: the investigation that sent it, "" when a developer did.
	JobID, RuleID                string
	Kind, Title, Summary, Action string
	// SentBy is the developer who sent it by hand; their name ends its text.
	SentBy, SentByName string
}

// noticeMessage is a notification's text: its summary, what it recommends,
// and who sent it, when a developer did.
func noticeMessage(summary, action, from string) string {
	m := summary
	if action != "" {
		m += "\n\nRecommended: " + action
	}
	if from != "" {
		m += "\n\nFrom " + from
	}
	return m
}

// tellOfInsight tells one person of one of their insights as they chose to
// hear (UX-03): "sent" at once, "queued" for their daily digest (due then),
// or "off" when they turned the AI Advisor's notifications off.
func (h *handler) tellOfInsight(ctx context.Context, n insightNotice) (string, time.Time, error) {
	pref, err := h.advisorNotifyPrefOf(ctx, n.ModelID, n.UserID)
	if err != nil {
		return "", time.Time{}, err
	}
	if pref.Delivery == "off" {
		return "off", time.Time{}, nil
	}
	summary, action := cutText(n.Summary, 1000), cutText(n.Action, 500)
	if pref.Delivery == "digest" {
		due := nextDigestAt(time.Now(), pref.DigestHour, pref.TimeZone)
		_, err := h.db.Exec(ctx, `
			INSERT INTO service.advisor_notice (application_id, model_id, user_id, insight_id, dedupe_key, job_id, rule_id, summary, action, due_at, sent_by)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5, NULLIF($6, '')::uuid, NULLIF($7, '')::uuid, $8, $9, $10, NULLIF($11, '')::uuid)`,
			n.ApplicationID, n.ModelID, n.UserID, n.InsightID, n.DedupeKey, n.JobID, n.RuleID, summary, action, due, n.SentBy)
		return "queued", due, err
	}
	var modelName string
	_ = h.db.QueryRow(ctx, `SELECT name FROM core.model WHERE id = $1::uuid`, n.ModelID).Scan(&modelName)
	vars := map[string]string{
		"subject": cutText(n.Title, 200), "message": noticeMessage(summary, action, n.SentByName),
		// What leaves the server says only that there is a finding (UX-04).
		"external_subject": "The AI Advisor has a finding for you",
		"external_message": fmt.Sprintf("A %s about %s. Open it to see it.", kindWord(n.Kind), modelName),
	}
	nid, err := notification.NewStoreOn(h.db.For(ctx)).Notify(ctx, n.UserID, "advisor_finding", vars, "advisor_insight", n.InsightID)
	if err != nil {
		return "", time.Time{}, err
	}
	_, err = h.db.Exec(ctx, `
		INSERT INTO service.advisor_notice (application_id, model_id, user_id, insight_id, dedupe_key, job_id, rule_id, summary, action,
		    sent_at, notification_id, sent_by)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5, NULLIF($6, '')::uuid, NULLIF($7, '')::uuid, $8, $9, now(), NULLIF($10, '')::uuid,
		    NULLIF($11, '')::uuid)`,
		n.ApplicationID, n.ModelID, n.UserID, n.InsightID, n.DedupeKey, n.JobID, n.RuleID, summary, action, nid, n.SentBy)
	return "sent", time.Now(), err
}

// developerOfModel is the caller when they develop the model named in the
// query; nil once answered.
func (h *handler) developerOfModel(w http.ResponseWriter, r *http.Request) (*actor, string) {
	a, err := h.resolveActor(r.Context(), r)
	if err != nil {
		jsonErr(w, errors.New("unauthorized"), http.StatusUnauthorized)
		return nil, ""
	}
	modelID := r.URL.Query().Get("model_id")
	if !h.developsModel(w, r, a, modelID) {
		return nil, ""
	}
	return a, modelID
}

type devInsightPerson struct {
	UserID    string     `json:"user_id"`
	Name      string     `json:"name"`
	InsightID string     `json:"insight_id"`
	Status    string     `json:"status"`
	Told      string     `json:"told"`
	ToldAt    *time.Time `json:"told_at,omitempty"`
}

// devInsight is one row of the developer's list: an insight of one person,
// or a developer's addition with its copy for each person it is for.
type devInsight struct {
	ID          string              `json:"id"`
	Kind        string              `json:"kind"`
	Title       string              `json:"title"`
	Body        string              `json:"body"`
	MetricIDs   []string            `json:"metric_ids"`
	Members     map[string][]string `json:"members"`
	About       string              `json:"about"`
	Source      string              `json:"source"`
	Rule        string              `json:"rule,omitempty"`
	AddedBy     string              `json:"added_by,omitempty"`
	CorrectedBy string              `json:"corrected_by,omitempty"`
	CorrectedAt *time.Time          `json:"corrected_at,omitempty"`
	Original    json.RawMessage     `json:"original,omitempty"`
	Sources     json.RawMessage     `json:"sources"`
	Summary     string              `json:"summary"`
	Action      string              `json:"action"`
	CreatedAt   time.Time           `json:"created_at"`
	AsOf        time.Time           `json:"as_of"`
	People      []devInsightPerson  `json:"people"`
}

// developerAdvisorInsights answers GET and POST /api/developer/advisor-insights?model_id=.
func (h *handler) developerAdvisorInsights(w http.ResponseWriter, r *http.Request) {
	a, modelID := h.developerOfModel(w, r)
	if a == nil {
		return
	}
	if r.Method == http.MethodPost {
		h.addDeveloperInsight(w, r, a, modelID)
		return
	}
	ctx := r.Context()
	rows, err := h.db.Query(ctx, `
		SELECT COALESCE(i.group_id, i.id)::text, i.id::text, i.user_id::text, COALESCE(NULLIF(u.display_name, ''), u.email, ''),
		       i.kind, i.title, i.body, i.metric_ids::text[], i.members, i.status, i.source, COALESCE(ar.name, ''),
		       COALESCE(NULLIF(ab.display_name, ''), ab.email, ''), COALESCE(NULLIF(cb.display_name, ''), cb.email, ''), i.corrected_at,
		       i.original, i.sources, i.created_at, i.as_of,
		       COALESCE(n.state, ''), n.at, COALESCE(n.summary, ''), COALESCE(n.action, '')
		FROM service.advisor_insight i
		LEFT JOIN identity.user u ON u.id = i.user_id
		LEFT JOIN identity.user ab ON ab.id = i.added_by
		LEFT JOIN identity.user cb ON cb.id = i.corrected_by
		LEFT JOIN workflow.automation_rule ar ON ar.id = i.rule_id
		LEFT JOIN LATERAL (
		    SELECT CASE WHEN sent_at IS NULL THEN 'queued' ELSE 'sent' END AS state, COALESCE(sent_at, due_at) AS at, summary, action
		    FROM service.advisor_notice WHERE insight_id = i.id ORDER BY created_at DESC LIMIT 1) n ON true
		WHERE i.model_id = $1::uuid AND i.source <> 'chat'
		ORDER BY i.created_at DESC, i.id LIMIT 2000`, modelID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	list := []*devInsight{}
	byGroup := map[string]*devInsight{}
	for rows.Next() {
		var group string
		var p devInsightPerson
		var d devInsight
		var members, original, sources []byte
		var correctedAt, toldAt *time.Time
		var summary, action string
		if err := rows.Scan(&group, &p.InsightID, &p.UserID, &p.Name, &d.Kind, &d.Title, &d.Body, &d.MetricIDs, &members, &p.Status,
			&d.Source, &d.Rule, &d.AddedBy, &d.CorrectedBy, &correctedAt, &original, &sources, &d.CreatedAt, &d.AsOf,
			&p.Told, &toldAt, &summary, &action); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		d.Title, d.Body = wholeFromThousand(d.Title), wholeFromThousand(d.Body)
		p.ToldAt = toldAt
		g := byGroup[group]
		if g == nil {
			g = &d
			g.ID = p.InsightID
			g.CorrectedAt = correctedAt
			_ = json.Unmarshal(members, &g.Members)
			if len(original) > 0 {
				g.Original = json.RawMessage(original)
			}
			g.Sources = json.RawMessage(sources)
			g.People = []devInsightPerson{}
			byGroup[group] = g
			list = append(list, g)
		}
		if g.Summary == "" && summary != "" {
			g.Summary, g.Action = summary, action
		}
		g.People = append(g.People, p)
	}
	if err := rows.Err(); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	rows.Close()
	about, err := h.insightAbouts(ctx, list)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	for _, d := range list {
		d.About = about[d.ID]
		slices.SortFunc(d.People, func(x, y devInsightPerson) int { return strings.Compare(x.Name, y.Name) })
	}
	settings, err := h.advisorSettingsOf(ctx, modelID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	roles, people, err := h.insightAudience(ctx, modelID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, map[string]any{"insights": list, "roles": roles, "people": people, "notify_enabled": settings.NotifyEnabled})
}

// insightAbouts is, per insight, what it is about in words: "Units · Market:
// Germany · Product: Bev 3".
func (h *handler) insightAbouts(ctx context.Context, list []*devInsight) (map[string]string, error) {
	var metricIDs, dimIDs []string
	codes := map[string][]string{}
	for _, d := range list {
		metricIDs = append(metricIDs, d.MetricIDs...)
		for dim, cs := range d.Members {
			dimIDs = append(dimIDs, dim)
			codes[dim] = append(codes[dim], cs...)
		}
	}
	names := map[string]string{}
	if len(metricIDs) > 0 || len(dimIDs) > 0 {
		// As the console names them: a metric's label or one made from its
		// name (/api/metrics), a dimension's label or its name (dimLabel).
		rows, err := h.db.Query(ctx, `
			SELECT id::text, COALESCE(label, ''), name, true FROM model.metric_def WHERE id = ANY($1::uuid[])
			UNION ALL SELECT id::text, COALESCE(label, ''), name, false FROM model.dimension_def WHERE id = ANY($2::uuid[])`, metricIDs, dimIDs)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, label, name string
			var metric bool
			if rows.Scan(&id, &label, &name, &metric) == nil {
				if metric {
					name = toLabel(name)
				}
				names[id] = cmpOr(label, name)
			}
		}
		rows.Close()
	}
	memberNames := map[string]map[string]string{}
	for dim, cs := range codes {
		memberNames[dim] = map[string]string{}
		rows, err := h.db.Query(ctx, `SELECT code, label FROM model.dimension_member WHERE dimension_id = $1::uuid AND code = ANY($2)`, dim, cs)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var c, l string
			if rows.Scan(&c, &l) == nil {
				memberNames[dim][c] = l
			}
		}
		rows.Close()
	}
	out := map[string]string{}
	for _, d := range list {
		var parts []string
		var metrics []string
		for _, id := range d.MetricIDs {
			metrics = append(metrics, cmpOr(names[id], "a metric no longer here"))
		}
		if len(metrics) > 0 {
			parts = append(parts, strings.Join(metrics, ", "))
		}
		dims := make([]string, 0, len(d.Members))
		for dim := range d.Members {
			dims = append(dims, dim)
		}
		slices.SortFunc(dims, func(x, y string) int { return strings.Compare(names[x], names[y]) })
		for _, dim := range dims {
			var ms []string
			for _, c := range d.Members[dim] {
				ms = append(ms, cmpOr(memberNames[dim][c], c))
			}
			parts = append(parts, cmpOr(names[dim], "a dimension")+": "+strings.Join(ms, ", "))
		}
		out[d.ID] = strings.Join(parts, " · ")
	}
	return out, nil
}

// insightAudience is the business roles of the model's workspace and the
// people who hold one: who a developer's insight may be for.
func (h *handler) insightAudience(ctx context.Context, modelID string) ([]map[string]string, []map[string]string, error) {
	roles := []map[string]string{}
	people := []map[string]string{}
	rows, err := h.db.Query(ctx, `
		SELECT 'role', br.id::text, br.name FROM identity.business_role br
		JOIN core.model m ON m.id = $1::uuid JOIN core.application app ON app.id = m.application_id
		JOIN core.workspace ws ON ws.id = br.workspace_id
		WHERE br.workspace_id = app.workspace_id OR (app.workspace_id IS NULL AND ws.customer_id = app.customer_id)
		UNION
		SELECT 'person', u.id::text, COALESCE(NULLIF(u.display_name, ''), u.email, '') FROM identity.business_role br
		JOIN identity.business_role_member brm ON brm.role_id = br.id
		JOIN identity.user u ON u.id = brm.user_id
		JOIN core.model m ON m.id = $1::uuid JOIN core.application app ON app.id = m.application_id
		JOIN core.workspace ws ON ws.id = br.workspace_id
		WHERE (br.workspace_id = app.workspace_id OR (app.workspace_id IS NULL AND ws.customer_id = app.customer_id)) AND u.disabled_at IS NULL
		ORDER BY 1, 3`, modelID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var kind, id, name string
		if err := rows.Scan(&kind, &id, &name); err != nil {
			return nil, nil, err
		}
		if kind == "role" {
			roles = append(roles, map[string]string{"id": id, "name": name})
		} else {
			people = append(people, map[string]string{"id": id, "name": name})
		}
	}
	return roles, people, rows.Err()
}

// devInsightText checks an insight's kind and text as a developer wrote them.
func devInsightText(kind, title, body string) (string, string, error) {
	title, body = strings.TrimSpace(title), strings.TrimSpace(body)
	if !insightKinds[kind] {
		return "", "", errors.New("kind is fact, forecast, hypothesis, recommendation or risk")
	}
	if title == "" || len([]rune(title)) > 300 {
		return "", "", errors.New("the title is 1 to 300 characters")
	}
	if len([]rune(body)) > 8000 {
		return "", "", errors.New("the text is at most 8,000 characters")
	}
	return title, body, nil
}

// addDeveloperInsight answers POST /api/developer/advisor-insights?model_id=:
// a developer's own insight, one copy for each person it is for who may see
// it; told to them as they chose to hear when the developer asks.
func (h *handler) addDeveloperInsight(w http.ResponseWriter, r *http.Request, a *actor, modelID string) {
	ctx := r.Context()
	var in struct {
		Kind      string              `json:"kind"`
		Title     string              `json:"title"`
		Body      string              `json:"body"`
		MetricIDs []string            `json:"metric_ids"`
		Members   map[string][]string `json:"members"`
		RoleIDs   []string            `json:"role_ids"`
		UserIDs   []string            `json:"user_ids"`
		Notify    bool                `json:"notify"`
		Summary   string              `json:"summary"`
		Action    string              `json:"action"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		jsonErr(w, fmt.Errorf("invalid body: %w", err), http.StatusBadRequest)
		return
	}
	title, body, err := devInsightText(in.Kind, in.Title, in.Body)
	if err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	for _, id := range append(slices.Clone(in.RoleIDs), in.UserIDs...) {
		if _, err := uuid.Parse(id); err != nil {
			jsonErr(w, fmt.Errorf("%q is not a role or person id", id), http.StatusBadRequest)
			return
		}
	}
	var live string
	if err := h.db.QueryRow(ctx, `SELECT COALESCE(active_revision_id::text, '') FROM core.model WHERE id = $1::uuid`, modelID).Scan(&live); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if live == "" {
		jsonErr(w, errors.New("the model has no live revision yet"), http.StatusBadRequest)
		return
	}
	target, err := h.liveInsightTarget(ctx, modelID, live, in.MetricIDs, in.Members)
	if err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	if in.Notify {
		settings, err := h.advisorSettingsOf(ctx, modelID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if !settings.NotifyEnabled {
			jsonErr(w, errors.New("notifications are off in this model: turn them on under What it may do, or add it without telling them"), http.StatusBadRequest)
			return
		}
	}
	// Who it is for: the people of the roles chosen and the people named;
	// everyone with a business role of the model's workspace when neither.
	everyone := len(in.RoleIDs) == 0 && len(in.UserIDs) == 0
	rows, err := h.db.Query(ctx, `
		SELECT DISTINCT brm.user_id::text FROM identity.business_role_member brm
		JOIN identity.business_role br ON br.id = brm.role_id
		JOIN core.model mo ON mo.id = $1::uuid JOIN core.application app ON app.id = mo.application_id
		JOIN core.workspace ws ON ws.id = br.workspace_id
		WHERE (br.workspace_id = app.workspace_id OR (app.workspace_id IS NULL AND ws.customer_id = app.customer_id))
		  AND ($2 OR br.id = ANY($3::uuid[]))`, modelID, everyone, in.RoleIDs)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	var candidates []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			candidates = append(candidates, id)
		}
	}
	rows.Close()
	for _, id := range in.UserIDs {
		if !slices.Contains(candidates, id) {
			candidates = append(candidates, id)
		}
	}
	type skipped struct {
		Name   string `json:"name"`
		Reason string `json:"reason"`
	}
	var recipients []string
	skips := []skipped{}
	for _, uid := range candidates {
		p, err := h.actorByUserID(ctx, uid)
		if err != nil || p == nil {
			skips = append(skips, skipped{Name: cmpOr(h.personName(ctx, uid), "a person"), Reason: "has no account here"})
			continue
		}
		ok, why, err := h.seesInsight(ctx, p, modelID, live, target)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if !ok {
			skips = append(skips, skipped{Name: cmpOr(h.personName(ctx, uid), "a person"), Reason: why})
			continue
		}
		recipients = append(recipients, uid)
	}
	if len(recipients) == 0 {
		msg := "nobody it is for may see it"
		if len(skips) > 0 {
			var why []string
			for i, s := range skips {
				if i == 5 {
					why = append(why, fmt.Sprintf("and %d more", len(skips)-5))
					break
				}
				why = append(why, s.Name+" "+s.Reason)
			}
			msg += ": " + strings.Join(why, "; ")
		}
		jsonErr(w, errors.New(msg), http.StatusBadRequest)
		return
	}
	appID, err := h.appIDFromModelID(ctx, modelID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	group := uuid.NewString()
	key := insightKey(in.Kind, title, target.MetricIDs, target.Members)
	members, _ := json.Marshal(target.Members)
	tx, err := h.db.Begin(ctx)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()
	copies := map[string]string{}
	for _, uid := range recipients {
		var id string
		if err := tx.QueryRow(ctx, `
			INSERT INTO service.advisor_insight (application_id, model_id, user_id, kind, title, body, metric_ids, members, dedupe_key,
			    source, added_by, group_id)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5, $6, $7::uuid[], $8, $9, 'developer', $10::uuid, $11::uuid) RETURNING id::text`,
			appID, modelID, uid, in.Kind, title, body, target.MetricIDs, members, key, a.UserID, group).Scan(&id); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		copies[uid] = id
	}
	if err := tx.Commit(ctx); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	told := map[string]int{}
	if in.Notify {
		told = h.tellCopies(ctx, a, appID, modelID, in.Kind, title, cmpOr(strings.TrimSpace(in.Summary), cutText(cmpOr(body, title), 1000)),
			strings.TrimSpace(in.Action), key, copies)
	}
	auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
		Category: auditlog.CategoryDataChange, EventType: auditlog.EventAdvisorInsightAdded,
		ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","), ResourceType: "advisor_insight", ResourceID: group,
		Metadata: map[string]string{"model_id": modelID, "kind": in.Kind, "title": cutText(title, 200), "people": strconv.Itoa(len(copies)),
			"skipped": strconv.Itoa(len(skips)), "sent": strconv.Itoa(told["sent"]), "queued": strconv.Itoa(told["queued"])},
	})
	jsonOK(w, map[string]any{"id": copies[recipients[0]], "people": len(copies), "skipped": skips, "sent": told["sent"],
		"queued": told["queued"], "off": told["off"]})
}

// tellCopies tells each person of their copy of an insight, as they chose
// to hear; it counts what happened ("sent", "queued", "off", "failed").
func (h *handler) tellCopies(ctx context.Context, a *actor, appID, modelID, kind, title, summary, action, key string, copies map[string]string) map[string]int {
	told := map[string]int{}
	name := h.personName(ctx, a.UserID)
	for uid, id := range copies {
		state, _, err := h.tellOfInsight(ctx, insightNotice{ApplicationID: appID, ModelID: modelID, UserID: uid, InsightID: id,
			DedupeKey: key, Kind: kind, Title: title, Summary: summary, Action: action, SentBy: a.UserID, SentByName: name})
		if err != nil {
			h.log.Warn().Err(err).Str("insight", id).Msg("a developer's notification could not be sent")
			state = "failed"
		}
		told[state]++
	}
	return told
}

// insightCopy is one person's copy of an insight a developer acts on.
type insightCopy struct {
	ID, UserID, Status string
	Told               bool
}

// devInsightCopies loads the insight in the path, when it is of the model
// and not a person's own chat finding, with every copy of it: the people a
// developer's addition is for, or the one person an Advisor's finding is
// for. Nil once answered.
func (h *handler) devInsightCopies(w http.ResponseWriter, r *http.Request, modelID string) (*devInsight, string, []insightCopy) {
	ctx := r.Context()
	id := r.PathValue("id")
	if _, err := uuid.Parse(id); err != nil {
		jsonErr(w, errors.New("insight not found"), http.StatusNotFound)
		return nil, "", nil
	}
	var d devInsight
	var group, key string
	var members []byte
	err := h.db.QueryRow(ctx, `
		SELECT COALESCE(group_id::text, ''), kind, title, body, metric_ids::text[], members, source, dedupe_key FROM service.advisor_insight
		WHERE id = $1::uuid AND model_id = $2::uuid AND source <> 'chat'`, id, modelID).
		Scan(&group, &d.Kind, &d.Title, &d.Body, &d.MetricIDs, &members, &d.Source, &key)
	if errors.Is(err, pgx.ErrNoRows) {
		jsonErr(w, errors.New("insight not found"), http.StatusNotFound)
		return nil, "", nil
	}
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return nil, "", nil
	}
	_ = json.Unmarshal(members, &d.Members)
	d.ID = id
	rows, err := h.db.Query(ctx, `
		SELECT i.id::text, i.user_id::text, i.status,
		       EXISTS (SELECT 1 FROM service.advisor_notice n WHERE n.insight_id = i.id AND n.sent_at IS NOT NULL)
		FROM service.advisor_insight i WHERE i.id = $1::uuid OR ($2 <> '' AND i.group_id::text = $2) ORDER BY i.id`, id, group)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return nil, "", nil
	}
	defer rows.Close()
	var copies []insightCopy
	for rows.Next() {
		var c insightCopy
		if err := rows.Scan(&c.ID, &c.UserID, &c.Status, &c.Told); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return nil, "", nil
		}
		copies = append(copies, c)
	}
	return &d, key, copies
}

// developerAdvisorInsightCorrect answers PATCH
// /api/developer/advisor-insights/{id}?model_id=: a developer corrects an
// insight, every copy of it, and what its notifications say. What it said
// before the first correction is kept; a person who could not see it once
// corrected no longer gets it; people told of it may be told again.
func (h *handler) developerAdvisorInsightCorrect(w http.ResponseWriter, r *http.Request) {
	a, modelID := h.developerOfModel(w, r)
	if a == nil {
		return
	}
	ctx := r.Context()
	var in struct {
		Kind      *string              `json:"kind"`
		Title     *string              `json:"title"`
		Body      *string              `json:"body"`
		MetricIDs *[]string            `json:"metric_ids"`
		Members   *map[string][]string `json:"members"`
		Summary   *string              `json:"summary"`
		Action    *string              `json:"action"`
		TellAgain bool                 `json:"tell_again"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		jsonErr(w, fmt.Errorf("invalid body: %w", err), http.StatusBadRequest)
		return
	}
	d, key, copies := h.devInsightCopies(w, r, modelID)
	if d == nil {
		return
	}
	kind, title, body := d.Kind, d.Title, d.Body
	if in.Kind != nil {
		kind = *in.Kind
	}
	if in.Title != nil {
		title = *in.Title
	}
	if in.Body != nil {
		body = *in.Body
	}
	title, body, err := devInsightText(kind, title, body)
	if err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	var live string
	if err := h.db.QueryRow(ctx, `SELECT COALESCE(active_revision_id::text, '') FROM core.model WHERE id = $1::uuid`, modelID).Scan(&live); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	before := insightTarget{MetricIDs: d.MetricIDs, Members: d.Members}
	target := before
	if in.MetricIDs != nil || in.Members != nil {
		metricIDs, members := d.MetricIDs, d.Members
		if in.MetricIDs != nil {
			metricIDs = *in.MetricIDs
		}
		if in.Members != nil {
			members = *in.Members
		}
		if target, err = h.liveInsightTarget(ctx, modelID, live, metricIDs, members); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
	}
	var summary, action string
	if in.Summary != nil {
		summary = strings.TrimSpace(*in.Summary)
	}
	if in.Action != nil {
		action = strings.TrimSpace(*in.Action)
	}
	// A copy whose person may not see what it is now about is theirs no more.
	type gone struct {
		Name   string `json:"name"`
		Reason string `json:"reason"`
	}
	gones := []gone{}
	keep := map[string]bool{}
	for _, c := range copies {
		if c.Status == "withdrawn" {
			continue
		}
		if !target.same(before) {
			p, err := h.actorByUserID(ctx, c.UserID)
			ok, why := false, "has no account here"
			if err == nil && p != nil {
				if ok, why, err = h.seesInsight(ctx, p, modelID, live, target); err != nil {
					jsonErr(w, err, http.StatusInternalServerError)
					return
				}
			}
			if !ok {
				gones = append(gones, gone{Name: cmpOr(h.personName(ctx, c.UserID), "a person"), Reason: why})
				continue
			}
		}
		keep[c.ID] = true
	}
	members, _ := json.Marshal(target.Members)
	tx, err := h.db.Begin(ctx)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()
	name := h.personName(ctx, a.UserID)
	ids := make([]string, 0, len(copies))
	for _, c := range copies {
		ids = append(ids, c.ID)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE service.advisor_insight SET
		    original = COALESCE(original, jsonb_build_object('kind', kind, 'title', title, 'body', body,
		        'metric_ids', to_jsonb(metric_ids), 'members', members)),
		    kind = $2, title = $3, body = $4, metric_ids = $5::uuid[], members = $6, corrected_by = $7::uuid, corrected_at = now(), updated_at = now()
		WHERE id = ANY($1::uuid[])`, ids, kind, title, body, target.MetricIDs, members, a.UserID); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	var withdrawn []string
	for _, c := range copies {
		if c.Status != "withdrawn" && !keep[c.ID] {
			withdrawn = append(withdrawn, c.ID)
		}
	}
	if len(withdrawn) > 0 {
		if _, err := tx.Exec(ctx, `UPDATE service.advisor_insight SET status = 'withdrawn' WHERE id = ANY($1::uuid[])`, withdrawn); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if _, err := tx.Exec(ctx, `DELETE FROM service.advisor_notice WHERE insight_id = ANY($1::uuid[]) AND sent_at IS NULL`, withdrawn); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
	}
	// What its notifications say: those waiting for a digest, and those
	// sent by themselves in the console (a digest's covers several findings:
	// its link opens them as they are now). E-mails said only that there is
	// a finding (UX-04): nothing in them to correct.
	if in.Summary != nil || in.Action != nil {
		if _, err := tx.Exec(ctx, `
			UPDATE service.advisor_notice SET summary = CASE WHEN $2 THEN $3 ELSE summary END, action = CASE WHEN $4 THEN $5 ELSE action END,
			    corrected_by = $6::uuid, corrected_at = now()
			WHERE insight_id = ANY($1::uuid[])`, ids, in.Summary != nil, cutText(summary, 1000), in.Action != nil, cutText(action, 500),
			a.UserID); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
	}
	nrows, err := tx.Query(ctx, `
		SELECT n.notification_id::text, n.summary, n.action, COALESCE(NULLIF(sb.display_name, ''), sb.email, '')
		FROM service.advisor_notice n
		JOIN notification.notification nn ON nn.id = n.notification_id AND nn.resource_type = 'advisor_insight' AND nn.resource_id::text = n.insight_id::text
		LEFT JOIN identity.user sb ON sb.id = n.sent_by
		WHERE n.insight_id = ANY($1::uuid[]) AND n.sent_at IS NOT NULL`, ids)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	type sentNote struct{ id, summary, action, by string }
	var sent []sentNote
	for nrows.Next() {
		var s sentNote
		if nrows.Scan(&s.id, &s.summary, &s.action, &s.by) == nil {
			sent = append(sent, s)
		}
	}
	nrows.Close()
	for _, s := range sent {
		msg := noticeMessage(s.summary, s.action, s.by) + "\n\nCorrected by " + name
		if _, err := tx.Exec(ctx, `
			UPDATE notification.notification SET template_vars = template_vars || jsonb_build_object('subject', $2::text, 'message', $3::text)
			WHERE id = $1::uuid`, s.id, cutText(title, 200), msg); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
	}
	if err := tx.Commit(ctx); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	told := map[string]int{}
	if in.TellAgain {
		settings, err := h.advisorSettingsOf(ctx, modelID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if settings.NotifyEnabled {
			again := map[string]string{}
			for _, c := range copies {
				if c.Told && keep[c.ID] {
					again[c.UserID] = c.ID
				}
			}
			appID, err := h.appIDFromModelID(ctx, modelID)
			if err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			told = h.tellCopies(ctx, a, appID, modelID, kind, "Corrected: "+title,
				cmpOr(summary, cutText(cmpOr(body, title), 1000)), action, key, again)
		} else {
			told["notifications_off"] = 1
		}
	}
	auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
		Category: auditlog.CategoryDataChange, EventType: auditlog.EventAdvisorInsightCorrected,
		ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","), ResourceType: "advisor_insight", ResourceID: d.ID,
		Metadata: map[string]string{"model_id": modelID, "source": d.Source, "title_before": cutText(d.Title, 200), "title_after": cutText(title, 200),
			"kind_before": d.Kind, "kind_after": kind, "about_changed": strconv.FormatBool(!target.same(before)),
			"people": strconv.Itoa(len(keep)), "withdrawn": strconv.Itoa(len(withdrawn)), "told_again": strconv.Itoa(told["sent"] + told["queued"])},
	})
	jsonOK(w, map[string]any{"people": len(keep), "no_longer_for": gones, "sent": told["sent"], "queued": told["queued"],
		"off": told["off"], "notifications_off": told["notifications_off"] > 0})
}

// developerAdvisorInsightAct answers POST
// /api/developer/advisor-insights/{id}/{act}?model_id=: withdraw it from
// everyone it is for (and what waits for their digest), restore it, or tell
// them of it now as each chose to hear.
func (h *handler) developerAdvisorInsightAct(w http.ResponseWriter, r *http.Request) {
	a, modelID := h.developerOfModel(w, r)
	if a == nil {
		return
	}
	ctx := r.Context()
	act := r.PathValue("act")
	if act != "withdraw" && act != "restore" && act != "notify" {
		jsonErr(w, errors.New("act is withdraw, restore or notify"), http.StatusBadRequest)
		return
	}
	var in struct {
		Summary string `json:"summary"`
		Action  string `json:"action"`
	}
	if act == "notify" && r.ContentLength != 0 {
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil {
			jsonErr(w, fmt.Errorf("invalid body: %w", err), http.StatusBadRequest)
			return
		}
	}
	d, key, copies := h.devInsightCopies(w, r, modelID)
	if d == nil {
		return
	}
	ids := make([]string, 0, len(copies))
	for _, c := range copies {
		ids = append(ids, c.ID)
	}
	meta := map[string]string{"model_id": modelID, "title": cutText(d.Title, 200), "people": strconv.Itoa(len(copies))}
	out := map[string]any{}
	var event auditlog.EventType
	switch act {
	case "withdraw":
		event = auditlog.EventAdvisorInsightWithdrawn
		tx, err := h.db.Begin(ctx)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `UPDATE service.advisor_insight SET status = 'withdrawn', updated_at = now() WHERE id = ANY($1::uuid[])`, ids); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		tag, err := tx.Exec(ctx, `DELETE FROM service.advisor_notice WHERE insight_id = ANY($1::uuid[]) AND sent_at IS NULL`, ids)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if err := tx.Commit(ctx); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		meta["digest_lines_dropped"] = strconv.FormatInt(tag.RowsAffected(), 10)
		out["withdrawn"] = len(ids)
	case "restore":
		event = auditlog.EventAdvisorInsightRestored
		if _, err := h.db.Exec(ctx, `UPDATE service.advisor_insight SET status = 'new', updated_at = now() WHERE id = ANY($1::uuid[]) AND status = 'withdrawn'`, ids); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		out["restored"] = len(ids)
	case "notify":
		event = auditlog.EventAdvisorInsightNotified
		settings, err := h.advisorSettingsOf(ctx, modelID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if !settings.NotifyEnabled {
			jsonErr(w, errors.New("notifications are off in this model: turn them on under What it may do"), http.StatusBadRequest)
			return
		}
		appID, err := h.appIDFromModelID(ctx, modelID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		live := map[string]string{}
		for _, c := range copies {
			if c.Status != "withdrawn" {
				live[c.UserID] = c.ID
			}
		}
		if len(live) == 0 {
			jsonErr(w, errors.New("it is withdrawn: restore it first"), http.StatusBadRequest)
			return
		}
		told := h.tellCopies(ctx, a, appID, modelID, d.Kind, d.Title,
			cmpOr(strings.TrimSpace(in.Summary), cutText(cmpOr(d.Body, d.Title), 1000)), strings.TrimSpace(in.Action), key, live)
		meta["sent"], meta["queued"], meta["off"] = strconv.Itoa(told["sent"]), strconv.Itoa(told["queued"]), strconv.Itoa(told["off"])
		out["sent"], out["queued"], out["off"], out["failed"] = told["sent"], told["queued"], told["off"], told["failed"]
	}
	auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
		Category: auditlog.CategoryDataChange, EventType: event,
		ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","), ResourceType: "advisor_insight", ResourceID: d.ID, Metadata: meta,
	})
	jsonOK(w, out)
}
