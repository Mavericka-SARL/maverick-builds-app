package gateway

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/mavericks-engine/mavericks/internal/buildinfo"
	"github.com/mavericks-engine/mavericks/internal/csvsafe"
	"github.com/mavericks-engine/mavericks/internal/securitycheck"
	"github.com/mavericks-engine/mavericks/pkg/auditlog"
)

// securityReport is the Security check as a dated report to hand over, for
// auditors and procurement questionnaires (Enterprise: security_report).
type securityReport struct {
	Of, Release, By string
	CheckedAt       time.Time
	Counts          string
	Checks          []securitycheck.Check
}

var statusLabels = map[securitycheck.Status]string{
	securitycheck.Passed: "Passed", securitycheck.Attention: "Needs attention", securitycheck.Failed: "Failed",
	securitycheck.Confirm: "Needs confirmation", securitycheck.NotApplicable: "Not applicable",
}

func statusLabel(s securitycheck.Status) string {
	if l, ok := statusLabels[s]; ok {
		return l
	}
	return string(s)
}

// securityReportFile serves GET /api/admin/security-check/report?format=csv|html:
// the checks run now, for the same people and scope as the page, and the
// download is audited.
func (h *handler) securityReportFile(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	act, tenant, ok := h.securityScope(w, r)
	if !ok {
		return
	}
	format := r.URL.Query().Get("format")
	if format != "csv" && format != "html" {
		jsonErr(w, fmt.Errorf("format must be csv or html"), http.StatusBadRequest)
		return
	}
	page, err := h.securityPage(ctx, tenant)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	rep := securityReport{Release: buildinfo.Describe(buildinfo.Version), By: act.Name, CheckedAt: page.CheckedAt.UTC(), Checks: page.Checks}
	if rep.By == "" {
		rep.By = "an administrator"
	}
	slug := "installation"
	if tenant == "" {
		rep.Of = "The installation"
		if u, err := url.Parse(h.publicURL); err == nil && u.Hostname() != "" {
			rep.Of += " at " + u.Hostname()
		}
	} else {
		slug = "tenant"
		var name string
		// The tenant's own database holds its row (dedicated mode), as the
		// shared one does.
		if err := h.db.For(ctx).QueryRow(ctx, `SELECT name FROM core.customer WHERE id = $1::uuid`, tenant).Scan(&name); err != nil || name == "" {
			name = "this tenant"
		}
		rep.Of = "Tenant " + name
	}
	counts := map[securitycheck.Status]int{}
	for _, c := range page.Checks {
		counts[c.Status]++
	}
	var parts []string
	for _, s := range []securitycheck.Status{securitycheck.Failed, securitycheck.Attention, securitycheck.Confirm, securitycheck.Passed, securitycheck.NotApplicable} {
		if counts[s] > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", counts[s], strings.ToLower(statusLabel(s))))
		}
	}
	rep.Counts = strings.Join(parts, ", ")

	var buf bytes.Buffer
	contentType := "text/csv; charset=utf-8"
	if format == "csv" {
		err = rep.writeCSV(&buf)
	} else {
		contentType = "text/html; charset=utf-8"
		err = securityReportHTML.Execute(&buf, rep)
	}
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	auditlog.Log(ctx, h.securityDB(ctx, tenant), h.log, auditlog.Fields{
		Category: auditlog.CategoryAdmin, EventType: auditlog.EventSecurityReportDownloaded,
		ActorUserID: act.UserID, ActorRole: strings.Join(act.Roles, ","),
		ResourceType: "security_check", ResourceID: slug,
		Metadata: map[string]string{"format": format, "checks": fmt.Sprint(len(page.Checks)), "summary": rep.Counts},
	})
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="security-check-%s-%s.%s"`, slug, rep.CheckedAt.Format(time.DateOnly), format))
	// Nothing in the page runs: it is text and its own styles.
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(buf.Bytes())
}

// writeCSV is the report as rows: what it is of, then one row per check.
// Every cell goes through csvsafe: names and notes are other people's text.
func (rep securityReport) writeCSV(b *bytes.Buffer) error {
	cw := csv.NewWriter(b)
	head := [][]string{
		{"Security check", rep.Of},
		{"Checked at", rep.CheckedAt.Format("2006-01-02 15:04 UTC")},
		{"Release", rep.Release},
		{"Downloaded by", rep.By},
		{"Summary", rep.Counts},
		{},
		{"Check", "Status", "Risk", "What was found", "What to do", "Details", "Confirmed by", "Confirmed for", "Confirmation expires"},
	}
	for _, row := range head {
		if err := cw.Write(csvsafe.Row(row)); err != nil {
			return err
		}
	}
	for _, c := range rep.Checks {
		var details []string
		for _, it := range c.Items {
			details = append(details, it.Label+": "+it.Detail)
		}
		if c.More > 0 {
			details = append(details, fmt.Sprintf("and %d more", c.More))
		}
		by, on, expires := "", "", ""
		if c.Confirmation != nil {
			by, on, expires = c.Confirmation.By, c.Confirmation.On, c.Confirmation.Expires.UTC().Format(time.DateOnly)
		}
		if err := cw.Write(csvsafe.Row([]string{c.Title, statusLabel(c.Status), string(c.Risk), c.Found, c.Fix, strings.Join(details, "\n"), by, on, expires})); err != nil {
			return err
		}
	}
	cw.Flush()
	return cw.Error()
}

var securityReportHTML = template.Must(template.New("report").Funcs(template.FuncMap{
	"status": statusLabel,
	"day":    func(t time.Time) string { return t.UTC().Format("2 January 2006") },
	"when":   func(t time.Time) string { return t.UTC().Format("2 January 2006, 15:04 UTC") },
}).Parse(`<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8"><title>Security check · {{.Of}} · {{day .CheckedAt}}</title>
<style>
body{font:14px/1.5 system-ui,-apple-system,"Segoe UI",sans-serif;color:#1d1d1f;max-width:880px;margin:32px auto;padding:0 24px}
h1{font-size:22px;margin:0 0 4px}h2{font-size:15px;margin:0}
.meta{color:#555;margin:0 0 20px}.meta div{margin:2px 0}
.check{border:1px solid #d9d9de;border-radius:8px;padding:12px 14px;margin:10px 0;break-inside:avoid}
.head{display:flex;justify-content:space-between;gap:12px;align-items:baseline}
.status{font-weight:600;white-space:nowrap}.failed{color:#b3261e}.attention{color:#8a5a00}.confirm{color:#3b4fa8}.passed{color:#1e6b34}.not_applicable{color:#666}
.risk{color:#666;font-size:12px}ul{margin:6px 0 0;padding-left:18px}li{margin:2px 0}p{margin:6px 0 0}
@media print{body{margin:0}.check{border-color:#999}}
</style></head><body>
<h1>Security check</h1>
<div class="meta"><div><b>{{.Of}}</b></div><div>Checked {{when .CheckedAt}} · release {{.Release}}</div><div>Downloaded by {{.By}} · {{.Counts}}</div></div>
{{range .Checks}}<section class="check">
<div class="head"><h2>{{.Title}}</h2><span class="status {{.Status}}">{{status .Status}}</span></div>
<div class="risk">Risk: {{.Risk}}</div>
{{if .Found}}<p>{{.Found}}</p>{{end}}
{{if .Fix}}<p><b>What to do:</b> {{.Fix}}</p>{{end}}
{{if .Items}}<ul>{{range .Items}}<li><b>{{.Label}}</b>: {{.Detail}}</li>{{end}}{{if .More}}<li>and {{.More}} more</li>{{end}}</ul>{{end}}
{{with .Confirmation}}<p>Confirmed by {{.By}} for {{.On}}{{if .Note}} ({{.Note}}){{end}}; counts until {{day .Expires}}.</p>{{end}}
</section>{{end}}
</body></html>`))
