package gateway

import (
	"context"
	"time"

	"github.com/mavericks-engine/mavericks/pkg/auditlog"
)

// AI draft retention (owner decision 2026-12-13, O116): a model keeps its
// latest AIDraftsKept AI draft revisions; older ones are deleted
// automatically. A workspace building with the AI Developer used to collect
// a draft per session, each holding the whole model's calculated results —
// 8 of an education workspace's 10 revisions, most of its storage.
//
// An AI draft is the revision a session works in (session.draft_revision_id,
// not yet promoted: promoting clears the link, so a promoted draft — the
// developer's working revision — is never one). "Latest" is by the last
// message of the sessions working in it. Never deleted: the model's active
// revision, and a draft whose session spoke within aiDraftInUse (a turn may
// be running in it; it is deleted at a later new draft if still old).
const (
	AIDraftsKept  = 3
	aiDraftInUse  = 30 * time.Minute
	aiDraftsLimit = 50 // drafts deleted at most in one pass
)

// pruneAIDrafts deletes the AI drafts of modelID beyond the latest
// AIDraftsKept, writing a note into each session whose draft it deleted.
// Returns how many it deleted. Runs after a new draft is made, apart from
// the request (a delete waits for the revision's rows); a failure is logged
// and tried again at the next new draft.
func (h *handler) pruneAIDrafts(ctx context.Context, modelID, actorUserID string) (int, error) {
	db := h.db.For(ctx)
	rows, err := db.Query(ctx, `
		WITH drafts AS (
			SELECT s.draft_revision_id AS rev,
			       max(GREATEST(s.created_at, COALESCE(
			           (SELECT max(m.created_at) FROM ai_assistant.message m WHERE m.session_id = s.id),
			           s.created_at))) AS active_at,
			       array_agg(s.id::text) AS sessions
			FROM ai_assistant.session s
			JOIN model.revision r ON r.id = s.draft_revision_id
			WHERE r.model_id = $1::uuid AND s.promoted_at IS NULL
			GROUP BY s.draft_revision_id
		)
		SELECT d.rev::text, d.sessions, d.active_at
		FROM drafts d
		WHERE d.rev IS DISTINCT FROM (SELECT active_revision_id FROM core.model WHERE id = $1::uuid)
		ORDER BY d.active_at DESC, d.rev`, modelID)
	if err != nil {
		return 0, err
	}
	type draft struct {
		rev      string
		sessions []string
		activeAt time.Time
	}
	var all []draft
	for rows.Next() {
		var d draft
		if err := rows.Scan(&d.rev, &d.sessions, &d.activeAt); err != nil {
			rows.Close()
			return 0, err
		}
		all = append(all, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(all) <= AIDraftsKept {
		return 0, nil
	}
	customer := h.customerOfModel(ctx, modelID)
	deleted := 0
	for _, d := range all[AIDraftsKept:] {
		if deleted >= aiDraftsLimit {
			break
		}
		if time.Since(d.activeAt) < aiDraftInUse {
			continue
		}
		if err := h.deleteAndRemeasure(ctx, customer, `DELETE FROM model.revision WHERE id=$1::uuid`, d.rev); err != nil {
			return deleted, err
		}
		deleted++
		// session.draft_revision_id went NULL with the revision (ON DELETE
		// SET NULL): a session continued later starts a new draft.
		auditlog.Log(ctx, db, h.log, auditlog.Fields{
			Category: auditlog.CategoryModelChange, EventType: auditlog.EventRevisionDeleted,
			ActorUserID: actorUserID, ActorRole: "system",
			ResourceType: "revision", ResourceID: d.rev,
			Metadata: map[string]string{"source": "ai_draft_retention", "kept": "3"},
		})
		store := h.aiChatStore(ctx)
		for _, sid := range d.sessions {
			_, _ = store.SaveMessage(ctx, sid, "assistant",
				"This session's draft was deleted automatically: a model keeps its latest 3 AI drafts. "+
					"Sending a new message starts a new draft from the revision you work in.", nil, "", "")
		}
	}
	return deleted, nil
}
