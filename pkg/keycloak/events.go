package keycloak

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// SignInEventTypes are the realm's events that make a person's sign-in
// record: signing in and out, the failures, and changes to how they sign in.
// The realm records them (deploy/compose/keycloak/mavericks-realm.json and
// scripts/keycloak-realm-hardening.sh); UPDATE_CREDENTIAL and
// REMOVE_CREDENTIAL are what Keycloak 26 writes besides the TOTP ones.
var SignInEventTypes = []string{
	"LOGIN", "LOGIN_ERROR", "LOGOUT",
	"SEND_RESET_PASSWORD", "RESET_PASSWORD", "RESET_PASSWORD_ERROR",
	"UPDATE_PASSWORD", "UPDATE_PASSWORD_ERROR",
	"UPDATE_TOTP", "REMOVE_TOTP", "UPDATE_CREDENTIAL", "REMOVE_CREDENTIAL",
}

// Event is one of the realm's events. UserID is empty for a failed sign-in
// to an account that does not exist; Details["username"] is what was typed.
type Event struct {
	ID        string            `json:"id"`
	Time      int64             `json:"time"` // milliseconds since 1970
	Type      string            `json:"type"`
	ClientID  string            `json:"clientId"`
	UserID    string            `json:"userId"`
	IPAddress string            `json:"ipAddress"`
	Error     string            `json:"error"`
	Details   map[string]string `json:"details"`
}

// At is when the event happened.
func (e Event) At() time.Time { return time.UnixMilli(e.Time).UTC() }

// Events returns up to limit of the realm's events of the given types from
// from on (inclusive), oldest first, after skipping skip of them. It needs
// the view-events role on realm-management.
func (c *Client) Events(ctx context.Context, from time.Time, types []string, skip, limit int) ([]Event, error) {
	q := url.Values{}
	for _, t := range types {
		q.Add("type", t)
	}
	q.Set("dateFrom", strconv.FormatInt(from.UnixMilli(), 10))
	q.Set("direction", "asc")
	q.Set("first", strconv.Itoa(skip))
	q.Set("max", strconv.Itoa(limit))
	var out []Event
	if _, err := c.do(ctx, http.MethodGet, "/events?"+q.Encode(), nil, &out); err != nil {
		return nil, fmt.Errorf("read the realm's sign-in events: %w", err)
	}
	return out, nil
}

// NewestEvent is the time of the realm's newest event of types; ok is false
// when it holds none. The Security check compares it with the newest copied.
func (c *Client) NewestEvent(ctx context.Context, types []string) (at time.Time, ok bool, err error) {
	q := url.Values{}
	for _, t := range types {
		q.Add("type", t)
	}
	q.Set("direction", "desc")
	q.Set("first", "0")
	q.Set("max", "1")
	var out []Event
	if _, err := c.do(ctx, http.MethodGet, "/events?"+q.Encode(), nil, &out); err != nil {
		return time.Time{}, false, fmt.Errorf("read the realm's newest sign-in event: %w", err)
	}
	if len(out) == 0 {
		return time.Time{}, false, nil
	}
	return out[0].At(), true, nil
}
