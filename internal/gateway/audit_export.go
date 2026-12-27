package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mavericks-engine/mavericks/ee/auditexport"
	"github.com/mavericks-engine/mavericks/pkg/auditlog"
	"github.com/mavericks-engine/mavericks/pkg/tenantdb"
)

// Audit export and retention (enterprise). The scope is the listing's own
// (auditScope); the streaming, formats, cursor and sweep live in
// ee/auditexport. An export is recorded in the log it exports.

// auditExport handles GET /api/admin/audit/export. format=csv downloads a
// file; format=jsonl streams one event per line for a collector. Without
// limit or after the whole matching log is streamed; with either, one page
// is, ending in a `next_cursor` line when more remain.
func (h *handler) auditExport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		return
	}
	ctx := r.Context()
	act, ok := h.requireRole(w, r, "platform_admin", "tenant_admin")
	if !ok {
		return
	}
	cond, args, visible, err := h.auditScope(ctx, act)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	qs := r.URL.Query()
	switch qs.Get("source") {
	case "", "audit":
	case "sign_ins":
		h.exportSignIns(w, r, act)
		return
	default:
		jsonErr(w, fmt.Errorf("source must be audit or sign_ins"), http.StatusBadRequest)
		return
	}
	format := auditexport.Format(strings.ToLower(qs.Get("format")))
	if format == "" {
		format = auditexport.FormatCSV
	}
	if format != auditexport.FormatCSV && format != auditexport.FormatJSONL {
		jsonErr(w, fmt.Errorf("format must be csv or jsonl"), http.StatusBadRequest)
		return
	}
	q := auditexport.Query{ScopeCond: cond, ScopeArgs: args, Category: qs.Get("category"), EventType: qs.Get("event_type"), After: qs.Get("after")}
	if !visible {
		q.ScopeCond, q.ScopeArgs = "FALSE", nil
	}
	parseTime := func(name string) (*time.Time, error) {
		v := qs.Get(name)
		if v == "" {
			return nil, nil
		}
		for _, layout := range []string{time.RFC3339, "2006-01-02"} {
			if t, err := time.Parse(layout, v); err == nil {
				return &t, nil
			}
		}
		return nil, fmt.Errorf("%s must be a date (2006-01-02) or an RFC 3339 time", name)
	}
	if q.Since, err = parseTime("since"); err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	if q.Until, err = parseTime("until"); err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	if q.Until != nil && len(qs.Get("until")) == len("2006-01-02") {
		// A bare date as "until" means the whole of that day.
		end := q.Until.Add(24 * time.Hour)
		q.Until = &end
	}
	q.Limit, _ = strconv.Atoi(qs.Get("limit"))
	if q.After != "" {
		// Checked before the response is committed: once streaming starts
		// there is no status left to send.
		if _, _, err := auditexport.DecodeCursor(q.After); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
	}

	// A platform administrator naming no tenant, with a database per tenant:
	// every database's events, each row naming its tenant (O234). It used to
	// be the control plane's alone, under the label "platform". A collector's
	// paged pull follows one database's cursor, so it names the tenant.
	var parts []auditexport.Part
	if h.db.Router() != nil {
		q.Tenant = h.homeAddress(tenantdb.TenantFrom(ctx))
		if r.Header.Get(tenantHeader) == "" && h.isPlatformLevel(ctx, act) {
			if q.Limit > 0 || q.After != "" {
				jsonErr(w, fmt.Errorf("a paged pull reads one database: name the tenant in the X-Tenant-Id header (%q for the platform's own events)", controlPlaneAddress), http.StatusConflict)
				return
			}
			homes, unavailable := h.platformHomes(ctx, act)
			if len(unavailable) > 0 {
				jsonErr(w, fmt.Errorf("%d tenant database(s) cannot be read now, so the export would be incomplete: try again shortly, or name a tenant", len(unavailable)), http.StatusServiceUnavailable)
				return
			}
			for _, hm := range homes {
				hctx := tenantdb.WithScope(ctx, hm.Scope)
				hcond, hargs, hvisible, err := h.auditScope(hctx, hm.Actor)
				if err != nil {
					jsonErr(w, err, http.StatusInternalServerError)
					return
				}
				pq := q
				pq.ScopeCond, pq.ScopeArgs, pq.Tenant = hcond, hargs, h.homeAddress(hm.TenantID)
				if !hvisible {
					pq.ScopeCond, pq.ScopeArgs = "FALSE", nil
				}
				parts = append(parts, auditexport.Part{Pool: h.db.For(hctx), Query: pq})
			}
		}
	}

	tenant := "platform"
	if parts != nil {
		tenant = "all-tenants"
	} else if !visible || cond != "" {
		if ids, ok := args[0].([]string); ok && len(ids) == 1 {
			tenant = ids[0][:8]
		} else {
			tenant = "tenant"
		}
	}
	stamp := time.Now().UTC().Format("20060102-150405")
	switch format {
	case auditexport.FormatCSV:
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="audit-%s-%s.csv"`, tenant, stamp))
	default:
		w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
	}
	// Headers must be decided before the body starts streaming, so the cursor
	// is sent as a trailer-free header only when the page is known to be
	// full — which we learn while streaming. A collector therefore reads the
	// cursor from the last line instead: see below.
	cw := &countingWriter{w: w}
	// A download that names neither a page size nor a cursor is a person's
	// "export everything": stream every page. A collector passing limit or
	// after gets one page and a cursor.
	stream := auditexport.Stream
	if q.Limit <= 0 && q.After == "" {
		stream = auditexport.StreamAll
	}
	var res auditexport.Result
	if parts != nil {
		res, err = auditexport.StreamAllParts(ctx, parts, format, cw)
	} else {
		res, err = stream(ctx, h.db.For(ctx), q, format, cw)
	}
	if err != nil {
		if cw.n == 0 {
			// Nothing sent yet, so a real status can still go out.
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		h.log.Warn().Err(err).Msg("audit export failed mid-stream")
		return
	}
	if format == auditexport.FormatJSONL && res.NextCursor != "" {
		// The final line names the next page; a collector loops until the
		// stream ends without one.
		_ = json.NewEncoder(w).Encode(map[string]string{"next_cursor": res.NextCursor})
	}
	// Recorded AFTER streaming, so an export never contains itself, and only
	// for the first page of a paged pull — otherwise every collector poll
	// would mint the event the next poll then fetches, forever.
	if q.After == "" {
		auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
			Category: auditlog.CategoryAdmin, EventType: auditlog.EventAuditExported,
			ActorUserID: act.UserID, ActorRole: strings.Join(act.Roles, ","),
			ResourceType: "audit_log", ResourceID: "export",
			Metadata: map[string]string{"format": string(format), "since": qs.Get("since"), "until": qs.Get("until"),
				"category": q.Category, "event_type": q.EventType, "events": strconv.Itoa(res.Count)},
		})
	}
}

// exportSignIns serves GET /api/admin/audit/export?source=sign_ins: the
// sign-in records the Sign-ins page shows, in the export's formats and with a
// cursor of their own — a tenant's people's for its administrators, every
// account's for a platform administrator who names no tenant. Collectors
// pull it beside the audit events (docs/AUDIT_EXPORT.md).
func (h *handler) exportSignIns(w http.ResponseWriter, r *http.Request, act *actor) {
	ctx := r.Context()
	_, tenant, ok := h.securityScope(w, r)
	if !ok {
		return
	}
	qs := r.URL.Query()
	format := auditexport.Format(strings.ToLower(qs.Get("format")))
	if format == "" {
		format = auditexport.FormatCSV
	}
	if format != auditexport.FormatCSV && format != auditexport.FormatJSONL {
		jsonErr(w, fmt.Errorf("format must be csv or jsonl"), http.StatusBadRequest)
		return
	}
	q := auditexport.SignInQuery{After: qs.Get("after"), Tenant: tenant}
	q.Limit, _ = strconv.Atoi(qs.Get("limit"))
	for name, dst := range map[string]**time.Time{"since": &q.Since, "until": &q.Until} {
		v := qs.Get(name)
		if v == "" {
			continue
		}
		var parsed bool
		for _, layout := range []string{time.RFC3339, "2006-01-02"} {
			if t, err := time.Parse(layout, v); err == nil {
				if name == "until" && layout == "2006-01-02" {
					t = t.Add(24 * time.Hour) // a bare date: the whole of that day
				}
				*dst, parsed = &t, true
				break
			}
		}
		if !parsed {
			jsonErr(w, fmt.Errorf("%s must be a date (2006-01-02) or an RFC 3339 time", name), http.StatusBadRequest)
			return
		}
	}
	if q.After != "" {
		if _, _, err := auditexport.DecodeSignInCursor(q.After); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
	}
	if tenant != "" {
		q.Subs, q.People = []string{}, map[string]auditexport.Person{}
		rows, err := h.db.For(ctx).Query(ctx, securityPeopleSQL, tenant)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		people, err := pgx.CollectRows(rows, scanSecurityPerson)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		for _, p := range people {
			if p.Sub != "" {
				q.Subs = append(q.Subs, p.Sub)
				q.People[p.Sub] = auditexport.Person{ID: p.ID, Name: p.Name, Email: p.Email}
			}
		}
	}
	label := "all"
	if tenant != "" {
		label = tenant[:8]
	}
	switch format {
	case auditexport.FormatCSV:
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="sign-ins-%s-%s.csv"`, label, time.Now().UTC().Format("20060102-150405")))
	default:
		w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
	}
	cw := &countingWriter{w: w}
	res, err := auditexport.StreamSignIns(ctx, h.db.Control(), q, format, cw)
	if err != nil {
		if cw.n == 0 {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		h.log.Warn().Err(err).Msg("sign-in export failed mid-stream")
		return
	}
	if format == auditexport.FormatJSONL && res.NextCursor != "" {
		_ = json.NewEncoder(w).Encode(map[string]string{"next_cursor": res.NextCursor})
	}
	if q.After == "" {
		auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
			Category: auditlog.CategoryAdmin, EventType: auditlog.EventAuditExported,
			ActorUserID: act.UserID, ActorRole: strings.Join(act.Roles, ","),
			ResourceType: "audit_log", ResourceID: "export",
			Metadata: map[string]string{"source": "sign_ins", "format": string(format), "since": qs.Get("since"), "until": qs.Get("until"),
				"events": strconv.Itoa(res.Count)},
		})
	}
}

// auditSettings handles GET and PUT on /api/admin/audit/settings.
func (h *handler) auditSettings(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	act, ok := h.requireRole(w, r, "platform_admin", "tenant_admin")
	if !ok {
		return
	}
	scope, ok := h.settingsScopeFor(w, r, act, true)
	if !ok {
		return
	}
	respond := func(s auditexport.Settings, inherited bool) {
		scope.Inherited = inherited
		jsonOK(w, map[string]any{"retention_days": s.RetentionDays, "min_retention_days": auditexport.MinRetentionDays, "updated_at": s.UpdatedAt, "scope": scope})
	}
	switch r.Method {
	case http.MethodGet:
		s, inherited, err := auditexport.Effective(ctx, h.db.For(ctx), scope.CustomerID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		respond(s, inherited)
	case http.MethodDelete:
		if err := auditexport.ClearSettings(ctx, h.db.For(ctx), scope.CustomerID); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
			Category: auditlog.CategoryAdmin, EventType: auditlog.EventAuditRetentionUpdated,
			ActorUserID: act.UserID, ActorRole: strings.Join(act.Roles, ","),
			ResourceType: "audit_log", ResourceID: scopeResourceID(scope),
			Metadata: map[string]string{"scope": scopeWord(scope), "cleared": "true"},
		})
		s, inherited, err := auditexport.Effective(ctx, h.db.For(ctx), scope.CustomerID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		respond(s, inherited)
	case http.MethodPut:
		var body struct {
			RetentionDays int `json:"retention_days"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			jsonErr(w, fmt.Errorf("invalid body"), http.StatusBadRequest)
			return
		}
		s, err := auditexport.UpdateSettings(ctx, h.db.For(ctx), scope.CustomerID, body.RetentionDays)
		if err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
			Category: auditlog.CategoryAdmin, EventType: auditlog.EventAuditRetentionUpdated,
			ActorUserID: act.UserID, ActorRole: strings.Join(act.Roles, ","),
			ResourceType: "audit_log", ResourceID: scopeResourceID(scope),
			Metadata: map[string]string{"scope": scopeWord(scope), "retention_days": strconv.Itoa(s.RetentionDays)},
		})
		respond(s, false)
	default:
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
	}
}

// countingWriter records whether any body bytes have gone out, which
// decides whether an error can still become a status code.
type countingWriter struct {
	w http.ResponseWriter
	n int
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += n
	return n, err
}
