package gateway

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The alerts of failed sign-ins find their bursts among the events copied
// recently, whatever the events' own time (2026-12-28): when the copy falls
// behind (a flood, Keycloak or the gateway down for a while) a burst reaches
// the table after its fifteen minutes are over, and a look at the last
// fifteen minutes alone never saw it. Each burst is a window of
// failedSignInWindow ending at a failure copied in the last signInRecentFor,
// so it is found whenever it arrives, and told once (security_seen).
const (
	// signInRecentFor is how long a copied failure is news to the watches:
	// longer than a watch's minute, so a slow round or a woken workspace's
	// first look misses nothing.
	signInRecentFor = 10 * time.Minute
	// signInFailuresRead bounds the failures one look reads: the newest, under
	// a flood far beyond what any alert needs to see.
	signInFailuresRead = 200000
)

// signInFailure is one failed sign-in, as the alerts count it.
type signInFailure struct {
	// account is the account's Keycloak id, or "name:" and the name typed
	// for a name nobody has.
	account string
	// visitor is who the address counts as (visitorOf).
	visitor, ip string
	at          time.Time
	// recent: copied within signInRecentFor.
	recent bool
}

// recentSignInFailures reads the failed sign-ins the alerts need: those
// copied in the last signInRecentFor, and the ones within failedSignInWindow
// before them. subs nil: every account's, names nobody has too; otherwise
// those accounts' only. Oldest first.
func recentSignInFailures(ctx context.Context, control *pgxpool.Pool, subs []string, now time.Time) ([]signInFailure, error) {
	var only any
	if subs != nil {
		only = subs
	}
	rows, err := control.Query(ctx, `
		WITH r AS (
		    SELECT min(at) AS lo, max(at) AS hi FROM platform.sign_in_event
		    WHERE type = 'LOGIN_ERROR' AND copied_at > $2 AND ($1::text[] IS NULL OR user_sub = ANY($1::text[])))
		SELECT COALESCE(e.user_sub, 'name:' || lower(e.username)), e.ip_address, e.at, e.copied_at > $2
		FROM platform.sign_in_event e, r
		WHERE e.type = 'LOGIN_ERROR' AND ($1::text[] IS NULL OR e.user_sub = ANY($1::text[]))
		  AND e.at > r.lo - $3::interval AND e.at <= r.hi
		ORDER BY e.at DESC, e.id LIMIT $4`,
		only, now.Add(-signInRecentFor), fmt.Sprintf("%d seconds", int(failedSignInWindow.Seconds())), signInFailuresRead)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (f signInFailure, err error) {
		err = r.Scan(&f.account, &f.ip, &f.at, &f.recent)
		f.visitor = visitorOf(f.ip)
		return f, err
	})
	slices.Reverse(out)
	return out, err
}

// failureBurst is a window of failedSignInWindow with the most failures, of
// one account or from one visitor, that ends at a recent failure.
type failureBurst struct {
	key         string   // the account, or the visitor
	n           int      // failures in the window
	accounts    []string // the accounts tried, for a visitor's
	ips         []string // the addresses they came from
	first, last time.Time
}

// burstsBy finds, for each key, the window of failedSignInWindow ending at a
// recent failure with the most failures (byAccounts false) or the most
// accounts tried (true), among the windows with leastAccounts accounts or
// more, and keeps those reaching least. fs is oldest first.
func burstsBy(fs []signInFailure, keyOf func(signInFailure) string, byAccounts bool, least, leastAccounts int) []failureBurst {
	groups := map[string][]signInFailure{}
	var keys []string
	for _, f := range fs {
		k := keyOf(f)
		if k == "" {
			continue
		}
		if _, ok := groups[k]; !ok {
			keys = append(keys, k)
		}
		groups[k] = append(groups[k], f)
	}
	sort.Strings(keys)
	var out []failureBurst
	for _, k := range keys {
		g := groups[k]
		inWindow := map[string]int{}
		best, bestI, bestJ := 0, -1, -1
		i := 0
		for j, f := range g {
			inWindow[f.account]++
			for f.at.Sub(g[i].at) >= failedSignInWindow {
				if inWindow[g[i].account]--; inWindow[g[i].account] == 0 {
					delete(inWindow, g[i].account)
				}
				i++
			}
			if !f.recent || len(inWindow) < leastAccounts {
				continue
			}
			score := j - i + 1
			if byAccounts {
				score = len(inWindow)
			}
			if score > best || (score == best && score > 0) { // the latest of equals
				best, bestI, bestJ = score, i, j
			}
		}
		if best < least || bestJ < 0 {
			continue
		}
		b := failureBurst{key: k, n: bestJ - bestI + 1, first: g[bestI].at, last: g[bestJ].at}
		for _, f := range g[bestI : bestJ+1] {
			if !slices.Contains(b.accounts, f.account) {
				b.accounts = append(b.accounts, f.account)
			}
			if f.ip != "" && !slices.Contains(b.ips, f.ip) {
				b.ips = append(b.ips, f.ip)
			}
		}
		out = append(out, b)
	}
	return out
}

// accountBursts are the accounts with failedSignInBurst failures or more
// within failedSignInWindow, among accounts that exist.
func accountBursts(fs []signInFailure) []failureBurst {
	return burstsBy(fs, func(f signInFailure) string {
		if strings.HasPrefix(f.account, "name:") {
			return ""
		}
		return f.account
	}, false, failedSignInBurst, 0)
}

// withoutNames leaves out the failures at names nobody has.
func withoutNames(fs []signInFailure) []signInFailure {
	kept := make([]signInFailure, 0, len(fs))
	for _, f := range fs {
		if !strings.HasPrefix(f.account, "name:") {
			kept = append(kept, f)
		}
	}
	return kept
}

// visitorBursts are the visitors that failed to sign in to least accounts or
// more within failedSignInWindow; names nobody has count as accounts when
// names is true.
func visitorBursts(fs []signInFailure, least int, names bool) []failureBurst {
	if !names {
		fs = withoutNames(fs)
	}
	return burstsBy(fs, func(f signInFailure) string { return f.visitor }, true, least, 0)
}

// visitorWords names a visitor in an alert: an address, or an IPv6 block.
func visitorWords(visitor string) string {
	if strings.Contains(visitor, "/") {
		return "the addresses of the block " + visitor
	}
	return "the address " + visitor
}
