package gateway

// The AI Advisor's AI key and call limits (stage 6, D2, SEC-03). A developer
// sets one per application; the tenant admin may set one for the tenant and
// enforce it; in every edition (D1: the Advisor is open). Which key a call
// uses, highest first, as for the AI Developer (docs/AI_KEYS.md):
//
//  1. the tenant's key, when its tenant admin enforces it;
//  2. the application's key, set by its developer;
//  3. the tenant's key, set but not enforced;
//  4. the server's environment key for the provider.
//
// Keys are sealed (internal/secretbox) and never returned. Calls are limited
// per day and per month (UTC): the lower of the application's and the
// tenant's limits, and the server's own (ADVISOR_MAX_CALLS_PER_DAY,
// ADVISOR_MAX_CALLS_PER_MONTH) on the server's key, since whoever runs the
// server pays for those.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/mavericks-engine/mavericks/internal/secretbox"
	"github.com/mavericks-engine/mavericks/pkg/auditlog"
)

const (
	defaultAdvisorCallsPerDay   = 1000
	defaultAdvisorCallsPerMonth = 20000
)

func advisorServerLimits() (day, month int) {
	return envPositiveInt("ADVISOR_MAX_CALLS_PER_DAY", defaultAdvisorCallsPerDay),
		envPositiveInt("ADVISOR_MAX_CALLS_PER_MONTH", defaultAdvisorCallsPerMonth)
}

// advisorKeyRow is one stored key (service.advisor_key), its key unsealed
// only where a call needs it.
type advisorKeyRow struct {
	ok              bool
	Provider, Model string
	sealed          string
	Enforced        bool
	Daily, Monthly  *int
	UpdatedBy       string
}

func (h *handler) advisorKeyRow(ctx context.Context, customerID, appID string) (advisorKeyRow, error) {
	var k advisorKeyRow
	q := `SELECT provider, model, api_key_enc, enforced, daily_limit, monthly_limit, updated_by_name FROM service.advisor_key
		WHERE customer_id = $1::uuid AND scope = 'tenant'`
	args := []any{customerID}
	if appID != "" {
		q = `SELECT provider, model, api_key_enc, enforced, daily_limit, monthly_limit, updated_by_name FROM service.advisor_key
			WHERE scope = 'application' AND application_id = $1::uuid`
		args = []any{appID}
	}
	err := h.db.QueryRow(ctx, q, args...).Scan(&k.Provider, &k.Model, &k.sealed, &k.Enforced, &k.Daily, &k.Monthly, &k.UpdatedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return k, nil
	}
	k.ok = err == nil
	return k, err
}

// advisorKeyChoice is the key the Advisor's calls for an application use,
// and the limits that count for them.
type advisorKeyChoice struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	apiKey   string
	// Source: tenant_enforced, application, tenant, server, or none.
	Source     string `json:"source"`
	ServerPays bool   `json:"server_pays"`
	Daily      int    `json:"daily_limit"`
	DailyBy    string `json:"daily_limit_by"`
	Monthly    int    `json:"monthly_limit"`
	MonthlyBy  string `json:"monthly_limit_by"`
}

// chooseAdvisorKey is the key and limits for appID of customerID. With no key
// anywhere it answers Source "none" and no error: the Advisor says it has no
// AI key, it does not fail. Every AI call of the Advisor takes its key here,
// so the tenant's AI switch is asked here (docs/AI_KEYS.md): off, or a
// provider it does not allow, refuses (wrapping aipolicy.ErrRefused).
func (h *handler) chooseAdvisorKey(ctx context.Context, customerID, appID string) (advisorKeyChoice, error) {
	c, err := h.chooseAdvisorKeyUnchecked(ctx, customerID, appID)
	if err != nil || c.Source == "none" {
		return c, err
	}
	if err := h.aiPolicyRefusal(ctx, customerID, c.Provider); err != nil {
		return advisorKeyChoice{}, err
	}
	return c, nil
}

func (h *handler) chooseAdvisorKeyUnchecked(ctx context.Context, customerID, appID string) (advisorKeyChoice, error) {
	var c advisorKeyChoice
	tenant, err := h.advisorKeyRow(ctx, customerID, "")
	if err != nil {
		return c, err
	}
	app, err := h.advisorKeyRow(ctx, customerID, appID)
	if err != nil {
		return c, err
	}
	use := func(k advisorKeyRow, source string) error {
		key, err := secretbox.Decrypt(k.sealed)
		if err != nil {
			return fmt.Errorf("the %s AI key cannot be opened on this server: enter it again", map[bool]string{true: "tenant's", false: "application's"}[strings.HasPrefix(source, "tenant")])
		}
		c.Provider, c.Model, c.apiKey, c.Source = firstNonEmpty(k.Provider, "openai"), k.Model, key, source
		return nil
	}
	switch {
	case tenant.ok && tenant.Enforced && tenant.sealed != "":
		err = use(tenant, "tenant_enforced")
	case app.ok && app.sealed != "":
		err = use(app, "application")
	case tenant.ok && tenant.sealed != "":
		err = use(tenant, "tenant")
	}
	if err != nil {
		return c, err
	}
	if c.Source == "" {
		provider := firstNonEmpty(app.Provider, tenant.Provider, "openai")
		if env := providerEnvKeys[provider]; env != "" && os.Getenv(env) != "" {
			c.Provider, c.Model, c.apiKey, c.Source, c.ServerPays = provider, firstNonEmpty(app.Model, tenant.Model), os.Getenv(env), "server", true
		} else {
			c.Source = "none"
		}
	}
	// Limits: the lower of the application's and the tenant's; the server's
	// when neither is set, and its ceiling on its own key.
	serverDay, serverMonth := advisorServerLimits()
	pick := func(appL, tenantL *int, server int) (int, string) {
		n, by := server, "server"
		if appL != nil && tenantL != nil {
			n, by = *appL, "application"
			if *tenantL < n {
				n, by = *tenantL, "tenant"
			}
		} else if appL != nil {
			n, by = *appL, "application"
		} else if tenantL != nil {
			n, by = *tenantL, "tenant"
		}
		if c.ServerPays && n > server {
			n, by = server, "server"
		}
		return n, by
	}
	c.Daily, c.DailyBy = pick(app.Daily, tenant.Daily, serverDay)
	c.Monthly, c.MonthlyBy = pick(app.Monthly, tenant.Monthly, serverMonth)
	return c, nil
}

// advisorCallsUsed is the Advisor's model calls for appID today and this
// month (UTC).
func (h *handler) advisorCallsUsed(ctx context.Context, appID string) (day, month int, err error) {
	err = h.db.QueryRow(ctx, `SELECT
		COALESCE(sum(calls) FILTER (WHERE day = (now() AT TIME ZONE 'UTC')::date), 0),
		COALESCE(sum(calls) FILTER (WHERE day >= date_trunc('month', now() AT TIME ZONE 'UTC')::date), 0)
		FROM service.advisor_usage WHERE application_id = $1::uuid`, appID).Scan(&day, &month)
	return day, month, err
}

// errAdvisorLimit: the Advisor's calls for the application reached a limit;
// the message says which and who sets it.
type errAdvisorLimit struct{ msg string }

func (e errAdvisorLimit) Error() string { return e.msg }

// takeAdvisorCall counts one model call of the Advisor for appID, or refuses
// it at a limit (stage 7's calls go through here).
func (h *handler) takeAdvisorCall(ctx context.Context, c advisorKeyChoice, appID string) error {
	day, month, err := h.advisorCallsUsed(ctx, appID)
	if err != nil {
		return err
	}
	who := map[string]string{"application": "the application's developer (Developer › AI Advisor)", "tenant": "the tenant admin (Admin › AI keys › AI Advisor)",
		"server": "whoever runs this server (ADVISOR_MAX_CALLS_PER_DAY, ADVISOR_MAX_CALLS_PER_MONTH)"}
	if day >= c.Daily {
		return errAdvisorLimit{fmt.Sprintf("the AI Advisor made its %d calls of today for this application; the limit is set by %s", c.Daily, who[c.DailyBy])}
	}
	if month >= c.Monthly {
		return errAdvisorLimit{fmt.Sprintf("the AI Advisor made its %d calls of this month for this application; the limit is set by %s", c.Monthly, who[c.MonthlyBy])}
	}
	_, err = h.db.Exec(ctx, `INSERT INTO service.advisor_usage (application_id, day, calls) VALUES ($1::uuid, (now() AT TIME ZONE 'UTC')::date, 1)
		ON CONFLICT (application_id, day) DO UPDATE SET calls = service.advisor_usage.calls + 1`, appID)
	return err
}

type advisorKeyBody struct {
	Provider *string `json:"provider"`
	Model    *string `json:"model"`
	APIKey   string  `json:"api_key"`
	Enforced *bool   `json:"enforced"`
	Daily    *int    `json:"daily_limit"`
	Monthly  *int    `json:"monthly_limit"`
	// NoDaily / NoMonthly clear a limit (back to the server's).
	NoDaily   bool `json:"clear_daily_limit"`
	NoMonthly bool `json:"clear_monthly_limit"`
}

// saveAdvisorKey writes the key row for scope ("tenant", or an application's
// id), keeping the stored key when api_key is left empty.
func (h *handler) saveAdvisorKey(ctx context.Context, customerID, appID string, b advisorKeyBody, a *actor) error {
	cur, err := h.advisorKeyRow(ctx, customerID, appID)
	if err != nil {
		return err
	}
	provider, model := firstNonEmpty(cur.Provider, "openai"), cur.Model
	if b.Provider != nil {
		provider = strings.TrimSpace(*b.Provider)
		if _, err := buildProvider(provider, "x"); err != nil {
			return err
		}
	}
	if b.Model != nil {
		model = strings.TrimSpace(*b.Model)
	}
	// A key goes to its provider when used: a provider the tenant's AI switch
	// refuses cannot be given one (as for the AI Developer's keys).
	if b.APIKey != "" || b.Provider != nil {
		if err := h.aiPolicyRefusal(ctx, customerID, provider); err != nil {
			return err
		}
	}
	sealed := cur.sealed
	if b.APIKey != "" {
		if sealed, err = secretbox.Encrypt(strings.TrimSpace(b.APIKey)); err != nil {
			return err
		}
	}
	enforced := cur.Enforced
	if b.Enforced != nil {
		if appID != "" && *b.Enforced {
			return errors.New("only the tenant's key can be enforced")
		}
		enforced = *b.Enforced
	}
	if enforced && sealed == "" {
		return errors.New("enforcing with no key stored would take the AI Advisor away from every application of the tenant: store a key first")
	}
	daily, monthly := cur.Daily, cur.Monthly
	for _, x := range []struct {
		v     *int
		clear bool
		into  **int
	}{{b.Daily, b.NoDaily, &daily}, {b.Monthly, b.NoMonthly, &monthly}} {
		if x.clear {
			*x.into = nil
		} else if x.v != nil {
			if *x.v < 1 {
				return errors.New("a limit is at least 1 call")
			}
			*x.into = x.v
		}
	}
	scope, app, conflict := "tenant", any(nil), "(customer_id) WHERE scope = 'tenant'"
	if appID != "" {
		scope, app, conflict = "application", appID, "(application_id) WHERE scope = 'application'"
	}
	_, err = h.db.Exec(ctx, `INSERT INTO service.advisor_key (customer_id, scope, application_id, provider, model, api_key_enc, enforced,
			daily_limit, monthly_limit, updated_by, updated_by_name, updated_at)
		VALUES ($1::uuid, $2, $3::uuid, $4, $5, $6, $7, $8, $9, $10::uuid, $11, now())
		ON CONFLICT `+conflict+` DO UPDATE SET provider = EXCLUDED.provider, model = EXCLUDED.model,
			api_key_enc = EXCLUDED.api_key_enc, enforced = EXCLUDED.enforced, daily_limit = EXCLUDED.daily_limit,
			monthly_limit = EXCLUDED.monthly_limit, updated_by = EXCLUDED.updated_by, updated_by_name = EXCLUDED.updated_by_name, updated_at = now()`,
		customerID, scope, app, provider, model, sealed, enforced, daily, monthly, a.UserID, firstNonEmpty(a.Name, a.Email))
	return err
}

// advisorKeyView is what the routes answer: never the key.
func (h *handler) advisorKeyView(ctx context.Context, customerID, appID string) (map[string]any, error) {
	k, err := h.advisorKeyRow(ctx, customerID, appID)
	if err != nil {
		return nil, err
	}
	day, month := advisorServerLimits()
	out := map[string]any{"has_key": k.sealed != "", "provider": firstNonEmpty(k.Provider, "openai"), "model": k.Model,
		"daily_limit": k.Daily, "monthly_limit": k.Monthly, "updated_by": k.UpdatedBy,
		"server":    map[string]int{"daily_limit": day, "monthly_limit": month},
		"providers": []string{"openai", "anthropic", "google", "mistral", "deepseek"},
		// What a blank model runs with each provider, as the AI Developer's
		// settings say it (owner, 2027-01-01: the providers "as in AI developer").
		"default_models": defaultModels()}
	if appID == "" {
		out["enforced"] = k.Enforced
		return out, nil
	}
	c, err := h.chooseAdvisorKey(ctx, customerID, appID)
	if err != nil {
		out["error"] = err.Error()
		return out, nil
	}
	used, usedMonth, err := h.advisorCallsUsed(ctx, appID)
	if err != nil {
		return nil, err
	}
	// The key is the application's, for all its models: say which, so a
	// key entered on one model's page is not taken for another's.
	var appName string
	var models []string
	if err := h.db.QueryRow(ctx, `SELECT a.name, COALESCE(array_agg(m.name ORDER BY m.name) FILTER (WHERE m.id IS NOT NULL), '{}')
		FROM core.application a LEFT JOIN core.model m ON m.application_id = a.id WHERE a.id = $1::uuid GROUP BY a.name`, appID).Scan(&appName, &models); err == nil {
		out["application"] = map[string]any{"name": appName, "models": models}
	}
	out["in_use"] = map[string]any{"source": c.Source, "provider": c.Provider, "model": c.Model, "server_pays": c.ServerPays,
		"daily_limit": c.Daily, "daily_limit_by": c.DailyBy, "monthly_limit": c.Monthly, "monthly_limit_by": c.MonthlyBy,
		"used_today": used, "used_this_month": usedMonth}
	return out, nil
}

// developerAdvisorKey: GET, PUT or DELETE /api/developer/advisor-key?model_id=,
// the AI Advisor's key and limits for the model's application, by its
// developer (D2).
func (h *handler) developerAdvisorKey(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, errors.New("unauthorized"), http.StatusUnauthorized)
		return
	}
	modelID := r.URL.Query().Get("model_id")
	if !h.developsModel(w, r, a, modelID) {
		return
	}
	cid := h.customerOfModel(ctx, modelID)
	var appID string
	if err := h.db.QueryRow(ctx, `SELECT application_id::text FROM core.model WHERE id = $1::uuid`, modelID).Scan(&appID); err != nil || cid == "" {
		jsonErr(w, errors.New("the model's application was not found"), http.StatusNotFound)
		return
	}
	if !h.changeAdvisorKey(w, r, a, cid, appID) {
		return
	}
	view, err := h.advisorKeyView(ctx, cid, appID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, view)
}

// tenantAdvisorKey: GET, PUT or DELETE /api/admin/advisor-key, the tenant's
// AI Advisor key, its enforcement and limits, by its tenant admin (or a
// platform admin for any tenant), in every edition (D2).
func (h *handler) tenantAdvisorKey(w http.ResponseWriter, r *http.Request) {
	act, ok := h.requireRole(w, r, "platform_admin", "tenant_admin")
	if !ok {
		return
	}
	scope, ok := h.settingsScopeFor(w, r, act, false)
	if !ok {
		return
	}
	if !h.changeAdvisorKey(w, r, act, scope.CustomerID, "") {
		return
	}
	view, err := h.advisorKeyView(r.Context(), scope.CustomerID, "")
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, view)
}

// changeAdvisorKey applies a PUT or DELETE (GET changes nothing); false once
// it answered with a refusal.
func (h *handler) changeAdvisorKey(w http.ResponseWriter, r *http.Request, a *actor, customerID, appID string) bool {
	ctx := r.Context()
	scopeName := "tenant"
	if appID != "" {
		scopeName = "application"
	}
	switch r.Method {
	case http.MethodGet:
		return true
	case http.MethodDelete:
		if appID == "" {
			_, _ = h.db.Exec(ctx, `DELETE FROM service.advisor_key WHERE customer_id = $1::uuid AND scope = 'tenant'`, customerID)
		} else {
			_, _ = h.db.Exec(ctx, `DELETE FROM service.advisor_key WHERE scope = 'application' AND application_id = $1::uuid`, appID)
		}
		h.auditAdvisorKey(ctx, a, customerID, appID, map[string]string{"scope": scopeName, "action": "removed"})
		return true
	case http.MethodPut:
		var b advisorKeyBody
		if err := decodeStrict(r, &b); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return false
		}
		if b.APIKey != "" && !secretbox.Configured() {
			jsonErr(w, errors.New("this server has no SECRETS_ENCRYPTION_KEY, so it cannot keep an AI key"), http.StatusConflict)
			return false
		}
		if err := h.saveAdvisorKey(ctx, customerID, appID, b, a); err != nil {
			jsonErr(w, err, aiErrStatus(err, http.StatusBadRequest))
			return false
		}
		md := map[string]string{"scope": scopeName, "action": "set", "key_changed": strconv.FormatBool(b.APIKey != "")}
		if b.Provider != nil {
			md["provider"] = *b.Provider
		}
		if b.Enforced != nil {
			md["enforced"] = strconv.FormatBool(*b.Enforced)
		}
		h.auditAdvisorKey(ctx, a, customerID, appID, md)
		return true
	}
	jsonErr(w, errors.New("method not allowed"), http.StatusMethodNotAllowed)
	return false
}

func (h *handler) auditAdvisorKey(ctx context.Context, a *actor, customerID, appID string, md map[string]string) {
	rid := customerID
	if appID != "" {
		rid = appID
	}
	auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
		Category: auditlog.CategoryAdmin, EventType: auditlog.EventAdvisorKeyChanged,
		ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","), ApplicationID: appID,
		ResourceType: "advisor_key", ResourceID: rid, Metadata: md,
	})
}
