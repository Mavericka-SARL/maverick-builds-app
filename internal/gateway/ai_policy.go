package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/mavericks-engine/mavericks/internal/aipolicy"
	"github.com/mavericks-engine/mavericks/pkg/auditlog"
)

// aiPolicyRefusal is nil when the tenant customerID lets data go to provider,
// and otherwise the refusal to show (wrapping aipolicy.ErrRefused). A tenant
// that cannot be named, or whose switch cannot be read, is refused: the
// switch exists to be relied on.
func (h *handler) aiPolicyRefusal(ctx context.Context, customerID, provider string) error {
	if customerID == "" {
		return nil // no tenant: a platform account's own AI, outside any workspace
	}
	p, err := aipolicy.Get(ctx, h.db.For(ctx), customerID)
	if err != nil {
		return fmt.Errorf("%w: the workspace's AI switch could not be read", aipolicy.ErrRefused)
	}
	return p.Refusal(provider)
}

// aiErrStatus is the status for an AI call's failure: 403 for the tenant's
// switch, otherwise what the caller would have used.
func aiErrStatus(err error, otherwise int) int {
	if errors.Is(err, aipolicy.ErrRefused) {
		return http.StatusForbidden
	}
	return otherwise
}

type aiPolicyResponse struct {
	aipolicy.Policy
	Providers []aiPolicyProvider `json:"catalog"`
}

type aiPolicyProvider struct {
	Key  string `json:"key"`
	Name string `json:"name"`
}

// aiPolicy serves GET and PUT /api/admin/ai-policy: a tenant's AI switch,
// for its administrators (and a platform administrator naming the tenant).
// It is part of every edition.
func (h *handler) aiPolicy(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	act, ok := h.requireRole(w, r, "platform_admin", "tenant_admin")
	if !ok {
		return
	}
	scope, ok := h.settingsScopeFor(w, r, act, false)
	if !ok {
		return
	}
	db := h.db.For(ctx)
	respond := func(p aipolicy.Policy) {
		res := aiPolicyResponse{Policy: p}
		for _, k := range aipolicy.Providers {
			res.Providers = append(res.Providers, aiPolicyProvider{Key: k, Name: aipolicy.Name(k)})
		}
		jsonOK(w, res)
	}
	switch r.Method {
	case http.MethodGet:
		p, err := aipolicy.Get(ctx, db, scope.CustomerID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		respond(p)
	case http.MethodPut:
		var body aipolicy.Policy
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			jsonErr(w, fmt.Errorf("invalid body"), http.StatusBadRequest)
			return
		}
		p, err := body.Check()
		if err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		if err := aipolicy.Set(ctx, db, scope.CustomerID, p, act.UserID); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		auditlog.Log(ctx, db, h.log, auditlog.Fields{
			Category: auditlog.CategoryAdmin, EventType: auditlog.EventTenantAIPolicyUpdated,
			ActorUserID: act.UserID, ActorRole: strings.Join(act.Roles, ","),
			ResourceType: "tenant_ai_policy", ResourceID: scope.CustomerID,
			Metadata: map[string]string{"mode": string(p.Mode), "providers": strings.Join(p.Providers, ",")},
		})
		if p, err = aipolicy.Get(ctx, db, scope.CustomerID); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		respond(p)
	default:
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
	}
}
