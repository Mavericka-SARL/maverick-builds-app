package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mavericks-engine/mavericks/internal/securitycheck"
	"github.com/mavericks-engine/mavericks/pkg/auditlog"
)

// Two-step sign-in required (docs/SECURITY_CHECK.md). A tenant's
// administrators require it of the tenant's people; a platform administrator
// of everyone on the installation (platform.sign_in_policy, migration 223).
// The gateway then refuses a person who signs in to the sign-in service with a
// password and has no authenticator app or passkey there, until they set one
// up: the console sends them to do it. Once they have one, the sign-in service
// asks for it at every sign-in. Not affected: API tokens, which are no
// sign-in, and people who sign in only through another identity provider
// (Google, the tenant's single sign-on), whose provider's two-step sign-in is
// theirs to require.

// twoStepRequiredCode is the error code the console looks for.
const twoStepRequiredCode = "two_step_required"

const (
	// A policy is read again after this; a change on this gateway at once.
	twoStepPolicyTTL = 30 * time.Second
	// A person with two-step sign-in is asked about again after this; one
	// without it sooner, so setting it up lets them in within seconds.
	twoStepHasTTL     = 5 * time.Minute
	twoStepLacksTTL   = 10 * time.Second
	twoStepCacheLimit = 10000
)

type twoStepCacheEntry struct {
	value bool
	until time.Time
}

// twoStepCache remembers policies by tenant ("" the installation's) and
// people by Keycloak subject.
type twoStepCache struct {
	mu     sync.Mutex
	policy map[string]twoStepCacheEntry
	person map[string]twoStepCacheEntry
}

// get and put take the map by its address: put replaces a full map, so it is
// read under the lock only.
func (c *twoStepCache) get(m *map[string]twoStepCacheEntry, key string, now time.Time) (bool, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := (*m)[key]
	if !ok || now.After(e.until) {
		return false, false
	}
	return e.value, true
}

func (c *twoStepCache) put(m *map[string]twoStepCacheEntry, key string, value bool, until time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if *m == nil || len(*m) >= twoStepCacheLimit {
		*m = map[string]twoStepCacheEntry{}
	}
	(*m)[key] = twoStepCacheEntry{value: value, until: until}
}

// forgetPerson drops what is known of sub's second step: it was just changed.
func (c *twoStepCache) forgetPerson(sub string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.person, sub)
}

func (c *twoStepCache) forget(tenant string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.policy, tenant)
}

// twoStepPolicy says whether tenant ("" the installation) requires two-step
// sign-in by its own row.
func (h *handler) twoStepPolicy(ctx context.Context, tenant string) (bool, error) {
	now := time.Now()
	if v, ok := h.twoStep.get(&h.twoStep.policy, tenant, now); ok {
		return v, nil
	}
	var on bool
	var err error
	if tenant == "" {
		err = h.db.Control().QueryRow(ctx, `SELECT require_two_step FROM platform.sign_in_policy WHERE customer_id IS NULL`).Scan(&on)
	} else {
		err = h.db.For(ctx).QueryRow(ctx, `SELECT require_two_step FROM platform.sign_in_policy WHERE customer_id = $1::uuid`, tenant).Scan(&on)
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	h.twoStep.put(&h.twoStep.policy, tenant, on, now.Add(twoStepPolicyTTL))
	return on, nil
}

// twoStepRequiredOf says whether the request's person must have two-step
// sign-in: the installation requires it, or the tenant the request is in and
// they are not a platform administrator, whom a tenant's rule does not bind.
func (h *handler) twoStepRequiredOf(ctx context.Context, r *http.Request, act *actor) (bool, error) {
	on, err := h.twoStepPolicy(ctx, "")
	if err != nil || on {
		return on, err
	}
	if act.hasRole("platform_admin") {
		return false, nil
	}
	cid := h.requestCustomerID(ctx, r, act)
	if cid == "" {
		return false, nil
	}
	return h.twoStepPolicy(ctx, cid)
}

// lacksTwoStep says whether the person signs in to the sign-in service with a
// password and has no authenticator app or passkey there. fresh asks the
// sign-in service whatever was remembered: the settings page shows what is
// true now, to someone who may have just set theirs up.
func (h *handler) lacksTwoStep(ctx context.Context, sub string, fresh bool) (bool, error) {
	now := time.Now()
	if has, ok := h.twoStep.get(&h.twoStep.person, sub, now); ok && !fresh {
		return !has, nil
	}
	types, err := h.kc.CredentialTypes(ctx, sub)
	if err != nil {
		return false, err
	}
	lacks := lacksTwoStepIn(types)
	ttl := twoStepHasTTL
	if lacks {
		ttl = twoStepLacksTTL
	}
	h.twoStep.put(&h.twoStep.person, sub, !lacks, now.Add(ttl))
	return lacks, nil
}

func lacksTwoStepIn(types []string) bool {
	return slices.Contains(types, "password") && !slices.Contains(types, "otp") && !slices.Contains(types, "webauthn")
}

// twoStepBlocks says whether the request's person is refused until they set
// up two-step sign-in. When the sign-in service cannot be asked the request
// goes on, logged: it is the service that keeps the gate shut at sign-in.
// recheck asks the sign-in service again about someone remembered without
// it: /api/me, the first thing the console asks when a person comes back from
// setting it up, so they are let in at once.
func (h *handler) twoStepBlocks(ctx context.Context, r *http.Request, act *actor, recheck bool) bool {
	if h.kc == nil {
		return false // a development stack has no sign-in service
	}
	if _, token := apiTokenOf(ctx); token {
		return false
	}
	required, err := h.twoStepRequiredOf(ctx, r, act)
	if err != nil {
		h.log.Warn().Err(err).Msg("two-step sign-in: the policy could not be read — request allowed")
		return false
	}
	if !required {
		return false
	}
	sub := h.subjectOf(r)
	if sub == "" {
		return false
	}
	lacks, err := h.lacksTwoStep(ctx, sub, false)
	if err == nil && lacks && recheck {
		lacks, err = h.lacksTwoStep(ctx, sub, true)
	}
	if err != nil {
		h.log.Warn().Err(err).Msg("two-step sign-in: the sign-in service could not be asked — request allowed")
		return false
	}
	return lacks
}

// twoStepGate refuses the requests of a person who must set up two-step
// sign-in, but /api/me, which tells the console so.
func (h *handler) twoStepGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h.kc == nil || !strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/api/me" ||
			strings.HasPrefix(r.URL.Path, "/api/signup") || strings.HasPrefix(r.URL.Path, "/api/scim/") {
			next.ServeHTTP(w, r)
			return
		}
		ctx := r.Context()
		act, err := h.resolveActor(ctx, r)
		if err != nil {
			next.ServeHTTP(w, r) // the handler answers 401 with its own message
			return
		}
		if h.twoStepBlocks(ctx, r, act, false) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]string{"code": twoStepRequiredCode,
				"error": "two-step sign-in is required here: set up an authenticator app in your account, then sign in again"})
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(ctx, actorCtxKey, act)))
	})
}

// signInPolicy is the setting as the console shows it.
type signInPolicy struct {
	// Scope is "tenant", or "installation" for a platform administrator
	// without a tenant chosen.
	Scope          string `json:"scope"`
	RequireTwoStep bool   `json:"require_two_step"`
	// InstallationRequires: the installation requires it of everyone, so a
	// tenant's own setting changes nothing while it does.
	InstallationRequires bool `json:"installation_requires,omitempty"`
	// WithoutTwoStep are the tenant's people who sign in with a password and
	// have no authenticator app or passkey: the ones it would stop.
	WithoutTwoStep []signInPerson `json:"without_two_step"`
	// Unknown are those the sign-in service could not be asked about.
	Unknown int `json:"unknown,omitempty"`
}

// signInPolicyHandler serves GET and PUT /api/admin/sign-in-policy: whether
// two-step sign-in is required of a tenant's people, for its administrators,
// or of everyone, for a platform administrator without a tenant chosen.
func (h *handler) signInPolicyHandler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	act, tenant, ok := h.securityScope(w, r)
	if !ok {
		return
	}
	if r.Method == http.MethodPut {
		if _, token := apiTokenOf(ctx); token {
			jsonErr(w, fmt.Errorf("two-step sign-in is required or not by a person signed in to the console, not with an API token"), http.StatusForbidden)
			return
		}
		var body struct {
			RequireTwoStep *bool `json:"require_two_step"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.RequireTwoStep == nil {
			jsonErr(w, fmt.Errorf("invalid body: require_two_step (true or false) is required"), http.StatusBadRequest)
			return
		}
		if *body.RequireTwoStep && h.kc != nil {
			// Whoever turns it on is the first it would stop.
			lacks, err := h.lacksTwoStep(ctx, h.subjectOf(r), true)
			if err != nil {
				jsonErr(w, fmt.Errorf("the sign-in service could not be asked whether you have two-step sign-in: %w", err), http.StatusBadGateway)
				return
			}
			if lacks {
				jsonErr(w, fmt.Errorf("set up your own two-step sign-in first (your account menu, Password and two-step sign-in), then require it of others"), http.StatusConflict)
				return
			}
		}
		db, cid := h.db.Control(), any(nil)
		if tenant != "" {
			db, cid = h.db.For(ctx), tenant
		}
		if _, err := db.Exec(ctx, `
			INSERT INTO platform.sign_in_policy (customer_id, require_two_step, updated_by, updated_at) VALUES ($1::uuid, $2, $3::uuid, now())
			ON CONFLICT (customer_id) DO UPDATE SET require_two_step = EXCLUDED.require_two_step, updated_by = EXCLUDED.updated_by, updated_at = now()`,
			cid, *body.RequireTwoStep, emptyAsNull(act.UserID)); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		h.twoStep.forget(tenant)
		resource := tenant
		if resource == "" {
			resource = "installation"
		}
		auditlog.Log(ctx, db, h.log, auditlog.Fields{
			Category: auditlog.CategoryAdmin, EventType: auditlog.EventSignInPolicyUpdated,
			ActorUserID: act.UserID, ActorRole: strings.Join(act.Roles, ","),
			ResourceType: "sign_in_policy", ResourceID: resource,
			Metadata: map[string]string{"require_two_step": boolWord(*body.RequireTwoStep)},
		})
	} else if r.Method != http.MethodGet {
		jsonErr(w, fmt.Errorf("method not allowed"), http.StatusMethodNotAllowed)
		return
	}
	out, err := h.signInPolicyOf(ctx, tenant)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, out)
}

func (h *handler) signInPolicyOf(ctx context.Context, tenant string) (signInPolicy, error) {
	out := signInPolicy{Scope: "tenant", WithoutTwoStep: []signInPerson{}}
	installation, err := h.twoStepPolicy(ctx, "")
	if err != nil {
		return out, err
	}
	if tenant == "" {
		out.Scope, out.RequireTwoStep = "installation", installation
		return out, nil
	}
	out.InstallationRequires = installation
	if out.RequireTwoStep, err = h.twoStepPolicy(ctx, tenant); err != nil {
		return out, err
	}
	if h.kc == nil {
		return out, nil
	}
	rows, err := h.db.For(ctx).Query(ctx, securityPeopleSQL, tenant)
	if err != nil {
		return out, err
	}
	people, err := pgx.CollectRows(rows, scanSecurityPerson)
	if err != nil {
		return out, err
	}
	people = slices.DeleteFunc(people, func(p securitycheck.Person) bool { return p.Sub == "" })
	askEach(ctx, people, func(ctx context.Context, p securitycheck.Person) func() {
		lacks, err := h.lacksTwoStep(ctx, p.Sub, true)
		return func() {
			switch {
			case err != nil:
				out.Unknown++
			case lacks:
				out.WithoutTwoStep = append(out.WithoutTwoStep, signInPerson{ID: p.ID, Name: personName(p), Email: p.Email})
			}
		}
	})
	slices.SortFunc(out.WithoutTwoStep, func(a, b signInPerson) int { return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)) })
	return out, nil
}

// emptyAsNull is a database NULL for "".
func emptyAsNull(s string) any {
	if s == "" {
		return nil
	}
	return s
}
