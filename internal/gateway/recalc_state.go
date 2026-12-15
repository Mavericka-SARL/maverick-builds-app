package gateway

import (
	"context"
	"time"

	"github.com/mavericks-engine/mavericks/internal/calculation"
)

// A write that answers before its dependents are recalculated leaves the
// revision waiting for a pass; runtime.revision_recalc_state counts what was
// asked for and what has run, and the grid read reports the gap
// (recalc_pending) so the console shows calculated cells as pending until
// the pass lands. A typed number on a 128-metric model used to wait ~4 s for
// the recalculation; a business user's removed row stayed in the totals for a
// minute with nothing saying so.

// recalcStaleAfter: a gap older than this is a pass cut short (a restart),
// not one still running.
const recalcStaleAfter = "15 minutes"

// recalcInBackground marks revisionID as awaiting a recalculation, then runs
// fn after the request has answered; the mark is lifted when fn ends, failed
// or not (a failed metric records its own error).
func (h *handler) recalcInBackground(ctx context.Context, revisionID, what string, fn func(ctx context.Context)) {
	h.recalcInBackgroundScoped(ctx, revisionID, what, nil, fn)
}

// recalcInBackgroundScoped is recalcInBackground for a write naming what it
// wrote (pendingScopeOf): a grid read reports the pass only where those
// cells can reach what it shows (gridRecalcPending). nil: the revision.
func (h *handler) recalcInBackgroundScoped(ctx context.Context, revisionID, what string, scope []byte, fn func(ctx context.Context)) {
	seq, err := calculation.RequestRecalcScoped(ctx, h.db.For(ctx), revisionID, scope)
	if err != nil {
		h.log.Warn().Err(err).Str("revision", revisionID).Msg("record a pending recalculation")
	}
	keep := context.WithoutCancel(ctx)
	go func() {
		bg, done := h.backgroundRecalc(keep, what)
		defer done()
		defer h.recalcDone(keep, revisionID, seq)
		// The pass answering for the request publishes its plan on it.
		if err == nil {
			bg = calculation.WithPendingRecalc(bg, revisionID, seq)
		}
		fn(bg)
	}()
}

// recalcAfterImport recalculates what an import's metrics reach after the
// request has answered, as a cell write's recalculation runs: the grid shows
// the revision's calculated cells as pending until it lands. An import used
// to start a bare pass nothing recorded, so the grid showed old totals with
// nothing saying they were about to change.
func (h *handler) recalcAfterImport(ctx context.Context, modelID, revisionID, what string, metricIDs []string) {
	sched := calculation.NewScheduler(h.log, calculation.NewStore(h.db.For(ctx)))
	h.recalcInBackground(ctx, revisionID, "recalculation after an "+what, func(bg context.Context) {
		_ = sched.RecalcAffected(bg, modelID, revisionID, metricIDs)
	})
}

func (h *handler) requestRecalc(ctx context.Context, revisionID string) int64 {
	seq, err := calculation.RequestRecalc(ctx, h.db.For(ctx), revisionID)
	if err != nil {
		h.log.Warn().Err(err).Str("revision", revisionID).Msg("record a pending recalculation")
	}
	return seq
}

func (h *handler) recalcDone(ctx context.Context, revisionID string, seq int64) {
	if err := calculation.RecalcFinished(ctx, h.db.For(ctx), revisionID, seq); err != nil {
		h.log.Warn().Err(err).Str("revision", revisionID).Msg("record a finished recalculation")
	}
	h.resumeHeldConditions(ctx)
}

// resumeHeldConditions decides the workflow conditions held while a
// recalculation was pending (workflow.ResumeHeldConditions), now that one
// finished.
func (h *handler) resumeHeldConditions(ctx context.Context) {
	if n := h.workflowStore(ctx).ResumeHeldConditions(context.WithoutCancel(ctx)); n > 0 {
		h.log.Info().Int("steps", n).Msg("decided workflow conditions held for a recalculation")
	}
}

// recalcPending reports whether revisionID has a recalculation still to land.
func (h *handler) recalcPending(ctx context.Context, revisionID string) bool {
	var pending bool
	_ = h.db.For(ctx).QueryRow(ctx, `
		SELECT requested > done AND updated_at > now() - $2::interval
		FROM runtime.revision_recalc_state WHERE revision_id = $1::uuid`, revisionID, recalcStaleAfter).Scan(&pending)
	return pending
}

// exportRecalcWait is how long a file export waits for its revision's
// pending recalculation before refusing.
var exportRecalcWait = 20 * time.Second

// waitRecalculated waits up to limit for revisionID's pending recalculation
// to land; false while it is still running then (or the request ended).
func (h *handler) waitRecalculated(ctx context.Context, revisionID string, limit time.Duration) bool {
	deadline := time.Now().Add(limit)
	for h.recalcPending(ctx, revisionID) {
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(250 * time.Millisecond):
		}
	}
	return true
}

// withPendingRecalcs is ctx naming each revision's pending request (seqs),
// so the pass answering for it publishes its plan on it
// (calculation.WithPendingRecalc).
func withPendingRecalcs(ctx context.Context, seqs map[string]int64) context.Context {
	for rev, seq := range seqs {
		if seq > 0 {
			ctx = calculation.WithPendingRecalc(ctx, rev, seq)
		}
	}
	return ctx
}
