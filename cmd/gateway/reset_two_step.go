package main

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mavericks-engine/mavericks/internal/gateway"
	"github.com/mavericks-engine/mavericks/pkg/db"
	"github.com/mavericks-engine/mavericks/pkg/keycloak"
)

// runResetTwoStep is `/app reset-two-step <e-mail>`, for when the only
// administrator lost their phone and nobody in the console can reset it
// (./setup.sh reset-two-step, or kubectl -n mavericks exec deploy/gateway --
// /app reset-two-step): the account's authenticator apps and passkeys are removed,
// it is signed out everywhere, and Keycloak's wait after too many wrong
// passwords is lifted. The password stays; where two-step sign-in is
// required, they set up a new one at their next sign-in. Whoever runs it
// holds the server, which is the proof asked.
//
// It is recorded, a reset that stops part of the way too (2026-12-28): the
// gateway's watch writes it to the audit log of each workspace the person
// belongs to, and tells the person, those workspaces' administrators and the
// platform administrators (internal/gateway/two_step_server_reset.go).
func runResetTwoStep(ctx context.Context, c cfg, args []string, out io.Writer) int {
	if len(args) != 1 || !strings.Contains(args[0], "@") {
		_, _ = fmt.Fprintln(out, "usage: reset-two-step <e-mail address of the account>")
		return 2
	}
	if c.KeycloakAdminClientID == "" || c.KeycloakAdminClientSecret == "" {
		_, _ = fmt.Fprintln(out, "  FAIL  KEYCLOAK_ADMIN_CLIENT_ID/SECRET are not set: the gateway cannot reach Keycloak's admin API")
		return 1
	}
	// The database first: a reset nobody can see afterwards is not made.
	pool, err := db.Connect(ctx, c.DatabaseURL)
	if err != nil {
		_, _ = fmt.Fprintf(out, "  FAIL  the database could not be reached, where the reset is recorded: %v\n", err)
		return 1
	}
	defer pool.Close()
	kc := keycloak.New(c.KeycloakURL, c.KeycloakRealm, c.KeycloakAdminClientID, c.KeycloakAdminClientSecret, c.ConsoleURL)
	return resetTwoStep(ctx, pool, kc, strings.TrimSpace(args[0]), out)
}

// resetTwoStep does the reset of runResetTwoStep with its database and
// Keycloak.
func resetTwoStep(ctx context.Context, pool *pgxpool.Pool, kc *keycloak.Client, email string, out io.Writer) int {
	sub, err := kc.FindUserByEmail(ctx, email)
	if err != nil {
		_, _ = fmt.Fprintf(out, "  FAIL  looking up %s: %v\n", email, err)
		return 1
	}
	if sub == "" {
		_, _ = fmt.Fprintf(out, "  FAIL  no account has the address %s\n", email)
		return 1
	}
	removed, removeErr := kc.RemoveSecondFactors(ctx, sub)
	if removeErr != nil && removed == 0 {
		_, _ = fmt.Fprintf(out, "  FAIL  removing the second step of %s: %v\n", email, removeErr)
		return 1
	}
	if err := gateway.RecordServerTwoStepReset(ctx, pool, sub, email, removed, removeErr); err != nil {
		_, _ = fmt.Fprintf(out, "  FAIL  %v: %d authenticator app(s) or passkey(s) of %s were removed, and nobody is told; run it again\n", err, removed, email)
		return 1
	}
	if removeErr != nil {
		_, _ = fmt.Fprintf(out, "  FAIL  removed %d authenticator app(s) or passkey(s) of %s, then: %v; run it again for the rest\n", removed, email, removeErr)
		return 1
	}
	if err := kc.SignOut(ctx, sub); err != nil {
		_, _ = fmt.Fprintf(out, "  FAIL  signing %s out everywhere: %v\n", email, err)
		return 1
	}
	if err := kc.Unlock(ctx, sub); err != nil {
		_, _ = fmt.Fprintf(out, "  FAIL  lifting the wait after wrong passwords of %s: %v\n", email, err)
		return 1
	}
	switch removed {
	case 0:
		_, _ = fmt.Fprintf(out, "  ok    %s had no authenticator app or passkey; they are signed out everywhere, and any wait after wrong passwords is lifted\n", email)
	default:
		_, _ = fmt.Fprintf(out, "  ok    removed %d authenticator app(s) or passkey(s) of %s, signed them out everywhere, and lifted any wait after wrong passwords\n", removed, email)
		_, _ = fmt.Fprintln(out, "        they sign in with their password and, where two-step sign-in is required, set up a new one")
	}
	_, _ = fmt.Fprintln(out, "        recorded: within a minute it is in the audit log, and the person and the administrators are told")
	return 0
}
