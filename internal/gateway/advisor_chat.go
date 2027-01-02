package gateway

// The AI Advisor's chat (docs/ADVISOR_FORECASTING_PLAN.md, stage 7): a
// person's conversations in one model, their messages, the evidence each
// answer rests on, and what the Advisor remembers about them (MEM-01). Each is
// the person's own: no route lists or opens another person's (S7-2).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mavericks-engine/mavericks/internal/services"
	"github.com/mavericks-engine/mavericks/pkg/auditlog"
)

const (
	advisorMaxMessage = 8000 // characters a person may write in one message
	advisorHistory    = 20   // earlier messages a turn is given
	advisorTurnKind   = "chat_turn"
	// advisorDescribeKind drafts a model's description (CTX-03, stage 7e).
	advisorDescribeKind = "describe_model"
)

// investigationTools are an investigation's (stage 8): reading, forecasting
// and optimising, calculating, keeping a finding, recommending, notifying
// and researching; nothing that writes the model's data while nobody is
// there to approve it.
var investigationTools = map[string]bool{"list_grids": true, "describe_grid": true, "list_members": true, "query_grid": true,
	"compare_grid": true, "list_tables": true, "query_records": true, "list_dashboards": true, "describe_dashboard": true,
	"list_workflows": true, "describe_workflow": true, "search_documents": true, "read_document": true, "calculate": true,
	"list_algorithms": true, "run_forecast": true, "forecast_result": true, "list_optimisations": true, "run_optimisation": true,
	"optimisation_result": true, "record_insight": true, "propose_action": true, "notify": true, "research": true}

// describeTools are the tools a description is drafted with: reading only.
var describeTools = map[string]bool{"list_grids": true, "describe_grid": true, "list_members": true, "list_tables": true,
	"list_dashboards": true, "describe_dashboard": true, "list_workflows": true, "describe_workflow": true,
	"search_documents": true, "read_document": true}

// advisorMemoryKinds are what the Advisor keeps about a person (MEM-01).
var advisorMemoryKinds = map[string]string{
	"objective":      "Objective",
	"preference":     "Preference",
	"responsibility": "Responsibility",
	"decision":       "Decision",
	"feedback":       "Feedback",
	"finding":        "Finding",
	"follow_up":      "Follow-up",
}

// advisorSettings is what a developer sets for a model's Advisor: whether its
// chat is on (S7-1) and where proposed values go (S7-6).
type advisorSettings struct {
	ChatEnabled   bool            `json:"chat_enabled"`
	Destinations  json.RawMessage `json:"destinations"`
	NotifyEnabled bool            `json:"notify_enabled"`
}

func (h *handler) advisorSettingsOf(ctx context.Context, modelID string) (advisorSettings, error) {
	s := advisorSettings{Destinations: json.RawMessage(`[]`)}
	err := h.db.QueryRow(ctx, `SELECT chat_enabled, destinations, notify_enabled FROM service.advisor_settings WHERE model_id = $1::uuid`,
		modelID).Scan(&s.ChatEnabled, &s.Destinations, &s.NotifyEnabled)
	if errors.Is(err, pgx.ErrNoRows) {
		return s, nil
	}
	if err == nil {
		s.Destinations = h.destinationsInLive(ctx, modelID, s.Destinations)
	}
	return s, err
}

// advisorPerson resolves the caller and checks they may open modelID: the
// chat, its memory and its evidence are for the model's own people.
func (h *handler) advisorPerson(w http.ResponseWriter, r *http.Request, modelID string) (*actor, string, bool) {
	ctx := r.Context()
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, errors.New("unauthorized"), http.StatusUnauthorized)
		return nil, "", false
	}
	if _, err := uuid.Parse(modelID); err != nil {
		jsonErr(w, errors.New("model_id is required"), http.StatusBadRequest)
		return nil, "", false
	}
	ok, err := h.actorCanAccessModel(ctx, a, modelID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return nil, "", false
	}
	if !ok {
		jsonErr(w, errors.New("model not found"), http.StatusNotFound)
		return nil, "", false
	}
	appID, err := h.appIDFromModelID(ctx, modelID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return nil, "", false
	}
	return a, appID, true
}

// advisorReadiness says whether the chat can answer a in modelID now, and if
// not, why, in words for the person.
func (h *handler) advisorReadiness(ctx context.Context, a *actor, modelID, appID string) (ready bool, reason string, provider string) {
	if h.services == nil {
		return false, "The AI Advisor is not installed on this server.", ""
	}
	settings, err := h.advisorSettingsOf(ctx, modelID)
	if err != nil {
		return false, "The AI Advisor's settings could not be read; try again.", ""
	}
	if !settings.ChatEnabled {
		return false, "The AI Advisor's chat is not turned on in this model. A developer turns it on in Developer › AI Advisor.", ""
	}
	if mode, _, err := h.advisorPolicyFor(ctx, a.UserID, modelID, "read_analyse"); err != nil || mode == policyOff {
		return false, "The AI Advisor may not read this model for you.", ""
	}
	key, err := h.chooseAdvisorKey(ctx, h.customerOfApplication(ctx, appID), appID)
	if err != nil {
		return false, err.Error(), ""
	}
	if key.Source == "none" {
		return false, "No AI key is set for the AI Advisor. A developer sets one in Developer › AI Advisor.", ""
	}
	if st := h.services.Status(ctx, services.Advisor); st.State != "running" {
		return false, "The AI Advisor is not running on this server.", key.Provider
	}
	return true, "", key.Provider
}

type advisorConversation struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	// Match: searched (q), where the first message holding the text says it.
	Match string `json:"match,omitempty"`
}

type advisorMessage struct {
	ID        string          `json:"id"`
	Role      string          `json:"role"`
	Content   string          `json:"content"`
	Status    string          `json:"status"`
	JobID     string          `json:"job_id,omitempty"`
	Context   json.RawMessage `json:"context,omitempty"`
	Progress  json.RawMessage `json:"progress,omitempty"`
	Evidence  int             `json:"evidence"`
	CreatedAt time.Time       `json:"created_at"`
	// Proposals the answer's turn made (stage 7c).
	Proposals []*advisorProposal `json:"proposals,omitempty"`
	// Feedback: what the person said of this answer (MEM-02).
	Feedback json.RawMessage `json:"feedback,omitempty"`
}

// advisorChat answers GET /api/advisor?model_id=: whether the chat can
// answer, and the person's conversations in the model.
func (h *handler) advisorChat(w http.ResponseWriter, r *http.Request) {
	modelID := r.URL.Query().Get("model_id")
	a, appID, ok := h.advisorPerson(w, r, modelID)
	if !ok {
		return
	}
	ctx := r.Context()
	ready, reason, provider := h.advisorReadiness(ctx, a, modelID, appID)
	// q: only the conversations whose title or any message holds the text
	// (owner, 2027-01-01: "add search in conversations"), each with the
	// first message that does, cut around it.
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if len([]rune(q)) > 200 {
		q = string([]rune(q)[:200])
	}
	pattern := "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(q) + "%"
	rows, err := h.db.Query(ctx, `
		SELECT c.id::text, c.title, c.created_at, c.updated_at,
		       CASE WHEN $3 = '' THEN '' ELSE COALESCE((SELECT m.content FROM service.advisor_message m
		         WHERE m.conversation_id = c.id AND m.content ILIKE $4 ESCAPE '\' ORDER BY m.created_at LIMIT 1), '') END
		FROM service.advisor_conversation c
		WHERE c.model_id = $1::uuid AND c.user_id = $2::uuid
		  AND ($3 = '' OR c.title ILIKE $4 ESCAPE '\' OR EXISTS (SELECT 1 FROM service.advisor_message m
		       WHERE m.conversation_id = c.id AND m.content ILIKE $4 ESCAPE '\'))
		ORDER BY c.updated_at DESC LIMIT 200`, modelID, a.UserID, q, pattern)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	convs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (advisorConversation, error) {
		var c advisorConversation
		var match string
		err := row.Scan(&c.ID, &c.Title, &c.CreatedAt, &c.UpdatedAt, &match)
		c.Match = matchExcerpt(match, q)
		return c, err
	})
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if convs == nil {
		convs = []advisorConversation{}
	}
	jsonOK(w, map[string]any{"ready": ready, "reason": reason, "provider": provider, "conversations": convs})
}

// matchExcerpt is text cut to about 120 characters around the first place
// it holds q, case aside ("" when it does not).
func matchExcerpt(text, q string) string {
	if q == "" || text == "" {
		return ""
	}
	rs, lower := []rune(text), []rune(strings.ToLower(text))
	qs := []rune(strings.ToLower(q))
	at := -1
	for i := 0; i+len(qs) <= len(lower); i++ {
		if string(lower[i:i+len(qs)]) == string(qs) {
			at = i
			break
		}
	}
	if at < 0 {
		return ""
	}
	from, to := max(0, at-50), min(len(rs), at+len(qs)+70)
	// plain text: the answer's markdown marks (bold, code, headings) dropped
	out := strings.NewReplacer("**", "", "__", "", "`", "", "### ", "", "## ", "", "# ", "").Replace(string(rs[from:to]))
	out = strings.Join(strings.Fields(out), " ")
	if from > 0 {
		out = "…" + out
	}
	if to < len(rs) {
		out += "…"
	}
	return out
}

// advisorConversationOf loads conversation id if it is the caller's.
func (h *handler) advisorConversationOf(w http.ResponseWriter, r *http.Request) (*actor, string, string, *advisorConversation, bool) {
	ctx := r.Context()
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, errors.New("unauthorized"), http.StatusUnauthorized)
		return nil, "", "", nil, false
	}
	id := r.PathValue("id")
	if _, err := uuid.Parse(id); err != nil {
		jsonErr(w, errors.New("conversation not found"), http.StatusNotFound)
		return nil, "", "", nil, false
	}
	var c advisorConversation
	var modelID, appID string
	err = h.db.QueryRow(ctx, `
		SELECT id::text, title, created_at, updated_at, model_id::text, application_id::text
		FROM service.advisor_conversation WHERE id = $1::uuid AND user_id = $2::uuid`, id, a.UserID).
		Scan(&c.ID, &c.Title, &c.CreatedAt, &c.UpdatedAt, &modelID, &appID)
	if errors.Is(err, pgx.ErrNoRows) {
		jsonErr(w, errors.New("conversation not found"), http.StatusNotFound)
		return nil, "", "", nil, false
	}
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return nil, "", "", nil, false
	}
	// A person who may no longer open the model no longer reads its
	// conversations either (SEC-01: access is checked again on viewing).
	if ok, err := h.actorCanAccessModel(ctx, a, modelID); err != nil || !ok {
		jsonErr(w, errors.New("conversation not found"), http.StatusNotFound)
		return nil, "", "", nil, false
	}
	return a, modelID, appID, &c, true
}

// advisorConversations answers POST /api/advisor/conversations: a new, empty
// conversation of the caller in a model.
func (h *handler) advisorConversations(w http.ResponseWriter, r *http.Request) {
	var b struct {
		ModelID string `json:"model_id"`
		Title   string `json:"title"`
	}
	if err := decodeStrict(r, &b); err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	a, appID, ok := h.advisorPerson(w, r, b.ModelID)
	if !ok {
		return
	}
	var c advisorConversation
	err := h.db.QueryRow(r.Context(), `
		INSERT INTO service.advisor_conversation (application_id, model_id, user_id, title)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4)
		RETURNING id::text, title, created_at, updated_at`, appID, b.ModelID, a.UserID, cutText(strings.TrimSpace(b.Title), 200)).
		Scan(&c.ID, &c.Title, &c.CreatedAt, &c.UpdatedAt)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(c)
}

// advisorConversation answers GET, PATCH and DELETE
// /api/advisor/conversations/{id}.
func (h *handler) advisorConversation(w http.ResponseWriter, r *http.Request) {
	_, _, _, c, ok := h.advisorConversationOf(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	switch r.Method {
	case http.MethodDelete:
		// Its messages and the tool results kept with them go with it (S7-2);
		// proposals and insights it made stay the person's, without it.
		if _, err := h.db.Exec(ctx, `DELETE FROM service.advisor_conversation WHERE id = $1::uuid`, c.ID); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	case http.MethodPatch:
		var b struct {
			Title string `json:"title"`
		}
		if err := decodeStrict(r, &b); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		c.Title = cutText(strings.TrimSpace(b.Title), 200)
		if _, err := h.db.Exec(ctx, `UPDATE service.advisor_conversation SET title = $2 WHERE id = $1::uuid`, c.ID, c.Title); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
	}
	msgs, err := h.advisorMessages(ctx, c.ID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, map[string]any{"conversation": c, "messages": msgs})
}

// advisorMessages lists a conversation's messages. An answer still being
// written carries its turn's progress; one whose turn ended without an answer
// says why.
func (h *handler) advisorMessages(ctx context.Context, conversationID string) ([]advisorMessage, error) {
	rows, err := h.db.Query(ctx, `
		SELECT m.id::text, m.role, m.content, m.status, COALESCE(m.job_id::text, ''), m.context, m.created_at,
		       j.status, COALESCE(j.error, ''), j.progress,
		       (SELECT count(*) FROM service.advisor_evidence e WHERE e.job_id = m.job_id AND e.tool NOT IN ('context', 'ai_call')),
		       (SELECT json_build_object('id', f.id, 'verdict', f.verdict, 'reason', f.reason, 'correction', f.correction)
		        FROM service.advisor_feedback f WHERE f.message_id = m.id LIMIT 1)
		FROM service.advisor_message m
		LEFT JOIN service.job j ON j.id = m.job_id
		WHERE m.conversation_id = $1::uuid ORDER BY m.created_at, m.role DESC`, conversationID)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (advisorMessage, error) {
		var m advisorMessage
		var jobStatus *string
		var jobErr string
		var progress, feedback []byte
		if err := row.Scan(&m.ID, &m.Role, &m.Content, &m.Status, &m.JobID, &m.Context, &m.CreatedAt,
			&jobStatus, &jobErr, &progress, &m.Evidence, &feedback); err != nil {
			return m, err
		}
		if m.Role == "assistant" {
			// The AI Advisor's words, with figures of 1,000 and more whole
			// (see wholeFromThousand); what the person wrote, as they wrote it.
			m.Content = wholeFromThousand(m.Content)
		}
		if len(feedback) > 0 {
			m.Feedback = feedback
		}
		if m.Status == "pending" && jobStatus != nil {
			switch *jobStatus {
			case services.StatusFailed, services.StatusCancelled:
				m.Status = "failed"
				m.Content = firstNonEmpty(jobErr, "The AI Advisor stopped before it answered. Ask again.")
			default:
				if len(progress) > 0 {
					m.Progress = progress
				}
			}
		}
		return m, nil
	})
	if err != nil {
		return nil, err
	}
	if out == nil {
		out = []advisorMessage{}
	}
	var jobs []string
	for _, m := range out {
		if m.Role == "assistant" && m.JobID != "" {
			jobs = append(jobs, m.JobID)
		}
	}
	props, err := h.proposalsOfJobs(ctx, jobs)
	if err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].Role == "assistant" {
			out[i].Proposals = props[out[i].JobID]
		}
	}
	return out, nil
}

// advisorPost answers POST /api/advisor/conversations/{id}/messages: the
// person's message, and a turn of the Advisor queued to answer it as them.
func (h *handler) advisorPost(w http.ResponseWriter, r *http.Request) {
	a, modelID, appID, c, ok := h.advisorConversationOf(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	var b struct {
		Text    string          `json:"text"`
		Context json.RawMessage `json:"context"`
	}
	if err := decodeStrict(r, &b); err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	b.Text = strings.TrimSpace(b.Text)
	if b.Text == "" {
		jsonErr(w, errors.New("write a message"), http.StatusBadRequest)
		return
	}
	if len([]rune(b.Text)) > advisorMaxMessage {
		jsonErr(w, fmt.Errorf("a message is at most %d characters", advisorMaxMessage), http.StatusBadRequest)
		return
	}
	if len(b.Context) > 16<<10 {
		jsonErr(w, errors.New("context is at most 16 KB"), http.StatusBadRequest)
		return
	}
	if ready, reason, _ := h.advisorReadiness(ctx, a, modelID, appID); !ready {
		jsonErr(w, errors.New(reason), http.StatusServiceUnavailable)
		return
	}
	var pending bool
	if err := h.db.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM service.advisor_message m JOIN service.job j ON j.id = m.job_id
		               WHERE m.conversation_id = $1::uuid AND m.status = 'pending' AND j.status IN ('queued', 'running'))`,
		c.ID).Scan(&pending); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if pending {
		jsonErr(w, errors.New("the AI Advisor is still answering your last message"), http.StatusConflict)
		return
	}
	questionID, answerID := uuid.NewString(), uuid.NewString()
	var opened any
	if len(b.Context) > 0 && string(b.Context) != "null" {
		opened = b.Context
	}
	tx, err := h.db.Begin(ctx)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `
		INSERT INTO service.advisor_message (id, conversation_id, role, content, context)
		VALUES ($1::uuid, $2::uuid, 'user', $3, $4)`, questionID, c.ID, b.Text, opened); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO service.advisor_message (id, conversation_id, role, content, status, created_at)
		VALUES ($1::uuid, $2::uuid, 'assistant', '', 'pending', now() + interval '1 millisecond')`, answerID, c.ID); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	title := c.Title
	if title == "" {
		title = cutText(strings.Join(strings.Fields(b.Text), " "), 80)
	}
	if _, err := tx.Exec(ctx, `UPDATE service.advisor_conversation SET title = $2, updated_at = now() WHERE id = $1::uuid`,
		c.ID, title); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	input, _ := json.Marshal(map[string]string{"conversation_id": c.ID, "question_id": questionID, "answer_id": answerID})
	job, err := h.services.Enqueue(ctx, a, services.NewJob{Service: services.Advisor, Kind: advisorTurnKind,
		ApplicationID: appID, ModelID: modelID, TriggerType: "chat", Input: input, MaxAttempts: 1}, false)
	if err != nil {
		// Nothing will answer: the question stays, the answer says why.
		msg := err.Error()
		var unavailable errServiceUnavailable
		if errors.As(err, &unavailable) {
			msg = "The AI Advisor is not running on this server."
		}
		_, _ = h.db.Exec(ctx, `UPDATE service.advisor_message SET status = 'failed', content = $2 WHERE id = $1::uuid`, answerID, msg)
		writeStatusErr(w, err)
		return
	}
	if _, err := h.db.Exec(ctx, `UPDATE service.advisor_message SET job_id = $2::uuid WHERE id = $1::uuid`, answerID, job.ID); err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	msgs, err := h.advisorMessages(ctx, c.ID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	c.Title = title
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]any{"conversation": c, "messages": msgs})
}

type advisorEvidenceRow struct {
	Seq       int             `json:"seq"`
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments"`
	Result    json.RawMessage `json:"result,omitempty"`
	Error     string          `json:"error,omitempty"`
	At        time.Time       `json:"at"`
}

// advisorEvidence answers GET /api/advisor/messages/{id}/evidence: the tool
// results an answer of the caller's rests on, in order.
func (h *handler) advisorEvidence(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, errors.New("unauthorized"), http.StatusUnauthorized)
		return
	}
	id := r.PathValue("id")
	if _, err := uuid.Parse(id); err != nil {
		jsonErr(w, errors.New("message not found"), http.StatusNotFound)
		return
	}
	var jobID, modelID string
	err = h.db.QueryRow(ctx, `
		SELECT COALESCE(m.job_id::text, ''), c.model_id::text FROM service.advisor_message m
		JOIN service.advisor_conversation c ON c.id = m.conversation_id
		WHERE m.id = $1::uuid AND c.user_id = $2::uuid`, id, a.UserID).Scan(&jobID, &modelID)
	if errors.Is(err, pgx.ErrNoRows) {
		jsonErr(w, errors.New("message not found"), http.StatusNotFound)
		return
	}
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if ok, err := h.actorCanAccessModel(ctx, a, modelID); err != nil || !ok {
		jsonErr(w, errors.New("message not found"), http.StatusNotFound)
		return
	}
	out := []advisorEvidenceRow{}
	if jobID != "" {
		rows, err := h.db.Query(ctx, `
			SELECT seq, tool, arguments, result, error, created_at FROM service.advisor_evidence
			WHERE job_id = $1::uuid AND tool NOT IN ('context', 'ai_call') ORDER BY seq`, jobID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		out, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (advisorEvidenceRow, error) {
			var e advisorEvidenceRow
			return e, row.Scan(&e.Seq, &e.Tool, &e.Arguments, &e.Result, &e.Error, &e.At)
		})
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
	}
	jsonOK(w, map[string]any{"evidence": out})
}

type advisorMemoryItem struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	KindName string `json:"kind_name"`
	Text     string `json:"text"`
	// State: active (used), stopped, suggested by the Advisor from their
	// feedback and not yet kept, or declined (not suggested again).
	State string `json:"state"`
	// Why: for a suggestion, the feedback it comes from.
	Why       string    `json:"why,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (h *handler) advisorMemoryOf(ctx context.Context, modelID, userID string) ([]advisorMemoryItem, error) {
	rows, err := h.db.Query(ctx, `
		SELECT id::text, kind, text, state, why, created_at, updated_at FROM service.advisor_memory
		WHERE model_id = $1::uuid AND user_id = $2::uuid ORDER BY kind, created_at`, modelID, userID)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (advisorMemoryItem, error) {
		var m advisorMemoryItem
		err := row.Scan(&m.ID, &m.Kind, &m.Text, &m.State, &m.Why, &m.CreatedAt, &m.UpdatedAt)
		m.KindName = advisorMemoryKinds[m.Kind]
		return m, err
	})
	if out == nil {
		out = []advisorMemoryItem{}
	}
	return out, err
}

// advisorMemory answers GET and POST /api/advisor/memory: what the Advisor
// keeps about the caller in a model, and an item the caller adds themselves.
func (h *handler) advisorMemory(w http.ResponseWriter, r *http.Request) {
	modelID := r.URL.Query().Get("model_id")
	var b struct {
		ModelID string `json:"model_id"`
		Kind    string `json:"kind"`
		Text    string `json:"text"`
	}
	if r.Method == http.MethodPost {
		if err := decodeStrict(r, &b); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		modelID = b.ModelID
	}
	a, _, ok := h.advisorPerson(w, r, modelID)
	if !ok {
		return
	}
	ctx := r.Context()
	if r.Method == http.MethodPost {
		if err := h.addAdvisorMemory(ctx, modelID, a.UserID, b.Kind, b.Text, ""); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
	}
	items, err := h.advisorMemoryOf(ctx, modelID, a.UserID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	kinds := []map[string]string{}
	for _, k := range []string{"objective", "preference", "responsibility", "decision", "feedback", "finding", "follow_up"} {
		kinds = append(kinds, map[string]string{"id": k, "name": advisorMemoryKinds[k]})
	}
	names, err := h.advisorNamesOf(ctx, modelID, a.UserID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	feedback, err := h.advisorFeedbackOf(ctx, modelID, a.UserID, 200, time.Time{})
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, map[string]any{"memory": items, "kinds": kinds, "names": names, "feedback": feedback})
}

// addAdvisorMemory keeps one item about a person (theirs or the Advisor's).
func (h *handler) addAdvisorMemory(ctx context.Context, modelID, userID, kind, text, sourceMessageID string) error {
	text = strings.TrimSpace(text)
	if _, ok := advisorMemoryKinds[kind]; !ok {
		return errors.New("kind is one of: objective, preference, responsibility, decision, feedback, finding, follow_up")
	}
	if text == "" || len([]rune(text)) > 2000 {
		return errors.New("the text is 1 to 2,000 characters")
	}
	var n int
	if err := h.db.QueryRow(ctx, `SELECT count(*) FROM service.advisor_memory WHERE model_id = $1::uuid AND user_id = $2::uuid`,
		modelID, userID).Scan(&n); err != nil {
		return err
	}
	if n >= 200 {
		return errors.New("the AI Advisor keeps at most 200 items about one person in a model: remove some first")
	}
	_, err := h.db.Exec(ctx, `
		INSERT INTO service.advisor_memory (model_id, user_id, kind, text, source_message_id)
		VALUES ($1::uuid, $2::uuid, $3, $4, NULLIF($5, '')::uuid)`, modelID, userID, kind, text, sourceMessageID)
	return err
}

// advisorMemoryItemRoute answers PATCH and DELETE /api/advisor/memory/{id}:
// the caller corrects, stops or removes an item about themselves.
func (h *handler) advisorMemoryItemRoute(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, errors.New("unauthorized"), http.StatusUnauthorized)
		return
	}
	id := r.PathValue("id")
	if _, err := uuid.Parse(id); err != nil {
		jsonErr(w, errors.New("item not found"), http.StatusNotFound)
		return
	}
	if r.Method == http.MethodDelete {
		tag, err := h.db.Exec(ctx, `DELETE FROM service.advisor_memory WHERE id = $1::uuid AND user_id = $2::uuid`, id, a.UserID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if tag.RowsAffected() == 0 {
			jsonErr(w, errors.New("item not found"), http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	var b struct {
		Text  *string `json:"text"`
		State *string `json:"state"`
	}
	if err := decodeStrict(r, &b); err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	if b.Text != nil {
		t := strings.TrimSpace(*b.Text)
		if t == "" || len([]rune(t)) > 2000 {
			jsonErr(w, errors.New("the text is 1 to 2,000 characters"), http.StatusBadRequest)
			return
		}
		b.Text = &t
	}
	if b.State != nil && *b.State != "active" && *b.State != "stopped" && *b.State != "declined" {
		jsonErr(w, errors.New("state is active, stopped or declined"), http.StatusBadRequest)
		return
	}
	var item advisorMemoryItem
	err = h.db.QueryRow(ctx, `
		UPDATE service.advisor_memory SET text = COALESCE($3, text), state = COALESCE($4, state), updated_at = now()
		WHERE id = $1::uuid AND user_id = $2::uuid
		RETURNING id::text, kind, text, state, why, created_at, updated_at`, id, a.UserID, b.Text, b.State).
		Scan(&item.ID, &item.Kind, &item.Text, &item.State, &item.Why, &item.CreatedAt, &item.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		jsonErr(w, errors.New("item not found"), http.StatusNotFound)
		return
	}
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	item.KindName = advisorMemoryKinds[item.Kind]
	jsonOK(w, item)
}

// developerAdvisorSettings answers GET and PUT
// /api/developer/advisor-settings?model_id=: whether the model's chat is on
// (S7-1).
func (h *handler) developerAdvisorSettings(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, errors.New("unauthorized"), http.StatusUnauthorized)
		return
	}
	modelID := r.URL.Query().Get("model_id")
	if !h.developsModel(w, r, a, modelID) {
		return
	}
	if r.Method == http.MethodPut {
		var b advisorSettingsChange
		if err := decodeStrict(r, &b); err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		if err := h.saveAdvisorSettings(ctx, a, modelID, b, false); err != nil {
			writeStatusErr(w, err)
			return
		}
	}
	s, err := h.advisorSettingsOf(ctx, modelID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, s)
}

// advisorSettingsChange is a change of a model's AI Advisor settings: what
// it names changes, the rest stays.
type advisorSettingsChange struct {
	ChatEnabled   *bool                 `json:"chat_enabled"`
	NotifyEnabled *bool                 `json:"notify_enabled"`
	Destinations  *[]advisorDestination `json:"destinations"`
}

// saveAdvisorSettings saves a change of a model's AI Advisor settings, each
// part audited; with checkOnly it only checks it (an AI Developer plan's
// check).
func (h *handler) saveAdvisorSettings(ctx context.Context, a *actor, modelID string, b advisorSettingsChange, checkOnly bool) error {
	if b.Destinations != nil {
		if err := h.checkDestinations(ctx, modelID, *b.Destinations); err != nil {
			return &statusError{status: http.StatusBadRequest, msg: err.Error()}
		}
	}
	if checkOnly {
		return nil
	}
	if b.Destinations != nil {
		raw, _ := json.Marshal(*b.Destinations)
		if _, err := h.db.Exec(ctx, `
			INSERT INTO service.advisor_settings (model_id, destinations, updated_by) VALUES ($1::uuid, $2, $3::uuid)
			ON CONFLICT (model_id) DO UPDATE SET destinations = EXCLUDED.destinations,
			    updated_by = EXCLUDED.updated_by, updated_at = now()`, modelID, raw, a.UserID); err != nil {
			return err
		}
		h.auditAdvisorSettings(ctx, a, modelID, map[string]string{"destinations": string(raw)})
	}
	if b.ChatEnabled != nil {
		if _, err := h.db.Exec(ctx, `
			INSERT INTO service.advisor_settings (model_id, chat_enabled, updated_by) VALUES ($1::uuid, $2, $3::uuid)
			ON CONFLICT (model_id) DO UPDATE SET chat_enabled = EXCLUDED.chat_enabled,
			    updated_by = EXCLUDED.updated_by, updated_at = now()`, modelID, *b.ChatEnabled, a.UserID); err != nil {
			return err
		}
		h.auditAdvisorSettings(ctx, a, modelID, map[string]string{"chat_enabled": fmt.Sprint(*b.ChatEnabled)})
	}
	// Notifications are turned on apart from the chat (UX-03).
	if b.NotifyEnabled != nil {
		if _, err := h.db.Exec(ctx, `
			INSERT INTO service.advisor_settings (model_id, notify_enabled, updated_by) VALUES ($1::uuid, $2, $3::uuid)
			ON CONFLICT (model_id) DO UPDATE SET notify_enabled = EXCLUDED.notify_enabled,
			    updated_by = EXCLUDED.updated_by, updated_at = now()`, modelID, *b.NotifyEnabled, a.UserID); err != nil {
			return err
		}
		h.auditAdvisorSettings(ctx, a, modelID, map[string]string{"notify_enabled": fmt.Sprint(*b.NotifyEnabled)})
	}
	return nil
}

// destinationsInLive is a model's destinations named in its live revision:
// each metric and dimension by lineage, so they follow a new live revision;
// one the live revision lacks stays as it was, and matches nothing.
func (h *handler) destinationsInLive(ctx context.Context, modelID string, raw json.RawMessage) json.RawMessage {
	var dests []advisorDestination
	if json.Unmarshal(raw, &dests) != nil || len(dests) == 0 {
		return raw
	}
	var ids []string
	for _, d := range dests {
		ids = append(ids, d.MetricID)
		for dim := range d.Members {
			ids = append(ids, dim)
		}
	}
	live := map[string]string{}
	rows, err := h.db.Query(ctx, `
		SELECT x.id::text, l.id::text FROM model.metric_def x
		JOIN model.metric_def l ON l.model_id = x.model_id AND COALESCE(l.lineage_id, l.id) = COALESCE(x.lineage_id, x.id)
		     AND l.revision_id = (SELECT active_revision_id FROM core.model WHERE id = $2::uuid)
		WHERE x.id = ANY($1::uuid[])
		UNION ALL
		SELECT x.id::text, l.id::text FROM model.dimension_def x
		JOIN model.dimension_def l ON l.model_id = x.model_id AND COALESCE(l.lineage_id, l.id) = COALESCE(x.lineage_id, x.id)
		     AND l.revision_id = (SELECT active_revision_id FROM core.model WHERE id = $2::uuid)
		WHERE x.id = ANY($1::uuid[])`, ids, modelID)
	if err != nil {
		return raw
	}
	for rows.Next() {
		var from, to string
		if rows.Scan(&from, &to) == nil {
			live[from] = to
		}
	}
	rows.Close()
	for i, d := range dests {
		if to := live[d.MetricID]; to != "" {
			dests[i].MetricID = to
		}
		members := map[string][]string{}
		for dim, codes := range d.Members {
			members[cmpOr(live[dim], dim)] = codes
		}
		dests[i].Members = members
	}
	out, err := json.Marshal(dests)
	if err != nil {
		return raw
	}
	return out
}

// auditAdvisorSettings records a change of a model's Advisor settings.
func (h *handler) auditAdvisorSettings(ctx context.Context, a *actor, modelID string, md map[string]string) {
	auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
		Category: auditlog.CategoryAdmin, EventType: auditlog.EventAdvisorSettingsChanged,
		ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
		ResourceType: "advisor_settings", ResourceID: modelID, Metadata: md,
	})
}

// advisorDestination is where proposed values may be saved (S7-6): a metric,
// narrowed by members of some of its dimensions.
type advisorDestination struct {
	MetricID string              `json:"metric_id"`
	Members  map[string][]string `json:"members"`
}

// checkDestinations checks that each destination names an input metric of
// the model and members its dimensions have.
func (h *handler) checkDestinations(ctx context.Context, modelID string, dests []advisorDestination) error {
	if len(dests) > 50 {
		return errors.New("at most 50 destinations")
	}
	for _, d := range dests {
		var input bool
		err := h.db.QueryRow(ctx, `SELECT m.is_input FROM model.metric_def m WHERE m.id = $1::uuid AND m.model_id = $2::uuid`,
			d.MetricID, modelID).Scan(&input)
		if err != nil || !input {
			return fmt.Errorf("%s is not an input metric of this model", d.MetricID)
		}
		for dim, codes := range d.Members {
			if len(codes) == 0 {
				return errors.New("a destination's dimension needs at least one member")
			}
			var n int
			if err := h.db.QueryRow(ctx, `SELECT count(DISTINCT code) FROM model.dimension_member WHERE dimension_id = $1::uuid AND code = ANY($2)`,
				dim, codes).Scan(&n); err != nil || n != len(codes) {
				return fmt.Errorf("a member of dimension %s does not exist", dim)
			}
		}
	}
	return nil
}

// cutText keeps the first n characters of s.
func cutText(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}
