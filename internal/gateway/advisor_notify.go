package gateway

// The AI Advisor's notifications (docs/ADVISOR_FORECASTING_PLAN.md, stage 8;
// UX-03, UX-04). An investigation may tell a person of a finding it kept, when
// a developer has turned notifications on for the model, the rule lets it and
// the person has not turned them off. Each person chooses how they hear: as it
// happens, or once a day at their hour. The same finding is told to a person
// at most once a day. A notification opens the finding's dashboard with its
// members chosen, after checking again that the person may still see it; mail
// says only that there is a finding, and in which model.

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
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"

	"github.com/mavericks-engine/mavericks/internal/aiassistant/providers"
	"github.com/mavericks-engine/mavericks/internal/notification"
	"github.com/mavericks-engine/mavericks/pkg/wake"
)

const (
	// advisorNoticeRepeat is how long a finding told to a person is not told
	// to them again (the duplicate check).
	advisorNoticeRepeat = 24 * time.Hour
	// advisorDigestInterval is how often digests that have come due are sent.
	advisorDigestInterval = 5 * time.Minute
)

var advisorDeliveries = map[string]bool{"now": true, "digest": true, "off": true}

var insightKindWord = map[string]string{"fact": "fact", "forecast": "forecast", "hypothesis": "hypothesis", "recommendation": "recommendation", "risk": "risk"}

// kindWord is how a notification's outside text names a finding's kind:
// "finding" for a kind it has no word for, never a blank.
func kindWord(kind string) string {
	if w := insightKindWord[kind]; w != "" {
		return w
	}
	return "finding"
}

func init() {
	advisorTools = append(advisorTools, advisorTool{
		def: providers.ToolDef{Name: "notify",
			Description: "Tells this person of a finding you kept in this investigation (its insight_id), when it needs their attention before they would next see it on their dashboards. One or two sentences: what it is, its key figure, why it matters to them; and the action you recommend. The same finding is told to them at most once a day; they may get it in a daily digest instead.",
			Parameters: schema(`"insight_id":{"type":"string"},"summary":{"type":"string"},"action":{"type":"string","description":"what they should do, if anything"}`,
				"insight_id", "summary")},
		run: func(ctx context.Context, t *advisorTurn, args json.RawMessage) (any, error) {
			return t.notifyPerson(ctx, args)
		}})
}

// advisorNotifyPref is how one person hears of the Advisor's findings in one
// model.
type advisorNotifyPref struct {
	Delivery   string `json:"delivery"`
	DigestHour int    `json:"digest_hour"`
	TimeZone   string `json:"time_zone"`
}

func (h *handler) advisorNotifyPrefOf(ctx context.Context, modelID, userID string) (advisorNotifyPref, error) {
	p := advisorNotifyPref{Delivery: "now", DigestHour: 8, TimeZone: "UTC"}
	err := h.db.QueryRow(ctx, `SELECT delivery, digest_hour, time_zone FROM service.advisor_notify_pref WHERE model_id = $1::uuid AND user_id = $2::uuid`,
		modelID, userID).Scan(&p.Delivery, &p.DigestHour, &p.TimeZone)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, nil
	}
	return p, err
}

// nextDigestAt is the next time it is hour o'clock in zone, after now.
func nextDigestAt(now time.Time, hour int, zone string) time.Time {
	loc, err := time.LoadLocation(zone)
	if err != nil {
		loc = time.UTC
	}
	t := now.In(loc)
	at := time.Date(t.Year(), t.Month(), t.Day(), hour, 0, 0, 0, loc)
	if !at.After(t) {
		at = at.AddDate(0, 0, 1)
	}
	return at
}

// notifyPerson is the notify tool.
func (t *advisorTurn) notifyPerson(ctx context.Context, args json.RawMessage) (any, error) {
	h := t.s.h
	var in struct {
		InsightID string `json:"insight_id"`
		Summary   string `json:"summary"`
		Action    string `json:"action"`
	}
	if err := decodeArgs(args, &in); err != nil {
		return nil, err
	}
	in.Summary, in.Action = strings.TrimSpace(wholeFromThousand(in.Summary)), strings.TrimSpace(wholeFromThousand(in.Action))
	if t.hj.job.Kind != advisorInvestigationKind {
		return nil, errors.New("invalid_request: notify is for investigations; in a chat, answer the person")
	}
	if in.Summary == "" {
		return nil, errors.New("invalid_request: a notification needs a summary")
	}
	if _, err := uuid.Parse(in.InsightID); err != nil {
		return nil, errors.New("invalid_request: insight_id is the id record_insight gave")
	}
	settings, err := h.advisorSettingsOf(ctx, t.hj.job.ModelID)
	if err != nil {
		return nil, err
	}
	if !settings.NotifyEnabled {
		return nil, errors.New("not_enabled: notifications are off in this model; the finding stays on their dashboards")
	}
	pref, err := h.advisorNotifyPrefOf(ctx, t.hj.job.ModelID, t.person.UserID)
	if err != nil {
		return nil, err
	}
	if pref.Delivery == "off" {
		return map[string]any{"notified": false, "note": "This person has turned the AI Advisor's notifications off; the finding stays on their dashboards."}, nil
	}
	var kind, title, key string
	err = h.db.QueryRow(ctx, `
		SELECT kind, title, dedupe_key FROM service.advisor_insight
		WHERE id = $1::uuid AND user_id = $2::uuid AND model_id = $3::uuid AND evidence @> jsonb_build_array(jsonb_build_object('job_id', $4::text))`,
		in.InsightID, t.person.UserID, t.hj.job.ModelID, t.hj.job.ID).Scan(&kind, &title, &key)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errors.New("invalid_request: insight_id is not a finding you kept in this investigation; keep it with record_insight first")
	}
	if err != nil {
		return nil, err
	}
	ev, err := t.advisorEvidenceOf()
	if err != nil {
		return nil, err
	}
	if missing := ev.Unsupported(in.Summary + "\n" + in.Action); len(missing) > 0 {
		var figs []string
		for _, f := range missing {
			figs = append(figs, f.Text)
		}
		return nil, fmt.Errorf("unsupported: these figures are in no result you read or calculated: %s", strings.Join(figs, ", "))
	}
	var told bool
	if err := h.db.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM service.advisor_notice WHERE user_id = $1::uuid AND model_id = $2::uuid AND dedupe_key = $3
		                AND created_at > now() - $4::interval)`,
		t.person.UserID, t.hj.job.ModelID, key, fmt.Sprintf("%d seconds", int(advisorNoticeRepeat.Seconds()))).Scan(&told); err != nil {
		return nil, err
	}
	if told {
		return map[string]any{"notified": false, "note": "They were told of this finding in the last day; not again. It is up to date on their dashboards."}, nil
	}
	var inv struct {
		RuleID string `json:"rule_id"`
	}
	_ = json.Unmarshal(t.hj.job.Input, &inv)
	state, due, err := h.tellOfInsight(ctx, insightNotice{ApplicationID: t.hj.job.ApplicationID, ModelID: t.hj.job.ModelID,
		UserID: t.person.UserID, InsightID: in.InsightID, DedupeKey: key, JobID: t.hj.job.ID, RuleID: inv.RuleID,
		Kind: kind, Title: title, Summary: in.Summary, Action: in.Action})
	if err != nil {
		return nil, err
	}
	switch state {
	case "off":
		return map[string]any{"notified": false, "note": "This person has turned the AI Advisor's notifications off; the finding stays on their dashboards."}, nil
	case "queued":
		return map[string]any{"notified": true, "digest": true, "note": "It goes in their daily digest, at " + due.Format("15:04 MST") + "."}, nil
	}
	return map[string]any{"notified": true, "note": "Sent to them now."}, nil
}

// advisorNotifyPrefRoute answers GET and PUT /api/advisor/notify-pref: how
// the caller hears of the Advisor's findings in a model, and whether a
// developer has turned notifications on there.
func (h *handler) advisorNotifyPrefRoute(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	modelID := r.URL.Query().Get("model_id")
	a, _, ok := h.advisorPerson(w, r, modelID)
	if !ok {
		return
	}
	if r.Method == http.MethodPut {
		var b advisorNotifyPref
		if err := decodeStrict(r, &b); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		if !advisorDeliveries[b.Delivery] {
			jsonErr(w, errors.New("delivery is now, digest or off"), http.StatusBadRequest)
			return
		}
		if b.DigestHour < 0 || b.DigestHour > 23 {
			jsonErr(w, errors.New("digest_hour is from 0 to 23"), http.StatusBadRequest)
			return
		}
		if b.TimeZone == "" {
			b.TimeZone = "UTC"
		}
		if _, err := time.LoadLocation(b.TimeZone); err != nil {
			jsonErr(w, fmt.Errorf("%q is not a time zone this server knows", b.TimeZone), http.StatusBadRequest)
			return
		}
		if _, err := h.db.Exec(ctx, `
			INSERT INTO service.advisor_notify_pref (model_id, user_id, delivery, digest_hour, time_zone) VALUES ($1::uuid, $2::uuid, $3, $4, $5)
			ON CONFLICT (model_id, user_id) DO UPDATE SET delivery = EXCLUDED.delivery, digest_hour = EXCLUDED.digest_hour,
			    time_zone = EXCLUDED.time_zone, updated_at = now()`, modelID, a.UserID, b.Delivery, b.DigestHour, b.TimeZone); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		// Findings waiting for a digest follow the new choice: sent at the
		// new hour, at the next pass when they are now to go at once, and
		// dropped when the person turned them off.
		switch b.Delivery {
		case "digest":
			_, _ = h.db.Exec(ctx, `UPDATE service.advisor_notice SET due_at = $3 WHERE model_id = $1::uuid AND user_id = $2::uuid AND sent_at IS NULL`,
				modelID, a.UserID, nextDigestAt(time.Now(), b.DigestHour, b.TimeZone))
		case "now":
			_, _ = h.db.Exec(ctx, `UPDATE service.advisor_notice SET due_at = now() WHERE model_id = $1::uuid AND user_id = $2::uuid AND sent_at IS NULL`,
				modelID, a.UserID)
		case "off":
			_, _ = h.db.Exec(ctx, `UPDATE service.advisor_notice SET sent_at = now() WHERE model_id = $1::uuid AND user_id = $2::uuid AND sent_at IS NULL`,
				modelID, a.UserID)
		}
	}
	pref, err := h.advisorNotifyPrefOf(ctx, modelID, a.UserID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	settings, err := h.advisorSettingsOf(ctx, modelID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	var waiting int
	_ = h.db.QueryRow(ctx, `SELECT count(*) FROM service.advisor_notice WHERE model_id = $1::uuid AND user_id = $2::uuid AND sent_at IS NULL`,
		modelID, a.UserID).Scan(&waiting)
	jsonOK(w, map[string]any{"notify_enabled": settings.NotifyEnabled, "delivery": pref.Delivery, "digest_hour": pref.DigestHour,
		"time_zone": pref.TimeZone, "waiting": waiting})
}

// advisorInsightLink answers GET /api/advisor/insights/{id}/link: where a
// notification about one of the caller's findings opens. It checks again that
// they may open the model and see what the finding is about, and picks the
// first dashboard open to them that shows it: one with an Insights widget about
// its metrics, else one with a widget on a grid holding them. "stale" says why
// a link cannot open it any more (UX-04).
func (h *handler) advisorInsightLink(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, errors.New("unauthorized"), http.StatusUnauthorized)
		return
	}
	id := r.PathValue("id")
	stale := func(msg, modelID string) { jsonOK(w, map[string]any{"stale": msg, "model_id": modelID}) }
	if _, err := uuid.Parse(id); err != nil {
		stale("This finding is no longer there.", "")
		return
	}
	var modelID, status string
	var membersRaw []byte
	err = h.db.QueryRow(ctx, `SELECT model_id::text, status, members FROM service.advisor_insight WHERE id = $1::uuid AND user_id = $2::uuid`,
		id, a.UserID).Scan(&modelID, &status, &membersRaw)
	if errors.Is(err, pgx.ErrNoRows) {
		stale("This finding is no longer there.", "")
		return
	}
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if status == "withdrawn" {
		stale("A developer withdrew this finding.", "")
		return
	}
	if ok, err := h.actorCanAccessModel(ctx, a, modelID); err != nil || !ok {
		stale("You can no longer open the model this finding is about.", "")
		return
	}
	list, err := h.visibleInsights(ctx, a, modelID, []string{"new", "read", "acknowledged", "dismissed", "resolved"})
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	var found *advisorInsight
	for _, in := range list {
		if in.ID == id {
			found = in
		}
	}
	if found == nil {
		stale("You can no longer see what this finding is about.", modelID)
		return
	}
	var modelName, appID, live string
	if err := h.db.QueryRow(ctx, `SELECT name, application_id::text, COALESCE(active_revision_id::text, '') FROM core.model WHERE id = $1::uuid`,
		modelID).Scan(&modelName, &appID, &live); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	out := map[string]any{"model_id": modelID, "model_name": modelName, "application_id": appID, "insight_id": id, "status": status}
	// The finding's members, as one choice per dimension of the live
	// revision (a finding kept in an earlier revision names its own ids).
	filters := map[string]string{}
	var members map[string][]string
	_ = json.Unmarshal(membersRaw, &members)
	for dim, codes := range members {
		if len(codes) == 0 {
			continue
		}
		var liveDim string
		if err := h.db.QueryRow(ctx, `
			SELECT d2.id::text FROM model.dimension_def d1
			JOIN model.dimension_def d2 ON d2.lineage_id = d1.lineage_id AND d2.revision_id = $2::uuid
			WHERE d1.id = $1::uuid`, dim, live).Scan(&liveDim); err == nil {
			filters[liveDim] = codes[0]
		}
	}
	out["filters"] = filters
	adminBypass := h.dashboardAdminBypass(ctx, a, modelID)
	rows, err := h.db.Query(ctx, `
		SELECT dd.id::text, dd.name,
		       COALESCE(bool_or(w.widget_type = 'advisor_insights' AND (
		           COALESCE(jsonb_array_length(w.widget_props->'metric_ids'), 0) = 0
		           OR EXISTS (SELECT 1 FROM jsonb_array_elements_text(w.widget_props->'metric_ids') wm(mid)
		                      JOIN model.metric_def m ON m.id::text = wm.mid
		                      WHERE COALESCE(m.lineage_id, m.id)::text = ANY($4::text[])))), false),
		       COALESCE(bool_or(EXISTS (SELECT 1 FROM model.grid_metric gm JOIN model.metric_def m ON m.id = gm.metric_id
		                                WHERE gm.grid_id::text = w.ref_id::text AND COALESCE(m.lineage_id, m.id)::text = ANY($4::text[]))), false)
		FROM model.dashboard_def dd
		LEFT JOIN model.dashboard_widget w ON w.dashboard_id = dd.id
		WHERE dd.model_id = $1::uuid AND dd.revision_id = $2::uuid`+dashboardRoleClause(adminBypass, "$3")+`
		GROUP BY dd.id, dd.name, dd.sort_order
		ORDER BY dd.sort_order NULLS LAST, dd.name`, modelID, live, a.UserID, found.lineages)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	var best map[string]string
	bestScore := 0
	for rows.Next() {
		var did, name string
		var insights, grids bool
		if err := rows.Scan(&did, &name, &insights, &grids); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		score := 0
		if insights {
			score = 2
		} else if grids {
			score = 1
		}
		if score > bestScore {
			best, bestScore = map[string]string{"id": did, "name": name}, score
		}
	}
	if best != nil {
		out["dashboard"] = best
		// A selector that offers some members only takes one of them: the
		// finding's member, else the nearest one above it it offers; with
		// none, the selector keeps its own default.
		var bar []struct {
			DimensionID string   `json:"dimension_id"`
			Members     []string `json:"members"`
		}
		var raw []byte
		_ = h.db.QueryRow(ctx, `SELECT selector_bar FROM model.dashboard_def WHERE id = $1::uuid`, best["id"]).Scan(&raw)
		_ = json.Unmarshal(raw, &bar)
		var dims []string
		for _, e := range bar {
			if _, ok := filters[e.DimensionID]; ok && len(e.Members) > 0 {
				dims = append(dims, e.DimensionID)
			}
		}
		parents, err := h.memberParents(ctx, dims)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		for _, e := range bar {
			code, ok := filters[e.DimensionID]
			if !ok || len(e.Members) == 0 {
				continue
			}
			delete(filters, e.DimensionID)
			for _, c := range lineOf(parents[e.DimensionID], code) {
				if slices.Contains(e.Members, c) {
					filters[e.DimensionID] = c
					break
				}
			}
		}
	}
	jsonOK(w, out)
}

// RunAdvisorDigests sends, for one database, the digests that have come due:
// each person's waiting findings of a model in one notification.
func (s *Services) RunAdvisorDigests(ctx context.Context, pool *pgxpool.Pool, log zerolog.Logger, gate wake.Gate) {
	if s == nil {
		return
	}
	wake.Loop(ctx, wake.OrTimer(gate), advisorDigestInterval, func(ctx context.Context) bool {
		if s.h == nil {
			return false
		}
		ctx = s.h.scopeFor(ctx, pool)
		n, err := s.h.sendAdvisorDigests(ctx)
		if err != nil && ctx.Err() == nil {
			log.Warn().Err(err).Msg("AI Advisor digests could not be sent")
		}
		return n > 0
	})
}

// AdvisorDigestNextAt is when the next digest of a database comes due, for
// its tenant's Waker; the zero time when none waits.
func AdvisorDigestNextAt(ctx context.Context, pool *pgxpool.Pool) (time.Time, error) {
	var next *time.Time
	if err := pool.QueryRow(ctx, `SELECT min(due_at) FROM service.advisor_notice WHERE sent_at IS NULL`).Scan(&next); err != nil || next == nil {
		return time.Time{}, err
	}
	return *next, nil
}

// sendAdvisorDigests sends the digests due now and says how many went.
// Before each, it checks again what the person may see: a finding about what
// is hidden from them now, or closed since, is left out.
func (h *handler) sendAdvisorDigests(ctx context.Context) (int, error) {
	rows, err := h.db.Query(ctx, `
		SELECT DISTINCT user_id::text, model_id::text FROM service.advisor_notice
		WHERE sent_at IS NULL AND due_at <= now() LIMIT 200`)
	if err != nil {
		return 0, err
	}
	type due struct{ userID, modelID string }
	var list []due
	for rows.Next() {
		var d due
		if rows.Scan(&d.userID, &d.modelID) == nil {
			list = append(list, d)
		}
	}
	rows.Close()
	sent := 0
	for _, d := range list {
		ok, err := h.sendAdvisorDigest(ctx, d.userID, d.modelID)
		if err != nil {
			return sent, err
		}
		if ok {
			sent++
		}
	}
	return sent, nil
}

func (h *handler) sendAdvisorDigest(ctx context.Context, userID, modelID string) (bool, error) {
	type notice struct{ id, insightID, title, summary, action string }
	rows, err := h.db.Query(ctx, `
		SELECT n.id::text, n.insight_id::text, i.title, n.summary, n.action FROM service.advisor_notice n
		JOIN service.advisor_insight i ON i.id = n.insight_id
		WHERE n.user_id = $1::uuid AND n.model_id = $2::uuid AND n.sent_at IS NULL AND n.due_at <= now()
		ORDER BY n.created_at`, userID, modelID)
	if err != nil {
		return false, err
	}
	var all []notice
	for rows.Next() {
		var n notice
		if rows.Scan(&n.id, &n.insightID, &n.title, &n.summary, &n.action) == nil {
			all = append(all, n)
		}
	}
	rows.Close()
	ids := make([]string, 0, len(all))
	for _, n := range all {
		ids = append(ids, n.id)
	}
	done := func(notificationID string) error {
		_, err := h.db.Exec(ctx, `UPDATE service.advisor_notice SET sent_at = now(), notification_id = NULLIF($2, '')::uuid WHERE id = ANY($1::uuid[])`,
			ids, notificationID)
		return err
	}
	settings, err := h.advisorSettingsOf(ctx, modelID)
	if err != nil {
		return false, err
	}
	pref, err := h.advisorNotifyPrefOf(ctx, modelID, userID)
	if err != nil {
		return false, err
	}
	a, err := h.actorByUserID(ctx, userID)
	if err != nil || a == nil || !settings.NotifyEnabled || pref.Delivery == "off" {
		return false, done("")
	}
	if ok, err := h.actorCanAccessModel(ctx, a, modelID); err != nil || !ok {
		return false, done("")
	}
	open, err := h.visibleInsights(ctx, a, modelID, []string{"new", "read", "acknowledged"})
	if err != nil {
		return false, err
	}
	visible := map[string]bool{}
	for _, in := range open {
		visible[in.ID] = true
	}
	// One line per finding, its latest summary.
	latest := map[string]notice{}
	var order []string
	for _, n := range all {
		if !visible[n.insightID] {
			continue
		}
		if _, seen := latest[n.insightID]; !seen {
			order = append(order, n.insightID)
		}
		latest[n.insightID] = n
	}
	if len(order) == 0 {
		return false, done("")
	}
	var modelName string
	_ = h.db.QueryRow(ctx, `SELECT name FROM core.model WHERE id = $1::uuid`, modelID).Scan(&modelName)
	var b strings.Builder
	for i, id := range order {
		n := latest[id]
		if i > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString("• " + n.title + ": " + n.summary)
		if n.action != "" {
			b.WriteString(" Recommended: " + n.action)
		}
	}
	word, them := "findings", "them"
	if len(order) == 1 {
		word, them = "finding", "it"
	}
	vars := map[string]string{
		"subject":          fmt.Sprintf("AI Advisor: %d %s in %s", len(order), word, modelName),
		"message":          b.String(),
		"external_subject": "The AI Advisor's daily digest",
		"external_message": fmt.Sprintf("%d %s about %s. Open %s to see %s.", len(order), word, modelName, them, them),
	}
	nid, err := notification.NewStoreOn(h.db.For(ctx)).Notify(ctx, userID, "advisor_digest", vars, "advisor_digest", modelID)
	if err != nil {
		return false, err
	}
	return true, done(nid)
}
