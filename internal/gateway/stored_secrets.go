package gateway

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mavericks-engine/mavericks/internal/integration"
	"github.com/mavericks-engine/mavericks/internal/secretbox"
	"github.com/mavericks-engine/mavericks/pkg/tenantdb"
)

// storedSecrets are the columns secretbox seals.
var storedSecrets = []struct{ table, column string }{
	{"ai_assistant.llm_settings", "api_key_enc"},
	{"ai_assistant.tenant_llm_settings", "api_key_enc"},
	{"platform.license_key", "token"},
	// The webhook's signing secret (2026-12-27): sealed on saving since then.
	{"notification.settings", "webhook_secret"},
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

// Resealed is what ResealStoredSecrets did: values moved from the previous key
// to the key, and values no key opens (to be entered again).
type Resealed struct{ Moved, Unreadable int }

// ResealStoredSecrets seals again under the key every stored value only the
// previous key opens: AI and license keys (SECRETS_ENCRYPTION_KEY_PREVIOUS)
// and the passwords of integrations (INTEGRATION_CRED_KEY_PREVIOUS), in the
// control database and, with dedicated databases, in every tenant's. Without
// a previous key it does nothing; a second run moves nothing. A tenant that
// fails is reported and does not stop the others.
func ResealStoredSecrets(ctx context.Context, control *pgxpool.Pool, router *tenantdb.Router) (Resealed, error) {
	var total Resealed
	if !secretbox.HasPrevious() && !integration.HasPreviousCredKey() {
		return total, nil
	}
	errs := []error{}
	each := func(where string, db *pgxpool.Pool) {
		r, err := resealIn(ctx, db)
		total.Moved += r.Moved
		total.Unreadable += r.Unreadable
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", where, err))
		}
	}
	each("control database", control)
	if router != nil {
		errs = append(errs, router.Each(ctx, func(t tenantdb.Tenant, pool *pgxpool.Pool) error {
			each("tenant "+t.CustomerID, pool)
			return nil
		}))
	}
	return total, errors.Join(errs...)
}

// sealedCredentials are the columns integration.EncryptCredential seals, with
// the two columns its associated data binds a value to.
var sealedCredentials = []struct{ table, first, second string }{
	{"model.integration_connection", "application_id::text", "id::text"},
	{"core.tenant_credential", "customer_id::text", "kind"},
}

func resealIn(ctx context.Context, db *pgxpool.Pool) (Resealed, error) {
	var out Resealed
	type row struct{ Row, A, B, Value string }
	// write puts the new value only where the one read still is: another
	// replica may be starting too, or someone may be saving a new value.
	write := func(table, column string, r row, sealed string) error {
		tag, err := db.Exec(ctx, fmt.Sprintf(`UPDATE %[1]s SET %[2]s = $1 WHERE ctid = $2::text::tid AND %[2]s = $3`, table, column), sealed, r.Row, r.Value)
		if err == nil {
			out.Moved += int(tag.RowsAffected())
		}
		return err
	}
	exists := func(table string) (bool, error) {
		var ok bool
		err := db.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, table).Scan(&ok)
		return ok, err
	}
	if secretbox.HasPrevious() {
		for _, c := range storedSecrets {
			rows, err := db.Query(ctx, fmt.Sprintf(`SELECT ctid::text, '', '', %[2]s FROM %[1]s WHERE starts_with(%[2]s, $1)`, c.table, c.column), secretbox.Prefix)
			if err != nil {
				return out, fmt.Errorf("read %s: %w", c.table, err)
			}
			found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[row])
			if err != nil {
				return out, fmt.Errorf("read %s: %w", c.table, err)
			}
			for _, r := range found {
				sealed, changed, err := secretbox.Reseal(r.Value)
				switch {
				case errors.Is(err, secretbox.ErrNoKeyOpens):
					out.Unreadable++
				case err != nil:
					return out, fmt.Errorf("%s: %w", c.table, err)
				case changed:
					if err := write(c.table, c.column, r, sealed); err != nil {
						return out, fmt.Errorf("update %s: %w", c.table, err)
					}
				}
			}
		}
	}
	if integration.HasPreviousCredKey() {
		for _, c := range sealedCredentials {
			if ok, err := exists(c.table); err != nil || !ok {
				if err != nil {
					return out, fmt.Errorf("find %s: %w", c.table, err)
				}
				continue
			}
			rows, err := db.Query(ctx, fmt.Sprintf(`SELECT ctid::text, %[2]s, %[3]s, secret_enc FROM %[1]s WHERE secret_enc <> ''`, c.table, c.first, c.second))
			if err != nil {
				return out, fmt.Errorf("read %s: %w", c.table, err)
			}
			found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[row])
			if err != nil {
				return out, fmt.Errorf("read %s: %w", c.table, err)
			}
			for _, r := range found {
				sealed, changed, err := integration.ResealCredential(r.Value, r.A, r.B)
				switch {
				case err != nil:
					out.Unreadable++
				case changed:
					if err := write(c.table, "secret_enc", r, sealed); err != nil {
						return out, fmt.Errorf("update %s: %w", c.table, err)
					}
				}
			}
		}
	}
	return out, nil
}
