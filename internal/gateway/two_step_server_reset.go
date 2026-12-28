package gateway

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mavericks-engine/mavericks/internal/notification"
	"github.com/mavericks-engine/mavericks/internal/securitycheck"
	"github.com/mavericks-engine/mavericks/pkg/auditlog"
)

// A second step removed with the server's own command (/app reset-two-step,
// cmd/gateway/reset_two_step.go) is recorded and told as one an
// administrator removes in the console (2026-12-28): the command leaves the
// reset in platform.server_two_step_reset, the control database it can
// reach, and the watch of each tenant the person belongs to writes it to that
// tenant's audit log and tells the person and the tenant's administrators.
const (
	// serverResetTold is how long a reset waits there to be told: a gateway
	// that is down when the command runs tells it once it is up again.
	serverResetTold = 24 * time.Hour
	// serverResetKept is how long the control database keeps the record.
	serverResetKept = signInKeep
)

// RecordServerTwoStepReset leaves a reset made with the server's command for
// the watches: removed is how many authenticator apps and passkeys went,
// failure why it stopped part of the way (nil when it went through).
func RecordServerTwoStepReset(ctx context.Context, control *pgxpool.Pool, sub, email string, removed int, failure error) error {
	why := ""
	if failure != nil {
		why = failure.Error()
	}
	_, err := control.Exec(ctx, `INSERT INTO platform.server_two_step_reset (user_sub, email, removed, error) VALUES ($1, $2, $3, $4)`,
		sub, email, removed, why)
	if err != nil {
		return fmt.Errorf("record the reset: %w", err)
	}
	return nil
}

// tellServerResets writes to the tenant's audit log the resets made with the
// server's command to its people, and tells each person and the tenant's
// administrators: if nobody asked for it, someone who holds the server is
// taking the account over. Once each.
func (s *securityChecker) tellServerResets(ctx context.Context, db *pgxpool.Pool, tenant string, people []securitycheck.Person, now time.Time) error {
	if s.control == nil {
		return nil
	}
	subs, bySub := subsOf(people, false)
	if len(subs) == 0 {
		return nil
	}
	rows, err := s.control.Query(ctx, `
		SELECT id::text, user_sub, at, email, removed, error FROM platform.server_two_step_reset
		WHERE user_sub = ANY($1) AND at > $2 ORDER BY at`, subs, now.Add(-serverResetTold))
	if err != nil {
		return err
	}
	type reset struct {
		id, sub, email, failure string
		at                      time.Time
		removed                 int
	}
	resets, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (x reset, err error) {
		return x, r.Scan(&x.id, &x.sub, &x.at, &x.email, &x.removed, &x.failure)
	})
	if err != nil {
		return err
	}
	refs := make([]string, len(resets))
	for i, x := range resets {
		refs[i] = x.id
	}
	news, err := claimSeen(ctx, db, tenant, "server_two_step_reset", refs)
	if err != nil {
		return err
	}
	for _, x := range resets {
		if !slices.Contains(news, x.id) {
			continue
		}
		p := bySub[x.sub]
		md := map[string]string{"email": x.email, "removed": strconv.Itoa(x.removed), "by": "the server's reset-two-step command",
			"at": x.at.UTC().Format(time.RFC3339)}
		if x.failure != "" {
			md["failed"] = x.failure
		}
		if err := auditlog.Write(ctx, db, auditlog.Fields{
			Category: auditlog.CategoryAdmin, EventType: auditlog.EventTwoStepReset,
			ActorRole: "server", ResourceType: "identity_user", ResourceID: p.ID, Metadata: md,
		}); err != nil {
			return err
		}
		what := "removed the authenticator app or passkey of " + personName(p) + " and lifted any wait after wrong passwords"
		if x.failure != "" {
			what = fmt.Sprintf("began to remove the authenticator apps and passkeys of %s and stopped after %d", personName(p), x.removed)
		}
		tellAdmins(ctx, db, people, "", p.ID, securityTwoStepResetTemplate,
			"Two-step sign-in of "+personName(p)+" was reset on the server",
			fmt.Sprintf("Someone with access to the server %s at %s UTC, with the server's own command (reset-two-step). "+
				"It is meant for an administrator who lost their phone and is locked out. If nobody asked for this, "+
				"someone who holds the server is taking the account over: disable it, look at its sign-ins on the Sign-ins page, and change the server's passwords.",
				what, x.at.UTC().Format("2 January 15:04")))
	}
	return nil
}

// tellInstallationServerResets tells the platform administrators of each
// reset made with the server's command, once, and forgets the resets older
// than serverResetKept.
func tellInstallationServerResets(ctx context.Context, control *pgxpool.Pool, now time.Time) error {
	if control == nil {
		return nil
	}
	if _, err := control.Exec(ctx, `DELETE FROM platform.server_two_step_reset WHERE at < $1`, now.Add(-serverResetKept)); err != nil {
		return err
	}
	if _, err := control.Exec(ctx, `
		DELETE FROM platform.installation_seen s WHERE s.kind = 'server_two_step_reset'
		AND NOT EXISTS (SELECT 1 FROM platform.server_two_step_reset r WHERE r.id::text = s.ref AND r.at > $1)`, now.Add(-serverResetTold)); err != nil {
		return err
	}
	rows, err := control.Query(ctx, `
		WITH fresh AS (
		    INSERT INTO platform.installation_seen (kind, ref)
		    SELECT 'server_two_step_reset', id::text FROM platform.server_two_step_reset WHERE at > $1
		    ON CONFLICT DO NOTHING RETURNING ref)
		SELECT r.email, r.at, r.removed, r.error FROM platform.server_two_step_reset r JOIN fresh ON fresh.ref = r.id::text
		ORDER BY r.at`, now.Add(-serverResetTold))
	if err != nil {
		return err
	}
	type reset struct {
		email, failure string
		at             time.Time
		removed        int
	}
	resets, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (x reset, err error) {
		return x, r.Scan(&x.email, &x.at, &x.removed, &x.failure)
	})
	if err != nil || len(resets) == 0 {
		return err
	}
	admins, err := platformAdminIDs(ctx, control)
	if err != nil {
		return err
	}
	store := notification.NewStore(control)
	for _, x := range resets {
		what := fmt.Sprintf("removed %d authenticator app(s) or passkey(s) of the account %s", x.removed, x.email)
		if x.failure != "" {
			what = fmt.Sprintf("began to remove the authenticator apps and passkeys of the account %s and stopped after %d (%s)", x.email, x.removed, x.failure)
		}
		subject := "Two-step sign-in of " + x.email + " was reset on the server"
		message := fmt.Sprintf("Someone with access to the server %s at %s UTC, with the server's own command (reset-two-step). "+
			"If nobody asked for this, someone who holds the server is taking the account over.", what, x.at.UTC().Format("2 January 15:04"))
		for _, id := range admins {
			_, _ = store.NotifyUrgent(ctx, id, securityTwoStepResetTemplate, map[string]string{"subject": subject, "message": message}, securityResource, securityTwoStepResetTemplate)
		}
	}
	return nil
}
