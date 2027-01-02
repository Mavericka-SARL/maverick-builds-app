// The AI Advisor (docs/ADVISOR_FORECASTING_PLAN.md): an optional service.
//
// Like the Forecasting Engine it has no database and no sealing key: it holds
// the gateway's service address (GATEWAY_SERVICE_URL) and its token
// (ADVISOR_TOKEN), asks the gateway for work, reads as the person a job runs
// for, and gives its result back (internal/gateway/services.go). This first
// version connects, is seen by the gateway as running, and answers health
// checks. Since stage 7 it answers chat turns (internal/advisor), several at
// once (ADVISOR_CONCURRENCY, 8 by default); any other job kind it ends, saying
// so.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/rs/zerolog"

	"github.com/mavericks-engine/mavericks/internal/advisor"

	"github.com/mavericks-engine/mavericks/pkg/logger"
)

var version = "0.1.0-dev"

type state struct {
	gatewayOK   atomic.Bool
	lastContact atomic.Int64 // unix seconds
	lastError   atomic.Value // string
}

func main() {
	log := logger.New("advisor")
	base := strings.TrimRight(os.Getenv("GATEWAY_SERVICE_URL"), "/")
	token := os.Getenv("ADVISOR_TOKEN")
	if base == "" || token == "" {
		log.Fatal().Msg("GATEWAY_SERVICE_URL and ADVISOR_TOKEN are both needed: the gateway's service address and the token it was given")
	}
	if v := os.Getenv("SERVICE_VERSION"); v != "" {
		version = v
	}
	workerID := os.Getenv("WORKER_ID")
	if workerID == "" {
		workerID, _ = os.Hostname()
	}
	port := 8080
	if p, err := strconv.Atoi(os.Getenv("PORT")); err == nil && p > 0 {
		port = p
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	st := &state{}
	st.lastError.Store("")
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, st.snapshot())
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		code := http.StatusOK
		if !st.gatewayOK.Load() {
			code = http.StatusServiceUnavailable
		}
		writeJSON(w, code, st.snapshot())
	})
	srv := &http.Server{Addr: net.JoinHostPort("", strconv.Itoa(port)), Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal().Err(err).Msg("health listener")
		}
	}()

	c := &client{base: base + "/v1", token: token, http: &http.Client{Timeout: 60 * time.Second}}
	log.Info().Str("worker", workerID).Str("gateway", base).Str("version", version).Msg("AI Advisor started")
	loop(ctx, c, workerID, st, log)
	shut, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shut)
}

func (s *state) snapshot() map[string]any {
	since := any(nil)
	if t := s.lastContact.Load(); t > 0 {
		since = time.Now().Unix() - t
	}
	return map[string]any{"ok": true, "version": version, "gateway_ok": s.gatewayOK.Load(),
		"seconds_since_contact": since, "last_error": s.lastError.Load()}
}

// loop asks the gateway for work until ctx ends. Each request is held open up
// to 25 s, and is also how the gateway knows the Advisor is running.
func loop(ctx context.Context, c *client, workerID string, st *state, log zerolog.Logger) {
	backoff := 2 * time.Second
	n := 8
	if v, err := strconv.Atoi(os.Getenv("ADVISOR_CONCURRENCY")); err == nil && v > 0 {
		n = min(v, 64)
	}
	slots := make(chan struct{}, n)
	for range n {
		slots <- struct{}{}
	}
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-slots:
		}
		job, grant, err := c.claim(ctx, workerID)
		if err != nil {
			slots <- struct{}{}
			if ctx.Err() != nil {
				return
			}
			st.gatewayOK.Store(false)
			st.lastError.Store(err.Error())
			log.Warn().Err(err).Dur("retry_in", backoff).Msg("the gateway did not answer a claim")
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, 30*time.Second)
			continue
		}
		backoff = 2 * time.Second
		st.gatewayOK.Store(true)
		st.lastContact.Store(time.Now().Unix())
		st.lastError.Store("")
		if job == nil {
			slots <- struct{}{}
			continue
		}
		if (job.Kind != "chat_turn" && job.Kind != "describe_model" && job.Kind != "investigation") || job.AI == nil {
			// A kind this version does not run: the job ends, saying so,
			// rather than waiting for a worker that cannot do it.
			msg := fmt.Sprintf("this AI Advisor (%s) does not run %q jobs", version, job.Kind)
			if err := c.finish(ctx, job.ID, grant, "failed", "unsupported_kind", msg); err != nil {
				log.Warn().Err(err).Str("job", job.ID).Msg("could not report a job it does not run")
			}
			slots <- struct{}{}
			continue
		}
		go func() {
			defer func() { slots <- struct{}{} }()
			runTurn(ctx, c, job, grant, log)
		}()
	}
}

// runTurn answers one chat turn, keeping its lease while it runs.
func runTurn(ctx context.Context, c *client, job *claimedJob, grant string, log zerolog.Logger) {
	started := time.Now()
	gw := advisor.NewHTTPGateway(c.base, c.token, job.ID, grant, &http.Client{Timeout: 2 * time.Minute})
	tctx, stop := context.WithCancel(ctx)
	defer stop()
	go gw.KeepLease(tctx, 20*time.Second, stop)
	ai, err := advisor.Provider(job.AI.Provider, job.AI.APIKey)
	if err == nil {
		err = advisor.Run(tctx, gw, ai, job.AI.Model)
	}
	if err != nil {
		log.Warn().Err(err).Str("job", job.ID).Msg("a chat turn failed")
		fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		_ = gw.Fail(fctx, "advisor_error", "The AI Advisor could not finish this answer. Ask again.")
		return
	}
	log.Info().Str("job", job.ID).Dur("took", time.Since(started)).Msg("chat turn answered")
}

type client struct {
	base, token string
	http        *http.Client
}

type claimedJob struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	// AI is the key the job runs with, handed over for this run only.
	AI *struct {
		Provider string `json:"provider"`
		Model    string `json:"model"`
		APIKey   string `json:"api_key"`
	} `json:"-"`
}

func (c *client) post(ctx context.Context, path, grant string, body any) (int, []byte, error) {
	buf, err := json.Marshal(body)
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(buf))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	if grant != "" {
		req.Header.Set("X-Run-Grant", grant)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close() //nolint:errcheck
	out, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	return resp.StatusCode, out, err
}

func (c *client) claim(ctx context.Context, workerID string) (*claimedJob, string, error) {
	status, body, err := c.post(ctx, "/claim", "", map[string]any{"worker_id": workerID, "version": version,
		"info": map[string]any{"kinds": []string{}}, "wait_seconds": 25})
	if err != nil {
		return nil, "", err
	}
	switch status {
	case http.StatusNoContent:
		return nil, "", nil
	case http.StatusOK:
		var out struct {
			Job   claimedJob `json:"job"`
			Grant string     `json:"grant"`
			AI    *struct {
				Provider string `json:"provider"`
				Model    string `json:"model"`
				APIKey   string `json:"api_key"`
			} `json:"ai"`
		}
		if err := json.Unmarshal(body, &out); err != nil {
			return nil, "", err
		}
		out.Job.AI = out.AI
		return &out.Job, out.Grant, nil
	}
	return nil, "", fmt.Errorf("claim answered %d: %s", status, strings.TrimSpace(string(body)))
}

func (c *client) finish(ctx context.Context, jobID, grant, status, code, msg string) error {
	got, body, err := c.post(ctx, "/jobs/"+jobID+"/finish", grant, map[string]any{"status": status, "error_code": code, "error": msg})
	if err != nil {
		return err
	}
	if got != http.StatusOK {
		return fmt.Errorf("finish answered %d: %s", got, strings.TrimSpace(string(body)))
	}
	return nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
