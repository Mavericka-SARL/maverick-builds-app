package notification

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/mavericks-engine/mavericks/internal/secretbox"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mavericks-engine/mavericks/internal/testdb"
	migrationfs "github.com/mavericks-engine/mavericks/migrations"
	"github.com/mavericks-engine/mavericks/pkg/logger"
)

type sentMail struct{ To, Name, Subject, Body string }

type fakeMailer struct {
	mu   sync.Mutex
	sent []sentMail
	fail error
}

func (f *fakeMailer) Send(_ context.Context, to, name, subject, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return f.fail
	}
	f.sent = append(f.sent, sentMail{to, name, subject, body})
	return nil
}

func (f *fakeMailer) all() []sentMail {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]sentMail(nil), f.sent...)
}

func setupStore(t *testing.T) (*Store, *pgxpool.Pool, string) {
	t.Helper()
	pool := testdb.New(t, migrationfs.FS, ".")
	var userID string
	// The user belongs to a tenant: outbound channels are the tenant's
	// settings (migration 091), and a user of no tenant gets in-app only.
	if err := pool.QueryRow(context.Background(),
		`WITH c AS (INSERT INTO core.customer (name, plan) VALUES ('Notify Co', 'commercial') RETURNING id)
		 INSERT INTO identity.user (keycloak_sub, email, display_name, customer_id)
		 SELECT 'notif-user', 'jo@example.test', 'Jo Planner', c.id FROM c RETURNING id::text`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	return NewStore(pool), pool, userID
}

func statusOf(t *testing.T, pool *pgxpool.Pool, id string) (status, lastErr string, attempts int) {
	t.Helper()
	if err := pool.QueryRow(context.Background(),
		`SELECT status::text, last_error, attempts FROM notification.notification WHERE id=$1::uuid`, id,
	).Scan(&status, &lastErr, &attempts); err != nil {
		t.Fatal(err)
	}
	return
}

// makeDue puts every pending outbound row's next attempt a minute in the
// past. A pass takes rows whose next_attempt_at <= now(), and both times are
// the database's clock: a full suite on a busy machine once saw a pass find
// nothing just after Notify ("delivered 0, want 2", 2026-11-08), which only
// a clock that stepped back between the two statements explains. Tests that
// expect a delivery seed their rows as due whatever the clock does.
func makeDue(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `
		UPDATE notification.notification SET next_attempt_at = now() - interval '1 minute'
		WHERE status = 'pending' AND channel <> 'in_app'`); err != nil {
		t.Fatal(err)
	}
}

// outboundRows describes every outbound row for a failure message: its
// status, attempts and last error, and how far its next attempt is from the
// database's clock — what a pass that delivered too few saw.
func outboundRows(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
		SELECT channel::text, status::text, attempts, last_error,
		       round(extract(epoch FROM next_attempt_at - clock_timestamp())::numeric, 3)::text
		FROM notification.notification WHERE channel <> 'in_app' ORDER BY channel`)
	if err != nil {
		return err.Error()
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var channel, status, lastErr, dueIn string
		var attempts int
		if err := rows.Scan(&channel, &status, &attempts, &lastErr, &dueIn); err != nil {
			return err.Error()
		}
		out = append(out, channel+" "+status+" attempts="+strconv.Itoa(attempts)+" due_in="+dueIn+"s last_error="+strconv.Quote(lastErr))
	}
	return strings.Join(out, "; ")
}

// Turning a channel on is what makes a notification leave the platform; with
// everything off, a notification is still written for the console and nothing
// is sent anywhere.
func TestNotifyFansOutOnlyToEnabledChannels(t *testing.T) {
	ctx := context.Background()
	store, pool, userID := setupStore(t)

	if _, err := store.Notify(ctx, userID, "workflow_step_notification",
		map[string]string{"subject": "Budget submitted", "message": "Please review."}, "workflow_instance", "wf-1"); err != nil {
		t.Fatal(err)
	}
	var channels []string
	rows, err := pool.Query(ctx, `SELECT channel::text FROM notification.notification ORDER BY channel`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var c string
		_ = rows.Scan(&c)
		channels = append(channels, c)
	}
	rows.Close()
	if len(channels) != 1 || channels[0] != "in_app" {
		t.Fatalf("with every outbound channel off, channels = %v", channels)
	}

	if _, err := store.UpdateSettings(ctx, tenantOf(t, store, userID), Settings{
		EmailEnabled: true, WebhookEnabled: true, WebhookURL: "https://hooks.example.test/mvx",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Notify(ctx, userID, "workflow_step_notification",
		map[string]string{"subject": "Second", "message": "Also review."}, "workflow_instance", "wf-2"); err != nil {
		t.Fatal(err)
	}
	var email, webhook, inApp int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE channel='email'),
		       count(*) FILTER (WHERE channel='webhook'),
		       count(*) FILTER (WHERE channel='in_app')
		FROM notification.notification`).Scan(&email, &webhook, &inApp); err != nil {
		t.Fatal(err)
	}
	if email != 1 || webhook != 1 || inApp != 2 {
		t.Fatalf("fan-out wrote email=%d webhook=%d in_app=%d", email, webhook, inApp)
	}
	// in-app is delivered by being written; the outbound rows wait.
	var pending int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM notification.notification WHERE status='pending'`).Scan(&pending)
	if pending != 2 {
		t.Fatalf("pending outbound rows = %d, want 2", pending)
	}
}

func TestDispatcherDeliversEmailAndWebhook(t *testing.T) {
	ctx := context.Background()
	store, pool, userID := setupStore(t)

	var got struct {
		mu        sync.Mutex
		body      []byte
		signature string
		hits      int
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.mu.Lock()
		defer got.mu.Unlock()
		got.hits++
		got.signature = r.Header.Get("X-Mavericks-Signature")
		buf := make([]byte, r.ContentLength)
		_, _ = r.Body.Read(buf)
		got.body = buf
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	if _, err := store.UpdateSettings(ctx, tenantOf(t, store, userID), Settings{
		EmailEnabled: true, WebhookEnabled: true, WebhookURL: srv.URL, WebhookSecret: "s3cret",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Notify(ctx, userID, "workflow_step_notification",
		map[string]string{"subject": "Approval needed", "message": "The FY2027 budget is waiting."}, "workflow_instance", "wf-7"); err != nil {
		t.Fatal(err)
	}

	mailer := &fakeMailer{}
	// The test server listens on 127.0.0.1, which the gateway's guarded
	// client refuses: its own client stands in here.
	d := &Dispatcher{Store: store, Mailer: mailer, Log: logger.New("test"), HTTP: srv.Client()}
	makeDue(t, pool)
	delivered, err := d.RunOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if delivered != 2 {
		t.Fatalf("delivered %d, want 2; the outbound rows: %s", delivered, outboundRows(t, pool))
	}

	sent := mailer.all()
	if len(sent) != 1 || sent[0].To != "jo@example.test" || sent[0].Name != "Jo Planner" ||
		sent[0].Subject != "Approval needed" || !strings.Contains(sent[0].Body, "FY2027") {
		t.Fatalf("e-mail was not what the notification said: %+v", sent)
	}

	got.mu.Lock()
	defer got.mu.Unlock()
	if got.hits != 1 {
		t.Fatalf("webhook hits = %d", got.hits)
	}
	var payload webhookPayload
	if err := json.Unmarshal(got.body, &payload); err != nil {
		t.Fatalf("webhook body is not the documented JSON: %v (%s)", err, got.body)
	}
	if payload.Subject != "Approval needed" || payload.ResourceID != "wf-7" || payload.Email != "jo@example.test" {
		t.Fatalf("webhook payload = %+v", payload)
	}
	if !strings.HasPrefix(got.signature, "sha256=") {
		t.Fatalf("webhook was not signed: %q", got.signature)
	}

	var stillPending int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM notification.notification WHERE status='pending'`).Scan(&stillPending)
	if stillPending != 0 {
		t.Fatalf("%d notifications left pending after delivery", stillPending)
	}
	// A second pass has nothing to do: delivery is not repeated.
	if n, err := d.RunOnce(ctx); err != nil || n != 0 {
		t.Fatalf("second pass delivered %d (%v)", n, err)
	}
}

// A notification nobody could deliver must end up failed with the reason on
// it, after a bounded number of attempts — never silently dropped, never
// retried forever.
func TestDeliveryRetriesThenFails(t *testing.T) {
	ctx := context.Background()
	store, pool, userID := setupStore(t)
	if _, err := store.UpdateSettings(ctx, tenantOf(t, store, userID), Settings{EmailEnabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Notify(ctx, userID, "t", map[string]string{"subject": "s"}, "", ""); err != nil {
		t.Fatal(err)
	}
	var id string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM notification.notification WHERE channel='email'`).Scan(&id); err != nil {
		t.Fatal(err)
	}

	d := &Dispatcher{Store: store, Mailer: &fakeMailer{fail: errRelayDown}, Log: logger.New("test")}
	makeDue(t, pool)
	for i := 1; i <= MaxAttempts; i++ {
		if _, err := d.RunOnce(ctx); err != nil {
			t.Fatal(err)
		}
		status, lastErr, attempts := statusOf(t, pool, id)
		if !strings.Contains(lastErr, "relay is down") {
			t.Fatalf("attempt %d lost the reason: %q", i, lastErr)
		}
		if i < MaxAttempts {
			if status != "pending" {
				t.Fatalf("attempt %d/%d already %s", i, MaxAttempts, status)
			}
			if attempts != i {
				t.Fatalf("attempts = %d after pass %d", attempts, i)
			}
			// The backoff pushed the next attempt into the future; bring it
			// back so the next pass picks the row up again.
			if _, err := pool.Exec(ctx,
				`UPDATE notification.notification SET next_attempt_at = now() - interval '1 minute' WHERE id=$1::uuid`, id); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if status != "failed" {
			t.Fatalf("after %d attempts status = %s, want failed", MaxAttempts, status)
		}
	}
	// A failed notification is not claimed again.
	if _, err := pool.Exec(ctx, `UPDATE notification.notification SET next_attempt_at = now() WHERE id=$1::uuid`, id); err != nil {
		t.Fatal(err)
	}
	if n, err := d.RunOnce(ctx); err != nil || n != 0 {
		t.Fatalf("a failed notification was retried (%d, %v)", n, err)
	}
}

// Turning a channel off after rows were queued must not deliver them.
func TestDisabledChannelIsNotDelivered(t *testing.T) {
	ctx := context.Background()
	store, pool, userID := setupStore(t)
	if _, err := store.UpdateSettings(ctx, tenantOf(t, store, userID), Settings{EmailEnabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Notify(ctx, userID, "t", map[string]string{"subject": "s"}, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateSettings(ctx, tenantOf(t, store, userID), Settings{EmailEnabled: false}); err != nil {
		t.Fatal(err)
	}
	mailer := &fakeMailer{}
	d := &Dispatcher{Store: store, Mailer: mailer, Log: logger.New("test")}
	if n, _ := d.RunOnce(ctx); n != 0 || len(mailer.all()) != 0 {
		t.Fatalf("delivered %d notifications on a channel that is off", n)
	}
	var id, lastErr string
	_ = pool.QueryRow(ctx, `SELECT id::text, last_error FROM notification.notification WHERE channel='email'`).Scan(&id, &lastErr)
	if !strings.Contains(lastErr, "turned off") {
		t.Fatalf("reason = %q", lastErr)
	}
}

func TestSettingsValidationAndSecretHandling(t *testing.T) {
	ctx := context.Background()
	store, _, userID := setupStore(t)

	if _, err := store.UpdateSettings(ctx, tenantOf(t, store, userID), Settings{WebhookEnabled: true, WebhookURL: "hooks.example.test"}); err == nil {
		t.Fatal("a webhook url without a scheme was accepted")
	}
	if _, err := store.UpdateSettings(ctx, tenantOf(t, store, userID), Settings{ReminderLeadHours: -1}); err == nil {
		t.Fatal("a negative lead time was accepted")
	}
	got, err := store.UpdateSettings(ctx, tenantOf(t, store, userID), Settings{
		WebhookEnabled: true, WebhookURL: "https://hooks.example.test/x", WebhookSecret: "first",
		RemindersEnabled: true, ReminderLeadHours: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !got.HasWebhookSecret || got.WebhookSecret != "" {
		t.Fatalf("the secret must be reported as set but never returned: %+v", got)
	}
	// Saving without the secret keeps the stored one, so a console that never
	// receives it can still save the form.
	if _, err := store.UpdateSettings(ctx, tenantOf(t, store, userID), Settings{
		WebhookEnabled: true, WebhookURL: "https://hooks.example.test/x", RemindersEnabled: true, ReminderLeadHours: 2,
	}); err != nil {
		t.Fatal(err)
	}
	if got, _, err := store.GetSettings(ctx, tenantOf(t, store, userID)); err != nil || got.webhookSecretValue != "first" {
		t.Fatalf("secret after a save without one = %q (%v)", got.webhookSecretValue, err)
	}
}

var errRelayDown = &relayError{}

type relayError struct{}

func (*relayError) Error() string { return "the relay is down" }

func TestBackoffGrows(t *testing.T) {
	prev := time.Duration(0)
	for attempt := 1; attempt <= MaxAttempts; attempt++ {
		d := backoff(attempt)
		if d < prev {
			t.Fatalf("backoff shrank at attempt %d: %s after %s", attempt, d, prev)
		}
		prev = d
	}
}

// tenantOf is the tenant the fixture user belongs to — the scope whose
// settings decide their outbound channels.
func tenantOf(t *testing.T, store *Store, userID string) string {
	t.Helper()
	cid := store.CustomerOf(context.Background(), userID, "", "")
	if cid == "" {
		t.Fatal("fixture user has no tenant")
	}
	return cid
}

// A person disabled after a notification was queued is not mailed it, and
// is notified of nothing afterwards: a person removed from the tenant kept
// receiving workflow e-mails carrying the workflow's name and message.
func TestDisabledRecipientsAreNotNotified(t *testing.T) {
	ctx := context.Background()
	store, pool, userID := setupStore(t)
	if _, err := store.UpdateSettings(ctx, tenantOf(t, store, userID), Settings{EmailEnabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Notify(ctx, userID, "t", map[string]string{"subject": "Queued before"}, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE identity.user SET disabled_at = now() WHERE id = $1::uuid`, userID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Notify(ctx, userID, "t", map[string]string{"subject": "After"}, "", ""); !errors.Is(err, ErrRecipientDisabled) {
		t.Errorf("Notify for a disabled account: %v, want ErrRecipientDisabled", err)
	}
	mailer := &fakeMailer{}
	d := &Dispatcher{Store: store, Mailer: mailer, Log: logger.New("test")}
	if _, err := d.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if sent := mailer.all(); len(sent) != 0 {
		t.Errorf("mailed a disabled account: %+v", sent)
	}
	var rows int
	var lastErr string
	if err := pool.QueryRow(ctx, `SELECT count(*), max(last_error) FROM notification.notification WHERE recipient_user_id = $1::uuid AND channel = 'email' AND status = 'failed'`, userID).Scan(&rows, &lastErr); err != nil {
		t.Fatal(err)
	}
	if rows != 1 || !strings.Contains(lastErr, "disabled") {
		t.Errorf("%d failed e-mail row(s), reason %q; want the one queued before, failed as disabled", rows, lastErr)
	}
	var total int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM notification.notification WHERE recipient_user_id = $1::uuid`, userID).Scan(&total); err != nil {
		t.Fatal(err)
	}
	if total != 2 {
		t.Errorf("%d notification rows, want 2 (the in-app and e-mail of the one queued before)", total)
	}
}

// A notification e-mail ends with a link to the console, opened on the page
// the news is about; until 2026-11-20 it held the message alone.
func TestEmailBodyLinksToTheConsole(t *testing.T) {
	run := Message{Vars: map[string]string{"message": "Approve the figures."}, ResourceType: "workflow_instance", ResourceID: "r1"}
	if got, want := run.EmailBody("https://app.example.com/", ""), "Approve the figures.\n\nOpen maverickbuilds.app: https://app.example.com/?open=workflow"; got != want {
		t.Errorf("run body = %q, want %q", got, want)
	}
	over := Message{Vars: map[string]string{"message": "Cancelled.", "open": "workflow/history"}, ResourceType: "workflow_instance"}
	if got, want := over.EmailBody("https://app.example.com", "Acme"), "Cancelled.\n\nOpen Acme: https://app.example.com/?open=workflow%2Fhistory"; got != want {
		t.Errorf("history body = %q, want %q", got, want)
	}
	other := Message{Vars: map[string]string{"message": "Access granted.", "open": "elsewhere"}, ResourceType: "workspace"}
	if got, want := other.ConsoleLink("https://app.example.com"), "https://app.example.com/"; got != want {
		t.Errorf("a page the console does not open gives %q, want the console itself %q", got, want)
	}
	if got := run.EmailBody("", ""); got != "Approve the figures." {
		t.Errorf("no CONSOLE_URL: body = %q, want the message alone", got)
	}
}

// A dispatcher built without a guarded client posts no webhook at all: it
// never falls back to a plain client that would reach the server's own
// network (2026-12-26).
func TestDispatcherWithoutAGuardedClientSendsNoWebhook(t *testing.T) {
	ctx := context.Background()
	store, pool, userID := setupStore(t)
	hits := 0
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	if _, err := store.UpdateSettings(ctx, tenantOf(t, store, userID), Settings{WebhookEnabled: true, WebhookURL: srv.URL}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Notify(ctx, userID, "workflow_step_notification",
		map[string]string{"subject": "Approval needed", "message": "x"}, "workflow_instance", "wf-8"); err != nil {
		t.Fatal(err)
	}
	makeDue(t, pool)
	if _, err := (&Dispatcher{Store: store, Mailer: &fakeMailer{}, Log: logger.New("test")}).RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if hits != 0 {
		t.Fatalf("a webhook went out without a guarded client (%d)", hits)
	}
	if rows := outboundRows(t, pool); !strings.Contains(rows, "no guarded HTTP client") {
		t.Fatalf("the webhook row does not say why: %s", rows)
	}
}

// A security alert goes by e-mail although the tenant sends no e-mail: the
// owner's rule (2026-12-26). Anything else stays in the console.
func TestUrgentNotificationIsMailedWhateverTheTenantChose(t *testing.T) {
	store, pool, userID := setupStore(t)
	ctx := context.Background()
	if _, err := store.Notify(ctx, userID, "workflow_task", map[string]string{"subject": "A task"}, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := store.NotifyUrgent(ctx, userID, "security_failed_sign_ins", map[string]string{"subject": "5 failed sign-ins", "message": "m"}, "security_check", "x"); err != nil {
		t.Fatal(err)
	}
	var outbound string
	if err := pool.QueryRow(ctx, `SELECT string_agg(channel::text || ':' || template_id || ':' || urgent::text, ',') FROM notification.notification WHERE channel <> 'in_app'`).Scan(&outbound); err != nil {
		t.Fatal(err)
	}
	if outbound != "email:security_failed_sign_ins:true" {
		t.Fatalf("outbound rows: %q, want the urgent e-mail only", outbound)
	}
	makeDue(t, pool)
	mailer := &fakeMailer{}
	d := &Dispatcher{Store: store, Mailer: mailer, Log: logger.New("test")}
	if n, err := d.RunOnce(ctx); err != nil || n != 1 {
		t.Fatalf("delivered %d (%v), want 1", n, err)
	}
	if sent := mailer.all(); len(sent) != 1 || sent[0].To != "jo@example.test" || !strings.Contains(sent[0].Subject, "5 failed sign-ins") {
		t.Errorf("sent: %+v", sent)
	}
}

// The webhook's signing secret is stored sealed under the deployment's key
// (2026-12-27), and opens again for the dispatcher.
func TestWebhookSecretIsStoredSealed(t *testing.T) {
	t.Setenv(secretbox.EnvVar, strings.Repeat("k", secretbox.MinKeyLength))
	ctx := context.Background()
	store, pool, userID := setupStore(t)
	tenant := tenantOf(t, store, userID)
	if _, err := store.UpdateSettings(ctx, tenant, Settings{WebhookEnabled: true, WebhookURL: "https://hooks.example.test/x", WebhookSecret: "first"}); err != nil {
		t.Fatal(err)
	}
	var raw string
	if err := pool.QueryRow(ctx, `SELECT webhook_secret FROM notification.settings WHERE customer_id = $1::uuid`, tenant).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(raw, secretbox.Prefix) || strings.Contains(raw, "first") {
		t.Fatalf("stored as %q, want it sealed", raw)
	}
	if got, _, err := store.GetSettings(ctx, tenant); err != nil || got.webhookSecretValue != "first" {
		t.Fatalf("opened as %q (%v)", got.webhookSecretValue, err)
	}
}

// A producer's shorter text for delivery outside the console goes in mail and
// webhooks; the console keeps the full text. A linked resource's mail opens it
// by its id alone (UX-04).
// Requirements: UX-04
func TestExternalTextAndResourceLink(t *testing.T) {
	m := Message{Vars: map[string]string{"subject": "Revenue fell in Germany", "message": "Down 12% on the plan.",
		"external_subject": "The AI Advisor has a finding for you", "external_message": "A risk about Demand."},
		ResourceType: "advisor_insight", ResourceID: "i-1"}
	if got := m.Subject(); got != "The AI Advisor has a finding for you" {
		t.Errorf("subject = %q", got)
	}
	if got, want := m.EmailBody("https://app.example.com", ""), "A risk about Demand.\n\nOpen maverickbuilds.app: https://app.example.com/?resource=advisor_insight&id=i-1"; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
	plain := Message{Vars: map[string]string{"subject": "Approve", "message": "Approve the figures."}}
	if plain.Subject() != "Approve" || plain.Body() != "Approve the figures." {
		t.Errorf("without external text: %q %q", plain.Subject(), plain.Body())
	}
}
