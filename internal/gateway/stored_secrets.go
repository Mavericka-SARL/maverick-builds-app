package gateway

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mavericks-engine/mavericks/internal/secretbox"
	"github.com/mavericks-engine/mavericks/pkg/tenantdb"
)

// storedSecrets are the columns secretbox seals.
var storedSecrets = []struct{ table, column string }{
	{"ai_assistant.llm_settings", "api_key_enc"},
	{"ai_assistant.tenant_llm_settings", "api_key_enc"},
	{"platform.license_key", "token"},
}

// EncryptStoredSecrets seals every secret written before the deployment had
// an encryption key, in the control database and, with dedicated databases,
// in every tenant's. It returns how many it sealed; a second run finds none.
// A tenant that fails is reported and does not stop the others. Without a key
// (dev mode) it does nothing.
func EncryptStoredSecrets(ctx context.Context, control *pgxpool.Pool, router *tenantdb.Router) (int, error) {
	if !secretbox.Configured() {
		return 0, nil
	}
	total, err := encryptSecretsIn(ctx, control)
	if err != nil {
		err = fmt.Errorf("control database: %w", err)
	}
	if router == nil {
		return total, err
	}
	errs := []error{err}
	errs = append(errs, router.Each(ctx, func(t tenantdb.Tenant, pool *pgxpool.Pool) error {
		n, err := encryptSecretsIn(ctx, pool)
		total += n
		if err != nil {
			errs = append(errs, fmt.Errorf("tenant %s: %w", t.CustomerID, err))
		}
		return nil
	}))
	return total, errors.Join(errs...)
}

func encryptSecretsIn(ctx context.Context, db *pgxpool.Pool) (int, error) {
	type secret struct{ Row, Plain string }
	sealed := 0
	for _, c := range storedSecrets {
		rows, err := db.Query(ctx, fmt.Sprintf(
			`SELECT ctid::text, %[2]s FROM %[1]s WHERE %[2]s <> '' AND NOT starts_with(%[2]s, $1)`, c.table, c.column), secretbox.Prefix)
		if err != nil {
			return sealed, fmt.Errorf("read %s: %w", c.table, err)
		}
		found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[secret])
		if err != nil {
			return sealed, fmt.Errorf("read %s: %w", c.table, err)
		}
		for _, s := range found {
			enc, err := secretbox.Encrypt(s.Plain)
			if err != nil {
				return sealed, fmt.Errorf("%s: %w", c.table, err)
			}
			// Only the value that was read: another replica may be starting
			// too, or the person may be saving a new key.
			tag, err := db.Exec(ctx, fmt.Sprintf(
				`UPDATE %[1]s SET %[2]s = $1 WHERE ctid = $2::text::tid AND %[2]s = $3`, c.table, c.column), enc, s.Row, s.Plain)
			if err != nil {
				return sealed, fmt.Errorf("update %s: %w", c.table, err)
			}
			sealed += int(tag.RowsAffected())
		}
	}
	return sealed, nil
}
