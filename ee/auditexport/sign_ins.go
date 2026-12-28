package auditexport

import (
	"context"
	"encoding/base64"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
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

// signInSettle is how long a collector's page waits behind the copy: rows
// are numbered as they are copied, and a page reads only rows copied this
// long ago, when every row numbered before them has been written.
const signInSettle = 30 * time.Second

// SignInCursor is the position after a sign-in record: Seq, its place in
// the order of the copy (2026-12-28), or, in a cursor from before, its time
// and id.
type SignInCursor struct {
	Seq int64
	At  time.Time
	ID  string
}

// EncodeSignInCursor names the position after the record copied seq-th.
func EncodeSignInCursor(seq int64) string {
	return base64.RawURLEncoding.EncodeToString([]byte("s:" + strconv.FormatInt(seq, 10)))
}

// DecodeSignInCursor inverts EncodeSignInCursor, and reads a cursor of a
// release before 2026.12.28 too: a time and an id (Keycloak's event ids are
// not always UUIDs: older events had none, and the copy made one up).
func DecodeSignInCursor(c string) (SignInCursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(c))
	if err != nil {
		return SignInCursor{}, fmt.Errorf("invalid cursor")
	}
	if n, ok := strings.CutPrefix(string(raw), "s:"); ok {
		seq, err := strconv.ParseInt(n, 10, 64)
		if err != nil || seq < 0 {
			return SignInCursor{}, fmt.Errorf("invalid cursor")
		}
		return SignInCursor{Seq: seq}, nil
	}
	ts, id, ok := strings.Cut(string(raw), "|")
	t, perr := time.Parse(time.RFC3339Nano, ts)
	if !ok || perr != nil || id == "" {
		return SignInCursor{}, fmt.Errorf("invalid cursor")
	}
	return SignInCursor{At: t, ID: id}, nil
}

// StreamSignIns writes the selected sign-in records, as Stream writes audit
// events: one page with a cursor when the page is full, or with Limit 0 every
// record (a person's download, oldest first).
//
// A collector's pages (a Limit, or a cursor) follow the order of the copy,
// not the records' own time (2026-12-28): a record copied late, after the
// copy fell behind, comes in the next page, where by its time it would be
// behind the cursor already and never come.
func StreamSignIns(ctx context.Context, control *pgxpool.Pool, q SignInQuery, format Format, w io.Writer) (Result, error) {
	byCopy := q.Limit > 0 || q.After != ""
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
	var subs any
	if q.Subs != nil {
		subs = q.Subs
	}
	var after SignInCursor
	if q.After != "" {
		c, err := DecodeSignInCursor(q.After)
		if err != nil {
			return Result{}, err
		}
		after = c
		if c.ID != "" { // a cursor from before: the place of its record in the copy
			if err := control.QueryRow(ctx, `SELECT COALESCE(
				    (SELECT seq FROM platform.sign_in_event WHERE id = $1),
				    (SELECT max(seq) FROM platform.sign_in_event WHERE at <= $2), 0)`, c.ID, c.At).Scan(&after.Seq); err != nil {
				return Result{}, err
			}
			after.ID = ""
		}
	}
	total := Result{}
	for {
		var rows pgx.Rows
		var err error
		if byCopy {
			rows, err = control.Query(ctx, `
				SELECT id, at, seq, type, COALESCE(user_sub, ''), username, client_id, ip_address, error
				FROM platform.sign_in_event
				WHERE ($1::text[] IS NULL OR user_sub = ANY($1::text[]))
				  AND ($2::timestamptz IS NULL OR at >= $2) AND ($3::timestamptz IS NULL OR at < $3)
				  AND seq > $4 AND copied_at <= now() - $5::interval
				ORDER BY seq LIMIT $6`, subs, q.Since, q.Until, after.Seq, fmt.Sprintf("%d seconds", int(signInSettle.Seconds())), q.Limit+1)
		} else {
			var afterAt *time.Time
			if !after.At.IsZero() {
				afterAt = &after.At
			}
			rows, err = control.Query(ctx, `
				SELECT id, at, seq, type, COALESCE(user_sub, ''), username, client_id, ip_address, error
				FROM platform.sign_in_event
				WHERE ($1::text[] IS NULL OR user_sub = ANY($1::text[]))
				  AND ($2::timestamptz IS NULL OR at >= $2) AND ($3::timestamptz IS NULL OR at < $3)
				  AND ($4::timestamptz IS NULL OR (at, id) > ($4, $5))
				ORDER BY at, id LIMIT $6`, subs, q.Since, q.Until, afterAt, after.ID, q.Limit+1)
		}
		if err != nil {
			return total, err
		}
		n, last, lastSeq := 0, Event{}, int64(0)
		full := false
		for rows.Next() {
			var id, typ, sub, username, client, ip, failure string
			var at time.Time
			var seq int64
			if err := rows.Scan(&id, &at, &seq, &typ, &sub, &username, &client, &ip, &failure); err != nil {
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
			last, lastSeq = e, seq
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return total, err
		}
		total.Count += n
		if !full {
			break
		}
		if byCopy {
			after = SignInCursor{Seq: lastSeq}
		} else {
			after = SignInCursor{At: last.OccurredAt, ID: last.ID}
		}
		if !all {
			total.NextCursor = EncodeSignInCursor(lastSeq)
			break
		}
	}
	if cw != nil {
		cw.Flush()
		return total, cw.Error()
	}
	return total, nil
}
