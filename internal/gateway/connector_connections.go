package gateway

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/mavericks-engine/mavericks/pkg/auditlog"
	"github.com/mavericks-engine/mavericks/pkg/keycloak"
)

// A person's chat connector connections (O043). A host (ChatGPT, Claude)
// holds a token Keycloak issued to its registered client after the person
// consented, and keeps the connection with an offline token until it is
// revoked. Before, the person could end it only in the chat app, or an
// administrator by disabling the whole account: someone who lost a device,
// or connected the wrong account, could not revoke it from the app that
// granted it. These routes list the hosts the person connected (Keycloak's
// consents for the connector clients) and end one, from the account menu's
// Connect ChatGPT or Claude. Signed in to the console only: never with an
// API token.

// connectorConnection is one chat host a person connected.
type connectorConnection struct {
	ClientID string `json:"client_id"`
	// Host is the chat app it is for, as people know it.
	Host string `json:"host"`
	// Writes: the person allowed it to change grid values and records.
	Writes      bool      `json:"writes"`
	ConnectedAt time.Time `json:"connected_at"`
	UpdatedAt   time.Time `json:"updated_at"`
	// KeptOpen: the host holds an offline token, so the connection lasts
	// until it is ended.
	KeptOpen bool `json:"kept_open"`
}

// connectorHostName names the chat app a connector client is for, as the
// connector's own details do (keycloak.DefaultConnectorHosts).
func connectorHostName(clientID string) string {
	for _, host := range keycloak.DefaultConnectorHosts {
		if host.ClientID == clientID {
			return host.Name
		}
	}
	return clientID
}

// connectionsCaller is the person a connection route acts for, or false
// when the request may not manage connections (answered).
func (h *handler) connectionsCaller(w http.ResponseWriter, r *http.Request) (string, bool) {
	if _, ok := apiTokenOf(r.Context()); ok {
		jsonErr(w, fmt.Errorf("chat connections are seen and ended by signing in to the console, not with a token"), http.StatusForbidden)
		return "", false
	}
	sub := h.subjectOf(r)
	if sub == "" {
		jsonErr(w, fmt.Errorf("unauthenticated"), http.StatusUnauthorized)
		return "", false
	}
	return sub, true
}

// listConnectorConnections serves GET /api/me/connections: the chat hosts
// the caller connected. available is false on a deployment whose gateway
// cannot ask the identity provider (no administration credentials): the
// person then ends a connection in the chat app.
func (h *handler) listConnectorConnections(w http.ResponseWriter, r *http.Request) {
	sub, ok := h.connectionsCaller(w, r)
	if !ok {
		return
	}
	out := []connectorConnection{}
	if h.kc == nil {
		jsonOK(w, map[string]any{"available": false, "connections": out})
		return
	}
	consents, err := h.kc.UserConsents(r.Context(), sub)
	if err != nil {
		jsonErr(w, fmt.Errorf("the identity provider did not answer: %w", err), http.StatusBadGateway)
		return
	}
	clients := h.mcp.clients()
	write := cmpOr(h.mcp.WriteScope, DefaultMCPWriteScope)
	for _, c := range consents {
		if !slices.Contains(clients, c.ClientID) {
			continue
		}
		out = append(out, connectorConnection{
			ClientID: c.ClientID, Host: connectorHostName(c.ClientID),
			Writes:      slices.Contains(c.GrantedClientScopes, write),
			ConnectedAt: time.UnixMilli(c.CreatedDate).UTC(), UpdatedAt: time.UnixMilli(c.LastUpdatedDate).UTC(),
			KeptOpen: c.Offline(),
		})
	}
	jsonOK(w, map[string]any{"available": true, "connections": out})
}

// endConnectorConnection serves DELETE /api/me/connections/{client}: the
// host loses the connection (consent, offline tokens and sessions revoked);
// a token it already holds lasts until it expires, minutes. Audited.
func (h *handler) endConnectorConnection(w http.ResponseWriter, r *http.Request) {
	sub, ok := h.connectionsCaller(w, r)
	if !ok {
		return
	}
	client := r.PathValue("client")
	if !slices.Contains(h.mcp.clients(), client) {
		jsonErr(w, fmt.Errorf("no such chat connection"), http.StatusNotFound)
		return
	}
	if h.kc == nil {
		jsonErr(w, fmt.Errorf("this deployment cannot end chat connections from here: disconnect in the chat app"), http.StatusServiceUnavailable)
		return
	}
	ctx := r.Context()
	if err := h.kc.RevokeConsent(ctx, sub, client); errors.Is(err, keycloak.ErrNoConsent) {
		jsonErr(w, fmt.Errorf("no such chat connection"), http.StatusNotFound)
		return
	} else if err != nil {
		jsonErr(w, fmt.Errorf("the identity provider did not end it: %w", err), http.StatusBadGateway)
		return
	}
	act, _ := h.resolveActor(ctx, r)
	f := auditlog.Fields{
		Category: auditlog.CategoryAuth, EventType: auditlog.EventConnectorDisconnected,
		ResourceType: "connector", ResourceID: client,
		Metadata: map[string]string{"host": connectorHostName(client)},
	}
	if act != nil {
		f.ActorUserID, f.ActorRole = act.UserID, strings.Join(act.Roles, ",")
	}
	auditlog.Log(ctx, h.db.For(ctx), h.log, f)
	jsonOK(w, map[string]any{"disconnected": true})
}
