package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/mavericks-engine/mavericks/ee/scim"
	"github.com/mavericks-engine/mavericks/ee/sso"
	"github.com/mavericks-engine/mavericks/pkg/auditlog"
	"github.com/mavericks-engine/mavericks/pkg/license"
	"github.com/mavericks-engine/mavericks/pkg/tenantdb"
)

// SCIM provisioning (enterprise). Token administration is a console
// concern for the tenant admin; the SCIM endpoint itself is called by the
// tenant's identity provider with one of those tokens and never by a
// person. The service lives in ee/scim; this file authenticates the token,
// routes to the tenant and hands over.

// scimTokens handles GET and POST on /api/admin/scim/tokens.
func (h *handler) scimTokens(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	act, ok := h.requireRole(w, r, "platform_admin", "tenant_admin")
	if !ok {
		return
	}
	customerID, err := h.currentCustomerID(ctx, r, act)
	if err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	tctx := h.tenantCtx(ctx, customerID)
	store := scim.NewTokenStore(h.db.For(tctx))

	switch r.Method {
	case http.MethodGet:
		list, err := store.List(tctx, customerID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		jsonOK(w, list)
	case http.MethodPost:
		var body struct {
			Name        string `json:"name"`
			DefaultRole string `json:"default_role"`
			WorkspaceID string `json:"workspace_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			jsonErr(w, fmt.Errorf("invalid body"), http.StatusBadRequest)
			return
		}
		if body.WorkspaceID != "" {
			var n int
			if err := h.db.For(tctx).QueryRow(tctx, `SELECT count(*) FROM core.workspace WHERE id = $1::uuid AND customer_id = $2::uuid`, body.WorkspaceID, customerID).Scan(&n); err != nil || n == 0 {
				jsonErr(w, fmt.Errorf("workspace %s does not belong to this tenant", body.WorkspaceID), http.StatusBadRequest)
				return
			}
		}
		tok, plain, err := store.Issue(tctx, customerID, body.Name, body.DefaultRole, body.WorkspaceID, act.UserID)
		if err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
			Category: auditlog.CategoryAdmin, EventType: auditlog.EventScimTokenIssued,
			ActorUserID: act.UserID, ActorRole: strings.Join(act.Roles, ","),
			ResourceType: "scim_token", ResourceID: tok.ID,
			Metadata: map[string]string{"name": tok.Name, "default_role": tok.DefaultRole, "tenant": customerID},
		})
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": tok.ID, "name": tok.Name, "default_role": tok.DefaultRole, "workspace_id": tok.WorkspaceID,
			"created_at": tok.CreatedAt, "token": plain, "base_url": strings.TrimSuffix(h.publicURL, "/") + "/api/scim/v2",
		})
	default:
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
	}
}

// scimTokenRevoke handles DELETE /api/admin/scim/tokens/{id}.
func (h *handler) scimTokenRevoke(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		return
	}
	ctx := r.Context()
	act, ok := h.requireRole(w, r, "platform_admin", "tenant_admin")
	if !ok {
		return
	}
	customerID, err := h.currentCustomerID(ctx, r, act)
	if err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/api/admin/scim/tokens/")
	tctx := h.tenantCtx(ctx, customerID)
	if err := scim.NewTokenStore(h.db.For(tctx)).Revoke(tctx, customerID, id); err != nil {
		jsonErr(w, err, http.StatusNotFound)
		return
	}
	auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
		Category: auditlog.CategoryAdmin, EventType: auditlog.EventScimTokenRevoked,
		ActorUserID: act.UserID, ActorRole: strings.Join(act.Roles, ","),
		ResourceType: "scim_token", ResourceID: id,
	})
	jsonOK(w, map[string]string{"status": "revoked"})
}

// scimEndpoint serves every /api/scim/v2 route: licence, token, tenant,
// then the service. Errors are SCIM-shaped so the identity provider logs
// something it understands.
func (h *handler) scimEndpoint(w http.ResponseWriter, r *http.Request) {
	scimErr := func(status int, detail string) {
		w.Header().Set("Content-Type", "application/scim+json; charset=utf-8")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"schemas": []string{"urn:ietf:params:scim:api:messages:2.0:Error"}, "status": fmt.Sprint(status), "detail": detail,
		})
	}
	// Provisioning keeps running through a key's transition period: a
	// directory that stopped reaching the platform would leave leavers
	// active. Issuing new tokens is refused then (scimGate).
	if err := h.lic.Require(license.FeatureSCIM); err != nil {
		scimErr(http.StatusForbidden, err.Error())
		return
	}
	plain := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer"))
	customerID, ok := scim.ParseToken(plain)
	if !ok {
		w.Header().Set("WWW-Authenticate", `Bearer realm="scim"`)
		scimErr(http.StatusUnauthorized, "a SCIM bearer token is required")
		return
	}
	ctx := r.Context()
	tctx := h.tenantCtx(ctx, customerID)
	pool := h.db.For(tctx)
	tok, err := scim.NewTokenStore(pool).Verify(tctx, plain)
	if err != nil {
		w.Header().Set("WWW-Authenticate", `Bearer realm="scim"`)
		if errors.Is(err, scim.ErrOldToken) {
			scimErr(http.StatusUnauthorized, err.Error())
			return
		}
		scimErr(http.StatusUnauthorized, "invalid or revoked SCIM token")
		return
	}
	// A tenant that signs in through its own provider gets no invitation
	// mail: those users never have a password here.
	invite := true
	if s, err := sso.NewStore(pool).Get(tctx, customerID); err == nil && s.Enabled && s.Configured {
		invite = false
	}
	svc := &scim.Service{
		Pool: pool, CustomerID: customerID, DefaultRole: tok.DefaultRole, WorkspaceID: tok.WorkspaceID,
		InviteNewUsers: invite, InviteLifetime: inviteLifetime, Log: h.log,
		OnUserCreated: func(c context.Context, sub, email string) { h.noteUser(c, sub, email) },
		OnUserDeleted: func(c context.Context, sub string) { h.forgetUser(c, sub) },
		HeldElsewhere: func(c context.Context, email, sub string) (bool, error) {
			held, _, err := h.identityHeldIn(c, email, sub)
			return held != heldNowhere, err
		},
		PlatformReach: func(c context.Context, sub string) (bool, error) {
			reach, err := h.platformReachOf(c, []string{sub})
			return reach[sub], err
		},
		OwnDatabase: tenantdb.TenantFrom(tctx) == customerID,
		RemoveFromTenant: func(c context.Context, userID string) (bool, error) {
			return h.scimRemoveFromTenant(c, customerID, userID)
		},
	}
	if h.kc != nil {
		svc.IdP = h.kc
	}
	if h.plans != nil {
		// A provisioned user counts against the tenant's plan like any other.
		svc.CanCreateUser = func(c context.Context) error { return h.plans.CheckUsers(c, pool, customerID, 1) }
	}
	svc.ServeHTTP(w, r.WithContext(tctx))
}

// scimRemoveFromTenant is a tenant's SCIM delete of a member it does not own:
// what Remove from this tenant takes (removeFromTenant), audited with the
// directory as the actor. A role only a platform admin may remove refuses it.
func (h *handler) scimRemoveFromTenant(ctx context.Context, customerID, userID string) (bool, error) {
	var email, own string
	var platform bool
	// A platform admin or a platform-wide builder is never a tenant
	// directory's to change, in its own database too: removing its place
	// would revoke the developer grant it builds everywhere with.
	if err := h.db.QueryRow(ctx, `SELECT u.email, COALESCE(u.customer_id::text, ''),
		       EXISTS (SELECT 1 FROM identity.role_assignment pa WHERE pa.user_id = u.id AND pa.role = 'platform_admin')
		       OR `+platformWideBuilderSQL("u.id")+`
		FROM identity."user" u WHERE u.id = $1::uuid`, userID).Scan(&email, &own, &platform); err != nil {
		return false, err
	}
	if platform {
		return false, nil
	}
	scope := []string{customerID}
	_, _, err := h.removeFromTenant(ctx, userID, own, scope, func(tx pgx.Tx, removed tenantAccessRemoval, revoked []revokedGrant) error {
		return h.auditRemovedFromTenant(ctx, tx, &actor{Roles: []string{"scim"}}, userID, email, homeTenant(own, false, scope), scope, removed, revoked)
	})
	var ue *unrevocableRolesErr
	if errors.As(err, &ue) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	return true, nil
}
