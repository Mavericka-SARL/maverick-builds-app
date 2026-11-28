package gateway

// Temporary passwords: how a deployment with no SMTP relay lets people in.
//
// Everywhere else a new account gets an invitation e-mail whose link lets its
// owner choose their password, so the credential never passes through anyone
// (keycloak.SendInvite). Without a relay that mail cannot be sent, and a
// self-hosted deployment could add nobody at all. With TEMPORARY_PASSWORDS the
// gateway sets a random password on the account instead, returns it once to
// the administrator who made the account, and Keycloak makes the person choose
// their own at their first sign-in.
//
// A platform admin may ask for one on any deployment, the Playground too
// (temporary_password on POST /api/admin/users): the operator, who could set
// any password in the sign-in service's administration anyway, sets up an
// account for someone who cannot receive e-mail — a demo account. That one is
// kept, not replaced at the first sign-in (owner 2026-11-28: "must be used
// multiple times"; keycloak.SetAdminPassword), and since its owner has no
// e-mail to reset it with, the platform admin may set a new one while it is
// still the account's password (keycloak.HoldsAdminPassword). Otherwise the
// same rules hold: only an account just created or one with no sign-in of its
// own gets one.
//
// What that gives up, and why it is a deployment's opt-in and never the
// Playground's or a deployment with public sign-up (Deps.TemporaryPasswords):
// whoever hands the password over can sign in first, and the address is never
// proven. Such an account, added later to another tenant, is reachable by
// whoever knew its first password there. And an invitation's answer no longer
// looks the same for an address that already has an account — that one gets
// no password.

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strconv"
	"strings"

	"github.com/mavericks-engine/mavericks/pkg/auditlog"
)

// temporaryPasswordAlphabet leaves out characters read alike (0 O o, 1 l I),
// since the password is read out or retyped.
const temporaryPasswordAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnpqrstuvwxyz23456789"

// newTemporaryPassword is four groups of four random characters joined by
// hyphens (about 92 bits), with an upper-case letter, a lower-case letter
// and a digit in it, so a realm password policy asking for those, a special
// character or up to 19 characters accepts it.
func newTemporaryPassword() (string, error) {
	n := big.NewInt(int64(len(temporaryPasswordAlphabet)))
	for {
		var b strings.Builder
		for i := range 16 {
			if i > 0 && i%4 == 0 {
				b.WriteByte('-')
			}
			k, err := rand.Int(rand.Reader, n)
			if err != nil {
				return "", fmt.Errorf("generate temporary password: %w", err)
			}
			b.WriteByte(temporaryPasswordAlphabet[k.Int64()])
		}
		pw := b.String()
		if strings.ContainsAny(pw, "ABCDEFGHJKLMNPQRSTUVWXYZ") &&
			strings.ContainsAny(pw, "abcdefghijkmnpqrstuvwxyz") &&
			strings.ContainsAny(pw, "23456789") {
			return pw, nil
		}
	}
}

// temporaryPasswordFor sets a generated password on the identity-provider
// account sub (user userID) and returns it, or returns "" when the account
// already signs in its own way. An account this request created is new; one
// it adopted gets a password only while nobody has signed in to it with one
// of their own (keycloak.AwaitsFirstSignIn). lasting: see setGeneratedPassword.
func (h *handler) temporaryPasswordFor(ctx context.Context, userID, sub string, created, lasting bool) (string, error) {
	if !created {
		ok, err := h.mayGetPassword(ctx, sub, false)
		if err != nil || !ok {
			return "", err
		}
	}
	return h.setGeneratedPassword(ctx, userID, sub, lasting)
}

// mayGetPassword reports whether whoever hands a password over may set one
// on the account sub: while nobody has signed in to it with one of their own,
// or — adminSet — while it still holds the one a platform admin set.
func (h *handler) mayGetPassword(ctx context.Context, sub string, adminSet bool) (bool, error) {
	ok, err := h.kc.AwaitsFirstSignIn(ctx, sub)
	if err != nil || ok || !adminSet {
		return ok, err
	}
	return h.kc.HoldsAdminPassword(ctx, sub)
}

// setGeneratedPassword sets a new generated password and returns it. A
// lasting one — a platform admin's, on a deployment that sends invitations —
// is kept by its owner (keycloak.SetAdminPassword); any other must be
// replaced at the next sign-in (keycloak.SetTemporaryPassword). The user
// list's hint follows (password_set_by_admin_at): a failure to write it is
// only logged, since the password is already set and Keycloak decides.
func (h *handler) setGeneratedPassword(ctx context.Context, userID, sub string, lasting bool) (string, error) {
	pw, err := newTemporaryPassword()
	if err != nil {
		return "", err
	}
	if lasting {
		err = h.kc.SetAdminPassword(ctx, sub, pw)
	} else {
		err = h.kc.SetTemporaryPassword(ctx, sub, pw)
	}
	if err != nil {
		return "", err
	}
	h.noteAdminSetPassword(ctx, userID, lasting)
	return pw, nil
}

// noteAdminSetPassword records whether the account's password is one a
// platform admin set (password_set_by_admin_at), for the user list.
func (h *handler) noteAdminSetPassword(ctx context.Context, userID string, set bool) {
	if _, err := h.db.Exec(ctx, `UPDATE identity.user SET password_set_by_admin_at = CASE WHEN $2::boolean THEN now() END
		WHERE id = $1::uuid`, userID, set); err != nil {
		h.log.Warn().Err(err).Str("user_id", userID).Msg("password_set_by_admin_at not updated")
	}
}

// errTemporaryPasswordPlatformOnly refuses temporary_password to anyone but a
// platform admin on a deployment that sends invitations: a tenant admin there
// would hold a password to an address nobody proved, and could sign in as it.
var errTemporaryPasswordPlatformOnly = errors.New("forbidden: on this deployment only a platform admin gives a " +
	"temporary password; everyone else invites by e-mail")

// errOwnPassword refuses a new temporary password for an account that signs
// in its own way: whoever set it could sign in as the owner.
var errOwnPassword = errors.New("this person already signs in with a password of their own (or through another " +
	"identity provider), so no temporary password is given: on this deployment, which sends no e-mail, " +
	"the operator resets a forgotten password in the sign-in service's administration")

// errOwnPasswordKept is errOwnPassword where invitations are sent: the
// person chose their own password since, and resets it by e-mail.
var errOwnPasswordKept = errors.New("this person now signs in with a password of their own (or through another " +
	"identity provider), so no new one is set: they reset a forgotten password with \"Forgot password?\" on " +
	"the sign-in page")

// adminTemporaryPassword serves POST /api/admin/users/{id}/temporary-password:
// a new temporary password for an account that has not signed in yet — one
// whose first was lost before it was used. Whoever may re-invite the account
// elsewhere may (accountPermissions.Reinvite); the list offers it as
// temporary_password (withUserPermissions). On a deployment that sends
// invitations, a platform admin only, and the password is kept (lasting):
// given also to an account still holding the one a platform admin set, since
// its owner has no e-mail to reset it with.
func (h *handler) adminTemporaryPassword(ctx context.Context, w http.ResponseWriter, act *actor, tiers adminTiers, userID string) {
	if h.kc == nil || !h.tempPasswords && !tiers.platform {
		jsonErr(w, errors.New("this deployment gives new accounts an invitation e-mail, not a temporary password"), http.StatusConflict)
		return
	}
	if !h.accountActionAllowed(ctx, w, act, tiers, userID, "give a temporary password to",
		func(p accountPermissions) bool { return p.Reinvite }) {
		return
	}
	var sub, email string
	if err := h.db.QueryRow(ctx, `SELECT keycloak_sub, email FROM identity.user WHERE id = $1::uuid`, userID).Scan(&sub, &email); err != nil {
		jsonErr(w, fmt.Errorf("user not found"), http.StatusNotFound)
		return
	}
	if strings.HasPrefix(sub, "admin-created-") {
		jsonErr(w, fmt.Errorf("this user has no identity provider account (created before provisioning existed); "+
			"delete and re-create them to give them a temporary password"), http.StatusConflict)
		return
	}
	lasting := !h.tempPasswords
	ok, err := h.mayGetPassword(ctx, sub, lasting)
	if err != nil {
		jsonErr(w, err, http.StatusBadGateway)
		return
	}
	if !ok {
		if lasting {
			// The owner chose their own since: the list stops offering one.
			h.noteAdminSetPassword(ctx, userID, false)
			jsonErr(w, errOwnPasswordKept, http.StatusConflict)
			return
		}
		jsonErr(w, errOwnPassword, http.StatusConflict)
		return
	}
	pw, err := h.setGeneratedPassword(ctx, userID, sub, lasting)
	if err != nil {
		jsonErr(w, err, http.StatusBadGateway)
		return
	}
	auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
		Category: auditlog.CategoryAdmin, EventType: auditlog.EventUserUpdated,
		ActorUserID: act.UserID, ActorRole: strings.Join(act.Roles, ","),
		ResourceType: "identity_user", ResourceID: userID,
		Metadata: map[string]string{"action": "temporary_password_issued", "email": email, "kept": strconv.FormatBool(lasting)},
	})
	jsonOK(w, map[string]string{"status": "ok", "email": email, "temporary_password": pw})
}
