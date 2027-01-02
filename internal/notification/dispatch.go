package notification

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/mail"
	"net/smtp"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/rs/zerolog"

	"github.com/mavericks-engine/mavericks/pkg/wake"
)

// Outbound delivery.
//
// A notification on the email or webhook channel is written pending and left
// for the dispatcher, which claims due rows, delivers them and records the
// outcome. Delivery is at-least-once with a bounded number of attempts: a
// notification nobody could deliver becomes 'failed' with the reason on the
// row, never a silent gap.

// MaxAttempts is how often one notification is retried before it is failed.
const MaxAttempts = 5

// backoff is the delay before attempt n+1 (1 min, 5, 15, 60, then give up).
func backoff(attempts int) time.Duration {
	switch attempts {
	case 1:
		return time.Minute
	case 2:
		return 5 * time.Minute
	case 3:
		return 15 * time.Minute
	default:
		return time.Hour
	}
}

// Message is one notification ready to leave the platform.
type Message struct {
	ID           string
	Channel      string // "email" or "webhook"
	RecipientID  string
	Email        string
	DisplayName  string
	TemplateID   string
	Vars         map[string]string
	ResourceType string
	ResourceID   string
	CreatedAt    time.Time
	// OtherTenant is set when the message is the news of a tenant other
	// than the recipient's own (CustomerOf): it then leaves under the
	// platform's name, never the brand of the recipient's tenant
	// (BrandName), which had nothing to do with it.
	OtherTenant bool
	// Urgent is an alert that goes by e-mail whatever the tenant chose for
	// e-mail (NotifyUrgent).
	Urgent bool
}

// Subject is the notification's subject line, falling back to something
// readable when a producer did not set one.
func (m Message) Subject() string { return m.SubjectFor("") }

// SubjectFor is Subject with the tenant's own name in the fallback when the
// tenant is white-labelled.
//
// A producer may give shorter text for delivery outside the console
// (external_subject, external_message): mail and webhooks then carry it,
// and only the console shows the full text (UX-04: what leaves the server
// says as little as it can). Without it, both carry the same text.
func (m Message) SubjectFor(brand string) string {
	if s := strings.TrimSpace(m.Vars["external_subject"]); s != "" {
		return s
	}
	if s := strings.TrimSpace(m.Vars["subject"]); s != "" {
		return s
	}
	if brand != "" {
		return "Notification from " + brand
	}
	return "Notification from " + PlatformName
}

// PlatformName is how outbound mail names the sender when the recipient's
// tenant is not white-labelled.
const PlatformName = "maverickbuilds.app"

// Body is the notification's text.
func (m Message) Body() string {
	if b := strings.TrimSpace(m.Vars["external_message"]); b != "" {
		return b
	}
	if b := strings.TrimSpace(m.Vars["message"]); b != "" {
		return b
	}
	return m.Subject()
}

// ConsoleViews are the console pages a notification may open
// (?open=…), each a view of the Workflow page; the console reads the same
// list (web/src/router/sections.ts, OPEN_VIEWS).
var ConsoleViews = map[string]bool{"workflow": true, "workflow/history": true}

// LinkedResources are the resources a notification's mail opens directly
// (?resource=…&id=…), as clicking it in the console does; the console reads
// the same list (web/src/router/sections.ts, LINKED_RESOURCES). The link
// carries ids only.
var LinkedResources = map[string]bool{"advisor_insight": true, "advisor_digest": true}

// ConsoleLink is where the notification's e-mail sends its reader: the
// console at consoleURL, opened on the page its "open" var names — a run's
// news opens the Workflow page when the producer named none. "" when the
// deployment has no console address (CONSOLE_URL).
func (m Message) ConsoleLink(consoleURL string) string {
	base := strings.TrimRight(strings.TrimSpace(consoleURL), "/")
	if base == "" {
		return ""
	}
	view := m.Vars["open"]
	if view == "" && LinkedResources[m.ResourceType] && m.ResourceID != "" {
		return base + "/?resource=" + url.QueryEscape(m.ResourceType) + "&id=" + url.QueryEscape(m.ResourceID)
	}
	if view == "" && m.ResourceType == "workflow_instance" {
		view = "workflow"
	}
	if !ConsoleViews[view] {
		return base + "/"
	}
	return base + "/?open=" + url.QueryEscape(view)
}

// EmailBody is Body, ending with a link to the console (ConsoleLink) under
// the name the mail is sent as. Until 2026-11-20 a mail held the message
// alone: its reader had to find the workspace and the run themselves.
func (m Message) EmailBody(consoleURL, brand string) string {
	link := m.ConsoleLink(consoleURL)
	if link == "" {
		return m.Body()
	}
	name := brand
	if name == "" {
		name = PlatformName
	}
	return m.Body() + "\n\nOpen " + name + ": " + link
}

// Mailer sends one e-mail. The interface exists so the dispatcher can be
// tested without an SMTP server.
type Mailer interface {
	Send(ctx context.Context, to, displayName, subject, body string) error
}

// SMTPConfig is the deployment's mail relay, read from the environment by
// cmd/gateway. Host empty means "no mail relay configured", and the
// dispatcher then fails e-mail notifications with that reason rather than
// pretending to deliver them.
type SMTPConfig struct {
	Host     string
	Port     int
	Username string
	Password string
	From     string
}

// ImplicitTLSPort is the one port on which the relay expects TLS from the
// first byte (SMTPS). Every other port starts in clear and upgrades with
// STARTTLS when the relay offers it, which net/smtp does on its own and
// which PLAIN authentication requires. The backup watchdog's curl draws
// the same line.
const ImplicitTLSPort = 465

// SMTPMailer delivers through a standard SMTP relay.
type SMTPMailer struct{ Cfg SMTPConfig }

// NewMailer returns nil when no relay is configured, which the dispatcher
// treats as "e-mail cannot be delivered here".
func NewMailer(cfg SMTPConfig) Mailer {
	if strings.TrimSpace(cfg.Host) == "" {
		return nil
	}
	if cfg.Port == 0 {
		cfg.Port = 587
	}
	if cfg.From == "" {
		cfg.From = "mavericks@localhost"
	}
	return &SMTPMailer{Cfg: cfg}
}

func (m *SMTPMailer) Send(ctx context.Context, to, displayName, subject, body string) error {
	return m.SendAs(ctx, "", to, displayName, subject, body)
}

// SendAs is Send with a display name on the From header, so a
// white-labelled tenant's mail arrives as "Acme Planning <relay address>".
func (m *SMTPMailer) SendAs(ctx context.Context, fromName, to, displayName, subject, body string) error {
	addr := fmt.Sprintf("%s:%d", m.Cfg.Host, m.Cfg.Port)
	msg := m.message(fromName, to, displayName, subject, body)
	var auth smtp.Auth
	if m.Cfg.Username != "" {
		auth = smtp.PlainAuth("", m.Cfg.Username, m.Cfg.Password, m.Cfg.Host)
	}
	// net/smtp has no context support; the deadline is the caller's timeout
	// around the whole dispatch pass.
	done := make(chan error, 1)
	go func() {
		if m.Cfg.Port == ImplicitTLSPort {
			done <- sendImplicitTLS(ctx, addr, m.Cfg.Host, auth, m.Cfg.From, to, []byte(msg))
			return
		}
		done <- smtp.SendMail(addr, auth, m.Cfg.From, []string{to}, []byte(msg))
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// headerText is s on one line. Names and subjects are people's own words: a
// line break in one would end the header and start another, or the body.
func headerText(s string) string {
	return strings.Join(strings.FieldsFunc(s, unicode.IsControl), " ")
}

// message is the mail as it goes to the relay. net/smtp itself refuses a line
// break in the two addresses.
func (m *SMTPMailer) message(fromName, to, displayName, subject, body string) string {
	recipient := to
	if name := headerText(displayName); name != "" {
		recipient = (&mail.Address{Name: name, Address: to}).String()
	}
	// The From header always carries a display name: the tenant's own when
	// white-labelled, the platform's otherwise — a bare address is what a
	// mail client shows as the sender, and it reads like a machine.
	if fromName == "" {
		fromName = PlatformName
	}
	from := fmt.Sprintf("%q <%s>", headerText(fromName), m.Cfg.From)
	return strings.Join([]string{
		"From: " + from,
		"To: " + recipient,
		"Subject: " + headerText(subject),
		"MIME-Version: 1.0",
		"Content-Type: text/plain; charset=UTF-8",
		"Date: " + time.Now().Format(time.RFC1123Z),
		"",
		body,
	}, "\r\n")
}

// sendImplicitTLS is smtp.SendMail over a connection that is TLS from the
// start, which is what a relay on 465 expects; SendMail itself would send
// EHLO in clear and be cut off.
func sendImplicitTLS(ctx context.Context, addr, host string, auth smtp.Auth, from, to string, msg []byte) error {
	dialer := &tls.Dialer{Config: &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	defer conn.Close() //nolint:errcheck
	c, err := smtp.NewClient(conn, host)
	if err != nil {
		return err
	}
	defer c.Close() //nolint:errcheck
	if auth != nil {
		if err := c.Auth(auth); err != nil {
			return err
		}
	}
	if err := c.Mail(from); err != nil {
		return err
	}
	if err := c.Rcpt(to); err != nil {
		return err
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write(msg); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return c.Quit()
}

// webhookPayload is the JSON a webhook receiver gets. Stable by contract:
// receivers parse it.
type webhookPayload struct {
	ID           string            `json:"id"`
	Template     string            `json:"template_id"`
	Subject      string            `json:"subject"`
	Message      string            `json:"message"`
	Recipient    string            `json:"recipient_user_id"`
	Email        string            `json:"recipient_email,omitempty"`
	ResourceType string            `json:"resource_type,omitempty"`
	ResourceID   string            `json:"resource_id,omitempty"`
	Vars         map[string]string `json:"vars"`
	CreatedAt    time.Time         `json:"created_at"`
}

// brandTenantOf is the tenant whose brand BrandName puts on the recipient's
// mail, resolved as ee/branding EmailNameForUser resolves it: the account's
// own tenant, else that of the first workspace it was given a role in. ""
// when there is none.
func (s *Store) brandTenantOf(ctx context.Context, userID string) string {
	var cid string
	_ = s.db.QueryRow(ctx, `
		SELECT COALESCE(u.customer_id::text, (
		    SELECT w.customer_id::text FROM identity.role_assignment ra JOIN core.workspace w ON w.id = ra.workspace_id
		    WHERE ra.user_id = u.id ORDER BY ra.assigned_at LIMIT 1), '')
		FROM identity."user" u WHERE u.id = $1::uuid`, userID).Scan(&cid)
	return cid
}

// Dispatcher delivers the outbound notifications of one database.
type Dispatcher struct {
	Store  *Store
	Mailer Mailer
	// HTTP delivers webhooks. It must refuse destinations inside the
	// server's own network (the gateway passes integration.NewSafeClient,
	// the REST connectors' guarded client); nil refuses every webhook, so a
	// dispatcher built without one never posts through an unguarded client.
	HTTP *http.Client
	Log  zerolog.Logger
	// Batch is how many notifications one pass claims (default 50).
	Batch int
	// BrandName, when set, names the recipient's tenant on outbound mail
	// (the subject fallback and the sender's display name) — white-labelling.
	// It receives the recipient's user id; the tenant is resolved from it,
	// so a message that is another tenant's news is sent without it
	// (Message.OtherTenant).
	BrandName func(ctx context.Context, recipientUserID string) string
	// Gate paces Run: nil is a plain timer (see pkg/wake).
	Gate wake.Gate
	// ConsoleURL is the console's address (CONSOLE_URL); a mail ends with a
	// link to it (Message.EmailBody). Empty: no link.
	ConsoleURL string
}

// BrandedMailer is a Mailer that can send under a display name.
type BrandedMailer interface {
	SendAs(ctx context.Context, fromName, to, displayName, subject, body string) error
}

// errNoWebhookClient: a dispatcher without a guarded client sends no webhook.
var errNoWebhookClient = errors.New("webhooks are not delivered: this dispatcher has no guarded HTTP client")

// Run delivers every due notification, then repeats on interval until ctx
// ends. One of these runs per database.
func (d *Dispatcher) Run(ctx context.Context, interval time.Duration) {
	wake.Loop(ctx, wake.OrTimer(d.Gate), interval, func(ctx context.Context) bool {
		n, err := d.RunOnce(ctx)
		if err != nil && ctx.Err() == nil {
			d.Log.Warn().Err(err).Msg("notification dispatch pass failed")
		}
		return n > 0
	})
}

// NextRetryAt is when the next pending delivery is due, for the tenant's
// Waker; the zero time when none is pending.
func (s *Store) NextRetryAt(ctx context.Context) (time.Time, error) {
	var next *time.Time
	err := s.db.QueryRow(ctx, `
		SELECT min(next_attempt_at) FROM notification.notification
		WHERE status = 'pending' AND channel <> 'in_app'`).Scan(&next)
	if err != nil || next == nil {
		return time.Time{}, err
	}
	return *next, nil
}

// RunOnce delivers one batch and reports how many were delivered.
func (d *Dispatcher) RunOnce(ctx context.Context) (int, error) {
	batch := d.Batch
	if batch <= 0 {
		batch = 50
	}
	msgs, err := d.Store.claimOutbound(ctx, batch)
	if err != nil {
		return 0, err
	}
	if len(msgs) == 0 {
		return 0, nil
	}
	// Each message is delivered by its own tenant's settings — the webhook
	// URL above all (migration 091) — resolved once per tenant per pass.
	perTenant := map[string]Settings{}
	brandOf := map[string]string{}
	delivered := 0
	for _, m := range msgs {
		cid := d.Store.CustomerOf(ctx, m.RecipientID, m.ResourceType, m.ResourceID)
		if d.BrandName != nil && m.Channel == "email" {
			brandTenant, ok := brandOf[m.RecipientID]
			if !ok {
				brandTenant = d.Store.brandTenantOf(ctx, m.RecipientID)
				brandOf[m.RecipientID] = brandTenant
			}
			m.OtherTenant = brandTenant != cid
		}
		settings, ok := perTenant[cid]
		if !ok && cid != "" {
			var err error
			settings, _, err = d.Store.Effective(ctx, cid, DeploymentDefaults)
			if err != nil {
				return delivered, err
			}
			perTenant[cid] = settings
		} // a message whose tenant is gone has every channel off and fails with that reason
		if dErr := d.deliver(ctx, settings, m); dErr != nil {
			if rErr := d.Store.recordFailure(ctx, m.ID, dErr.Error()); rErr != nil {
				d.Log.Warn().Err(rErr).Str("notification", m.ID).Msg("recording a delivery failure failed")
			}
			d.Log.Warn().Err(dErr).Str("notification", m.ID).Str("channel", m.Channel).Msg("notification delivery failed")
			continue
		}
		if rErr := d.Store.recordDelivered(ctx, m.ID); rErr != nil {
			d.Log.Warn().Err(rErr).Str("notification", m.ID).Msg("recording a delivery failed")
			continue
		}
		delivered++
	}
	return delivered, nil
}

func (d *Dispatcher) deliver(ctx context.Context, settings Settings, m Message) error {
	switch m.Channel {
	case "email":
		if !settings.EmailEnabled && !m.Urgent {
			return fmt.Errorf("e-mail notifications are turned off")
		}
		if d.Mailer == nil {
			return fmt.Errorf("no mail relay is configured for this deployment (SMTP_HOST)")
		}
		if m.Email == "" {
			return fmt.Errorf("recipient has no e-mail address")
		}
		brand := ""
		if d.BrandName != nil && !m.OtherTenant {
			brand = d.BrandName(ctx, m.RecipientID)
		}
		body := m.EmailBody(d.ConsoleURL, brand)
		if bm, ok := d.Mailer.(BrandedMailer); ok && brand != "" {
			return bm.SendAs(ctx, brand, m.Email, m.DisplayName, m.SubjectFor(brand), body)
		}
		return d.Mailer.Send(ctx, m.Email, m.DisplayName, m.SubjectFor(brand), body)
	case "webhook":
		if !settings.WebhookEnabled || settings.WebhookURL == "" {
			return fmt.Errorf("webhook notifications are turned off")
		}
		return d.postWebhook(ctx, settings, m)
	default:
		return fmt.Errorf("channel %q has no sender", m.Channel)
	}
}

func (d *Dispatcher) postWebhook(ctx context.Context, settings Settings, m Message) error {
	body, err := json.Marshal(webhookPayload{
		ID: m.ID, Template: m.TemplateID, Subject: m.Subject(), Message: m.Body(),
		Recipient: m.RecipientID, Email: m.Email,
		ResourceType: m.ResourceType, ResourceID: m.ResourceID,
		Vars: m.Vars, CreatedAt: m.CreatedAt,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, settings.WebhookURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "mavericks-engine")
	// Let a receiver prove the delivery came from this deployment.
	if secret := settings.webhookSecretValue; secret != "" {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(body)
		req.Header.Set("X-Mavericks-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	}
	if d.HTTP == nil {
		return errNoWebhookClient
	}
	resp, err := d.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close() //nolint:errcheck
	// Read a little of the body so a failure names what the receiver said.
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("webhook returned %d: %s", resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
	return nil
}

// ── store helpers for the dispatcher ────────────────────────────────────────

// claimOutbound takes the next due pending notifications off the outbound
// channels and pushes their next attempt out, so a second dispatcher (another
// gateway replica) does not pick up the same rows. Claiming and delivering
// are separate: a crash after claiming costs a delay, never a duplicate
// storm.
func (s *Store) claimOutbound(ctx context.Context, limit int) ([]Message, error) {
	// Mail and posts queued for someone since disabled are not sent: their
	// rows fail, saying why (Notify queues nothing new for them).
	if _, err := s.db.Exec(ctx, `
		UPDATE notification.notification n
		SET status = 'failed', last_error = 'the recipient''s account is disabled'
		FROM identity.user u
		WHERE u.id = n.recipient_user_id AND u.disabled_at IS NOT NULL
		  AND n.status = 'pending' AND n.channel <> 'in_app'`); err != nil {
		return nil, fmt.Errorf("drop disabled recipients' notifications: %w", err)
	}
	rows, err := s.db.Query(ctx, `
		WITH due AS (
		    SELECT id FROM notification.notification
		    WHERE status = 'pending' AND channel <> 'in_app' AND next_attempt_at <= now()
		    ORDER BY next_attempt_at
		    LIMIT $1
		    FOR UPDATE SKIP LOCKED
		)
		UPDATE notification.notification n
		SET attempts = n.attempts + 1, next_attempt_at = now() + interval '5 minutes'
		FROM due
		WHERE n.id = due.id
		RETURNING n.id::text, n.channel::text, n.recipient_user_id::text, n.template_id,
		          n.template_vars, COALESCE(n.resource_type,''), COALESCE(n.resource_id,''), n.created_at,
		          COALESCE((SELECT email FROM identity.user u WHERE u.id = n.recipient_user_id), ''),
		          COALESCE((SELECT display_name FROM identity.user u WHERE u.id = n.recipient_user_id), ''),
		          n.urgent
	`, limit)
	if err != nil {
		return nil, fmt.Errorf("claim outbound notifications: %w", err)
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		var m Message
		var varsJSON []byte
		if err := rows.Scan(&m.ID, &m.Channel, &m.RecipientID, &m.TemplateID, &varsJSON,
			&m.ResourceType, &m.ResourceID, &m.CreatedAt, &m.Email, &m.DisplayName, &m.Urgent); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(varsJSON, &m.Vars)
		if m.Vars == nil {
			m.Vars = map[string]string{}
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) recordDelivered(ctx context.Context, id string) error {
	_, err := s.db.Exec(ctx, `
		UPDATE notification.notification
		SET status = 'delivered', delivered_at = now(), last_error = ''
		WHERE id = $1::uuid`, id)
	return err
}

// recordFailure schedules the next attempt, or gives up once MaxAttempts is
// reached, keeping the reason on the row either way.
func (s *Store) recordFailure(ctx context.Context, id, reason string) error {
	var attempts int
	if err := s.db.QueryRow(ctx,
		`SELECT attempts FROM notification.notification WHERE id = $1::uuid`, id).Scan(&attempts); err != nil {
		return err
	}
	if attempts >= MaxAttempts {
		_, err := s.db.Exec(ctx, `
			UPDATE notification.notification SET status = 'failed', last_error = $2
			WHERE id = $1::uuid`, id, reason)
		return err
	}
	_, err := s.db.Exec(ctx, `
		UPDATE notification.notification SET last_error = $2, next_attempt_at = now() + $3::interval
		WHERE id = $1::uuid`, id, reason, backoff(attempts).String())
	return err
}
