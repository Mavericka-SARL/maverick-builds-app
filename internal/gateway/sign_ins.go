package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"

	"github.com/mavericks-engine/mavericks/internal/securitycheck"
	"github.com/mavericks-engine/mavericks/pkg/keycloak"
)

// Sign-in records (docs/SECURITY_CHECK.md). The realm keeps its sign-in
// events; the installation's watch copies them every minute into
// platform.sign_in_event in the control database, so a tenant's
// administrators read their own people's from there, and each tenant's watch
// can tell its administrators of repeated failed sign-ins. Keycloak is asked
// once a minute however many tenants there are.

const (
	// signInKeep is how long the records are kept: as long as the realm keeps
	// its events (eventsExpiration in deploy/compose/keycloak/mavericks-realm.json).
	signInKeep = 90 * 24 * time.Hour
	// signInOverlap is read again each time: an event is written when its
	// sign-in ends, so one that started earlier can arrive after a later one.
	// At most signInOverlapPages of it, after the copy has moved forward: a
	// flood of failed sign-ins inside it must not hold the copy where it is.
	signInOverlap      = 5 * time.Minute
	signInOverlapPages = 2
	signInPageSize     = 500
	// signInPullFor bounds one pull: it copies page after page until it has
	// caught up, or for this long, inside the watch's minute. Under a flood
	// (2026-12-28: twenty pages a minute fell behind any flood above 170
	// events a second, for as long as it lasted) a pull goes on until it
	// has caught up or its time is spent, and the next pull goes on from
	// there.
	signInPullFor = 40 * time.Second

	// Repeated failed sign-ins (the owner's rule, 2026-12-26): this many to
	// one account within the window tell its tenant's administrators and the
	// person, at most once in the quiet time per account.
	failedSignInBurst  = 5
	failedSignInWindow = 15 * time.Minute
	failedSignInQuiet  = time.Hour

	securitySignInTemplate = "security_failed_sign_ins"
)

// signInReading is how this replica's last copy of the events went, shown on
// the page so an installation whose gateway may not read them says so.
var signInReading struct {
	sync.Mutex
	at     time.Time // the last copy that worked
	err    string    // the last copy's error, "" when it worked
	behind bool      // the last copy stopped at its page limit: more wait
}

// noteSignInReading records a copy, and says whether its outcome differs from
// the last one's: what is worth a line in the log.
func noteSignInReading(now time.Time, err error, behind bool) bool {
	signInReading.Lock()
	defer signInReading.Unlock()
	msg := ""
	if err != nil {
		msg = err.Error()
	} else {
		signInReading.at = now
		signInReading.behind = behind
	}
	changed := msg != signInReading.err
	signInReading.err = msg
	return changed
}

// signInReadingNow is this replica's last copy: when it worked, its error,
// and whether it stopped with more to read.
func signInReadingNow() (time.Time, string, bool) {
	signInReading.Lock()
	defer signInReading.Unlock()
	return signInReading.at, signInReading.err, signInReading.behind
}

// pullSignIns copies the realm's sign-in events that are new since the last
// copy, and forgets those older than signInKeep. Whether Keycloak may be read
// is logged when it changes, not every minute; other errors are returned.
//
// The copy moves forward from the newest event it holds, whatever the minutes
// before it hold: until 2026-12-27 it began signInOverlap earlier, so more than
// a pull's worth of events inside those five minutes (a flood of failed
// sign-ins, about 33 a second) held it there for good, and with it every
// alert of failed sign-ins. The overlap is read after, and only in part.
func (s *securityChecker) pullSignIns(ctx context.Context, now time.Time, log zerolog.Logger) error {
	if s.kc == nil || s.control == nil {
		return nil
	}
	var newest time.Time
	if err := s.control.QueryRow(ctx, `SELECT COALESCE(max(at), $1) FROM platform.sign_in_event`, now.Add(-signInKeep)).Scan(&newest); err != nil {
		return err
	}
	pullFor := s.pullFor
	if pullFor <= 0 {
		pullFor = signInPullFor
	}
	// dateFrom is inclusive: the newest millisecond's events come again and
	// are kept once.
	behind, err := s.copySignIns(ctx, newest, 0, time.Now().Add(pullFor))
	if err == nil {
		_, err = s.copySignIns(ctx, newest.Add(-signInOverlap), signInOverlapPages, time.Time{})
	}
	var kcErr *keycloakReadError
	if errors.As(err, &kcErr) {
		if noteSignInReading(now, kcErr.err, false) && ctx.Err() == nil {
			log.Warn().Err(kcErr.err).Msg("security watch: sign-in events are not read (the gateway's Keycloak account needs view-events: ./setup.sh keycloak)")
		}
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := s.control.Exec(ctx, `DELETE FROM platform.sign_in_event WHERE at < $1`, now.Add(-signInKeep)); err != nil {
		return err
	}
	if noteSignInReading(now, nil, behind) {
		log.Info().Msg("security watch: sign-in events are read")
	}
	if behind && ctx.Err() == nil {
		log.Warn().Time("copied_from", newest).Msg("security watch: more sign-in events wait than one pull copies in its time (a flood of sign-ins?): the next pull goes on from here")
	}
	return nil
}

// signInCopy is how the copy stands, for the Security check: this replica's
// last copy, the newest event copied, and the newest the realm holds.
func (s *securityChecker) signInCopy(ctx context.Context) securitycheck.SignInCopy {
	if s.kc == nil || s.control == nil {
		return securitycheck.SignInCopy{}
	}
	c := securitycheck.SignInCopy{Realm: true}
	c.ReadAt, c.ReadError, c.Behind = signInReadingNow()
	var copied *time.Time
	if err := s.control.QueryRow(ctx, `SELECT max(at) FROM platform.sign_in_event`).Scan(&copied); err == nil {
		c.Copied = copied
	}
	if at, ok, err := s.kc.NewestEvent(ctx, keycloak.SignInEventTypes); err == nil && ok {
		c.Newest = &at
	}
	if missing, err := s.kc.UnrecordedEventTypes(ctx, keycloak.SignInEventTypes); err == nil {
		c.Unrecorded = missing
	}
	return c
}

// keycloakReadError is Keycloak refusing, or failing, to give the events:
// logged once, shown on the Sign-ins page and the Security check.
type keycloakReadError struct{ err error }

func (e *keycloakReadError) Error() string { return e.err.Error() }

// copySignIns copies events from from on, page after page: up to pages
// pages (0: no bound), and until until (zero: no bound). It says whether it
// stopped with more to read. Each page starts at the last one's newest
// event, so a long catch-up asks Keycloak for no deep offsets; the events of
// that millisecond come again and are kept once.
func (s *securityChecker) copySignIns(ctx context.Context, from time.Time, pages int, until time.Time) (bool, error) {
	skip := 0
	for page := 0; pages <= 0 || page < pages; page++ {
		events, err := s.kc.Events(ctx, from, keycloak.SignInEventTypes, skip, signInPageSize)
		if err != nil {
			return false, &keycloakReadError{err}
		}
		if err := keepSignIns(ctx, s.control, events); err != nil {
			return false, err
		}
		if len(events) < signInPageSize {
			return false, nil
		}
		if last := events[len(events)-1].At(); last.After(from) {
			from, skip = last, 0
		} else { // a whole page in one millisecond: page past it
			skip += len(events)
		}
		if ctx.Err() != nil || (!until.IsZero() && time.Now().After(until)) {
			return true, nil
		}
	}
	return true, nil
}

// keepSignIns writes events, each once: every replica copies them.
func keepSignIns(ctx context.Context, db *pgxpool.Pool, events []keycloak.Event) error {
	if len(events) == 0 {
		return nil
	}
	n := len(events)
	ids, types, subs, names, clients, ips, errs := make([]string, n), make([]string, n), make([]string, n), make([]string, n), make([]string, n), make([]string, n), make([]string, n)
	kinds := make([]string, n) // credential_type: what a sign-in method event added or removed
	ats := make([]time.Time, n)
	for i, e := range events {
		ids[i] = e.ID
		if ids[i] == "" { // an event from before Keycloak gave them ids
			ids[i] = fmt.Sprintf("%d %s %s %s", e.Time, e.Type, e.UserID, e.IPAddress)
		}
		ats[i], types[i], subs[i], names[i] = e.At(), e.Type, e.UserID, e.Details["username"]
		clients[i], ips[i], errs[i], kinds[i] = e.ClientID, e.IPAddress, e.Error, e.Details["credential_type"]
	}
	_, err := db.Exec(ctx, `
		INSERT INTO platform.sign_in_event (id, at, type, user_sub, username, client_id, ip_address, error, credential_type)
		SELECT id, at, type, NULLIF(sub, ''), username, client_id, ip, err, kind
		FROM unnest($1::text[], $2::timestamptz[], $3::text[], $4::text[], $5::text[], $6::text[], $7::text[], $8::text[], $9::text[])
		     AS e(id, at, type, sub, username, client_id, ip, err, kind)
		ON CONFLICT (id) DO NOTHING`, ids, ats, types, subs, names, clients, ips, errs, kinds)
	if err != nil {
		return fmt.Errorf("keep sign-in events: %w", err)
	}
	return nil
}

// tellSignInFailures tells a tenant's administrators, and the person, of
// failedSignInBurst failed sign-ins to one of its accounts within
// failedSignInWindow; again for the same account after failedSignInQuiet.
func (s *securityChecker) tellSignInFailures(ctx context.Context, db *pgxpool.Pool, tenant string, people []securitycheck.Person, now time.Time) error {
	if s.control == nil {
		return nil
	}
	subs, bySub := make([]string, 0, len(people)), map[string]securitycheck.Person{}
	for _, p := range people {
		if p.Sub != "" {
			subs, bySub[p.Sub] = append(subs, p.Sub), p
		}
	}
	if len(subs) == 0 {
		return nil
	}
	fs, err := recentSignInFailures(ctx, s.control, subs, now)
	if err != nil {
		return err
	}
	bursts := accountBursts(fs)
	if len(bursts) == 0 {
		return nil
	}
	if _, err := db.Exec(ctx, `DELETE FROM platform.security_seen WHERE customer_id = $1::uuid AND kind = 'sign_in_failures' AND seen_at < $2`,
		tenant, now.Add(-failedSignInQuiet)); err != nil {
		return err
	}
	var name string
	if err := db.QueryRow(ctx, `SELECT name FROM core.customer WHERE id = $1::uuid`, tenant).Scan(&name); err != nil {
		return err
	}
	for _, b := range bursts {
		var claimed bool
		err := db.QueryRow(ctx, `INSERT INTO platform.security_seen (customer_id, kind, ref) VALUES ($1::uuid, 'sign_in_failures', $2)
			ON CONFLICT DO NOTHING RETURNING true`, tenant, b.key).Scan(&claimed)
		if errors.Is(err, pgx.ErrNoRows) {
			continue // told within the quiet time, here or by another replica
		}
		if err != nil {
			return err
		}
		p := bySub[b.key]
		from := ""
		if len(b.ips) > 0 {
			from = ", from " + strings.Join(b.ips, ", ")
		}
		tellAdmins(ctx, db, people, "", p.ID, securitySignInTemplate,
			fmt.Sprintf("%d failed sign-ins to the account of %s", b.n, personName(p)),
			fmt.Sprintf("There were %d failed sign-ins to the account of %s (%s) in “%s” between %s and %s UTC%s. "+
				"If it was not them, someone may be trying to guess the password: have them change it and set up two-step sign-in. "+
				"Every sign-in is on the Sign-ins page.",
				b.n, personName(p), p.Email, oneLineName(name), b.first.UTC().Format("15:04"), b.last.UTC().Format("15:04"), from))
	}
	return nil
}

// signInRecord is one row of the Sign-ins page.
type signInRecord struct {
	ID       string    `json:"id"`
	At       time.Time `json:"at"`
	Type     string    `json:"type"`
	PersonID string    `json:"person_id,omitempty"`
	Name     string    `json:"name,omitempty"`
	Email    string    `json:"email,omitempty"`
	Username string    `json:"username,omitempty"`
	Client   string    `json:"client,omitempty"`
	IP       string    `json:"ip_address,omitempty"`
	Error    string    `json:"error,omitempty"`
}

type signInPerson struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Email string `json:"email"`
}

type signInRecordsPage struct {
	// Scope is "tenant", or "installation" for a platform administrator
	// without a tenant chosen: every account's, unknown ones included.
	Scope   string         `json:"scope"`
	Records []signInRecord `json:"records"`
	// Next is the cursor of the following page; "" on the last.
	Next string `json:"next,omitempty"`
	// People are the tenant's, to choose whose records to show.
	People   []signInPerson `json:"people,omitempty"`
	KeptDays int            `json:"kept_days"`
	// ReadAt is when this gateway last copied the events; ReadError why the
	// last copy failed, "" when it worked.
	ReadAt    *time.Time `json:"read_at,omitempty"`
	ReadError string     `json:"read_error,omitempty"`
}

// signIns serves GET /api/admin/sign-ins: the sign-in records of a tenant's
// people for its administrators, or every account's for a platform
// administrator without a tenant chosen. ?person= one person's, ?failed=1
// failures only, ?before= the cursor of the next page, ?limit= up to 500.
func (h *handler) signIns(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	_, tenant, ok := h.securityScope(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	limit := 100
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 500 {
			jsonErr(w, fmt.Errorf("limit must be a number from 1 to 500"), http.StatusBadRequest)
			return
		}
		limit = n
	}
	beforeAt, beforeID, err := parseSignInCursor(q.Get("before"))
	if err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	page := signInRecordsPage{Scope: "tenant", Records: []signInRecord{}, KeptDays: int(signInKeep / (24 * time.Hour))}
	signInReading.Lock()
	if !signInReading.at.IsZero() {
		at := signInReading.at
		page.ReadAt = &at
	}
	page.ReadError = signInReading.err
	signInReading.Unlock()

	byID, bySub := map[string]securitycheck.Person{}, map[string]securitycheck.Person{}
	var subs []string
	all := tenant == ""
	if all {
		page.Scope = "installation"
	} else {
		rows, err := h.db.For(ctx).Query(ctx, securityPeopleSQL, tenant)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		people, err := pgx.CollectRows(rows, scanSecurityPerson)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		for _, p := range people {
			byID[p.ID] = p
			if p.Sub != "" {
				bySub[p.Sub] = p
				subs = append(subs, p.Sub)
			}
			page.People = append(page.People, signInPerson{ID: p.ID, Name: personName(p), Email: p.Email})
		}
	}
	if id := strings.TrimSpace(q.Get("person")); id != "" {
		p, found := byID[id]
		if all || !found || p.Sub == "" {
			jsonErr(w, fmt.Errorf("no such person in this tenant"), http.StatusNotFound)
			return
		}
		subs = []string{p.Sub}
	}
	if subs == nil {
		subs = []string{}
	}
	rows, err := h.db.Control().Query(ctx, `
		SELECT id, at, type, COALESCE(user_sub, ''), username, client_id, ip_address, error
		FROM platform.sign_in_event
		WHERE ($1 OR user_sub = ANY($2))
		  AND ($3::timestamptz IS NULL OR (at, id) < ($3, $4))
		  AND (NOT $5 OR type LIKE '%\_ERROR')
		ORDER BY at DESC, id DESC
		LIMIT $6`, all, subs, beforeAt, beforeID, q.Get("failed") == "1", limit+1)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	recs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (rec signInRecord, err error) {
		var sub string
		err = row.Scan(&rec.ID, &rec.At, &rec.Type, &sub, &rec.Username, &rec.Client, &rec.IP, &rec.Error)
		if p, ok := bySub[sub]; ok {
			rec.PersonID, rec.Name, rec.Email = p.ID, personName(p), p.Email
		}
		return rec, err
	})
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if len(recs) > limit {
		recs = recs[:limit]
		last := recs[limit-1]
		page.Next = strconv.FormatInt(last.At.UnixMicro(), 10) + "_" + last.ID
	}
	page.Records = append(page.Records, recs...)
	jsonOK(w, page)
}

// parseSignInCursor reads a page's Next: the time, in microseconds, and the id
// of the last record shown. Empty is the first page.
func parseSignInCursor(s string) (*time.Time, string, error) {
	if s == "" {
		return nil, "", nil
	}
	micros, id, ok := strings.Cut(s, "_")
	n, err := strconv.ParseInt(micros, 10, 64)
	if !ok || err != nil || id == "" {
		return nil, "", fmt.Errorf("before is not a cursor this page gave")
	}
	at := time.UnixMicro(n).UTC()
	return &at, id, nil
}
