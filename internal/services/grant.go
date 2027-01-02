package services

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
)

// Grant names what one run of a job may do, and as whom: the tenant whose
// database holds the job, the job, its model and revision, the person it runs
// for, the actions allowed, and the worker holding it. The gateway signs it
// when a worker claims the job and checks it on every request of the run;
// the worker cannot change it. It expires with the lease and is renewed with
// it, so a worker that lost the job holds nothing that still opens it.
//
// What the person may see is not in it: every read of the run is made as the
// person, through the gateway's own routes, under their access rules as they
// are at that moment. A right withdrawn during a run stops the next read.
type Grant struct {
	Version    int      `json:"v"`
	CustomerID string   `json:"c,omitempty"` // "" with one shared database
	JobID      string   `json:"j"`
	Service    string   `json:"s"`
	AppID      string   `json:"a"`
	ModelID    string   `json:"m"`
	RevisionID string   `json:"r,omitempty"` // "" the model's active revision
	UserID     string   `json:"u"`
	Actions    []string `json:"x"`
	WorkerID   string   `json:"w"`
	Expires    int64    `json:"e"` // unix seconds
}

// Allows reports whether the grant allows action.
func (g Grant) Allows(action string) bool { return slices.Contains(g.Actions, action) }

// Signer signs and checks grants with a key only gateways hold.
type Signer struct{ key []byte }

// NewSigner derives the grant key from the secret every gateway holds
// (SECRETS_ENCRYPTION_KEY) under a label of its own, so no secret is
// provisioned for it and the key opens nothing else. nil without a secret.
func NewSigner(sharedSecret string) *Signer {
	if sharedSecret == "" {
		return nil
	}
	m := hmac.New(sha256.New, []byte(sharedSecret))
	m.Write([]byte("mavericks service run grant v1"))
	return &Signer{key: m.Sum(nil)}
}

// Sign returns g, valid for ttl from now, as a token.
func (s *Signer) Sign(g Grant, ttl time.Duration, now time.Time) (string, error) {
	g.Version = 1
	g.Expires = now.Add(ttl).Unix()
	body, err := json.Marshal(g)
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(body)
	return payload + "." + base64.RawURLEncoding.EncodeToString(s.mac(payload)), nil
}

func (s *Signer) mac(payload string) []byte {
	m := hmac.New(sha256.New, s.key)
	m.Write([]byte(payload))
	return m.Sum(nil)
}

// Grant refusals.
var (
	ErrGrantInvalid = errors.New("the run grant is not valid")
	ErrGrantExpired = errors.New("the run grant has expired: renew the lease")
)

// Verify checks token's signature and expiry and returns its grant.
func (s *Signer) Verify(token string, now time.Time) (Grant, error) {
	payload, sig, ok := strings.Cut(token, ".")
	if !ok || payload == "" {
		return Grant{}, ErrGrantInvalid
	}
	got, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || !hmac.Equal(got, s.mac(payload)) {
		return Grant{}, ErrGrantInvalid
	}
	body, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return Grant{}, ErrGrantInvalid
	}
	var g Grant
	if err := json.Unmarshal(body, &g); err != nil || g.Version != 1 || g.JobID == "" || g.WorkerID == "" {
		return Grant{}, ErrGrantInvalid
	}
	if now.Unix() >= g.Expires {
		return Grant{}, ErrGrantExpired
	}
	return g, nil
}
