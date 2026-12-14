package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/mail"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mavericks-engine/mavericks/internal/plan"
	"github.com/mavericks-engine/mavericks/internal/startersync"
	"github.com/mavericks-engine/mavericks/pkg/auditlog"
	"github.com/mavericks-engine/mavericks/pkg/keycloak"
)

// Self-service sign-up: a visitor with a company name and a work address
// gets a tenant on the self-service plan, the "Getting started" application
// (installGettingStarted: the "Learn the platform" tour, what they first
// see, and one guide per role), and an invitation to set their password.
// They arrive holding every tenant role (grantEveryTenantRole), which is
// everything one person needs to build and run an application on their own.
//
// Public by nature (nobody is signed in yet), so it is rate-limited per
// address, refuses an address that already has an account, and creates
// nothing until the identity provider has agreed to the account. A failure
// after that point undoes everything it made: a half-created tenant would
// be a support ticket, not a lead.

const (
	signupRate     = 1.0 / 300 // one attempt per five minutes per address, sustained
	signupBurst    = 3
	signupAppName  = startersync.AppName
	signupMaxField = 80
	// signupProvisionTimeout bounds a sign-up that no longer depends on the
	// visitor's connection: the server's own write timeout.
	signupProvisionTimeout = 2 * time.Minute
)

type signupRequest struct {
	Company   string `json:"company"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	Email     string `json:"email"`
}

// signupOptions serves GET /api/signup/options: whether sign-up is open
// here and on what terms, which is all the page needs before it renders.
func (h *handler) signupOptions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	out := map[string]any{"enabled": false, "contact_url": h.signupCfg.ContactURL}
	p, reason := h.signupOffer(ctx)
	// The hosted Playground, where unused workspaces are retired: the
	// terms and the console's edition settings say so only there.
	out["playground"] = h.signupCfg.Playground
	switch {
	case reason != "":
		out["reason"] = reason
	default:
		out["enabled"] = true
		// "Sign up with Google": a first Google sign-in is a sign-up on
		// these terms (google_signin.go).
		out["google"] = h.googleSignInOffered(ctx)
		offered := map[string]any{"key": p.Key, "name": p.Name, "description": p.Description, "limits": p.Limits, "limit_note": p.LimitNote}
		if h.signupCfg.Playground {
			// The terms quote these, in the Playground only: when a
			// workspace nobody uses is deleted, and how long a backup can
			// bring it back.
			offered["dormant_warn_days"], offered["dormant_delete_days"] = p.DormantWarnDays, p.DormantDeleteDays
			offered["backup_retention_days"] = h.signupCfg.BackupRetentionDays
		}
		out["plan"] = offered
	}
	jsonOK(w, out)
}

// signupOffer is the edition a visitor would sign up to right now, or why
// there is none. /signup (signupOptions) and the terms (legal_pages.go) both
// describe this one offer, so they share it.
func (h *handler) signupOffer(ctx context.Context) (plan.Plan, string) {
	switch {
	case !h.signupCfg.Enabled:
		return plan.Plan{}, "Self-service sign-up is not enabled on this deployment."
	case h.kc == nil && !h.devMode:
		return plan.Plan{}, "Sign-up is not available: the identity provider is not configured."
	}
	p, ok, err := h.selfServicePlan(ctx)
	switch {
	case err != nil:
		return plan.Plan{}, "Sign-up is temporarily unavailable."
	case !ok:
		return plan.Plan{}, "No edition is open for self-service sign-up."
	}
	return p, ""
}

// selfServicePlan is the edition sign-up assigns: the first self-service
// one the deployment offers (plan.Offered), in the catalog's order.
func (h *handler) selfServicePlan(ctx context.Context) (plan.Plan, bool, error) {
	p, ok, err := plan.SelfService(ctx, h.db.Control())
	if err != nil || !ok || plan.Allowed(p.Key, h.signupCfg.Playground, h.lic.Edition()) {
		return p, ok, err
	}
	plans, err := plan.List(ctx, h.db.Control())
	if err != nil {
		return plan.Plan{}, false, err
	}
	for _, q := range plan.Offered(plans, h.signupCfg.Playground, h.lic.Edition()) {
		if q.SelfService {
			return q, true, nil
		}
	}
	return plan.Plan{}, false, nil
}

// signupCapacityReached reports whether a new self-service workspace on
// edition p could not grow to its storage limit within the server's data
// capacity (SignupConfig.DataCapacityMB): what every database the gateway
// can open holds now, plus that limit. Without a capacity it checks
// nothing. Sign-up used to create databases with no bound on their sum
// (O164).
func (h *handler) signupCapacityReached(ctx context.Context, p plan.Plan) (bool, error) {
	if h.signupCfg.DataCapacityMB <= 0 {
		return false, nil
	}
	var held int64
	if err := h.db.Control().QueryRow(ctx, `
		SELECT COALESCE(sum(pg_database_size(oid)), 0)::bigint FROM pg_database
		WHERE NOT datistemplate AND datallowconn AND has_database_privilege(oid, 'CONNECT')`).Scan(&held); err != nil {
		return false, fmt.Errorf("measure the server's data: %w", err)
	}
	return held+int64(p.Limits.MaxStorageMB)<<20 > int64(h.signupCfg.DataCapacityMB)<<20, nil
}

// signup serves POST /api/signup.
func (h *handler) signup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		return
	}
	ctx := r.Context()
	if !h.signupCfg.Enabled {
		jsonErr(w, fmt.Errorf("self-service sign-up is not enabled on this deployment"), http.StatusServiceUnavailable)
		return
	}
	if h.kc == nil && !h.devMode {
		jsonErr(w, fmt.Errorf("sign-up is not available: the identity provider is not configured"), http.StatusServiceUnavailable)
		return
	}
	ip := clientIP(r)
	if !h.signupLimit.allow(ip) {
		jsonErr(w, fmt.Errorf("too many sign-up attempts from your address — try again in a few minutes"), http.StatusTooManyRequests)
		return
	}
	var req signupRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		jsonErr(w, fmt.Errorf("invalid body"), http.StatusBadRequest)
		return
	}
	req.Company, req.FirstName, req.LastName = strings.TrimSpace(req.Company), strings.TrimSpace(req.FirstName), strings.TrimSpace(req.LastName)
	req.Email = strings.ToLower(strings.TrimSpace(req.Email))
	if err := validateSignup(req); err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	p, ok, err := h.selfServicePlan(ctx)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if !ok {
		jsonErr(w, fmt.Errorf("no edition is open for self-service sign-up"), http.StatusServiceUnavailable)
		return
	}
	if full, err := h.signupCapacityReached(ctx, p); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	} else if full {
		h.log.Warn().Int("capacity_mb", h.signupCfg.DataCapacityMB).Msg("sign-up paused: the database server is near its data capacity (SIGNUP_DATA_CAPACITY_MB)")
		jsonErr(w, fmt.Errorf("new workspaces are paused for now: this server is full. Please try again later"), http.StatusServiceUnavailable)
		return
	}

	// An address that already has an account signs in instead. Checked in
	// the control plane (every shared-mode user, and the directory of every
	// dedicated tenant) and at the identity provider.
	if exists, err := h.emailRegistered(ctx, req.Email); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	} else if exists {
		// An account whose invitation was never completed — the mail went
		// astray, or came late after a slow relay — gets it again: the
		// realm has no "forgot password", and "sign in instead" left the
		// person with no way in. The mail goes only to that address.
		if h.resendPendingInvite(ctx, req.Email) {
			jsonOK(w, map[string]any{"status": "invitation_resent", "invited": true, "email": req.Email})
			return
		}
		jsonErr(w, fmt.Errorf("an account with this e-mail address already exists — sign in instead"), http.StatusConflict)
		return
	}

	// From here on the sign-up finishes even if the visitor closes the tab.
	// The identity provider mails the invitation the moment it is asked, so
	// undoing the sign-up because the connection dropped would leave a mail
	// whose link names a deleted account.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), signupProvisionTimeout)
	defer cancel()

	// Everything created from here on is undone if a later step fails.
	var undo []func()
	rollback := func() {
		for i := len(undo) - 1; i >= 0; i-- {
			undo[i]()
		}
	}
	fail := func(status int, err error) {
		rollback()
		jsonErr(w, err, status)
	}
	bg := context.WithoutCancel(ctx)

	// 1. The identity-provider account and its roles. Nothing else exists
	//    yet, so a refusal here costs nothing.
	sub := "signup-" + req.Email
	if h.kc != nil {
		created, err := h.kc.CreateUser(ctx, req.Email, req.FirstName, req.LastName)
		if err != nil {
			jsonErr(w, fmt.Errorf("create identity provider account: %w", err), http.StatusBadGateway)
			return
		}
		sub = created
		undo = append(undo, func() {
			if err := h.kc.DeleteUser(bg, sub); err != nil {
				h.log.Error().Err(err).Str("email", req.Email).Msg("sign-up rollback: identity provider account not removed")
			}
		})
		for _, role := range everyTenantRole {
			if err := h.kc.AssignRealmRole(ctx, sub, role); err != nil {
				fail(http.StatusBadGateway, fmt.Errorf("assign %s role in identity provider: %w", role, err))
				return
			}
		}
	}

	// 2–3. The tenant, the person holding every tenant role, and the
	//      "Getting started" application (createSignupTenant).
	made, undoTenant, err := h.createSignupTenant(ctx, req.Company, req.Email, req.FirstName+" "+req.LastName, sub, p)
	if err != nil {
		fail(http.StatusInternalServerError, err)
		return
	}
	undo = append(undo, undoTenant...)
	customerID, userID, gs := made.customerID, made.userID, made.gs
	tctx := h.signupCtx(ctx, customerID)
	appID, modelID := gs.appID, gs.landingModelID()

	// 4. The invitation, which is what makes the account usable. Without
	//    it there is nothing to show for the sign-up, so its failure undoes
	//    all of the above — unless the call only timed out: Keycloak sends
	//    the mail inside the call, so a relay slower than the client's
	//    timeout may still deliver it, and undoing the sign-up then left a
	//    link to a deleted account. That outcome is unknown, not failed:
	//    the account stays, the person is told the mail may be late, and
	//    signing up again with the address resends it (resendPendingInvite).
	invited, delayed := false, false
	if h.kc != nil {
		if err := h.sendInvitation(ctx, sub, &keycloak.Invitation{SignUp: true}); err != nil {
			var ne net.Error
			if !errors.As(err, &ne) || !ne.Timeout() {
				fail(http.StatusBadGateway, fmt.Errorf("%w — nothing was created; the deployment's mail relay may be down", err))
				return
			}
			h.log.Warn().Err(err).Str("email", req.Email).Msg("sign-up invitation timed out; account kept")
			delayed = true
		} else {
			invited = true
		}
	}

	meta := map[string]string{"email": req.Email, "company": req.Company, "plan": p.Key, "ip": ip, "application_id": appID,
		"model_id": modelID, "guide_model_ids": strings.Join(gs.guideModelIDs(), ",")}
	auditlog.Log(tctx, h.db.For(tctx), h.log, auditlog.Fields{
		Category: auditlog.CategoryAdmin, EventType: auditlog.EventTenantSignedUp,
		ActorUserID: userID, ActorRole: "signup",
		ResourceType: "tenant", ResourceID: customerID, ApplicationID: appID,
		Metadata: meta,
	})
	h.log.Info().Str("tenant", customerID).Str("email", req.Email).Str("plan", p.Key).Msg("self-service sign-up")

	out := map[string]any{
		"status": "created", "invited": invited, "email": req.Email, "tenant_id": customerID,
		"application_id": appID, "model_id": modelID, "plan": p.Key,
	}
	if invited {
		out["status"] = "invited"
	}
	if delayed {
		out["status"] = "invitation_delayed"
	}
	if h.devMode && h.kc == nil {
		// The dev stack has no identity provider: the new account is
		// reachable as an X-Dev-User persona instead of by invitation.
		out["dev_persona"] = sub
	}
	jsonOK(w, out)
}

// signedUpTenant is what a self-service sign-up made: the tenant, its first
// workspace, the person and their "Getting started" application.
type signedUpTenant struct {
	customerID, workspaceID, userID string
	gs                              gettingStarted
}

// signupCtx is ctx routed to a signed-up tenant's database: its own when the
// deployment runs dedicated databases, else ctx itself.
func (h *handler) signupCtx(ctx context.Context, customerID string) context.Context {
	if h.db.Dedicated() {
		return h.tenantCtx(ctx, customerID)
	}
	return ctx
}

// createSignupTenant makes a signed-up person's tenant on edition p — its
// own database when the deployment runs that way — with them in it holding
// every tenant role, and the "Getting started" application: the part of a
// sign-up the form (POST /api/signup) and a first Google sign-in
// (googleSignUp) share. sub is their identity-provider account, which the
// caller made or was given. A step that fails undoes what this made; on
// success it returns how to undo it, for a later step of the caller's.
func (h *handler) createSignupTenant(ctx context.Context, company, email, displayName, sub string, p plan.Plan) (signedUpTenant, []func(), error) {
	var out signedUpTenant
	var undo []func()
	rollback := func() {
		for i := len(undo) - 1; i >= 0; i-- {
			undo[i]()
		}
	}
	bg := context.WithoutCancel(ctx)
	var err error
	if h.db.Dedicated() {
		out.customerID, out.workspaceID, err = h.provisionTenant(ctx, company, p.Key)
		if err != nil {
			return out, nil, fmt.Errorf("create tenant: %w", err)
		}
		customerID := out.customerID
		undo = append(undo, func() {
			if err := h.db.Router().Deprovision(bg, customerID); err != nil {
				h.log.Error().Err(err).Str("tenant", customerID).Msg("sign-up rollback: tenant database not dropped")
			}
		})
	} else {
		if err := h.db.QueryRow(ctx, `INSERT INTO core.customer (name, plan) VALUES ($1, $2) RETURNING id::text`, company, p.Key).Scan(&out.customerID); err != nil {
			return out, nil, fmt.Errorf("create tenant: %w", err)
		}
		customerID := out.customerID
		undo = append(undo, func() {
			// Applications first: the starter model's rows name the person
			// who "entered" them, so the user row can only go once the
			// model has.
			for _, stmt := range []string{
				`DELETE FROM core.application WHERE customer_id = $1::uuid`,
				`DELETE FROM identity.user WHERE customer_id = $1::uuid`,
				`DELETE FROM core.customer WHERE id = $1::uuid`,
			} {
				if _, err := h.db.Exec(bg, stmt, customerID); err != nil {
					h.log.Error().Err(err).Str("tenant", customerID).Str("stmt", stmt).Msg("sign-up rollback: statement failed")
				}
			}
		})
		if err := h.db.QueryRow(ctx, `INSERT INTO core.workspace (customer_id, name) VALUES ($1::uuid, 'Default') RETURNING id::text`, customerID).Scan(&out.workspaceID); err != nil {
			rollback()
			return out, nil, fmt.Errorf("create workspace: %w", err)
		}
	}
	tctx := h.signupCtx(ctx, out.customerID)
	if err := plan.SetPlan(tctx, h.db.For(tctx), out.customerID, p.Key); err != nil {
		rollback()
		return out, nil, fmt.Errorf("assign edition: %w", err)
	}

	// The person, every tenant role, and the "Getting started" application,
	// in one transaction on the tenant's database: all of them or none.
	err = pgx.BeginFunc(tctx, h.db.For(tctx), func(tx pgx.Tx) error {
		if err := tx.QueryRow(tctx, `
			INSERT INTO identity.user (keycloak_sub, email, display_name, customer_id)
			VALUES ($1, $2, $3, $4::uuid) RETURNING id::text`,
			sub, email, displayName, out.customerID).Scan(&out.userID); err != nil {
			return fmt.Errorf("create user: %w", err)
		}
		if err := grantEveryTenantRole(tctx, tx, out.userID, out.workspaceID, out.userID); err != nil {
			return err
		}
		var err error
		out.gs, err = installGettingStarted(tctx, tx, out.customerID, out.workspaceID, out.userID)
		return err
	})
	if err != nil {
		rollback()
		return out, nil, err
	}
	h.noteUser(tctx, sub, email)
	h.noteApplication(tctx, out.gs.appID)
	h.recalcGettingStarted(tctx, out.gs)
	return out, undo, nil
}

func validateSignup(req signupRequest) error {
	switch {
	case len(req.Company) < 2 || len(req.Company) > signupMaxField:
		return fmt.Errorf("company name must be between 2 and %d characters", signupMaxField)
	case req.FirstName == "" || len(req.FirstName) > signupMaxField:
		return fmt.Errorf("first name is required")
	case req.LastName == "" || len(req.LastName) > signupMaxField:
		return fmt.Errorf("last name is required")
	case req.Email == "" || len(req.Email) > 254:
		return fmt.Errorf("e-mail address is required")
	}
	addr, err := mail.ParseAddress(req.Email)
	if err != nil || addr.Address != req.Email || !strings.Contains(strings.SplitN(req.Email, "@", 2)[1], ".") {
		return fmt.Errorf("that does not look like a valid e-mail address")
	}
	return nil
}

// emailRegistered reports whether an account with this address exists in
// the control plane, any dedicated tenant's directory, or the identity
// provider.
func (h *handler) emailRegistered(ctx context.Context, email string) (bool, error) {
	if taken, err := h.emailOnPlatform(ctx, email); err != nil || taken {
		return taken, err
	}
	if h.kc != nil {
		existing, err := h.kc.FindUserByEmail(ctx, email)
		if err != nil {
			return false, fmt.Errorf("look up identity provider account: %w", err)
		}
		return existing != "", nil
	}
	return false, nil
}

// emailOnPlatform reports whether an account of the platform — in the
// control plane or any dedicated tenant's directory — has this address,
// whatever the identity provider holds.
func (h *handler) emailOnPlatform(ctx context.Context, email string) (bool, error) {
	var n int
	if err := h.db.Control().QueryRow(ctx, `
		SELECT (SELECT count(*) FROM identity."user" WHERE lower(email) = $1)
		     + (SELECT count(*) FROM platform.user_directory WHERE lower(email) = $1)`, email).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// resendPendingInvite sends the invitation again to the identity-provider
// account of email when it was never completed — it has no password and no
// link to a company identity provider (which signs in without one) — and
// reports whether it did.
func (h *handler) resendPendingInvite(ctx context.Context, email string) bool {
	if h.kc == nil {
		return false
	}
	sub, err := h.kc.FindUserByEmail(ctx, email)
	if err != nil || sub == "" {
		return false
	}
	if has, err := h.kc.HasPassword(ctx, sub); err != nil || has {
		return false
	}
	if links, err := h.kc.FederatedIdentities(ctx, sub); err != nil || len(links) > 0 {
		return false
	}
	// The account keeps what its first invitation said: a sign-up, or
	// whoever invited the address before it was signed up with.
	if err := h.sendInvitation(ctx, sub, nil); err != nil {
		h.log.Warn().Err(err).Str("email", email).Msg("resend a pending sign-up invitation")
		return false
	}
	return true
}

// sendInvitation sends the set-your-password mail, first marking on the
// account what the mail is to say (keycloak.MarkInvitation) unless inv is
// nil. The mark only words the mail, so a failed one is logged, not
// returned: the invitation still goes out, worded neutrally.
func (h *handler) sendInvitation(ctx context.Context, sub string, inv *keycloak.Invitation) error {
	if inv != nil {
		if err := h.kc.MarkInvitation(ctx, sub, *inv); err != nil {
			h.log.Warn().Err(err).Str("sub", sub).Msg("the invitation mail will read neutrally: marking the account failed")
		}
	}
	return h.kc.SendInvite(ctx, sub, inviteLifetime)
}

// adminInvitation is what an administrator's invitation says: who sent it,
// and the name of the tenant it is to.
func (h *handler) adminInvitation(ctx context.Context, act *actor, customerID string) *keycloak.Invitation {
	inv := &keycloak.Invitation{By: act.Name}
	if inv.By == "" {
		inv.By = act.Email
	}
	if customerID != "" {
		_ = h.db.QueryRow(ctx, `SELECT name FROM core.customer WHERE id = $1::uuid`, customerID).Scan(&inv.Workspace)
	}
	return inv
}
