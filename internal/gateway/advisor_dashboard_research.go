package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/mavericks-engine/mavericks/internal/services"
)

// Outside news for a dashboard (owner, 2027-01-01: "these insights maybe
// should include also external research relevant to specific dashboard").
// A developer turns it on in an AI Advisor insights widget, with what to look
// out for if they like (widget_props.research {enabled, brief}); it stays off
// otherwise. A person who may open the dashboard then asks for it there: an
// investigation for them alone, with the web research investigations have
// (searches logged, pages read as data, findings with their sources), about
// the figures the widget shows and the members the dashboard's selector bar
// has chosen. What it keeps are their findings, in that widget.
//
//	POST /api/dashboard-widgets/{id}/insights/research  {filters: {dimension id: code}}
//	GET  /api/dashboard-widgets/{id}/insights/research?job=
var errInsightsWidgetNotFound = errors.New("insights widget not found")

type insightsResearchSettings struct {
	Enabled bool   `json:"enabled"`
	Brief   string `json:"brief"`
}

// insightsWidgetResearch is a widget's research settings and the metrics it
// shows (none: every finding).
func insightsWidgetResearch(props []byte) (insightsResearchSettings, []string) {
	var p struct {
		MetricIDs []string                 `json:"metric_ids"`
		Research  insightsResearchSettings `json:"research"`
	}
	_ = json.Unmarshal(props, &p)
	p.Research.Brief = strings.TrimSpace(p.Research.Brief)
	return p.Research, p.MetricIDs
}

func (h *handler) insightsWidgetResearch(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, errors.New("unauthorized"), http.StatusUnauthorized)
		return
	}
	iw, props, err := h.loadServiceWidget(ctx, r.PathValue("id"), "advisor_insights", errInsightsWidgetNotFound)
	if errors.Is(err, errInsightsWidgetNotFound) {
		jsonErr(w, err, http.StatusNotFound)
		return
	}
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if !h.mayOpenDashboard(ctx, a, iw.DashboardID) {
		jsonErr(w, errInsightsWidgetNotFound, http.StatusNotFound)
		return
	}
	if r.Method == http.MethodGet {
		h.insightsResearchStatus(w, r, a, iw.ModelID)
		return
	}
	settings, metricIDs := insightsWidgetResearch(props)
	if !settings.Enabled {
		jsonErr(w, errors.New("outside research is not turned on in this widget: its developer can turn it on"), http.StatusConflict)
		return
	}
	var b struct {
		Filters map[string]string `json:"filters"`
	}
	if err := decodeStrict(r, &b); err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	if len(b.Filters) > 20 {
		jsonErr(w, errors.New("at most 20 filters"), http.StatusBadRequest)
		return
	}
	for d, c := range b.Filters {
		if _, err := uuid.Parse(d); err != nil || c == "" || len(c) > 200 {
			jsonErr(w, errors.New("filters are dimension ids to member codes"), http.StatusBadRequest)
			return
		}
	}
	if h.services == nil || !h.services.Installed(services.Advisor) {
		jsonErr(w, errors.New("the AI Advisor is not installed on this server"), http.StatusServiceUnavailable)
		return
	}
	if st := h.services.Status(ctx, services.Advisor); st.State != "running" {
		jsonErr(w, errors.New("the AI Advisor is not running on this server"), http.StatusServiceUnavailable)
		return
	}
	key, err := h.chooseAdvisorKey(ctx, h.customerOfApplication(ctx, iw.AppID), iw.AppID)
	if err != nil {
		jsonErr(w, err, http.StatusServiceUnavailable)
		return
	}
	if key.Source == "none" {
		jsonErr(w, errors.New("no AI key is set for the AI Advisor"), http.StatusServiceUnavailable)
		return
	}
	if key.Provider != "openai" {
		jsonErr(w, errors.New("outside research uses OpenAI's web search, and the AI Advisor's key is not OpenAI's"), http.StatusConflict)
		return
	}
	if mode, _, err := h.advisorPolicyFor(ctx, a.UserID, iw.ModelID, "read_analyse"); err != nil || mode == policyOff {
		jsonErr(w, errors.New("the model's developer does not let the AI Advisor analyse for you"), http.StatusForbidden)
		return
	}
	brief, about, err := h.insightsResearchBrief(ctx, iw.DashboardID, metricIDs, b.Filters, settings.Brief)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	// One look at a time: asked again within ten minutes for the same view,
	// the same investigation is answered.
	view, _ := json.Marshal(b.Filters)
	sum := sha256.Sum256([]byte(iw.ID + "|" + a.UserID + "|" + string(view)))
	idem := "dashres." + hex.EncodeToString(sum[:8]) + "." + time.Now().UTC().Truncate(10*time.Minute).Format("200601021504")
	payload, _ := json.Marshal(map[string]string{"dashboard_id": iw.DashboardID, "widget_id": iw.ID, "about": about})
	input, _ := json.Marshal(map[string]any{"rule_name": "Outside news for the dashboard", "trigger": "dashboard", "caller": "the person, from the dashboard",
		"payload": json.RawMessage(payload), "brief": brief, "research": true, "notify": false})
	job, err := h.services.Enqueue(ctx, a, services.NewJob{Service: services.Advisor, Kind: advisorInvestigationKind,
		ApplicationID: iw.AppID, ModelID: iw.ModelID, TriggerType: "dashboard_research", Input: input, MaxAttempts: 1,
		IdempotencyKey: idem}, false)
	if err != nil {
		writeStatusErr(w, err)
		return
	}
	jsonOK(w, map[string]any{"job_id": job.ID, "status": job.Status, "about": about})
}

// insightsResearchBrief is what the investigation looks out for: the
// dashboard, the figures the widget shows, the members chosen, and the
// developer's words.
func (h *handler) insightsResearchBrief(ctx context.Context, dashboardID string, metricIDs []string, filters map[string]string, devBrief string) (string, string, error) {
	var dash string
	if err := h.db.QueryRow(ctx, `SELECT name FROM model.dashboard_def WHERE id = $1::uuid`, dashboardID).Scan(&dash); err != nil {
		return "", "", err
	}
	var metrics []string
	if len(metricIDs) > 0 {
		rows, err := h.db.Query(ctx, `SELECT COALESCE(NULLIF(label, ''), name) FROM model.metric_def WHERE id = ANY($1::uuid[]) ORDER BY 1`, metricIDs)
		if err != nil {
			return "", "", err
		}
		for rows.Next() {
			var n string
			if rows.Scan(&n) == nil {
				metrics = append(metrics, n)
			}
		}
		rows.Close()
	}
	dims := make([]string, 0, len(filters))
	for d := range filters {
		dims = append(dims, d)
	}
	sort.Strings(dims)
	var chosen []string
	for _, d := range dims {
		var dn, ml string
		_ = h.db.QueryRow(ctx, `
			SELECT COALESCE(NULLIF(dd.label, ''), dd.name), COALESCE((SELECT COALESCE(NULLIF(m.label, ''), m.code) FROM model.dimension_member m WHERE m.dimension_id = dd.id AND m.code = $2 LIMIT 1), $2)
			FROM model.dimension_def dd WHERE dd.id = $1::uuid`, d, filters[d]).Scan(&dn, &ml)
		if dn != "" {
			chosen = append(chosen, fmt.Sprintf("%s %s (dimension %s, member %s)", dn, ml, d, filters[d]))
		}
	}
	about := fmt.Sprintf("the dashboard %q", dash)
	if len(metrics) > 0 {
		about += ": " + strings.Join(metrics, ", ")
	}
	if len(chosen) > 0 {
		about += ", for " + strings.Join(chosen, "; ")
	}
	brief := "The person asked, from " + about + ", what outside events could change these figures: competitors and competing products, retailers and their promotions, prices, regulation, weather, supply. Plan the searches for what they look at, read the figures they concern, and keep what may matter as a hypothesis or a risk, with its source, linked to these metrics and members; say it when nothing material was found."
	if devBrief != "" {
		brief += " Their developer says what to look out for: " + devBrief
	}
	return brief, about, nil
}

// insightsResearchStatus is where a person's look outside stands.
func (h *handler) insightsResearchStatus(w http.ResponseWriter, r *http.Request, a *actor, modelID string) {
	ctx := r.Context()
	id := r.URL.Query().Get("job")
	if _, err := uuid.Parse(id); err != nil {
		jsonErr(w, errors.New("job is the id the request answered"), http.StatusBadRequest)
		return
	}
	job, err := services.NewStore(h.db.For(ctx)).Get(ctx, id)
	if errors.Is(err, services.ErrNotFound) || (err == nil && (job.RequestedBy != a.UserID || job.ModelID != modelID || job.Kind != advisorInvestigationKind)) {
		jsonErr(w, errors.New("not found"), http.StatusNotFound)
		return
	}
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	var kept, searches int
	_ = h.db.QueryRow(ctx, `SELECT count(*) FROM service.advisor_insight WHERE user_id = $1::uuid AND evidence @> jsonb_build_array(jsonb_build_object('job_id', $2::text))`, a.UserID, id).Scan(&kept)
	_ = h.db.QueryRow(ctx, `SELECT count(*) FROM service.advisor_search WHERE job_id = $1::uuid`, id).Scan(&searches)
	jsonOK(w, map[string]any{"job_id": id, "status": job.Status, "kept": kept, "searches": searches, "error": job.Error})
}
