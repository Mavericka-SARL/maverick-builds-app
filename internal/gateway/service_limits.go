package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/mavericks-engine/mavericks/internal/services"
	"github.com/mavericks-engine/mavericks/pkg/auditlog"
)

// A tenant's own limits on its open (waiting or running) jobs of each
// optional service: how many one person and the whole tenant may have at
// once (owner, 2026-12-23). Its tenant admin sets them, the platform admin
// for any tenant (X-Tenant-Id); neither set, the installation's. The tenant's
// is at most the installation's, so a tenant takes no more of a shared
// engine than the installation allows (one tenant must not affect another);
// one person's is at most the tenant's.

type serviceLimitsView struct {
	Service string `json:"service"`
	Name    string `json:"name"`
	// Installed: the gateway knows this service (its token is set).
	Installed bool `json:"installed"`
	// Own: the tenant's own (nil: the installation's); Effective: what
	// counts now.
	Own       services.Limits `json:"own"`
	PerUser   int             `json:"max_open_per_user"`
	PerTenant int             `json:"max_open_per_tenant"`
	OpenNow   int             `json:"open_now"`
}

type serviceLimitsAnswer struct {
	// Installation: the installation's limits, the default and the most a
	// tenant may allow.
	Installation struct {
		PerUser   int `json:"max_open_per_user"`
		PerTenant int `json:"max_open_per_tenant"`
	} `json:"installation"`
	Services []serviceLimitsView `json:"services"`
	Scope    settingsScope       `json:"scope"`
}

// serviceLimits is GET and PUT /api/admin/service-limits.
func (h *handler) serviceLimits(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	act, ok := h.requireRole(w, r, "platform_admin", "tenant_admin")
	if !ok {
		return
	}
	scope, ok := h.settingsScopeFor(w, r, act, false)
	if !ok {
		return
	}
	svc := h.services
	if svc == nil {
		svc = NewServices(ServicesConfig{})
	}
	store := services.NewStore(h.db.For(ctx))
	switch r.Method {
	case http.MethodGet:
	case http.MethodPut:
		var body struct {
			Service   string `json:"service"`
			PerUser   *int   `json:"max_open_per_user"`
			PerTenant *int   `json:"max_open_per_tenant"`
		}
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&body); err != nil {
			jsonErr(w, fmt.Errorf("invalid body: %w", err), http.StatusBadRequest)
			return
		}
		if _, known := serviceNames[body.Service]; !known {
			jsonErr(w, fmt.Errorf("service is forecasting or advisor"), http.StatusBadRequest)
			return
		}
		most := svc.cfg.maxOpenPerTenant()
		if body.PerTenant != nil && (*body.PerTenant < 1 || *body.PerTenant > most) {
			jsonErr(w, fmt.Errorf("a tenant may have from 1 to %d open jobs: this installation allows %d (its operator can change that)", most, most), http.StatusBadRequest)
			return
		}
		tenant := most
		if body.PerTenant != nil {
			tenant = *body.PerTenant
		}
		if body.PerUser != nil && (*body.PerUser < 1 || *body.PerUser > tenant) {
			jsonErr(w, fmt.Errorf("one person may have from 1 to %d open jobs, the tenant's limit", tenant), http.StatusBadRequest)
			return
		}
		before, err := store.LimitsOf(ctx, scope.CustomerID, body.Service)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		after := services.Limits{PerUser: body.PerUser, PerTenant: body.PerTenant}
		if err := store.SetLimits(ctx, scope.CustomerID, body.Service, act.UserID, after); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		word := func(v *int) string {
			if v == nil {
				return "installation"
			}
			return strconv.Itoa(*v)
		}
		auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
			Category: auditlog.CategoryAdmin, EventType: auditlog.EventServiceJobLimitsChanged,
			ActorUserID: act.UserID, ActorRole: strings.Join(act.Roles, ","),
			ResourceType: "service_job_limits", ResourceID: scopeResourceID(scope),
			Metadata: map[string]string{"service": body.Service,
				"per_user_before": word(before.PerUser), "per_user_after": word(after.PerUser),
				"per_tenant_before": word(before.PerTenant), "per_tenant_after": word(after.PerTenant)},
		})
	default:
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		return
	}
	var out serviceLimitsAnswer
	out.Installation.PerUser, out.Installation.PerTenant = svc.cfg.maxOpenPerUser(), svc.cfg.maxOpenPerTenant()
	out.Scope = scope
	for _, name := range []string{services.Forecasting, services.Advisor} {
		v := serviceLimitsView{Service: name, Name: strings.TrimPrefix(serviceNames[name], "The "),
			Installed: h.services != nil && h.services.Status(ctx, name).State != "not_installed"}
		var err error
		if v.Own, err = store.LimitsOf(ctx, scope.CustomerID, name); err == nil {
			v.PerUser, v.PerTenant, err = svc.limitsFor(ctx, store, scope.CustomerID, name)
		}
		if err == nil {
			_, v.OpenNow, err = store.OpenCount(ctx, name, act.UserID, scope.CustomerID)
		}
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		out.Services = append(out.Services, v)
	}
	jsonOK(w, out)
}
