package gateway

// The AI Advisor's side of a chat turn, on the service port
// (docs/ADVISOR_FORECASTING_PLAN.md, stage 7): the turn's context, one AI
// call taken from the limits before each call, the tools run as the person,
// and the answer, whose figures are checked against the turn's evidence
// before the person sees it.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mavericks-engine/mavericks/internal/advisorfig"
	"github.com/mavericks-engine/mavericks/internal/aiassistant/providers"
	"github.com/mavericks-engine/mavericks/internal/reporting"
	"github.com/mavericks-engine/mavericks/internal/services"
)

// A turn's bounds (RUN-01): AI calls, tool calls and time.
const (
	advisorMaxCalls = 12
	// 36 since stage 10's real-AI check: a campaign plan (documents, members,
	// four to six reads, sums, an optimisation and a proposal) needs more
	// than 24. The AI calls (12) and the time stay the cost bounds.
	advisorMaxTools = 36
	// An investigation reads more, and keeps its last calls for what it
	// keeps (keepingTools).
	advisorMaxInvestigationTools = 36
	advisorKeepCalls             = 6
	advisorTurnTime              = 4 * time.Minute
	advisorKnowledgeChars        = 30000
	advisorResultBytes           = 1 << 20
)

// keepingTools are those an investigation's last calls are kept for.
var keepingTools = map[string]bool{"record_insight": true, "propose_action": true, "notify": true}

// advisorRunAI is the AI a turn runs with, handed to the Advisor with the job
// and never stored by it (security design 4).
type advisorRunAI struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	APIKey   string `json:"api_key"`
}

// advisorAIFor chooses the key a job runs with, in the order of D2.
func (s *Services) advisorAIFor(ctx context.Context, job *services.Job) (*advisorRunAI, error) {
	key, err := s.h.chooseAdvisorKey(ctx, s.h.customerOfApplication(ctx, job.ApplicationID), job.ApplicationID)
	if err != nil {
		return nil, err
	}
	if key.Source == "none" {
		return nil, &statusError{status: http.StatusServiceUnavailable, msg: "No AI key is set for the AI Advisor. A developer sets one in Developer › AI Advisor."}
	}
	return &advisorRunAI{Provider: key.Provider, Model: firstNonEmpty(key.Model, defaultModel(key.Provider)), APIKey: key.apiKey}, nil
}

// advisorTurnOf is the turn a held advisor job answers.
func (s *Services) advisorTurnOf(w http.ResponseWriter, hj heldJob) (*advisorTurn, bool) {
	if hj.job.Service != services.Advisor || (hj.job.Kind != advisorTurnKind && hj.job.Kind != advisorDescribeKind && hj.job.Kind != advisorInvestigationKind) {
		jsonErr(w, errors.New("this job is not a turn of the AI Advisor"), http.StatusBadRequest)
		return nil, false
	}
	var in advisorTurnInput
	if err := json.Unmarshal(hj.job.Input, &in); err != nil || (hj.job.Kind == advisorTurnKind && (in.ConversationID == "" || in.AnswerID == "")) {
		jsonErr(w, errors.New("the turn's input is not valid"), http.StatusBadRequest)
		return nil, false
	}
	person, err := s.h.actorByKeycloakSub(hj.ctx, hj.job.Subject)
	if err != nil {
		jsonErr(w, errors.New("the person this turn is for is no longer an account here"), http.StatusForbidden)
		return nil, false
	}
	sess := reporting.New(s.reader).As(hj.job.Subject)
	pin, err := sess.Pin(hj.ctx, hj.job.ApplicationID, hj.job.ModelID, "")
	if err != nil {
		jsonErr(w, errors.New("the person this turn is for can no longer open the model"), http.StatusForbidden)
		return nil, false
	}
	return &advisorTurn{s: s, hj: hj, person: person, sess: sess, pin: pin, input: in}, true
}

// logEvidence keeps one of a turn's results, in order.
func (t *advisorTurn) logEvidence(tool string, args json.RawMessage, result any, errText string) error {
	var raw []byte
	if result != nil {
		var err error
		if raw, err = json.Marshal(result); err != nil {
			return err
		}
	}
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	var err error
	for range 3 { // a concurrent call may take the same seq: take the next
		_, err = t.s.h.db.Exec(t.hj.ctx, `
			INSERT INTO service.advisor_evidence (job_id, seq, conversation_id, tool, arguments, result, error)
			VALUES ($1::uuid, (SELECT COALESCE(max(seq), -1) + 1 FROM service.advisor_evidence WHERE job_id = $1::uuid),
			        NULLIF($2, '')::uuid, $3, $4, $5, $6)`,
			t.hj.job.ID, t.input.ConversationID, tool, args, raw, errText)
		if err == nil || !strings.Contains(err.Error(), "advisor_evidence_pkey") {
			return err
		}
	}
	return err
}

// countEvidence is how many rows of tool (or of every real tool, for "")
// the turn has kept.
func (t *advisorTurn) countEvidence(tool string) (int, error) {
	var n int
	err := t.s.h.db.QueryRow(t.hj.ctx, `
		SELECT count(*) FROM service.advisor_evidence WHERE job_id = $1::uuid
		  AND (($2 = '' AND tool NOT IN ('context', 'ai_call')) OR tool = $2)`, t.hj.job.ID, tool).Scan(&n)
	return n, err
}

func (t *advisorTurn) overTime() bool {
	return t.hj.job.StartedAt != nil && time.Since(*t.hj.job.StartedAt) > advisorTurnTime
}

type advisorHistoryMsg struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// advisorTurnRun is a forecast or an optimisation run or read earlier in the
// conversation: a later turn ("save it") names it by its job id, which the
// answer's text does not carry.
type advisorTurnRun struct {
	JobID   string `json:"job_id"`
	Kind    string `json:"kind"`
	Metric  string `json:"metric,omitempty"`
	From    string `json:"from,omitempty"`
	To      string `json:"to,omitempty"`
	Periods int    `json:"periods,omitempty"`
	// Limit: an optimisation's first limit as the run used it.
	Limit string `json:"limit,omitempty"`
}

type advisorTurnProposal struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"`
	Title  string `json:"title"`
	Status string `json:"status"`
	JobID  string `json:"job_id,omitempty"`
	Note   string `json:"note,omitempty"`
}

type advisorActionMode struct {
	Action string `json:"action"`
	Name   string `json:"name"`
	Mode   string `json:"mode"`
}

// advisorTurnContext is what a turn starts from (RUN-01): who it is for, the
// model's business context and live structure as they may see it, their
// memory, what the chat was opened with, the conversation so far, the
// question, the tools and the bounds.
type advisorTurnContext struct {
	// Kind is the turn's: a chat turn, or a model description drafted.
	Kind   string `json:"kind"`
	Person struct {
		Name  string   `json:"name"`
		Roles []string `json:"roles"`
	} `json:"person"`
	Model struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"model"`
	Now       time.Time             `json:"now"`
	Knowledge string                `json:"knowledge"`
	Documents []advisorKnowledgeDoc `json:"documents"`
	Memory    []advisorMemoryItem   `json:"memory"`
	// Feedback: what this person thought of the Advisor's advice (MEM-02).
	Feedback   advisorTurnFeedback `json:"feedback"`
	OpenedWith json.RawMessage     `json:"opened_with,omitempty"`
	History    []advisorHistoryMsg `json:"history"`
	Question   string              `json:"question"`
	// Proposals made in this conversation, with what became of them: a run
	// started on approval names its job, for its result.
	Proposals []advisorTurnProposal `json:"proposals"`
	// Runs are the conversation's forecasts and optimisations, newest first.
	Runs   []advisorTurnRun    `json:"runs"`
	Policy []advisorActionMode `json:"policy"`
	Tools  []providers.ToolDef `json:"tools"`
	Limits struct {
		Calls   int `json:"calls"`
		Tools   int `json:"tools"`
		Seconds int `json:"seconds"`
	} `json:"limits"`
}

// advisorContextRoute answers POST /v1/jobs/{id}/advisor/context.
func (s *Services) advisorContextRoute(w http.ResponseWriter, _ *http.Request, hj heldJob) {
	t, ok := s.advisorTurnOf(w, hj)
	if !ok {
		return
	}
	ctx, h := hj.ctx, s.h
	if mode, _, err := h.advisorPolicyFor(ctx, t.person.UserID, hj.job.ModelID, "read_analyse"); err != nil || mode == policyOff {
		writeStatusErr(w, &statusError{status: http.StatusForbidden, msg: "The AI Advisor may not read this model for this person."})
		return
	}
	k, err := h.advisorKnowledgeFor(ctx, t.person, hj.job.ModelID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	var c advisorTurnContext
	c.Kind = hj.job.Kind
	c.Person.Name, c.Person.Roles = t.person.Name, k.Roles
	c.Model.ID, c.Model.Name = hj.job.ModelID, k.ModelName
	c.Now = time.Now().UTC()
	c.Knowledge = k.Context
	if r := []rune(c.Knowledge); len(r) > advisorKnowledgeChars {
		c.Knowledge = string(r[:advisorKnowledgeChars]) + "\n… (cut here: read more with the tools)"
	}
	// The ids and member codes the tools take, as this person sees them: a
	// turn reads values at once instead of finding them first.
	if ids := t.advisorStructure(ctx); ids != "" {
		c.Knowledge = strings.TrimSpace(c.Knowledge + "\n\n" + ids)
	}
	c.Documents = k.Documents
	memory, err := h.advisorMemoryOf(ctx, hj.job.ModelID, t.person.UserID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	c.Memory = []advisorMemoryItem{}
	for _, m := range memory {
		if m.State == "active" {
			c.Memory = append(c.Memory, m)
		}
	}
	if c.Feedback, err = h.advisorTurnFeedbackOf(ctx, hj.job.ModelID, t.person.UserID); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if hj.job.Kind == advisorInvestigationKind {
		// An investigation for this one person: their memory and policy,
		// the rule's brief and what fired it; no conversation.
		var inv struct {
			RuleName  string            `json:"rule_name"`
			Trigger   string            `json:"trigger"`
			Caller    string            `json:"caller"`
			Payload   map[string]string `json:"payload"`
			Brief     string            `json:"brief"`
			Research  bool              `json:"research"`
			Notify    bool              `json:"notify"`
			OpenItems string            `json:"open_items"`
		}
		_ = json.Unmarshal(hj.job.Input, &inv)
		fired, _ := json.Marshal(inv.Payload)
		c.History, c.Proposals = []advisorHistoryMsg{}, []advisorTurnProposal{}
		c.Question = fmt.Sprintf("Investigation %q (%s, %s). What fired it: %s.\n\nThe brief: %s", inv.RuleName, inv.Trigger, inv.Caller, fired, inv.Brief)
		if change := h.describeGridChange(ctx, inv.Payload); change != "" {
			c.Question += "\n\n" + change
		}
		c.Question = c.Question +
			h.advisorMappingsText(ctx, hj.job.ModelID, t.person.UserID)
		if inv.OpenItems != "" {
			c.Question += "\n\nA follow-up: review what is open for this person. Read what each is about now; bring a finding up to date with record_insight when its facts changed, and say which no longer hold.\n" + inv.OpenItems
		}
		for _, act := range advisorActions {
			mode, _, err := h.advisorPolicyFor(ctx, t.person.UserID, hj.job.ModelID, act.ID)
			if err != nil {
				jsonErr(w, err, http.StatusInternalServerError)
				return
			}
			c.Policy = append(c.Policy, advisorActionMode{Action: act.ID, Name: act.Name, Mode: mode})
		}
		// notify is offered when the rule lets it and a developer has turned
		// notifications on in the model (UX-03).
		notify := inv.Notify
		if notify {
			if st, err := h.advisorSettingsOf(ctx, hj.job.ModelID); err != nil || !st.NotifyEnabled {
				notify = false
			}
		}
		for _, tool := range advisorTools {
			if !investigationTools[tool.def.Name] || (tool.def.Name == "notify" && !notify) || (tool.def.Name == "research" && !inv.Research) {
				continue
			}
			c.Tools = append(c.Tools, tool.def)
		}
		c.Limits.Calls, c.Limits.Tools, c.Limits.Seconds = advisorMaxCalls, advisorMaxTools, int(advisorTurnTime.Seconds())
		kept := c
		kept.Tools = nil
		if err := t.logEvidence("context", nil, kept, ""); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		jsonOK(w, c)
		return
	}
	if hj.job.Kind == advisorDescribeKind {
		// A description of the model for its people: no conversation, no
		// memory, the reading tools only.
		c.Memory, c.History, c.Policy = []advisorMemoryItem{}, []advisorHistoryMsg{}, []advisorActionMode{}
		c.Question = "Draft the business description of this model for its users."
		for _, tool := range advisorTools {
			if describeTools[tool.def.Name] {
				c.Tools = append(c.Tools, tool.def)
			}
		}
		c.Limits.Calls, c.Limits.Tools, c.Limits.Seconds = advisorMaxCalls, advisorMaxTools, int(advisorTurnTime.Seconds())
		kept := c
		kept.Tools = nil
		if err := t.logEvidence("context", nil, kept, ""); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		jsonOK(w, c)
		return
	}
	var questionAt time.Time
	if err := h.db.QueryRow(ctx, `SELECT content, context, created_at FROM service.advisor_message WHERE id = $1::uuid AND conversation_id = $2::uuid`,
		t.input.QuestionID, t.input.ConversationID).Scan(&c.Question, &c.OpenedWith, &questionAt); err != nil {
		jsonErr(w, errors.New("the question of this turn is gone (its conversation was deleted?)"), http.StatusGone)
		return
	}
	c.OpenedWith = h.withInsight(ctx, c.OpenedWith, t.person.UserID, hj.job.ModelID)
	rows, err := h.db.Query(ctx, `
		SELECT role, content FROM (
		    SELECT role, content, created_at FROM service.advisor_message
		    WHERE conversation_id = $1::uuid AND created_at < $2 AND status IN ('done', 'held_back')
		    ORDER BY created_at DESC LIMIT $3) m ORDER BY created_at`, t.input.ConversationID, questionAt, advisorHistory)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	c.History, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (advisorHistoryMsg, error) {
		var m advisorHistoryMsg
		return m, row.Scan(&m.Role, &m.Content)
	})
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if c.History == nil {
		c.History = []advisorHistoryMsg{}
	}
	prows, err := h.db.Query(ctx, `
		SELECT id::text, kind, title, status, COALESCE(result->>'job_id', ''), error FROM service.advisor_proposal
		WHERE conversation_id = $1::uuid ORDER BY created_at DESC LIMIT 20`, t.input.ConversationID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	c.Proposals, err = pgx.CollectRows(prows, func(row pgx.CollectableRow) (advisorTurnProposal, error) {
		var p advisorTurnProposal
		return p, row.Scan(&p.ID, &p.Kind, &p.Title, &p.Status, &p.JobID, &p.Note)
	})
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if c.Proposals == nil {
		c.Proposals = []advisorTurnProposal{}
	}
	rrows, err := h.db.Query(ctx, `
		SELECT DISTINCT ON (result->>'job_id') result->>'job_id',
		       CASE WHEN tool IN ('run_forecast', 'forecast_result') THEN 'forecast' ELSE 'optimisation' END,
		       COALESCE(result->>'metric', result->>'optimisation', ''), COALESCE(result->'periods'->0->>'period', ''),
		       COALESCE(result->'periods'->-1->>'period', ''), COALESCE(jsonb_array_length(CASE WHEN jsonb_typeof(result->'periods') = 'array' THEN result->'periods' END), 0),
		       COALESCE(result->'limits'->0->>'label' || ' ' || (result->'limits'->0->>'op') || ' ' || (result->'limits'->0->>'bound'), ''),
		       created_at
		FROM service.advisor_evidence
		WHERE conversation_id = $1::uuid AND tool IN ('run_forecast', 'forecast_result', 'run_optimisation', 'optimisation_result')
		  AND result ? 'job_id'
		ORDER BY result->>'job_id', created_at DESC`, t.input.ConversationID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	type runAt struct {
		r  advisorTurnRun
		at time.Time
	}
	var runs []runAt
	for rrows.Next() {
		var x runAt
		if err := rrows.Scan(&x.r.JobID, &x.r.Kind, &x.r.Metric, &x.r.From, &x.r.To, &x.r.Periods, &x.r.Limit, &x.at); err != nil {
			rrows.Close()
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		runs = append(runs, x)
	}
	rrows.Close()
	sort.Slice(runs, func(i, j int) bool { return runs[i].at.After(runs[j].at) })
	c.Runs = []advisorTurnRun{}
	for i, x := range runs {
		if i == 10 {
			break
		}
		c.Runs = append(c.Runs, x.r)
	}
	for _, act := range advisorActions {
		mode, _, err := h.advisorPolicyFor(ctx, t.person.UserID, hj.job.ModelID, act.ID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		c.Policy = append(c.Policy, advisorActionMode{Action: act.ID, Name: act.Name, Mode: mode})
	}
	for _, tool := range advisorTools {
		c.Tools = append(c.Tools, tool.def)
	}
	c.Limits.Calls, c.Limits.Tools, c.Limits.Seconds = advisorMaxCalls, advisorMaxTools, int(advisorTurnTime.Seconds())
	// What the turn was given is evidence too: a figure in the model's
	// description or the person's memory may be quoted.
	kept := c
	kept.Tools = nil
	if err := t.logEvidence("context", nil, kept, ""); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, c)
}

// advisorCallRoute answers POST /v1/jobs/{id}/advisor/call: before each AI
// call the Advisor takes it from the turn's bounds and the application's
// daily and monthly limits; refused, it makes no call.
func (s *Services) advisorCallRoute(w http.ResponseWriter, r *http.Request, hj heldJob) {
	t, ok := s.advisorTurnOf(w, hj)
	if !ok {
		return
	}
	var usage json.RawMessage
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&usage); err != nil && !errors.Is(err, io.EOF) {
		jsonErr(w, fmt.Errorf("invalid body: %w", err), http.StatusBadRequest)
		return
	}
	if t.overTime() {
		jsonErr(w, fmt.Errorf("the turn has used its %d minutes", int(advisorTurnTime.Minutes())), http.StatusTooManyRequests)
		return
	}
	n, err := t.countEvidence("ai_call")
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if n >= advisorMaxCalls {
		jsonErr(w, fmt.Errorf("the turn has made its %d AI calls", advisorMaxCalls), http.StatusTooManyRequests)
		return
	}
	ctx := hj.ctx
	key, err := s.h.chooseAdvisorKey(ctx, s.h.customerOfApplication(ctx, hj.job.ApplicationID), hj.job.ApplicationID)
	if err != nil {
		jsonErr(w, err, http.StatusServiceUnavailable)
		return
	}
	if err := s.h.takeAdvisorCall(ctx, key, hj.job.ApplicationID); err != nil {
		var limit errAdvisorLimit
		if errors.As(err, &limit) {
			jsonErr(w, err, http.StatusTooManyRequests)
			return
		}
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if err := t.logEvidence("ai_call", usage, nil, ""); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, map[string]any{"ok": true, "calls_left": advisorMaxCalls - n - 1})
}

// advisorToolRoute answers POST /v1/jobs/{id}/advisor/tool: one tool, run as
// the person; its result (or error) is kept as the turn's evidence.
func (s *Services) advisorToolRoute(w http.ResponseWriter, r *http.Request, hj heldJob) {
	t, ok := s.advisorTurnOf(w, hj)
	if !ok {
		return
	}
	var req struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&req); err != nil {
		jsonErr(w, fmt.Errorf("invalid body: %w", err), http.StatusBadRequest)
		return
	}
	tool, ok := advisorToolByName(req.Name)
	if ok && hj.job.Kind == advisorDescribeKind && !describeTools[req.Name] {
		ok = false
	}
	if ok && hj.job.Kind == advisorInvestigationKind && !investigationTools[req.Name] {
		ok = false
	}
	if !ok {
		jsonErr(w, fmt.Errorf("there is no tool %q", req.Name), http.StatusBadRequest)
		return
	}
	if t.overTime() {
		jsonErr(w, fmt.Errorf("the turn has used its %d minutes", int(advisorTurnTime.Minutes())), http.StatusTooManyRequests)
		return
	}
	n, err := t.countEvidence("")
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	limit := advisorMaxTools
	if hj.job.Kind == advisorInvestigationKind {
		limit = advisorMaxInvestigationTools
	}
	if n >= limit {
		jsonErr(w, fmt.Errorf("the turn has used its %d tool calls: answer with what you have", limit), http.StatusTooManyRequests)
		return
	}
	// The last calls of an investigation are kept for keeping what it found:
	// reading must stop in time for it.
	if hj.job.Kind == advisorInvestigationKind && n >= limit-advisorKeepCalls && !keepingTools[req.Name] {
		jsonErr(w, errors.New("reading is over for this investigation: keep what you found now (record_insight, propose_action, notify), then answer"), http.StatusTooManyRequests)
		return
	}
	ctx, cancel := context.WithTimeout(hj.ctx, 90*time.Second)
	defer cancel()
	result, runErr := tool.run(ctx, t, req.Arguments)
	if runErr == nil {
		if raw, err := json.Marshal(result); err != nil {
			runErr = err
		} else if len(raw) > advisorResultBytes {
			result, runErr = nil, errors.New("too_large: the result is over 1 MB; narrow it (filters, fewer metrics, no group_by)")
		}
	}
	errText := ""
	if runErr != nil {
		result, errText = nil, toolError(runErr)
	}
	if err := t.logEvidence(req.Name, req.Arguments, result, errText); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if errText != "" {
		jsonOK(w, map[string]any{"error": errText})
		return
	}
	jsonOK(w, map[string]any{"result": result})
}

// advisorEvidenceOf is every number the turn's answer may give: the results
// of this turn and of the conversation's earlier ones, what the turn was
// given, and what the person wrote.
func (t *advisorTurn) advisorEvidenceOf() (*advisorfig.Evidence, error) {
	var ev advisorfig.Evidence
	rows, err := t.s.h.db.Query(t.hj.ctx, `
		SELECT result FROM service.advisor_evidence
		WHERE (job_id = $1::uuid OR conversation_id = NULLIF($2, '')::uuid) AND result IS NOT NULL`, t.hj.job.ID, t.input.ConversationID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var raw json.RawMessage
		if err := rows.Scan(&raw); err != nil {
			rows.Close()
			return nil, err
		}
		ev.Add(raw)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	msgs, err := t.s.h.db.Query(t.hj.ctx, `SELECT content FROM service.advisor_message WHERE conversation_id = NULLIF($1, '')::uuid AND role = 'user'`,
		t.input.ConversationID)
	if err != nil {
		return nil, err
	}
	defer msgs.Close()
	for msgs.Next() {
		var text string
		if err := msgs.Scan(&text); err != nil {
			return nil, err
		}
		ev.AddText(text)
	}
	return &ev, msgs.Err()
}

// advisorAnswerRoute answers POST /v1/jobs/{id}/advisor/answer. With dry_run
// it only says which figures no evidence supports, so the Advisor can correct
// its answer; without, it decides: an answer with such a figure is held back
// (S7-3), and the turn ends.
func (s *Services) advisorAnswerRoute(w http.ResponseWriter, r *http.Request, hj heldJob) {
	t, ok := s.advisorTurnOf(w, hj)
	if !ok {
		return
	}
	var req struct {
		Text   string          `json:"text"`
		DryRun bool            `json:"dry_run"`
		Usage  json.RawMessage `json:"usage"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&req); err != nil {
		jsonErr(w, fmt.Errorf("invalid body: %w", err), http.StatusBadRequest)
		return
	}
	text := strings.TrimSpace(req.Text)
	if text == "" {
		jsonErr(w, errors.New("the answer is empty"), http.StatusBadRequest)
		return
	}
	if len([]rune(text)) > 30000 {
		text = string([]rune(text)[:30000])
	}
	ev, err := t.advisorEvidenceOf()
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	unsupported := ev.Unsupported(text)
	figures := []string{}
	for _, f := range unsupported {
		figures = append(figures, f.Text)
	}
	if req.DryRun {
		jsonOK(w, map[string]any{"unsupported": figures, "figures": len(advisorfig.Extract(text))})
		return
	}
	// Checked as written; kept with its figures of 1,000 and more whole.
	text = wholeFromThousand(text)
	ctx := hj.ctx
	if hj.job.Kind == advisorInvestigationKind {
		// What it concluded, for the record: the person sees its insights
		// and notifications, not this summary.
		answer := "answered"
		if len(unsupported) > 0 {
			answer = "held_back"
		}
		result, _ := json.Marshal(map[string]any{"answer": answer, "summary": map[bool]string{true: text, false: ""}[answer == "answered"],
			"unsupported": figures, "usage": req.Usage})
		outcome := services.Outcome{Status: services.StatusSucceeded, Result: result}
		// A web search that failed after its retry fails the investigation:
		// its person's checkpoint stays, so the next run looks again (TRG-02).
		if s.h.researchFailed(ctx, hj.job.ID) {
			answer = "research_failed"
			outcome = services.Outcome{Status: services.StatusFailed, Result: result, ErrorCode: "research_failed",
				Error: "a web search failed after it was tried again; the next run looks again"}
		}
		if _, err := hj.store.Finish(ctx, hj.job.ID, hj.grant.WorkerID, outcome); err != nil &&
			!errors.Is(err, services.ErrAlreadyFinished) {
			jsonErr(w, err, http.StatusConflict)
			return
		}
		s.h.settleCheckpoint(ctx, hj.job, answer == "answered")
		jsonOK(w, map[string]any{"status": answer, "unsupported": len(unsupported)})
		return
	}
	if hj.job.Kind == advisorDescribeKind {
		answer := "answered"
		if len(unsupported) > 0 {
			answer = "held_back"
		}
		result, _ := json.Marshal(map[string]any{"answer": answer, "draft": map[bool]string{true: text, false: ""}[answer == "answered"],
			"unsupported": figures, "usage": req.Usage})
		if _, err := hj.store.Finish(ctx, hj.job.ID, hj.grant.WorkerID, services.Outcome{Status: services.StatusSucceeded, Result: result}); err != nil &&
			!errors.Is(err, services.ErrAlreadyFinished) {
			jsonErr(w, err, http.StatusConflict)
			return
		}
		jsonOK(w, map[string]any{"status": answer, "unsupported": len(unsupported)})
		return
	}
	status, content, held := "done", text, any(nil)
	if len(unsupported) > 0 {
		status, held = "held_back", text
		content = fmt.Sprintf("This answer was held back: it gave %d %s that none of the data the AI Advisor read supports. Ask again, or ask where a figure comes from.",
			len(unsupported), map[bool]string{true: "figure", false: "figures"}[len(unsupported) == 1])
	}
	tag, err := s.h.db.Exec(ctx, `
		UPDATE service.advisor_message SET content = $2, status = $3, held_text = $4
		WHERE id = $1::uuid AND status = 'pending'`, t.input.AnswerID, content, status, held)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if tag.RowsAffected() > 0 {
		_, _ = s.h.db.Exec(ctx, `UPDATE service.advisor_conversation SET updated_at = now() WHERE id = $1::uuid`, t.input.ConversationID)
	}
	result, _ := json.Marshal(map[string]any{"answer": status, "figures": len(advisorfig.Extract(text)),
		"unsupported": figures, "usage": req.Usage})
	if _, err := hj.store.Finish(ctx, hj.job.ID, hj.grant.WorkerID, services.Outcome{Status: services.StatusSucceeded, Result: result}); err != nil &&
		!errors.Is(err, services.ErrAlreadyFinished) {
		jsonErr(w, err, http.StatusConflict)
		return
	}
	s.log.Info().Str("job", hj.job.ID).Str("answer", status).Int("unsupported", len(unsupported)).Msg("AI Advisor answered")
	jsonOK(w, map[string]any{"status": status, "unsupported": len(unsupported)})
}
