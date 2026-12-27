package main

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/mavericks-engine/mavericks/pkg/keycloak"
)

// runResetTwoStep is `/app reset-two-step <e-mail>`, for when the only
// administrator lost their phone and nobody in the console can reset it
// (./setup.sh reset-two-step, or kubectl exec deploy/gateway -- /app
// reset-two-step): the account's authenticator apps and passkeys are removed,
// and Keycloak's wait after too many wrong passwords is lifted. The password
// stays; where two-step sign-in is required, they set up a new one at their
// next sign-in. Whoever runs it holds the server, which is the proof asked.
func runResetTwoStep(ctx context.Context, c cfg, args []string, out io.Writer) int {
	if len(args) != 1 || !strings.Contains(args[0], "@") {
		_, _ = fmt.Fprintln(out, "usage: reset-two-step <e-mail address of the account>")
		return 2
	}
	if c.KeycloakAdminClientID == "" || c.KeycloakAdminClientSecret == "" {
		_, _ = fmt.Fprintln(out, "  FAIL  KEYCLOAK_ADMIN_CLIENT_ID/SECRET are not set: the gateway cannot reach Keycloak's admin API")
		return 1
	}
	kc := keycloak.New(c.KeycloakURL, c.KeycloakRealm, c.KeycloakAdminClientID, c.KeycloakAdminClientSecret, c.ConsoleURL)
	email := strings.TrimSpace(args[0])
	sub, err := kc.FindUserByEmail(ctx, email)
	if err != nil {
		_, _ = fmt.Fprintf(out, "  FAIL  looking up %s: %v\n", email, err)
		return 1
	}
	if sub == "" {
		_, _ = fmt.Fprintf(out, "  FAIL  no account has the address %s\n", email)
		return 1
	}
	removed, err := kc.RemoveSecondFactors(ctx, sub)
	if err != nil {
		_, _ = fmt.Fprintf(out, "  FAIL  removing the second step of %s: %v\n", email, err)
		return 1
	}
	if err := kc.Unlock(ctx, sub); err != nil {
		_, _ = fmt.Fprintf(out, "  FAIL  lifting the wait after wrong passwords of %s: %v\n", email, err)
		return 1
	}
	switch removed {
	case 0:
		_, _ = fmt.Fprintf(out, "  ok    %s had no authenticator app or passkey; any wait after wrong passwords is lifted\n", email)
	default:
		_, _ = fmt.Fprintf(out, "  ok    removed %d authenticator app(s) or passkey(s) of %s, and lifted any wait after wrong passwords\n", removed, email)
		_, _ = fmt.Fprintln(out, "        they sign in with their password and, where two-step sign-in is required, set up a new one")
	}
	return 0
}
