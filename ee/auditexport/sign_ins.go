package auditexport

import (
	"context"
	"encoding/base64"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mavericks-engine/mavericks/internal/csvsafe"
)

// Sign-in records in the export (source=sign_ins, 2026-12-27): the realm's
// sign-in events the gateway copies into platform.sign_in_event, as rows of
// the same shape as audit events, so a collector reads both alike: category
// "sign_in", event_type "sign_in." and Keycloak's type in lower case, the
// person as the actor, and the address, the application and the reason for a
// failure in metadata. They have a cursor of their own.

// Person is who a sign-in record's account belongs to.
type Person struct{ ID, Name, Email string }

// SignInQuery selects sign-in records. Subs nil is every account's (a
// platform administrator's export); otherwise the tenant's people's only,
// named in People.
type SignInQuery struct {
	Subs   []string
	People map[string]Person
	Since  *time.Time
	Until  *time.Time
	After  string
	Limit  int
	Tenant string
}

// EncodeSignInCursor names the position after a sign-in record.
func EncodeSignInCursor(t time.Time, id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(t.UTC().Format(time.RFC3339Nano) + "|" + id))
}

// DecodeSignInCursor inverts EncodeSignInCursor. Keycloak's event ids are
// not always UUIDs (older events had none, and the copy made one up).
func DecodeSignInCursor(c string) (time.Time, string, error) {
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(c))
	if err != nil {
		return time.Time{}, "", fmt.Errorf("invalid cursor")
	}
	ts, id, ok := strings.Cut(string(raw), "|")
	t, perr := time.Parse(time.RFC3339Nano, ts)
	if !ok || perr != nil || id == "" {
		return time.Time{}, "", fmt.Errorf("invalid cursor")
	}
	return t, id, nil
}

// StreamSignIns writes the selected sign-in records, oldest first, as
// Stream writes audit events: one page with a cursor when the page is full,
// or with Limit 0 every record (a person's download).
func StreamSignIns(ctx context.Context, control *pgxpool.Pool, q SignInQuery, format Format, w io.Writer) (Result, error) {
	all := q.Limit <= 0
	if all || q.Limit > MaxLimit {
		q.Limit = MaxLimit
	}
	var cw *csv.Writer
	var enc *json.Encoder
	switch format {
	case FormatCSV:
		cw = csv.NewWriter(w)
		if err := cw.Write(csvHeader); err != nil {
			return Result{}, err
		}
	case FormatJSONL:
		enc = json.NewEncoder(w)
	default:
		return Result{}, fmt.Errorf("format must be csv or jsonl")
	}
	total := Result{}
	for {
		var afterAt *time.Time
		afterID := ""
		if q.After != "" {
			t, id, err := DecodeSignInCursor(q.After)
			if err != nil {
				return total, err
			}
			afterAt, afterID = &t, id
		}
		var subs any
		if q.Subs != nil {
			subs = q.Subs
		}
		rows, err := control.Query(ctx, `
			SELECT id, at, type, COALESCE(user_sub, ''), username, client_id, ip_address, error
			FROM platform.sign_in_event
			WHERE ($1::text[] IS NULL OR user_sub = ANY($1::text[]))
			  AND ($2::timestamptz IS NULL OR at >= $2) AND ($3::timestamptz IS NULL OR at < $3)
			  AND ($4::timestamptz IS NULL OR (at, id) > ($4, $5))
			ORDER BY at, id LIMIT $6`, subs, q.Since, q.Until, afterAt, afterID, q.Limit+1)
		if err != nil {
			return total, err
		}
		n, last := 0, Event{}
		full := false
		for rows.Next() {
			var id, typ, sub, username, client, ip, failure string
			var at time.Time
			if err := rows.Scan(&id, &at, &typ, &sub, &username, &client, &ip, &failure); err != nil {
				rows.Close()
				return total, err
			}
			if n == q.Limit {
				full = true
				break
			}
			p := q.People[sub]
			meta, _ := json.Marshal(map[string]string{"username": username, "ip_address": ip, "client_id": client, "error": failure})
			e := Event{ID: id, OccurredAt: at, Category: "sign_in", EventType: "sign_in." + strings.ToLower(typ),
				ActorUserID: p.ID, ActorName: p.Name, ActorEmail: p.Email, ResourceType: "identity_user", ResourceID: p.ID,
				Metadata: meta, TenantID: q.Tenant}
			if e.ActorName == "" {
				e.ActorName = username
			}
			if cw != nil {
				if err := cw.Write(csvsafe.Values([]string{e.OccurredAt.UTC().Format(time.RFC3339), e.Category, e.EventType, e.ActorName, e.ActorEmail, e.ActorRole,
					"", "", "", "", e.ResourceType, e.ResourceID, string(e.Metadata), e.ID, e.TenantID})); err != nil {
					rows.Close()
					return total, err
				}
			} else if err := enc.Encode(e); err != nil {
				rows.Close()
				return total, err
			}
			n++
			last = e
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return total, err
		}
		total.Count += n
		if !full {
			break
		}
		cursor := EncodeSignInCursor(last.OccurredAt, last.ID)
		if !all {
			total.NextCursor = cursor
			break
		}
		q.After = cursor
	}
	if cw != nil {
		cw.Flush()
		return total, cw.Error()
	}
	return total, nil
}
