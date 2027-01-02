package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mavericks-engine/mavericks/internal/aiassistant/providers"
)

// What each person thinks of the AI Advisor's advice (stage 9 of the AI
// Advisor plan; MEM-02, QAL-01's personal part): an answer helpful or not,
// with what it should have said; a proposal approved or rejected; a finding
// acknowledged, dismissed or resolved; each with their reason when they give
// one. It is kept for them alone, shown to them, removable by them, and read
// into their own later turns, never anyone else's. The Advisor may suggest a
// preference from it, which counts only once they keep it.

// advisorFeedbackItem is one piece of a person's feedback.
type advisorFeedbackItem struct {
	ID string `json:"id"`
	// Subject is what it is about: answer, proposal or insight.
	Subject    string    `json:"subject"`
	SubjectID  string    `json:"subject_id"`
	Verdict    string    `json:"verdict"`
	Reason     string    `json:"reason"`
	Correction string    `json:"correction"`
	About      string    `json:"about"`
	CreatedAt  time.Time `json:"created_at"`
}

// advisorTurnFeedback is what a turn is told of its person's feedback: the
// latest pieces, and how many of each verdict in the last year.
type advisorTurnFeedback struct {
	Items  []advisorFeedbackItem `json:"items"`
	Counts map[string]int        `json:"counts"`
}

// advisorFeedbackTurnItems is how many of a person's latest feedback a turn
// is told.
const advisorFeedbackTurnItems = 30

// advisorFeedbackOf is a person's feedback in a model, newest first.
func (h *handler) advisorFeedbackOf(ctx context.Context, modelID, userID string, limit int, since time.Time) ([]advisorFeedbackItem, error) {
	rows, err := h.db.Query(ctx, `
		SELECT id::text, CASE WHEN message_id IS NOT NULL THEN 'answer' WHEN proposal_id IS NOT NULL THEN 'proposal' ELSE 'insight' END,
		       COALESCE(message_id, proposal_id, insight_id)::text, verdict, reason, correction, about, created_at
		FROM service.advisor_feedback
		WHERE model_id = $1::uuid AND user_id = $2::uuid AND created_at >= $3
		ORDER BY created_at DESC LIMIT $4`, modelID, userID, since, limit)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (advisorFeedbackItem, error) {
		var f advisorFeedbackItem
		err := row.Scan(&f.ID, &f.Subject, &f.SubjectID, &f.Verdict, &f.Reason, &f.Correction, &f.About, &f.CreatedAt)
		return f, err
	})
	if out == nil {
		out = []advisorFeedbackItem{}
	}
	return out, err
}

// advisorTurnFeedbackOf is a person's feedback as a turn is told it.
func (h *handler) advisorTurnFeedbackOf(ctx context.Context, modelID, userID string) (advisorTurnFeedback, error) {
	since := time.Now().AddDate(-1, 0, 0)
	f := advisorTurnFeedback{Counts: map[string]int{}}
	var err error
	if f.Items, err = h.advisorFeedbackOf(ctx, modelID, userID, advisorFeedbackTurnItems, since); err != nil {
		return f, err
	}
	rows, err := h.db.Query(ctx, `
		SELECT verdict, count(*) FROM service.advisor_feedback
		WHERE model_id = $1::uuid AND user_id = $2::uuid AND created_at >= $3 GROUP BY verdict`, modelID, userID, since)
	if err != nil {
		return f, err
	}
	defer rows.Close()
	for rows.Next() {
		var v string
		var n int
		if err := rows.Scan(&v, &n); err != nil {
			return f, err
		}
		f.Counts[v] = n
	}
	return f, rows.Err()
}

// feedbackText checks a reason and a correction as a person wrote them.
func feedbackText(reason, correction string) (string, string, error) {
	reason, correction = strings.TrimSpace(reason), strings.TrimSpace(correction)
	if len([]rune(reason)) > 1000 {
		return "", "", errors.New("the reason is at most 1,000 characters")
	}
	if len([]rune(correction)) > 2000 {
		return "", "", errors.New("what it should have said is at most 2,000 characters")
	}
	return reason, correction, nil
}

// keepFeedback keeps a person's verdict on one answer, proposal or finding:
// a new one replaces what they said of it before.
func (h *handler) keepFeedback(ctx context.Context, modelID, userID, subject, subjectID, verdict, reason, correction, about string) (advisorFeedbackItem, error) {
	column := map[string]string{"answer": "message_id", "proposal": "proposal_id", "insight": "insight_id"}[subject]
	if column == "" {
		return advisorFeedbackItem{}, errors.New("feedback is about an answer, a proposal or a finding")
	}
	f := advisorFeedbackItem{Subject: subject, SubjectID: subjectID, Verdict: verdict, Reason: reason, Correction: correction,
		About: cutText(strings.TrimSpace(about), 300)}
	// column is one of three fixed names above.
	err := h.db.QueryRow(ctx, `
		INSERT INTO service.advisor_feedback (model_id, user_id, `+column+`, verdict, reason, correction, about)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5, $6, $7)
		ON CONFLICT (user_id, `+column+`) WHERE `+column+` IS NOT NULL
		DO UPDATE SET verdict = EXCLUDED.verdict, reason = EXCLUDED.reason, correction = EXCLUDED.correction, created_at = now()
		RETURNING id::text, created_at`, modelID, userID, subjectID, verdict, reason, correction, f.About).Scan(&f.ID, &f.CreatedAt)
	return f, err
}

// optionalReason reads {"reason": "..."} from a body that may be empty.
func optionalReason(r *http.Request) (string, error) {
	if r.ContentLength == 0 {
		return "", nil
	}
	var b struct {
		Reason string `json:"reason"`
	}
	if err := decodeStrict(r, &b); err != nil {
		return "", err
	}
	reason, _, err := feedbackText(b.Reason, "")
	return reason, err
}

// advisorFeedbackRoute answers POST /api/advisor/feedback: the caller's
// verdict on one of the Advisor's answers to them, with why and what it
// should have said.
func (h *handler) advisorFeedbackRoute(w http.ResponseWriter, r *http.Request) {
	var b struct {
		ModelID    string `json:"model_id"`
		MessageID  string `json:"message_id"`
		Verdict    string `json:"verdict"`
		Reason     string `json:"reason"`
		Correction string `json:"correction"`
	}
	if err := decodeStrict(r, &b); err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	a, _, ok := h.advisorPerson(w, r, b.ModelID)
	if !ok {
		return
	}
	ctx := r.Context()
	if b.Verdict != "helpful" && b.Verdict != "not_helpful" {
		jsonErr(w, errors.New("verdict is helpful or not_helpful"), http.StatusBadRequest)
		return
	}
	reason, correction, err := feedbackText(b.Reason, b.Correction)
	if err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	if _, err := uuid.Parse(b.MessageID); err != nil {
		jsonErr(w, errors.New("answer not found"), http.StatusNotFound)
		return
	}
	// One of the Advisor's answers in one of the caller's conversations in
	// this model; what it answered is kept with the verdict.
	var question string
	err = h.db.QueryRow(ctx, `
		SELECT COALESCE((SELECT q.content FROM service.advisor_message q WHERE q.conversation_id = m.conversation_id AND q.role = 'user'
		                 AND q.created_at <= m.created_at ORDER BY q.created_at DESC LIMIT 1), '')
		FROM service.advisor_message m JOIN service.advisor_conversation c ON c.id = m.conversation_id
		WHERE m.id = $1::uuid AND m.role = 'assistant' AND m.status = 'done' AND c.user_id = $2::uuid AND c.model_id = $3::uuid`,
		b.MessageID, a.UserID, b.ModelID).Scan(&question)
	if errors.Is(err, pgx.ErrNoRows) {
		jsonErr(w, errors.New("answer not found"), http.StatusNotFound)
		return
	}
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	f, err := h.keepFeedback(ctx, b.ModelID, a.UserID, "answer", b.MessageID, b.Verdict, reason, correction, question)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, f)
}

// advisorFeedbackDelete answers DELETE /api/advisor/feedback/{id}: the
// caller removes a piece of their feedback; the Advisor no longer reads it.
func (h *handler) advisorFeedbackDelete(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, errors.New("unauthorized"), http.StatusUnauthorized)
		return
	}
	id := r.PathValue("id")
	if _, err := uuid.Parse(id); err != nil {
		jsonErr(w, errors.New("feedback not found"), http.StatusNotFound)
		return
	}
	tag, err := h.db.Exec(ctx, `DELETE FROM service.advisor_feedback WHERE id = $1::uuid AND user_id = $2::uuid`, id, a.UserID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	if tag.RowsAffected() == 0 {
		jsonErr(w, errors.New("feedback not found"), http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// advisorSuggestionsOpen is how many preferences the Advisor may have
// suggested to one person and not yet heard back on.
const advisorSuggestionsOpen = 3

func init() {
	advisorTools = append(advisorTools, advisorTool{
		def: providers.ToolDef{Name: "suggest_preference",
			Description: "Suggests to this person a preference for your later advice, drawn from their feedback below: when the same reason or correction comes back (twice or more), one sentence in their words, e.g. \"Leave out price cuts that take the margin below 30%.\" It is used only once they keep it; they see why you suggest it.",
			Parameters: schema(`"text":{"type":"string","description":"the preference, one sentence"},`+
				`"why":{"type":"string","description":"the feedback it comes from, briefly"}`, "text", "why")},
		run: func(ctx context.Context, t *advisorTurn, args json.RawMessage) (any, error) {
			var in struct {
				Text string `json:"text"`
				Why  string `json:"why"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			return t.s.h.suggestPreference(ctx, t.hj.job.ModelID, t.person.UserID, in.Text, in.Why)
		}})
	investigationTools["suggest_preference"] = true
}

// suggestPreference keeps a preference the Advisor suggests to a person, to
// be used once they keep it. At most a few wait at a time; one they have
// already, in any state, is not suggested again.
func (h *handler) suggestPreference(ctx context.Context, modelID, userID, text, why string) (any, error) {
	text, why = strings.TrimSpace(text), strings.TrimSpace(why)
	if text == "" || len([]rune(text)) > 500 {
		return nil, errors.New("invalid_request: the preference is one sentence, at most 500 characters")
	}
	if why == "" {
		return nil, errors.New("invalid_request: say which feedback it comes from")
	}
	var open int
	var known bool
	if err := h.db.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE state = 'suggested'), COALESCE(bool_or(lower(text) = lower($3)), false)
		FROM service.advisor_memory WHERE model_id = $1::uuid AND user_id = $2::uuid`, modelID, userID, text).Scan(&open, &known); err != nil {
		return nil, err
	}
	if known {
		return map[string]any{"suggested": false, "note": "They have this preference already, or declined it: not again."}, nil
	}
	if open >= advisorSuggestionsOpen {
		return map[string]any{"suggested": false, "note": "Three suggestions are waiting for them already: not now."}, nil
	}
	if _, err := h.db.Exec(ctx, `
		INSERT INTO service.advisor_memory (model_id, user_id, kind, text, state, why) VALUES ($1::uuid, $2::uuid, 'preference', $3, 'suggested', $4)`,
		modelID, userID, text, cutText(why, 1000)); err != nil {
		return nil, err
	}
	return map[string]any{"suggested": true, "note": "Suggested: they keep or remove it in what the AI Advisor keeps about them. Until then, do not act on it."}, nil
}
