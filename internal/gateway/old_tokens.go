package gateway

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mavericks-engine/mavericks/internal/tokenhash"
	"github.com/mavericks-engine/mavericks/pkg/tenantdb"
)

// tokenTables hold the bearer tokens tokenhash hashes.
var tokenTables = []string{"platform.api_token", "identity.scim_token"}

// RevokeOldTokens revokes every live token still stored the way tokens were
// before they were hashed under a key: such a row never opens anything, and
// revoked it leaves its owner's list, so that they make a new one. In the
// control database and, with dedicated databases, in every tenant's. It
// returns how many it revoked; a second run finds none. Without a key (dev
// mode, where every hash is unkeyed) it does nothing.
func RevokeOldTokens(ctx context.Context, control *pgxpool.Pool, router *tenantdb.Router) (int, error) {
	if !tokenhash.Configured() {
		return 0, nil
	}
	total, err := revokeOldTokensIn(ctx, control)
	if err != nil {
		err = fmt.Errorf("control database: %w", err)
	}
	if router == nil {
		return total, err
	}
	errs := []error{err}
	errs = append(errs, router.Each(ctx, func(t tenantdb.Tenant, pool *pgxpool.Pool) error {
		n, err := revokeOldTokensIn(ctx, pool)
		total += n
		if err != nil {
			errs = append(errs, fmt.Errorf("tenant %s: %w", t.CustomerID, err))
		}
		return nil
	}))
	return total, errors.Join(errs...)
}

func revokeOldTokensIn(ctx context.Context, db *pgxpool.Pool) (int, error) {
	revoked := 0
	for _, table := range tokenTables {
		var exists bool
		if err := db.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, table).Scan(&exists); err != nil {
			return revoked, fmt.Errorf("find %s: %w", table, err)
		}
		if !exists {
			continue
		}
		tag, err := db.Exec(ctx, fmt.Sprintf(
			`UPDATE %s SET revoked_at = now() WHERE revoked_at IS NULL AND NOT starts_with(token_hash, $1)`, table), tokenhash.Prefix)
		if err != nil {
			return revoked, fmt.Errorf("revoke in %s: %w", table, err)
		}
		revoked += int(tag.RowsAffected())
	}
	return revoked, nil
}
