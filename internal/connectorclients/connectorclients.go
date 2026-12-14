// Package connectorclients registers the chat connector's OAuth clients in a
// deployment's Keycloak realm (docs/CHAT_CONNECTOR.md): the models:read and
// grids:write scopes, and one confidential client per chat host (ChatGPT,
// Claude) with exactly that host's callback URLs. It is idempotent; run it
// again after changing the connector's URL.
//
// It signs in as a master-realm administrator, because it changes the
// realm's configuration, which the gateway's own service account cannot.
// cmd/connector-clients runs it from source; the gateway image runs it as
// `connector-clients`, so a self-hosted stack needs no Go toolchain
// (deploy/compose/setup.sh connector).
package connectorclients

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/mavericks-engine/mavericks/pkg/keycloak"
)

// Main runs the command with args (without the program name) and returns
// its exit code. With -secrets-env it prints one line only,
// MCP_CLIENT_SECRETS=<client>=<secret>,… — every client's secret, for the
// gateway's setting of that name.
func Main(args []string, stdout, stderr io.Writer) int {
	// say writes a line of the report; a report the terminal cannot take
	// changes nothing in Keycloak, so its write errors are not the result.
	say := func(w io.Writer, format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }
	fs := flag.NewFlagSet("connector-clients", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		kcURL       = fs.String("keycloak", os.Getenv("KEYCLOAK_URL"), "Keycloak origin")
		realm       = fs.String("realm", envOr("KEYCLOAK_REALM", "mavericks"), "realm")
		adminUser   = fs.String("admin-user", os.Getenv("KEYCLOAK_ADMIN"), "master-realm administrator")
		resource    = fs.String("resource", os.Getenv("MCP_RESOURCE_URL"), "the connector's URL, e.g. https://app.example.com/mcp (the gateway's MCP_RESOURCE_URL)")
		showSecrets = fs.Bool("show-secrets", false, "print the secrets of clients that already existed")
		secretsEnv  = fs.Bool("secrets-env", false, "print only MCP_CLIENT_SECRETS=<client>=<secret>,… for the gateway")
	)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	password := os.Getenv("KEYCLOAK_ADMIN_PASSWORD")
	if *kcURL == "" || *adminUser == "" || password == "" || *resource == "" {
		say(stderr, "need -keycloak, -admin-user (KEYCLOAK_ADMIN), KEYCLOAK_ADMIN_PASSWORD and -resource (MCP_RESOURCE_URL)\n")
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	clients, err := keycloak.NewAdmin(*kcURL, *realm, *adminUser, password).
		EnsureConnectorClients(ctx, keycloak.ConnectorSetup{ResourceURL: strings.TrimSuffix(*resource, "/")})
	if err != nil {
		say(stderr, "connector clients: %v\n", err)
		return 1
	}
	if *secretsEnv {
		pairs := make([]string, 0, len(clients))
		for _, c := range clients {
			if c.Secret == "" {
				say(stderr, "connector clients: Keycloak returned no secret for %s\n", c.ClientID)
				return 1
			}
			pairs = append(pairs, c.ClientID+"="+c.Secret)
		}
		// The line is the result here: a write that fails is a failure.
		if _, err := fmt.Fprintf(stdout, "MCP_CLIENT_SECRETS=%s\n", strings.Join(pairs, ",")); err != nil {
			say(stderr, "connector clients: %v\n", err)
			return 1
		}
		return 0
	}
	say(stdout, "Scope %s issues tokens for %s.\n\n", keycloak.ConnectorScope, *resource)
	for _, c := range clients {
		state := "updated"
		if c.Created {
			state = "created"
		}
		say(stdout, "%s — client %q (%s)\n  callbacks: %s\n", c.Name, c.ClientID, state, strings.Join(c.RedirectURIs, ", "))
		if c.Created || *showSecrets {
			say(stdout, "  secret:    %s\n", c.Secret)
		}
		say(stdout, "\n")
	}
	say(stdout, "In each host, add the connector URL %s and enter its client id and secret.\n", *resource)
	return 0
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
