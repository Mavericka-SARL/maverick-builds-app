// Package advisor is the AI Advisor service's reasoning
// (docs/ADVISOR_FORECASTING_PLAN.md, stage 7): a chat turn's loop of AI calls
// and tools. The service holds no database and no stored key: the gateway
// hands it the turn's key with the job, gives it the turn's context, runs every
// tool as the person, and checks the answer's figures before anyone sees it.
package advisor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/mavericks-engine/mavericks/internal/aiassistant/providers"
)

// Gateway is what a turn asks of the gateway.
type Gateway interface {
	// Context is the turn's starting point.
	Context(ctx context.Context) (*TurnContext, error)
	// TakeCall takes one AI call from the turn's bounds and the limits; a
	// refusal is a *Refused.
	TakeCall(ctx context.Context, last providers.Usage) error
	// Tool runs one tool as the person: its result, or the error it gave.
	Tool(ctx context.Context, name string, args json.RawMessage) (result json.RawMessage, toolErr string, err error)
	// Check returns the figures of text that no evidence supports.
	Check(ctx context.Context, text string) ([]string, error)
	// Answer gives the turn's answer; the gateway decides whether it is shown
	// or held back, and the turn ends.
	Answer(ctx context.Context, text string, usage Usage) (string, error)
	// Fail ends the turn without an answer, saying why to the person.
	Fail(ctx context.Context, code, msg string) error
	// Progress says what the turn is doing now.
	Progress(step string)
}

// Refused is a call the gateway did not allow: over a limit or a bound.
type Refused struct{ Msg string }

func (r *Refused) Error() string { return r.Msg }

// TurnContext is the gateway's /advisor/context answer.
type TurnContext struct {
	// Kind is "chat_turn", or "describe_model" for a model's description.
	Kind   string `json:"kind"`
	Person struct {
		Name  string   `json:"name"`
		Roles []string `json:"roles"`
	} `json:"person"`
	Model struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"model"`
	Now       time.Time `json:"now"`
	Knowledge string    `json:"knowledge"`
	Documents []struct {
		ID            string `json:"id"`
		Title         string `json:"title"`
		Version       int    `json:"version"`
		EffectiveFrom string `json:"effective_from"`
	} `json:"documents"`
	Memory []struct {
		Kind     string `json:"kind"`
		KindName string `json:"kind_name"`
		Text     string `json:"text"`
	} `json:"memory"`
	// Feedback is what this person thought of the Advisor's advice (MEM-02):
	// their latest verdicts with their reasons, and how many of each in the
	// last year.
	Feedback struct {
		Items []struct {
			Subject    string    `json:"subject"`
			Verdict    string    `json:"verdict"`
			Reason     string    `json:"reason"`
			Correction string    `json:"correction"`
			About      string    `json:"about"`
			CreatedAt  time.Time `json:"created_at"`
		} `json:"items"`
		Counts map[string]int `json:"counts"`
	} `json:"feedback"`
	OpenedWith json.RawMessage `json:"opened_with"`
	History    []struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	} `json:"history"`
	Question  string `json:"question"`
	Proposals []struct {
		ID     string `json:"id"`
		Kind   string `json:"kind"`
		Title  string `json:"title"`
		Status string `json:"status"`
		JobID  string `json:"job_id"`
		Note   string `json:"note"`
	} `json:"proposals"`
	// Runs are the conversation's forecasts and optimisations, newest first,
	// by job id (for save_forecast and the *_result tools).
	Runs []struct {
		JobID   string `json:"job_id"`
		Kind    string `json:"kind"`
		Metric  string `json:"metric"`
		From    string `json:"from"`
		To      string `json:"to"`
		Periods int    `json:"periods"`
		Limit   string `json:"limit"`
	} `json:"runs"`
	Policy []struct {
		Action string `json:"action"`
		Name   string `json:"name"`
		Mode   string `json:"mode"`
	} `json:"policy"`
	Tools  []providers.ToolDef `json:"tools"`
	Limits struct {
		Calls   int `json:"calls"`
		Tools   int `json:"tools"`
		Seconds int `json:"seconds"`
	} `json:"limits"`
}

// Usage is what a turn's AI calls cost, in tokens.
type Usage struct {
	Calls        int    `json:"calls"`
	InputTokens  int64  `json:"input_tokens"`
	OutputTokens int64  `json:"output_tokens"`
	CachedTokens int64  `json:"cached_tokens"`
	Model        string `json:"model"`
}

// HTTPGateway is a Gateway over the gateway's service port, for one held job.
type HTTPGateway struct {
	Base, Token, JobID string
	Client             *http.Client

	mu       sync.Mutex
	grant    string
	progress string
}

// NewHTTPGateway binds the service port at base to one job and its grant.
func NewHTTPGateway(base, token, jobID, grant string, client *http.Client) *HTTPGateway {
	return &HTTPGateway{Base: strings.TrimRight(base, "/"), Token: token, JobID: jobID, Client: client, grant: grant}
}

func (g *HTTPGateway) post(ctx context.Context, path string, body any) (int, []byte, error) {
	buf, err := json.Marshal(body)
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.Base+"/jobs/"+g.JobID+path, bytes.NewReader(buf))
	if err != nil {
		return 0, nil, err
	}
	g.mu.Lock()
	grant := g.grant
	g.mu.Unlock()
	req.Header.Set("Authorization", "Bearer "+g.Token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Run-Grant", grant)
	resp, err := g.Client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close() //nolint:errcheck
	out, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	return resp.StatusCode, out, err
}

func errorOf(body []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &e) == nil && e.Error != "" {
		return e.Error
	}
	return strings.TrimSpace(string(body))
}

func (g *HTTPGateway) Context(ctx context.Context) (*TurnContext, error) {
	status, body, err := g.post(ctx, "/advisor/context", map[string]any{})
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, &Refused{Msg: errorOf(body)}
	}
	var tc TurnContext
	return &tc, json.Unmarshal(body, &tc)
}

func (g *HTTPGateway) TakeCall(ctx context.Context, last providers.Usage) error {
	status, body, err := g.post(ctx, "/advisor/call", last)
	if err != nil {
		return err
	}
	switch status {
	case http.StatusOK:
		return nil
	case http.StatusTooManyRequests, http.StatusServiceUnavailable, http.StatusForbidden:
		return &Refused{Msg: errorOf(body)}
	}
	return fmt.Errorf("taking an AI call answered %d: %s", status, errorOf(body))
}

func (g *HTTPGateway) Tool(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, string, error) {
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	status, body, err := g.post(ctx, "/advisor/tool", map[string]any{"name": name, "arguments": args})
	if err != nil {
		return nil, "", err
	}
	if status != http.StatusOK {
		// Refused by the gateway (a bound, an unknown tool): the AI is told.
		return nil, errorOf(body), nil
	}
	var out struct {
		Result json.RawMessage `json:"result"`
		Error  string          `json:"error"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, "", err
	}
	return out.Result, out.Error, nil
}

func (g *HTTPGateway) Check(ctx context.Context, text string) ([]string, error) {
	status, body, err := g.post(ctx, "/advisor/answer", map[string]any{"text": text, "dry_run": true})
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("checking the answer answered %d: %s", status, errorOf(body))
	}
	var out struct {
		Unsupported []string `json:"unsupported"`
	}
	return out.Unsupported, json.Unmarshal(body, &out)
}

func (g *HTTPGateway) Answer(ctx context.Context, text string, usage Usage) (string, error) {
	status, body, err := g.post(ctx, "/advisor/answer", map[string]any{"text": text, "usage": usage})
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("giving the answer answered %d: %s", status, errorOf(body))
	}
	var out struct {
		Status string `json:"status"`
	}
	return out.Status, json.Unmarshal(body, &out)
}

func (g *HTTPGateway) Fail(ctx context.Context, code, msg string) error {
	status, body, err := g.post(ctx, "/finish", map[string]any{"status": "failed", "error_code": code, "error": msg})
	if err != nil {
		return err
	}
	if status != http.StatusOK && status != http.StatusConflict {
		return fmt.Errorf("finish answered %d: %s", status, errorOf(body))
	}
	return nil
}

func (g *HTTPGateway) Progress(step string) {
	g.mu.Lock()
	changed := g.progress != step
	g.progress = step
	g.mu.Unlock()
	if changed {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = g.renew(ctx)
	}
}

// renew keeps the job's lease, and with it the grant, and says what the turn
// is doing. It reports a job the gateway asked to stop.
func (g *HTTPGateway) renew(ctx context.Context) error {
	g.mu.Lock()
	progress := g.progress
	g.mu.Unlock()
	body := map[string]any{}
	if progress != "" {
		body["progress"] = map[string]string{"step": progress}
	}
	status, out, err := g.post(ctx, "/lease", body)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("renewing the lease answered %d: %s", status, errorOf(out))
	}
	var ans struct {
		Grant  string `json:"grant"`
		Cancel bool   `json:"cancel"`
	}
	if err := json.Unmarshal(out, &ans); err != nil {
		return err
	}
	g.mu.Lock()
	if ans.Grant != "" {
		g.grant = ans.Grant
	}
	g.mu.Unlock()
	if ans.Cancel {
		return errCancelled
	}
	return nil
}

var errCancelled = errors.New("the turn was cancelled")

// KeepLease renews the lease every interval until ctx ends, and cancels the
// turn (through stop) when the gateway asks or the job is lost.
func (g *HTTPGateway) KeepLease(ctx context.Context, interval time.Duration, stop context.CancelFunc) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			err := g.renew(rctx)
			cancel()
			if errors.Is(err, errCancelled) || (err != nil && strings.Contains(err.Error(), "answered 409")) {
				stop()
				return
			}
		}
	}
}
