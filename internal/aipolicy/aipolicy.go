// Package aipolicy is a tenant's AI switch: AI on, off, or only through
// chosen providers (ai_assistant.tenant_ai_policy, docs/AI_KEYS.md). Every AI
// path asks it before tenant data can reach a provider.
package aipolicy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Mode is what the tenant's administrators chose.
type Mode string

const (
	On   Mode = "on"   // every provider: what a tenant has until it chooses
	Off  Mode = "off"  // none
	Only Mode = "only" // the providers named
)

// Providers are the AI providers a tenant can allow, by the names the
// console and the keys use.
var Providers = []string{"openai", "anthropic", "google", "mistral", "deepseek"}

var names = map[string]string{"openai": "OpenAI", "anthropic": "Anthropic", "google": "Google", "mistral": "Mistral", "deepseek": "DeepSeek"}

// Name is a provider's name for a person.
func Name(provider string) string {
	if n, ok := names[provider]; ok {
		return n
	}
	return provider
}

// ErrRefused is wrapped by every refusal, so callers can answer 403.
var ErrRefused = errors.New("refused by the tenant's AI switch")

// Policy is a tenant's switch.
type Policy struct {
	Mode      Mode       `json:"mode"`
	Providers []string   `json:"providers"`
	UpdatedBy string     `json:"updated_by,omitempty"`
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
}

// Allows says whether data may go to provider.
func (p Policy) Allows(provider string) bool {
	switch p.Mode {
	case Off:
		return false
	case Only:
		return slices.Contains(p.Providers, provider)
	case On:
		return true
	}
	return true // no other mode can be stored
}

// Refusal is nil when the policy allows provider, and otherwise what to tell
// the person, wrapping ErrRefused.
func (p Policy) Refusal(provider string) error {
	if p.Allows(provider) {
		return nil
	}
	if p.Mode == Off {
		return fmt.Errorf("%w: AI is turned off for this workspace by its administrators", ErrRefused)
	}
	allowed := make([]string, len(p.Providers))
	for i, x := range p.Providers {
		allowed[i] = Name(x)
	}
	who := "this provider"
	if provider != "" {
		who = Name(provider)
	}
	return fmt.Errorf("%w: this workspace's administrators allow AI only through %s, not %s", ErrRefused, strings.Join(allowed, " and "), who)
}

// Check makes p one that can be stored: a known mode, and with Only at least
// one known provider, each once, in the catalogue's order.
func (p Policy) Check() (Policy, error) {
	switch p.Mode {
	case On, Off:
		p.Providers = nil
	case Only:
		var keep []string
		for _, x := range Providers {
			if slices.Contains(p.Providers, x) {
				keep = append(keep, x)
			}
		}
		for _, x := range p.Providers {
			if !slices.Contains(Providers, x) {
				return p, fmt.Errorf("unknown provider %q: use %s", x, strings.Join(Providers, ", "))
			}
		}
		if len(keep) == 0 {
			return p, errors.New("name at least one provider, or turn AI off")
		}
		p.Providers = keep
	default:
		return p, fmt.Errorf("mode must be on, off or only, not %q", p.Mode)
	}
	return p, nil
}

// DB is what the store needs of a pool.
type DB interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// Get is the tenant's policy: On when it never chose.
func Get(ctx context.Context, db DB, customerID string) (Policy, error) {
	p := Policy{Mode: On}
	var by *string
	var at time.Time
	err := db.QueryRow(ctx, `SELECT mode, providers, updated_by::text, updated_at FROM ai_assistant.tenant_ai_policy WHERE customer_id = $1::uuid`, customerID).
		Scan(&p.Mode, &p.Providers, &by, &at)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Policy{Mode: On}, nil
	case err != nil:
		return p, fmt.Errorf("read the AI switch: %w", err)
	}
	if by != nil {
		p.UpdatedBy = *by
	}
	p.UpdatedAt = &at
	if p.Mode != Only {
		p.Providers = nil
	}
	return p, nil
}

// Set stores the tenant's policy, already Checked, as set by the account by.
func Set(ctx context.Context, db DB, customerID string, p Policy, by string) error {
	providers := p.Providers
	if providers == nil {
		providers = []string{}
	}
	_, err := db.Exec(ctx, `
		INSERT INTO ai_assistant.tenant_ai_policy (customer_id, mode, providers, updated_by, updated_at)
		VALUES ($1::uuid, $2, $3, NULLIF($4, '')::uuid, now())
		ON CONFLICT (customer_id) DO UPDATE SET mode = EXCLUDED.mode, providers = EXCLUDED.providers,
		    updated_by = EXCLUDED.updated_by, updated_at = EXCLUDED.updated_at`,
		customerID, string(p.Mode), providers, by)
	if err != nil {
		return fmt.Errorf("store the AI switch: %w", err)
	}
	return nil
}
