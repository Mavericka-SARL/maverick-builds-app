// Command connector-clients registers the chat connector's OAuth clients in
// a deployment's Keycloak realm (internal/connectorclients):
//
//	KEYCLOAK_ADMIN=… KEYCLOAK_ADMIN_PASSWORD=… go run ./cmd/connector-clients \
//	  -keycloak https://auth.example.com -resource https://app.example.com/mcp
//
// It prints each client's id and secret for the host's connector settings.
// A secret is printed when its client is created, or with -show-secrets;
// -secrets-env prints the gateway's MCP_CLIENT_SECRETS line instead. The
// gateway image runs the same command as `connector-clients`.
package main

import (
	"os"

	"github.com/mavericks-engine/mavericks/internal/connectorclients"
)

func main() {
	os.Exit(connectorclients.Main(os.Args[1:], os.Stdout, os.Stderr))
}
