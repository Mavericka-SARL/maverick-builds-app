package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// A model keeps its latest 3 AI drafts (owner decision 2026-12-13, O116):
// a new draft deletes the older ones, never the model's active revision and
// never one whose session spoke in the last half hour; each session whose
// draft went is told so, and its link to the draft is cleared.
func TestModelKeepsItsLatestThreeAIDrafts(t *testing.T) {
	f := setupPromoteFixture(t)
	ctx := context.Background()
	draft := func(i int) (sessionID, revID string) {
		t.Helper()
		sid, pid := f.createSessionWithProposal(t, f.devID, fmt.Sprintf("RetentionDim%d", i))
		status, body := f.do(t, "POST", "/api/ai/sessions/"+sid+"/proposals/"+pid+"/confirm", f.devSub, nil)
		if status != http.StatusOK {
			t.Fatalf("confirm %d: %d %s", i, status, body)
		}
		var resp struct {
			Session struct {
				DraftRevisionID string `json:"draft_revision_id"`
			} `json:"session"`
		}
		_ = json.Unmarshal(body, &resp)
		if resp.Session.DraftRevisionID == "" {
			t.Fatalf("confirm %d made no draft", i)
		}
		return sid, resp.Session.DraftRevisionID
	}
	exists := func(rev string) bool {
		var n int
		_ = f.pool.QueryRow(ctx, `SELECT count(*) FROM model.revision WHERE id = $1::uuid`, rev).Scan(&n)
		return n == 1
	}

	// Four drafts, all spoken in just now: in use, none deleted.
	var sessions, revs []string
	for i := 0; i < 4; i++ {
		s, r := draft(i)
		sessions, revs = append(sessions, s), append(revs, r)
	}
	time.Sleep(500 * time.Millisecond)
	for i, r := range revs {
		if !exists(r) {
			t.Fatalf("draft %d was deleted while its session was in use", i)
		}
	}

	// Age them, draft 0 the oldest, and make draft 0 the model's active
	// revision: it stays whatever its age.
	for i, s := range sessions {
		age := fmt.Sprintf("%d hours", 10-i)
		for _, q := range []string{
			`UPDATE ai_assistant.session SET created_at = now() - $2::interval WHERE id = $1::uuid`,
			`UPDATE ai_assistant.message SET created_at = now() - $2::interval WHERE session_id = $1::uuid`,
		} {
			if _, err := f.pool.Exec(ctx, q, s, age); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := f.pool.Exec(ctx, `UPDATE core.model SET active_revision_id = $2::uuid WHERE id = $1::uuid`, f.modelID, revs[0]); err != nil {
		t.Fatal(err)
	}

	// A fifth draft: the latest 3 drafts are it, draft 3 and draft 2; draft 1
	// goes, draft 0 stays as the active revision.
	_, fifth := draft(4)
	// The pruning runs after the answer: the draft goes, the workspace is
	// re-measured, then the record and the session's note are written.
	noted := func() bool {
		var n int
		_ = f.pool.QueryRow(ctx, `SELECT count(*) FROM ai_assistant.message WHERE session_id = $1::uuid AND content LIKE '%latest 3 AI drafts%'`, sessions[1]).Scan(&n)
		return n > 0
	}
	deadline := time.Now().Add(30 * time.Second)
	for (exists(revs[1]) || !noted()) && time.Now().Before(deadline) {
		time.Sleep(200 * time.Millisecond)
	}
	if exists(revs[1]) {
		t.Fatal("the oldest draft beyond the latest 3 was not deleted")
	}
	for name, r := range map[string]string{"draft 0 (active)": revs[0], "draft 2": revs[2], "draft 3": revs[3], "the new draft": fifth} {
		if !exists(r) {
			t.Errorf("%s was deleted", name)
		}
	}
	var link *string
	if err := f.pool.QueryRow(ctx, `SELECT draft_revision_id::text FROM ai_assistant.session WHERE id = $1::uuid`, sessions[1]).Scan(&link); err != nil {
		t.Fatal(err)
	}
	if link != nil {
		t.Errorf("the session still names its deleted draft %s", *link)
	}
	var note string
	if err := f.pool.QueryRow(ctx, `SELECT content FROM ai_assistant.message WHERE session_id = $1::uuid
		ORDER BY created_at DESC LIMIT 1`, sessions[1]).Scan(&note); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(note, "latest 3 AI drafts") {
		t.Errorf("the session was not told its draft went: %q", note)
	}
	var audited int
	_ = f.pool.QueryRow(ctx, `SELECT count(*) FROM audit.audit_event WHERE resource_id = $1 AND metadata->>'source' = 'ai_draft_retention'`, revs[1]).Scan(&audited)
	if audited != 1 {
		t.Errorf("the deletion was audited %d times, want 1", audited)
	}
}
