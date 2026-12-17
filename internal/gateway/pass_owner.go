package gateway

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"

	"github.com/mavericks-engine/mavericks/internal/calculation"
	"github.com/mavericks-engine/mavericks/pkg/tenantdb"
)

// PassOwners is the gateway's calculation.PassRouter: one gateway owns a
// revision's passes, the others send theirs to it (calculation/route.go).
// Ownership is a claim in the revision's database (runtime.revision_owner,
// migration 215) with a lease its holder renews while the revision is in
// use; a gateway that cannot reach the holder takes the claim over and runs
// the pass itself. Ownership decides where a pass runs, never what it
// writes — the pass lock still runs a revision's passes one at a time — so
// every failure here falls back to running the pass where it was asked for.
//
// The gateways reach each other on an internal listener (InternalHandler),
// never exposed outside the cluster, each call carrying a token every
// gateway derives from the secret they share (InternalToken).
type PassOwners struct {
	id, addr, token string
	control         *pgxpool.Pool
	router          *tenantdb.Router
	client          *http.Client
	log             zerolog.Logger

	mu    sync.Mutex
	owned map[ownedRevision]*ownership
}

type ownedRevision struct{ customerID, revisionID string }

type ownership struct {
	pool     *pgxpool.Pool
	until    time.Time // the lease as last claimed or renewed
	lastPass time.Time
}

// Ownership timings: a claim lasts ownerLease; its holder renews it every
// ownerRenewEvery while a pass ran within ownerKeep, then lets it lapse.
var (
	ownerLease      = 60 * time.Second
	ownerRenewEvery = 20 * time.Second
	ownerKeep       = 30 * time.Minute
)

// NewPassOwners is the router of the gateway id, reachable at addr (its
// internal listener), calling the others with token. router is nil in
// shared mode (every revision in the control-plane database).
func NewPassOwners(id, addr, token string, control *pgxpool.Pool, router *tenantdb.Router, log zerolog.Logger) *PassOwners {
	return &PassOwners{id: id, addr: addr, token: token, control: control, router: router,
		client: &http.Client{Timeout: calculation.RecalcTimeout + 30*time.Second},
		log:    log.With().Str("component", "pass-owners").Logger(), owned: map[ownedRevision]*ownership{}}
}

// InternalToken is the token gateways call each other with: explicit when
// set (GATEWAY_INTERNAL_TOKEN), else derived from the secret every gateway
// holds (SECRETS_ENCRYPTION_KEY) under a label of its own, so no secret is
// provisioned for it and the derived value opens nothing else. "": none,
// and the gateways do not call each other.
func InternalToken(explicit, sharedSecret string) string {
	if explicit != "" {
		return explicit
	}
	if sharedSecret == "" {
		return ""
	}
	m := hmac.New(sha256.New, []byte(sharedSecret))
	m.Write([]byte("mavericks gateway internal listener v1"))
	return hex.EncodeToString(m.Sum(nil))
}

// Route implements calculation.PassRouter.
func (o *PassOwners) Route(ctx context.Context, ps calculation.PoolStore, modelID, revisionID string, req calculation.PassRequest) (bool, error) {
	pool := ps.Pool()
	key := ownedRevision{customerID: tenantdb.TenantFrom(ctx), revisionID: revisionID}
	if o.holds(key) {
		o.passed(key, pool, time.Time{})
		return false, nil
	}
	holder, addr, mine, err := o.claim(ctx, pool, revisionID)
	if err != nil {
		o.log.Warn().Err(err).Str("revision_id", revisionID).Msg("the revision's owner could not be read; the pass runs here")
		return false, nil
	}
	if mine {
		o.passed(key, pool, time.Now().Add(ownerLease))
		return false, nil
	}
	sent, err := o.send(ctx, addr, key.customerID, modelID, revisionID, req)
	if sent {
		return true, err
	}
	if errors.Is(err, errOwnerUnauthorized) {
		o.log.Error().Str("revision_id", revisionID).Str("owner", holder).Msg("the revision's owner refused this gateway's token: the gateways' GATEWAY_INTERNAL_TOKEN or SECRETS_ENCRYPTION_KEY differ; the pass runs here")
		return false, nil
	}
	// The owner did not take the pass (gone, or going): the revision is
	// taken over, while the claim is still that gateway's, and the pass runs
	// here.
	o.log.Warn().Err(err).Str("revision_id", revisionID).Str("owner", holder).Msg("the revision's owner did not take the pass; it runs here")
	if o.takeOver(ctx, pool, revisionID, holder) {
		o.passed(key, pool, time.Now().Add(ownerLease))
	}
	return false, nil
}

// holds reports whether this gateway's claim on key lasts long enough not
// to be renewed before a pass.
func (o *PassOwners) holds(key ownedRevision) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	w := o.owned[key]
	return w != nil && time.Until(w.until) > ownerLease/2
}

// passed records a pass on key, owned by this gateway (until: the lease
// claimed now; zero: unchanged).
func (o *PassOwners) passed(key ownedRevision, pool *pgxpool.Pool, until time.Time) {
	o.mu.Lock()
	defer o.mu.Unlock()
	w := o.owned[key]
	if w == nil {
		w = &ownership{pool: pool}
		o.owned[key] = w
	}
	w.lastPass = time.Now()
	if !until.IsZero() {
		w.until = until
	}
}

// claim takes revisionID for this gateway, or renews its claim, unless
// another gateway's claim lasts: mine, or the holder and its address.
func (o *PassOwners) claim(ctx context.Context, pool *pgxpool.Pool, revisionID string) (holder, addr string, mine bool, err error) {
	err = pool.QueryRow(ctx, `
		WITH c AS (
			INSERT INTO runtime.revision_owner AS o (revision_id, gateway, addr, lease_until)
			VALUES ($1::uuid, $2, $3, now() + make_interval(secs => $4))
			ON CONFLICT (revision_id) DO UPDATE
			SET gateway = EXCLUDED.gateway, addr = EXCLUDED.addr, lease_until = EXCLUDED.lease_until
			WHERE o.gateway = EXCLUDED.gateway OR o.lease_until < now()
			RETURNING gateway, addr)
		SELECT gateway, addr, true FROM c
		UNION ALL
		SELECT gateway, addr, false FROM runtime.revision_owner
		WHERE revision_id = $1::uuid AND NOT EXISTS (SELECT 1 FROM c)`,
		revisionID, o.id, o.addr, ownerLease.Seconds()).Scan(&holder, &addr, &mine)
	return holder, addr, mine, err
}

// takeOver claims revisionID from holder, a gateway that did not answer;
// false when another took it meanwhile.
func (o *PassOwners) takeOver(ctx context.Context, pool *pgxpool.Pool, revisionID, holder string) bool {
	tag, err := pool.Exec(ctx, `
		UPDATE runtime.revision_owner SET gateway = $2, addr = $3, lease_until = now() + make_interval(secs => $5)
		WHERE revision_id = $1::uuid AND gateway = $4`,
		revisionID, o.id, o.addr, holder, ownerLease.Seconds())
	return err == nil && tag.RowsAffected() == 1
}

// passCall is a pass sent to its revision's owner.
type passCall struct {
	CustomerID string                  `json:"customer_id"`
	ModelID    string                  `json:"model_id"`
	RevisionID string                  `json:"revision_id"`
	Request    calculation.PassRequest `json:"request"`
}

type passAnswer struct {
	Error string `json:"error,omitempty"`
}

// errOwnerRefused: the owner answered without running the pass;
// errOwnerUnauthorized: it refused this gateway's token (a configuration
// fault: the revision is not taken over from a gateway that is up).
var (
	errOwnerRefused      = errors.New("the owner refused the pass")
	errOwnerUnauthorized = errors.New("the owner refused this gateway's token")
)

// send runs the pass on the gateway at addr and waits for it: sent false
// when it did not take it (unreachable, shutting down, refusing the call).
func (o *PassOwners) send(ctx context.Context, addr, customerID, modelID, revisionID string, req calculation.PassRequest) (bool, error) {
	if addr == "" || o.token == "" {
		return false, errOwnerRefused
	}
	body, err := json.Marshal(passCall{CustomerID: customerID, ModelID: modelID, RevisionID: revisionID, Request: req})
	if err != nil {
		return false, err
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+"/internal/calc/pass", bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	hreq.Header.Set("Authorization", "Bearer "+o.token)
	hreq.Header.Set("Content-Type", "application/json")
	resp, err := o.client.Do(hreq)
	if err != nil {
		return false, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode == http.StatusUnauthorized {
		return false, errOwnerUnauthorized
	}
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("%w: %s %s", errOwnerRefused, resp.Status, strings.TrimSpace(string(raw)))
	}
	var a passAnswer
	if err := json.Unmarshal(raw, &a); err != nil {
		return true, fmt.Errorf("the owner's answer: %w", err)
	}
	if a.Error != "" {
		return true, errors.New(a.Error)
	}
	return true, nil
}

// passCallMax bounds a sent pass's body (a large delete's removed members).
const passCallMax = 64 << 20

// InternalHandler is the internal listener's handler: POST
// /internal/calc/pass runs a pass another gateway sent here, after its
// token; nothing else is served.
func (o *PassOwners) InternalHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /internal/calc/pass", func(w http.ResponseWriter, r *http.Request) {
		auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if o.token == "" || subtle.ConstantTimeCompare([]byte(auth), []byte(o.token)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var call passCall
		if err := json.NewDecoder(io.LimitReader(r.Body, passCallMax)).Decode(&call); err != nil || call.RevisionID == "" || call.ModelID == "" {
			http.Error(w, "bad pass", http.StatusBadRequest)
			return
		}
		ctx := r.Context()
		pool := o.control
		if call.CustomerID != "" {
			if o.router == nil {
				http.Error(w, "no tenant databases here", http.StatusServiceUnavailable)
				return
			}
			p, err := o.router.Pool(ctx, call.CustomerID)
			if err != nil {
				http.Error(w, "tenant database unavailable", http.StatusServiceUnavailable)
				return
			}
			pool = p
			ctx = tenantdb.WithScope(ctx, tenantdb.Scope{CustomerID: call.CustomerID, Pool: pool})
		}
		o.passed(ownedRevision{customerID: call.CustomerID, revisionID: call.RevisionID}, pool, time.Time{})
		err := calculation.NewScheduler(o.log, calculation.NewStore(pool)).RunRouted(ctx, call.ModelID, call.RevisionID, call.Request)
		var a passAnswer
		if err != nil {
			a.Error = err.Error()
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(a)
	})
	return mux
}

// Renew renews this gateway's claims every ownerRenewEvery until ctx ends,
// dropping those whose revision saw no pass within ownerKeep (their lease
// lapses) and those another gateway took.
func (o *PassOwners) Renew(ctx context.Context) {
	t := time.NewTicker(ownerRenewEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		o.renewOnce(ctx)
	}
}

func (o *PassOwners) renewOnce(ctx context.Context) {
	o.mu.Lock()
	due := make(map[ownedRevision]*ownership, len(o.owned))
	for k, w := range o.owned {
		if time.Since(w.lastPass) > ownerKeep {
			delete(o.owned, k)
			continue
		}
		due[k] = w
	}
	o.mu.Unlock()
	for k, w := range due {
		c, cancel := context.WithTimeout(ctx, 10*time.Second)
		tag, err := w.pool.Exec(c, `
			UPDATE runtime.revision_owner SET lease_until = now() + make_interval(secs => $3)
			WHERE revision_id = $1::uuid AND gateway = $2`, k.revisionID, o.id, ownerLease.Seconds())
		cancel()
		o.mu.Lock()
		if err == nil && tag.RowsAffected() == 1 {
			w.until = time.Now().Add(ownerLease)
		} else if err == nil {
			delete(o.owned, k) // another gateway holds it now
		}
		o.mu.Unlock()
	}
}

// Release gives up this gateway's claims (a gateway shutting down), so the
// next pass of each revision is claimed at once instead of after the lease.
func (o *PassOwners) Release(ctx context.Context) {
	o.mu.Lock()
	owned := o.owned
	o.owned = map[ownedRevision]*ownership{}
	o.mu.Unlock()
	for k, w := range owned {
		_, _ = w.pool.Exec(ctx, `DELETE FROM runtime.revision_owner WHERE revision_id = $1::uuid AND gateway = $2`, k.revisionID, o.id)
	}
}
