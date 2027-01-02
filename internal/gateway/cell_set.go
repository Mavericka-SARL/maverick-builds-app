package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/mavericks-engine/mavericks/internal/calculation"
	"github.com/mavericks-engine/mavericks/internal/writeguard"
	"github.com/mavericks-engine/mavericks/pkg/auditlog"
)

// One all-or-nothing write of many cells by one person to one revision (G2 in
// docs/ADVISOR_FORECASTING_PLAN.md): the write behind a batch of cells
// (POST /api/cells/batch, 500 at most), copying values (20,000 at most) and,
// later, saving a forecast. Every cell is checked as a typed one is
// (prepareCell: access rules, workflow locks, closed and posted cells) before
// any is stored; they are stored in one transaction, then recalculated once.
// Each caller keeps its own limit and its own answer.

// cellSet is what a set writes.
type cellSet struct {
	ModelID, RevisionID string
	Cells               []cellBatchCell
	// Infos are metrics the caller checked already (copy values knows its
	// metrics' formats from what it read); any other metric is checked by
	// cellMetric, as for a typed cell.
	Infos map[string]cellMetricInfo
}

// cellSetRecalc is when a set's recalculation runs.
type cellSetRecalc int

const (
	// recalcWait: before the answer.
	recalcWait cellSetRecalc = iota
	// recalcBackground: after the answer, the revision marked as
	// recalculating meanwhile (recalcInBackgroundScoped).
	recalcBackground
)

// cellSetOptions are a caller's choices.
type cellSetOptions struct {
	Op     string // the log's name for the write
	DryRun bool
	// KeepRefusals keeps at most this many refusals (0: all).
	KeepRefusals int
	// Audit adds to the audit event's metadata.
	Audit map[string]string
	// FireGridChange fires the grid_change automation rules of each metric
	// whose value really changed, after the recalculation.
	FireGridChange bool
	Recalc         cellSetRecalc
}

// cellSetResult is what a set did.
type cellSetResult struct {
	RevisionID    string
	Cells         int
	Cleared       int
	Recalculating bool
}

// errCellSetRefused: some cells were refused and nothing was written.
type errCellSetRefused struct {
	Refused []cellBatchRefusal
	Total   int
}

func (e *errCellSetRefused) Error() string {
	return fmt.Sprintf("%d of %d cells were refused; nothing was written", len(e.Refused), e.Total)
}

// checkCellSet checks every cell of set as a's write, and answers the cells
// ready to store, or every refusal. err is a failure the server could not
// decide (a refusal of 500 or more among them).
func (h *handler) checkCellSet(ctx context.Context, a *actor, set cellSet, opt cellSetOptions) ([]preparedCell, []cellBatchRefusal, error) {
	// The checks read each member's chain and the writer's rules once
	// (writeguard.Memo), the rules all at once.
	memo := writeguard.NewMemo()
	if err := memo.PreloadRules(ctx, h.db.For(ctx), a.UserID, set.RevisionID); err != nil {
		h.log.Warn().Err(err).Str("op", opt.Op).Msg("reading the writer's access rules at once failed; checking member by member")
		memo = writeguard.NewMemo()
	}
	ctx = writeguard.WithMemo(ctx, memo)

	infos := map[string]cellMetricInfo{}
	for id, info := range set.Infos {
		infos[id] = info
	}
	metricRefusals := map[string]*cellRefusal{}
	cells := make([]preparedCell, 0, len(set.Cells))
	var refused []cellBatchRefusal
	total := 0
	seen := map[string]int{}
	for i, c := range set.Cells {
		refuse := func(ref *cellRefusal) {
			total++
			if opt.KeepRefusals == 0 || len(refused) < opt.KeepRefusals {
				refused = append(refused, cellBatchRefusal{Index: i, MetricID: c.MetricID, Status: ref.status, Code: ref.code, Error: ref.message})
			}
		}
		if c.MetricID == "" {
			refuse(refuseCell(http.StatusBadRequest, "metric_id is required"))
			continue
		}
		info, known := infos[c.MetricID]
		if !known {
			if mref, done := metricRefusals[c.MetricID]; done {
				refuse(mref)
				continue
			}
			var mref *cellRefusal
			if info, mref = h.cellMetric(ctx, a, set.ModelID, c.MetricID); mref != nil {
				metricRefusals[c.MetricID] = mref
				refuse(mref)
				continue
			}
			infos[c.MetricID] = info
		}
		one := writebackReq{ModelID: set.ModelID, RevisionID: set.RevisionID, MetricID: c.MetricID, DimCodes: c.DimCodes,
			Value: c.Value, Member: c.Member, Text: c.Text, Clear: c.Clear, Expected: c.Expected}
		p, cref := h.prepareCell(ctx, a, set.RevisionID, one, info)
		if cref != nil {
			if cref.status >= http.StatusInternalServerError {
				return nil, nil, errors.New(cref.message)
			}
			refuse(cref)
			continue
		}
		// Two writes to one cell would leave it holding whichever was
		// stored last: the set says which it means instead.
		key := p.metricID + " " + p.dimMembers
		if first, dup := seen[key]; dup {
			refuse(refuseCell(http.StatusBadRequest, "the same cell as cell %d of this batch", first))
			continue
		}
		seen[key] = i
		cells = append(cells, p)
	}
	for _, rf := range refused {
		if rf.Status >= http.StatusInternalServerError {
			return nil, nil, errors.New(rf.Error)
		}
	}
	if total > 0 {
		return nil, refused, &errCellSetRefused{Refused: refused, Total: len(set.Cells)}
	}
	return cells, nil, nil
}

// writeCellSet checks and stores set as a's write, all or nothing. A refusal
// is *errCellSetRefused; a workspace over its plan's limits, the limit's
// error (jsonLimitErr).
func (h *handler) writeCellSet(ctx context.Context, a *actor, set cellSet, opt cellSetOptions) (cellSetResult, error) {
	res := cellSetResult{RevisionID: set.RevisionID}
	cells, _, err := h.checkCellSet(ctx, a, set, opt)
	if err != nil {
		return res, err
	}
	if err := h.checkCellLimits(ctx, set.ModelID, cells); err != nil {
		return res, err
	}
	var metricIDs []string
	for _, c := range cells {
		if c.write.clear {
			res.Cleared++
		}
		if !slices.Contains(metricIDs, c.metricID) {
			metricIDs = append(metricIDs, c.metricID)
		}
	}
	res.Cells = len(cells)
	if opt.DryRun {
		return res, nil
	}
	changedMetrics, err := h.storeCellsChanged(ctx, set.ModelID, set.RevisionID, a.UserID, cells)
	if err != nil {
		return res, err
	}
	// The cells are stored: what follows runs to its end even if the caller
	// stops waiting, so a write is never left without its recalculation.
	done := context.WithoutCancel(ctx)
	md := map[string]string{"model_id": set.ModelID, "revision_id": set.RevisionID,
		"cells": strconv.Itoa(len(cells)), "cleared": strconv.Itoa(res.Cleared), "metrics": strings.Join(metricIDs, ",")}
	for k, v := range opt.Audit {
		md[k] = v
	}
	auditlog.Log(done, h.db.For(done), h.log, auditlog.Fields{
		Category: auditlog.CategoryDataChange, EventType: auditlog.EventCellsWritten,
		ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
		ResourceType: "revision", ResourceID: set.RevisionID, RevisionID: set.RevisionID,
		Metadata: md,
	})
	recalc := func(ctx context.Context) {
		calcLog := h.log.With().Str("op", opt.Op).Logger()
		scheduler := calculation.NewScheduler(calcLog, calculation.NewStore(h.db.For(ctx)))
		if err := recalcWrittenCells(ctx, scheduler, set.ModelID, set.RevisionID, cells); err != nil {
			h.log.Warn().Err(err).Str("op", opt.Op).Msg("recalc failed after a write of cells")
		}
	}
	// grid_change rules fire once per metric written, as they would for one
	// cell of it, after the recalculation (cells()).
	dispatch := func(ctx context.Context) {
		if !opt.FireGridChange {
			return
		}
		appID, _ := h.appIDFromModelID(ctx, set.ModelID)
		if appID == "" {
			return
		}
		for _, metricID := range metricIDs {
			if !changedMetrics[metricID] {
				continue // every value written was the one the cell held
			}
			var sourceGridID string
			_ = h.db.QueryRow(ctx, `SELECT grid_id::text FROM model.grid_metric WHERE metric_id=$1::uuid LIMIT 1`, metricID).Scan(&sourceGridID)
			payload := map[string]string{"model_id": set.ModelID, "revision_id": set.RevisionID, "metric_id": metricID, "grid_id": sourceGridID}
			if members := changedMembers(cells, metricID); members != "" {
				payload["members"] = members
			}
			h.workflowStore(ctx).DispatchEventRules(ctx, appID, set.RevisionID, "grid_change", sourceGridID, a.UserID, payload)
		}
	}
	switch opt.Recalc {
	case recalcBackground:
		h.recalcInBackgroundScoped(done, set.RevisionID, "recalculation after a batch of cell writes", pendingScopeOf(cells), func(bg context.Context) {
			recalc(bg)
			dispatch(bg)
		})
		res.Recalculating = true
	case recalcWait:
		recalc(done)
		go dispatch(done)
	}
	return res, nil
}

// writeCellSetErr answers a writeCellSet failure as the batch route does.
func (h *handler) writeCellSetErr(w http.ResponseWriter, err error, refusedMsg string) {
	var refused *errCellSetRefused
	if errors.As(err, &refused) {
		msg := refusedMsg
		if msg == "" {
			msg = refused.Error()
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": msg, "refused": refused.Refused})
		return
	}
	// A plan's limit answers 402; a checked cell changed since it was read,
	// 409; anything else 500 (jsonErr).
	h.jsonLimitErr(w, err)
}

// storeCellsBulk stores cells as storeCellsChanged's loop does, with one
// statement for each step instead of two per cell: the values the cells hold
// now, the cleared ones' deletion, the new rows. Used when no cell is
// checked against what its writer read and no cell appears twice, where the
// order of the cells cannot matter.
func storeCellsBulk(ctx context.Context, tx pgx.Tx, modelID, revisionID, userID string, cells []preparedCell) (map[string]bool, error) {
	changed := map[string]bool{}
	metrics := make([]string, len(cells))
	dims := make([]string, len(cells))
	for i, c := range cells {
		metrics[i], dims[i] = c.metricID, c.dimMembers
	}
	type heldCell struct {
		value float64
		text  *string
	}
	held := map[int]heldCell{}
	rows, err := tx.Query(ctx, `
		SELECT k.i::int, f.value, f.text_value
		FROM unnest($3::uuid[], $4::jsonb[]) WITH ORDINALITY AS k(metric_id, dims, i)
		JOIN LATERAL (
			SELECT value, text_value FROM runtime.fact_input f
			WHERE f.model_id = $1::uuid AND f.revision_id = $2::uuid AND f.metric_id = k.metric_id
			  AND f.dim_members = k.dims AND f.source_ref IS NULL
			ORDER BY entered_at DESC, id DESC LIMIT 1) f ON true`, modelID, revisionID, metrics, dims)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var i int
		var hc heldCell
		if err := rows.Scan(&i, &hc.value, &hc.text); err != nil {
			rows.Close()
			return nil, err
		}
		held[i-1] = hc
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var clearM, clearD, putM, putD []string
	var putV []float64
	var putT []*string
	for i, c := range cells {
		old, wasHeld := held[i]
		if c.write.clear {
			if wasHeld {
				changed[c.metricID] = true
			}
			clearM, clearD = append(clearM, c.metricID), append(clearD, c.dimMembers)
			continue
		}
		same := wasHeld && old.value == c.write.value &&
			((old.text == nil && c.write.text == nil) || (old.text != nil && c.write.text != nil && *old.text == *c.write.text))
		if !same {
			changed[c.metricID] = true
		}
		putM, putD = append(putM, c.metricID), append(putD, c.dimMembers)
		putV, putT = append(putV, c.write.value), append(putT, c.write.text)
	}
	if len(clearM) > 0 {
		// The archive trigger keeps the deleted rows in fact_input_history
		// with the reason "cleared" (clearCellTx).
		if _, err := tx.Exec(ctx, `SET LOCAL mvx.delete_reason = 'cleared'`); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `
			DELETE FROM runtime.fact_input f
			USING unnest($3::uuid[], $4::jsonb[]) AS k(metric_id, dims)
			WHERE f.model_id = $1::uuid AND f.revision_id = $2::uuid AND f.metric_id = k.metric_id
			  AND f.dim_members = k.dims AND f.source_ref IS NULL`, modelID, revisionID, clearM, clearD); err != nil {
			return nil, err
		}
	}
	if len(putM) > 0 {
		if _, err := tx.Exec(ctx, `
			INSERT INTO runtime.fact_input (model_id, revision_id, metric_id, dim_members, value, entered_by, text_value)
			SELECT $1::uuid, $2::uuid, k.metric_id, k.dims, k.value, $5::uuid, k.text_value
			FROM unnest($3::uuid[], $4::jsonb[], $6::float8[], $7::text[]) WITH ORDINALITY AS k(metric_id, dims, value, text_value, i)
			ORDER BY k.i`, modelID, revisionID, putM, putD, userID, putV, putT); err != nil {
			return nil, err
		}
	}
	return changed, nil
}

// bulkStorable reports whether cells may be stored by storeCellsBulk.
func bulkStorable(cells []preparedCell) bool {
	if len(cells) < 2 {
		return false
	}
	seen := make(map[string]bool, len(cells))
	for _, c := range cells {
		if c.req.Expected.checks() {
			return false
		}
		k := c.metricID + " " + c.dimMembers
		if seen[k] {
			return false
		}
		seen[k] = true
	}
	return true
}

// changedMembers is the members a write of metricID touched, by dimension
// (JSON {dimId: [codes]}), so a rule's investigations start only for people
// who may see them (stage 8). Past 200 members in a dimension it says
// nothing of it: everyone who may open the grid is then asked.
func changedMembers(cells []preparedCell, metricID string) string {
	byDim := map[string]map[string]bool{}
	for _, c := range cells {
		if c.metricID != metricID {
			continue
		}
		var coord map[string]string
		if json.Unmarshal([]byte(c.dimMembers), &coord) != nil {
			return ""
		}
		for d, code := range coord {
			if byDim[d] == nil {
				byDim[d] = map[string]bool{}
			}
			byDim[d][code] = true
		}
	}
	out := map[string][]string{}
	for d, codes := range byDim {
		if len(codes) > 200 {
			continue
		}
		for c := range codes {
			out[d] = append(out[d], c)
		}
		slices.Sort(out[d])
	}
	if len(out) == 0 {
		return ""
	}
	raw, _ := json.Marshal(out)
	return string(raw)
}
