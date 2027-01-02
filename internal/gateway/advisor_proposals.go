package gateway

// The AI Advisor's proposals (docs/ADVISOR_FORECASTING_PLAN.md, stage 7c;
// PLN-03..05, ACT-02..04). A proposal of values names exact cells with their
// value when proposed and the value proposed; each proposed value must come
// from what the turn read or worked out. The model's policy for the person
// decides what follows: off refuses, automatic applies it, within limits
// applies what stays within them, with approval waits for the person. At
// approval the gateway checks again (the live revision, every cell's value,
// the data a forecast it rests on read, the policy) and writes all the cells
// or none, as the person, once. A standalone action changes nothing.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mavericks-engine/mavericks/internal/aiassistant/providers"
	"github.com/mavericks-engine/mavericks/internal/reporting"
	"github.com/mavericks-engine/mavericks/internal/services"
	"github.com/mavericks-engine/mavericks/pkg/auditlog"
)

const advisorMaxProposalCells = 500

type proposalCell struct {
	GridID   string            `json:"grid_id"`
	MetricID string            `json:"metric_id"`
	Members  map[string]string `json:"members"`
	Before   *float64          `json:"before"`
	After    float64           `json:"after"`
	// Label names the cell for people: its metric and members.
	Label string `json:"label,omitempty"`
	// Clear: the cell is to be blank (an undo of a cell that was blank).
	Clear bool `json:"clear,omitempty"`
}

// target is the cell's value once written: nil when it is to be blank.
func (c proposalCell) target() *float64 {
	if c.Clear {
		return nil
	}
	v := c.After
	return &v
}

type advisorProposal struct {
	ID             string          `json:"id"`
	Kind           string          `json:"kind"`
	Action         string          `json:"action,omitempty"`
	Title          string          `json:"title"`
	Reason         string          `json:"reason"`
	Assumptions    []string        `json:"assumptions"`
	Effect         string          `json:"effect"`
	Links          json.RawMessage `json:"links"`
	RevisionID     string          `json:"revision_id,omitempty"`
	Cells          []proposalCell  `json:"cells"`
	Status         string          `json:"status"`
	PolicyMode     string          `json:"policy_mode"`
	Error          string          `json:"error,omitempty"`
	Result         json.RawMessage `json:"result,omitempty"`
	JobID          string          `json:"job_id,omitempty"`
	ConversationID string          `json:"conversation_id,omitempty"`
	CreatedAt      time.Time       `json:"created_at"`
	DecidedAt      *time.Time      `json:"decided_at,omitempty"`
	AppliedAt      *time.Time      `json:"applied_at,omitempty"`
	// Names, for showing: each metric's and each member's.
	Names map[string]string `json:"names,omitempty"`

	appID, modelID, userID, basedOn string
}

const proposalColumns = `id::text, kind, action, title, reason, assumptions, effect, links, COALESCE(revision_id::text, ''), cells,
	status, policy_mode, error, result, COALESCE(job_id::text, ''), COALESCE(conversation_id::text, ''), created_at, decided_at, applied_at,
	application_id::text, model_id::text, user_id::text`

func scanProposal(row pgx.Row) (*advisorProposal, error) {
	var p advisorProposal
	var assumptions, cells []byte
	err := row.Scan(&p.ID, &p.Kind, &p.Action, &p.Title, &p.Reason, &assumptions, &p.Effect, &p.Links, &p.RevisionID, &cells,
		&p.Status, &p.PolicyMode, &p.Error, &p.Result, &p.JobID, &p.ConversationID, &p.CreatedAt, &p.DecidedAt, &p.AppliedAt,
		&p.appID, &p.modelID, &p.userID)
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal(assumptions, &p.Assumptions)
	_ = json.Unmarshal(cells, &p.Cells)
	if p.Assumptions == nil {
		p.Assumptions = []string{}
	}
	if p.Cells == nil {
		p.Cells = []proposalCell{}
	}
	var links []map[string]string
	_ = json.Unmarshal(p.Links, &links)
	for _, l := range links {
		if l["kind"] == "job" {
			p.basedOn = l["id"]
		}
	}
	return &p, nil
}

func init() {
	advisorTools = append(advisorTools[:len(advisorTools)-2:len(advisorTools)-2], append([]advisorTool{
		{def: providers.ToolDef{Name: "propose_values",
			Description: "Proposes new values for exact input cells (a plan, a correction). Each value must come from a result you read or calculated; to save a forecast, use save_forecast, which takes its values from the run itself. The model's policy decides: it is applied now, applied within limits, waits for the person's approval, or is refused. Give the reason, your assumptions and the expected effect.",
			Parameters: schema(`"title":{"type":"string"},"reason":{"type":"string"},"assumptions":{"type":"array","items":{"type":"string"}},`+
				`"effect":{"type":"string","description":"what it changes, in words a person reads: figures rounded as the grid shows them (162.67, not 162.6690074)"},`+
				`"based_on_job_id":{"type":"string","description":"the forecast or optimisation the values come from"},`+
				`"cells":{"type":"array","items":{"type":"object","properties":{"grid_id":{"type":"string"},"metric_id":{"type":"string","description":"an input metric"},`+
				`"members":{"type":"object","additionalProperties":{"type":"string"},"description":"dimension id to one leaf member code, for every dimension of the metric"},`+
				`"value":{"type":"number"}},"required":["grid_id","metric_id","members","value"]}}`, "title", "reason", "cells")},
			run: func(ctx context.Context, t *advisorTurn, args json.RawMessage) (any, error) {
				return t.proposeValues(ctx, args)
			}},
		{def: providers.ToolDef{Name: "save_forecast",
			Description: "Saves a forecast run_forecast made or read in this conversation into an input metric, as a proposal of values without listing its cells: each combination's forecast for each period becomes the cell of that combination and period in the destination metric, with the members you give for its other dimensions (a scenario). Use it when the person asks to save, adopt or keep a forecast. The model's policy decides, as for propose_values: applied now, applied within limits, waiting for the person's approval, or refused. At most 500 cells: save fewer periods at a time when there are more.",
			Parameters: schema(`"job_id":{"type":"string","description":"the forecast's job_id"},"grid_id":{"type":"string","description":"the destination's grid"},`+
				`"metric_id":{"type":"string","description":"the input metric to save into"},`+
				`"members":{"type":"object","additionalProperties":{"type":"string"},"description":"dimension id to one leaf member code, for each dimension of the destination metric the forecast does not cover (a scenario)"},`+
				`"algorithm":{"type":"string","description":"whose forecasts: selected (the best per combination, the default), reconciled, or an algorithm id"},`+
				`"periods":{"type":"array","items":{"type":"string"},"description":"only these period codes; all the forecast's periods when left out"},`+
				`"decimals":{"type":"integer","description":"round each value to this many decimals (0: whole numbers), for a metric that takes no fractions; as the engine made them when left out"},`+
				`"title":{"type":"string"},"reason":{"type":"string"},"assumptions":{"type":"array","items":{"type":"string"}},"effect":{"type":"string","description":"what it changes, in words a person reads: figures rounded as the grid shows them (162.67, not 162.6690074)"}`,
				"job_id", "grid_id", "metric_id", "title")},
			run: func(ctx context.Context, t *advisorTurn, args json.RawMessage) (any, error) {
				return t.saveForecast(ctx, args)
			}},
		{def: providers.ToolDef{Name: "save_optimisation",
			Description: "Saves the plan an optimisation (run_optimisation) made or read in this conversation found, into its decisions' cells, as a proposal of values without listing them: the solver's own values. Use it when the person asks to save, adopt or keep an optimised plan. Only a plan proven optimal or feasible is saved. The model's policy decides, as for propose_values. At most 500 cells: save fewer periods at a time when there are more.",
			Parameters: schema(`"job_id":{"type":"string","description":"the optimisation's job_id"},`+
				`"periods":{"type":"array","items":{"type":"string"},"description":"only these period codes; the whole plan when left out"},`+
				`"title":{"type":"string"},"reason":{"type":"string"},"assumptions":{"type":"array","items":{"type":"string"}},"effect":{"type":"string","description":"what it changes, in words a person reads: figures rounded as the grid shows them (162.67, not 162.6690074)"}`,
				"job_id", "title")},
			run: func(ctx context.Context, t *advisorTurn, args json.RawMessage) (any, error) {
				return t.saveOptimisation(ctx, args)
			}},
		{def: providers.ToolDef{Name: "propose_action",
			Description: "Recommends something the person (or someone in a role) should do, without changing any data: check recent orders, review a promotion's date. Say why, link the metrics and members it concerns, and the expected impact only where evidence supports it; list in assumptions what the impact rests on (each figure read or worked out with calculate).",
			Parameters: schema(`"title":{"type":"string"},"reason":{"type":"string"},"effect":{"type":"string","description":"what it changes, in words a person reads: figures rounded as the grid shows them (162.67, not 162.6690074)"},`+
				`"assumptions":{"type":"array","items":{"type":"string"},"description":"what the expected impact rests on, with its basis: an uplift from past promotions, a margin from the plan, a return worked out with calculate"},`+
				`"links":{"type":"array","items":{"type":"object","properties":{"grid_id":{"type":"string"},"metric_id":{"type":"string"},"members":{"type":"object","additionalProperties":{"type":"string"}}}}}`,
				"title", "reason")},
			run: func(ctx context.Context, t *advisorTurn, args json.RawMessage) (any, error) {
				return t.proposeAction(ctx, args)
			}},
	}, advisorTools[len(advisorTools)-2:]...)...)
}

// proposalCellKey is a cell's identity: its grid, metric and members.
func proposalCellKey(gridID, metricID string, members map[string]string) string {
	dims := make([]string, 0, len(members))
	for d := range members {
		dims = append(dims, d)
	}
	sort.Strings(dims)
	var b strings.Builder
	b.WriteString(gridID + "|" + metricID)
	for _, d := range dims {
		b.WriteString("|" + d + "=" + members[d])
	}
	return b.String()
}

// readCellValues reads the cells' values as hold's person: one series read
// per grid and metric. A cell the read does not return is absent.
func (h *handler) readCellValues(hold heldJob, cells []proposalCell) (map[string]*float64, map[string]string, error) {
	type group struct {
		grid, metric string
		codes        map[string]map[string]bool
	}
	groups := map[string]*group{}
	for _, c := range cells {
		k := c.GridID + "|" + c.MetricID
		g := groups[k]
		if g == nil {
			g = &group{grid: c.GridID, metric: c.MetricID, codes: map[string]map[string]bool{}}
			groups[k] = g
		}
		for d, code := range c.Members {
			if g.codes[d] == nil {
				g.codes[d] = map[string]bool{}
			}
			g.codes[d][code] = true
		}
	}
	out, names := map[string]*float64{}, map[string]string{}
	for _, g := range groups {
		spec := services.SeriesSpec{GridID: g.grid, MetricIDs: []string{g.metric}, Filters: map[string][]string{}}
		read, _, err := h.services.readSeries(hold, spec, "")
		if err != nil {
			return nil, nil, err
		}
		timeDim := read.Time.DimensionID
		for d, codes := range g.codes {
			if d == timeDim {
				continue
			}
			for c := range codes {
				spec.Filters[d] = append(spec.Filters[d], c)
			}
		}
		if len(spec.Filters) > 0 {
			if read, _, err = h.services.readSeries(hold, spec, ""); err != nil {
				return nil, nil, err
			}
		}
		for _, m := range read.Metrics {
			names[m.ID] = firstNonEmpty(m.Label, m.Name)
		}
		for _, d := range read.Dimensions {
			names[d.ID] = firstNonEmpty(d.Label, d.Name)
			for _, m := range d.Members {
				names[d.ID+"="+m.Code] = m.Label
			}
		}
		names[timeDim] = read.Time.Name
		for _, p := range read.Time.Periods {
			names[timeDim+"="+p.Code] = firstNonEmpty(p.Label, p.Code)
		}
		for _, s := range read.Series {
			for i, p := range read.Time.Periods {
				if i >= len(s.Values) {
					break
				}
				members := map[string]string{timeDim: p.Code}
				for d, c := range s.Key {
					members[d] = c
				}
				out[proposalCellKey(g.grid, s.Metric, members)] = s.Values[i]
			}
		}
	}
	// A blank cell's members are in no series the read returned (a forecast
	// saved into an empty scenario): their labels come from the dimensions,
	// so the person reads "Germany · Frozen Pizza", not "DE · FRZ-001". The
	// cells passed the write check as the person, so they may see them.
	var dims, codes []string
	for _, g := range groups {
		for d, cs := range g.codes {
			for c := range cs {
				if _, ok := names[d+"="+c]; !ok {
					dims, codes = append(dims, d), append(codes, c)
				}
			}
		}
	}
	if len(dims) > 0 {
		rows, err := h.db.Query(hold.ctx, `
			SELECT m.dimension_id::text, m.code, COALESCE(NULLIF(m.label, ''), m.code)
			FROM model.dimension_member m JOIN unnest($1::uuid[], $2::text[]) AS w(dim, code)
			  ON m.dimension_id = w.dim AND m.code = w.code`, dims, codes)
		if err != nil {
			return nil, nil, err
		}
		for rows.Next() {
			var d, c, label string
			if err := rows.Scan(&d, &c, &label); err != nil {
				rows.Close()
				return nil, nil, err
			}
			names[d+"="+c] = label
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, nil, err
		}
	}
	return out, names, nil
}

// destinationOf says whether every cell is in the destinations a developer
// set for proposed values (S7-6): the policy's "save proposed values"
// action; any other input cell is official planning data.
func destinationOf(cells []proposalCell, raw json.RawMessage) string {
	var dests []struct {
		MetricID string              `json:"metric_id"`
		Members  map[string][]string `json:"members"`
	}
	_ = json.Unmarshal(raw, &dests)
	in := func(c proposalCell) bool {
	next:
		for _, d := range dests {
			if d.MetricID != c.MetricID {
				continue
			}
			for dim, codes := range d.Members {
				found := false
				for _, code := range codes {
					if c.Members[dim] == code {
						found = true
					}
				}
				if !found {
					continue next
				}
			}
			return true
		}
		return false
	}
	for _, c := range cells {
		if !in(c) {
			return "modify_official_data"
		}
	}
	return "save_proposed_values"
}

// withinLimits says whether a "limited" policy lets the cells be written
// without asking.
func withinLimits(l policyLimits, cells []proposalCell) bool {
	if l.MaxValues != nil && len(cells) > *l.MaxValues {
		return false
	}
	if l.MaxChangePercent != nil {
		for _, c := range cells {
			if c.Before == nil || *c.Before == 0 {
				if c.After != 0 {
					return false
				}
				continue
			}
			if math.Abs(c.After-*c.Before)/math.Abs(*c.Before)*100 > *l.MaxChangePercent+1e-9 {
				return false
			}
		}
	}
	return true
}

// proposeValues is the propose_values tool.
func (t *advisorTurn) proposeValues(ctx context.Context, args json.RawMessage) (any, error) {
	var in struct {
		Title       string   `json:"title"`
		Reason      string   `json:"reason"`
		Assumptions []string `json:"assumptions"`
		Effect      string   `json:"effect"`
		BasedOn     string   `json:"based_on_job_id"`
		Cells       []struct {
			GridID   string            `json:"grid_id"`
			MetricID string            `json:"metric_id"`
			Members  map[string]string `json:"members"`
			Value    *float64          `json:"value"`
		} `json:"cells"`
	}
	if err := decodeArgs(args, &in); err != nil {
		return nil, err
	}
	in.Title = strings.TrimSpace(in.Title)
	if in.Title == "" || len(in.Cells) == 0 {
		return nil, errors.New("invalid_request: a proposal needs a title and at least one cell")
	}
	if len(in.Cells) > advisorMaxProposalCells {
		return nil, fmt.Errorf("invalid_request: a proposal names at most %d cells", advisorMaxProposalCells)
	}
	ev, err := t.advisorEvidenceOf()
	if err != nil {
		return nil, err
	}
	cells := make([]proposalCell, 0, len(in.Cells))
	seen := map[string]bool{}
	var unsupported []string
	for _, c := range in.Cells {
		if c.Value == nil || math.IsNaN(*c.Value) || math.IsInf(*c.Value, 0) {
			return nil, errors.New("invalid_request: every cell needs a number")
		}
		// names where ids are wanted are taken as the ids (advisor_refs.go)
		grid := t.gridRef(ctx, c.GridID)
		metric := t.metricRefs(ctx, grid, []string{c.MetricID})[0]
		members := make(map[string]string, len(c.Members))
		for d, code := range c.Members {
			members[t.dimRef(ctx, grid, d)] = code
		}
		k := proposalCellKey(grid, metric, members)
		if seen[k] {
			return nil, errors.New("invalid_request: a cell is named twice")
		}
		seen[k] = true
		if !ev.HasValue(*c.Value) {
			unsupported = append(unsupported, fmt.Sprint(*c.Value))
		}
		cells = append(cells, proposalCell{GridID: grid, MetricID: metric, Members: members, After: significant15(*c.Value)})
	}
	if len(unsupported) > 0 {
		if len(unsupported) > 8 {
			unsupported = append(unsupported[:8], "…")
		}
		return nil, fmt.Errorf("unsupported: these values are in no result you read or calculated: %s; run the forecast or optimisation they come from, or calculate them, first",
			strings.Join(unsupported, ", "))
	}
	if in.BasedOn != "" {
		if _, err := uuid.Parse(in.BasedOn); err != nil {
			return nil, errors.New("invalid_request: based_on_job_id is not an id")
		}
	}
	return t.submitValues(ctx, in.Title, in.Reason, in.Assumptions, in.Effect, in.BasedOn, cells)
}

// submitValues checks proposed cells as the person, then keeps the
// proposal and lets the model's policy decide: applied now, within limits,
// waiting for approval, or refused. propose_values and save_forecast both
// end here.
func (t *advisorTurn) submitValues(ctx context.Context, title, reason string, assumptionList []string, effect, basedOn string, cells []proposalCell) (any, error) {
	h := t.s.h
	title, reason, effect = wholeFromThousand(title), wholeFromThousand(reason), wholeFromThousand(effect)
	// Each cell must be one the person may write now: the console's own
	// checks (access, input metric, leaf members, locks), without writing.
	if res, err := t.writeCells(ctx, cells, true); err != nil {
		return nil, err
	} else if res.Status != "valid" {
		return nil, fmt.Errorf("refused: %s", firstNonEmpty(res.Note, res.Status))
	}
	before, names, err := h.readCellValues(t.hj, cells)
	if err != nil {
		return nil, err
	}
	for i := range cells {
		c := &cells[i]
		c.Before = before[proposalCellKey(c.GridID, c.MetricID, c.Members)]
		dims := make([]string, 0, len(c.Members))
		for d := range c.Members {
			dims = append(dims, d)
		}
		sort.Strings(dims)
		parts := []string{firstNonEmpty(names[c.MetricID], "a metric")}
		for _, d := range dims {
			parts = append(parts, firstNonEmpty(names[d+"="+c.Members[d]], c.Members[d]))
		}
		c.Label = strings.Join(parts, " · ")
	}
	settings, err := h.advisorSettingsOf(ctx, t.hj.job.ModelID)
	if err != nil {
		return nil, err
	}
	action := destinationOf(cells, settings.Destinations)
	mode, limits, err := h.advisorPolicyFor(ctx, t.person.UserID, t.hj.job.ModelID, action)
	if err != nil {
		return nil, err
	}
	if mode == policyOff {
		return nil, fmt.Errorf("refused: the model's developer does not let the AI Advisor %s for this person", strings.ToLower(actionName(action)))
	}
	var revisionID string
	if err := h.db.QueryRow(ctx, `SELECT COALESCE(active_revision_id::text, '') FROM core.model WHERE id = $1::uuid`, t.hj.job.ModelID).Scan(&revisionID); err != nil {
		return nil, err
	}
	links := []map[string]string{}
	if basedOn != "" {
		links = append(links, map[string]string{"kind": "job", "id": basedOn})
	}
	linksJSON, _ := json.Marshal(links)
	cellsJSON, _ := json.Marshal(cells)
	assumptions, _ := json.Marshal(nonNil(assumptionList))
	p, err := scanProposal(h.db.QueryRow(ctx, `
		INSERT INTO service.advisor_proposal (application_id, model_id, user_id, conversation_id, job_id, kind, action, title,
		    reason, assumptions, effect, links, revision_id, cells, policy_mode)
		VALUES ($1::uuid, $2::uuid, $3::uuid, NULLIF($4, '')::uuid, $5::uuid, 'values', $6, $7, $8, $9, $10, $11, NULLIF($12, '')::uuid, $13, $14)
		RETURNING `+proposalColumns,
		t.hj.job.ApplicationID, t.hj.job.ModelID, t.person.UserID, t.input.ConversationID, t.hj.job.ID, action,
		cutText(title, 300), cutText(reason, 8000), assumptions, cutText(effect, 4000), linksJSON, revisionID, cellsJSON, mode))
	if err != nil {
		return nil, err
	}
	p.Names = names
	out := map[string]any{"proposal_id": p.ID, "policy": mode, "action": actionName(action)}
	for k, v := range proposalCellsForAI(cells) {
		out[k] = v
	}
	if mode == policyAutomatic || (mode == policyLimited && withinLimits(limits, cells)) {
		status, note, err := h.applyAdvisorProposal(ctx, p, t.person, t.hj.job.Subject, "")
		if err != nil {
			return nil, err
		}
		out["status"], out["note"] = status, note
		return out, nil
	}
	out["status"] = "proposed"
	out["note"] = "Waiting for the person's approval: they see it with the values now and proposed, and approve or reject it."
	return out, nil
}

// proposalCellsShown is how many of a proposal's cells its tool result
// lists: a forecast saved for 25 products over six months is 150 cells, and
// all of them, with their labels and ids, are more than the AI is shown of
// one result (it was cut, and the AI could not tell what had happened).
const proposalCellsShown = 20

// proposalCellsForAI is what the tool result says of the cells: all of them
// when there are few; else a count, the first ones and the totals now and
// proposed.
func proposalCellsForAI(cells []proposalCell) map[string]any {
	if len(cells) <= proposalCellsShown {
		return map[string]any{"cells": cells}
	}
	var now, proposed float64
	blank := 0
	for _, c := range cells {
		if c.Before == nil {
			blank++
		} else {
			now += *c.Before
		}
		if !c.Clear {
			proposed += c.After
		}
	}
	return map[string]any{"cells": cells[:proposalCellsShown], "cell_count": len(cells),
		"cells_note": fmt.Sprintf("the first %d of %d cells; the person sees them all", proposalCellsShown, len(cells)),
		"total_now":  now, "blank_now": blank, "total_proposed": proposed}
}

// proposeAction is the propose_action tool (PLN-05).
func (t *advisorTurn) proposeAction(ctx context.Context, args json.RawMessage) (any, error) {
	var in struct {
		Title       string          `json:"title"`
		Reason      string          `json:"reason"`
		Effect      string          `json:"effect"`
		Assumptions []string        `json:"assumptions"`
		Links       json.RawMessage `json:"links"`
	}
	if err := decodeArgs(args, &in); err != nil {
		return nil, err
	}
	in.Title, in.Reason, in.Effect = wholeFromThousand(in.Title), wholeFromThousand(in.Reason), wholeFromThousand(in.Effect)
	if strings.TrimSpace(in.Title) == "" {
		return nil, errors.New("invalid_request: a recommendation needs a title")
	}
	// Its figures (an uplift, a return) are checked as a finding's are: each
	// one read or worked out with calculate.
	assumptions := []string{}
	for _, a := range in.Assumptions {
		if a = strings.TrimSpace(a); a != "" && len(assumptions) < 12 {
			assumptions = append(assumptions, cutText(a, 500))
		}
	}
	ev, err := t.advisorEvidenceOf()
	if err != nil {
		return nil, err
	}
	if missing := ev.Unsupported(strings.Join(append([]string{in.Title, in.Reason, in.Effect}, assumptions...), "\n")); len(missing) > 0 {
		var figs []string
		for _, f := range missing {
			figs = append(figs, f.Text)
		}
		return nil, fmt.Errorf("unsupported: these figures are in no result you read or calculated: %s; read them or work them out with calculate", strings.Join(figs, ", "))
	}
	assumptionsJSON, _ := json.Marshal(assumptions)
	if mode, _, err := t.s.h.advisorPolicyFor(ctx, t.person.UserID, t.hj.job.ModelID, "propose_plans"); err != nil {
		return nil, err
	} else if mode == policyOff {
		return nil, errors.New("refused: the model's developer does not let the AI Advisor propose actions for this person")
	}
	if len(in.Links) == 0 || string(in.Links) == "null" {
		in.Links = json.RawMessage(`[]`)
	}
	var id string
	err = t.s.h.db.QueryRow(ctx, `
		INSERT INTO service.advisor_proposal (application_id, model_id, user_id, conversation_id, job_id, kind, title, reason, effect, assumptions, links, policy_mode)
		VALUES ($1::uuid, $2::uuid, $3::uuid, NULLIF($4, '')::uuid, $5::uuid, 'action', $6, $7, $8, $9, $10, 'automatic') RETURNING id::text`,
		t.hj.job.ApplicationID, t.hj.job.ModelID, t.person.UserID, t.input.ConversationID, t.hj.job.ID,
		cutText(strings.TrimSpace(in.Title), 300), cutText(in.Reason, 8000), cutText(in.Effect, 4000), assumptionsJSON, in.Links).Scan(&id)
	if err != nil {
		return nil, err
	}
	return map[string]any{"proposal_id": id, "status": "proposed", "note": "Shown to the person as a recommendation; nothing changes."}, nil
}

func actionName(id string) string {
	if a, ok := actionByID(id); ok {
		return a.Name
	}
	return id
}

func nonNil(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

// significant15 is v on its 15 significant digits: what a value typed into
// a grid keeps (PostgreSQL turns a float into a number so). A value the AI
// Advisor worked out carries a float's noise past them (570.6425347 × 1.3 =
// 741.8352951100001), which the proposal would have written as it is, and
// which no one could type back (UAT FCT-05, 2027-01-01).
func significant15(v float64) float64 {
	r, err := strconv.ParseFloat(strconv.FormatFloat(v, 'g', 15, 64), 64)
	if err != nil {
		return v
	}
	return r
}

// writeCells writes (or, dry, checks) the cells as the turn's person.
func (t *advisorTurn) writeCells(ctx context.Context, cells []proposalCell, dry bool) (*reporting.WriteResult, error) {
	return t.s.h.writeAdvisorCells(ctx, t.hj.job.Subject, t.hj.job.ApplicationID, t.hj.job.ModelID, cells, dry)
}

func (h *handler) writeAdvisorCells(ctx context.Context, subject, appID, modelID string, cells []proposalCell, dry bool) (*reporting.WriteResult, error) {
	sess := reporting.New(h.services.reader).WithWriter(h.services.reader).As(subject).Via("AI Advisor")
	pin, err := sess.Pin(ctx, appID, modelID, "")
	if err != nil {
		return nil, err
	}
	writes := make([]reporting.CellWrite, 0, len(cells))
	for _, c := range cells {
		if c.Clear {
			writes = append(writes, reporting.CellWrite{MetricID: c.MetricID, Members: c.Members, Clear: true})
			continue
		}
		v := c.After
		writes = append(writes, reporting.CellWrite{MetricID: c.MetricID, Members: c.Members, Value: &v})
	}
	return sess.WriteCells(ctx, pin, writes, dry)
}

// applyAdvisorProposal checks a proposal again and writes it, once. approver
// is the person approving ("" when the policy applies it without asking).
func (h *handler) applyAdvisorProposal(ctx context.Context, p *advisorProposal, person *actor, subject, approver string) (string, string, error) {
	tx, err := h.db.Begin(ctx)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var status string
	if err := tx.QueryRow(ctx, `SELECT status FROM service.advisor_proposal WHERE id = $1::uuid FOR UPDATE`, p.ID).Scan(&status); err != nil {
		return "", "", err
	}
	if status == "applied" {
		return "applied", "It was applied already.", nil
	}
	if status != "proposed" {
		return status, "It is " + status + ".", nil
	}
	settle := func(status, errText, note string, result any) (string, string, error) {
		raw, _ := json.Marshal(result)
		if _, err := tx.Exec(ctx, `
			UPDATE service.advisor_proposal SET status = $2, error = $3, result = $4,
			    decided_by = NULLIF($5, '')::uuid, decided_at = now(),
			    applied_at = CASE WHEN $2 = 'applied' THEN now() END
			WHERE id = $1::uuid`, p.ID, status, errText, raw, approver); err != nil {
			return "", "", err
		}
		if err := tx.Commit(ctx); err != nil {
			return "", "", err
		}
		h.auditProposal(ctx, person, p, status, approver, errText)
		return status, note, nil
	}
	// The live revision it was proposed in.
	var live string
	if err := h.db.QueryRow(ctx, `SELECT COALESCE(active_revision_id::text, '') FROM core.model WHERE id = $1::uuid`, p.modelID).Scan(&live); err != nil {
		return "", "", err
	}
	if p.RevisionID != "" && live != p.RevisionID {
		return settle("stale", "the model's live revision changed since it was proposed", "The model's live revision changed since: ask for a new proposal.", nil)
	}
	// Every cell's value now, read again as the person: a value that moved
	// since makes it a proposal about other figures (ACT-03).
	hold := heldJob{ctx: ctx, grant: services.Grant{AppID: p.appID, ModelID: p.modelID}, job: &services.Job{Subject: subject}}
	now, _, err := h.readCellValues(hold, p.Cells)
	if err != nil {
		return settle("failed", err.Error(), "Its cells could not be read again: "+err.Error(), nil)
	}
	changed, written := 0, 0
	for _, c := range p.Cells {
		cur := now[proposalCellKey(c.GridID, c.MetricID, c.Members)]
		if !sameCellValue(cur, c.Before) {
			changed++
			if sameCellValue(cur, c.target()) {
				written++
			}
		}
	}
	if changed > 0 && written == len(p.Cells) {
		// Written already (a retry after a lost answer): applied, once.
		return settle("applied", "", "It was applied already.", map[string]any{"cells": len(p.Cells)})
	}
	if changed > 0 {
		return settle("stale", fmt.Sprintf("%d of its cells changed since it was proposed", changed),
			fmt.Sprintf("%d of its cells changed since it was proposed: ask for a new proposal.", changed), nil)
	}
	if p.basedOn != "" {
		if job, err := services.NewStore(h.db.For(ctx)).Get(ctx, p.basedOn); err == nil && job.ReadDigest != "" {
			if moved, err := h.jobDataChanged(job, hold, ""); err == nil && moved {
				return settle("stale", "the data the forecast it rests on read has changed", "The data the forecast it rests on read has changed: ask for a new forecast and proposal.", nil)
			}
		}
	}
	mode, _, err := h.advisorPolicyFor(ctx, person.UserID, p.modelID, p.Action)
	if err != nil {
		return "", "", err
	}
	if mode == policyOff {
		return settle("failed", "the policy no longer allows it", "The model's developer no longer allows this.", nil)
	}
	res, err := h.writeAdvisorCells(ctx, subject, p.appID, p.modelID, p.Cells, false)
	if err != nil {
		return settle("failed", toolError(err), "It could not be written: "+toolError(err), nil)
	}
	if res.Status != "written" {
		return settle("failed", firstNonEmpty(res.Note, res.Status), "It could not be written: "+firstNonEmpty(res.Note, res.Status), res)
	}
	return settle("applied", "", fmt.Sprintf("Applied: %d cells written.", res.Cells), res)
}

func sameCellValue(a, b *float64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return math.Abs(*a-*b) <= 1e-9*math.Max(1, math.Abs(*b))
}

func (h *handler) auditProposal(ctx context.Context, person *actor, p *advisorProposal, status, approver, errText string) {
	md := map[string]string{"proposal": p.ID, "kind": p.Kind, "action": p.Action, "policy": p.PolicyMode, "status": status,
		"cells": fmt.Sprint(len(p.Cells)), "for": person.UserID, "initiated_by": "ai_advisor", "job": p.JobID}
	if approver != "" {
		md["approver"] = approver
	}
	if errText != "" {
		md["error"] = cutText(errText, 300)
	}
	if len(p.Cells) > 0 {
		md["grid"], md["metric"] = p.Cells[0].GridID, p.Cells[0].MetricID
	}
	auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
		Category: auditlog.CategoryDataChange, EventType: auditlog.EventAdvisorProposalDecided,
		ActorUserID: firstNonEmpty(approver, person.UserID), ActorRole: strings.Join(person.Roles, ","), ApplicationID: p.appID,
		ResourceType: "advisor_proposal", ResourceID: p.ID, Metadata: md,
	})
}

// proposalsOfJobs is the proposals the turns of jobIDs made, by job.
func (h *handler) proposalsOfJobs(ctx context.Context, jobIDs []string) (map[string][]*advisorProposal, error) {
	out := map[string][]*advisorProposal{}
	if len(jobIDs) == 0 {
		return out, nil
	}
	rows, err := h.db.Query(ctx, `SELECT `+proposalColumns+` FROM service.advisor_proposal WHERE job_id = ANY($1::uuid[]) ORDER BY created_at`, jobIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		p, err := scanProposal(rows)
		if err != nil {
			return nil, err
		}
		out[p.JobID] = append(out[p.JobID], p)
	}
	return out, rows.Err()
}

// advisorProposalOf loads proposal {id} if it is the caller's.
func (h *handler) advisorProposalOf(w http.ResponseWriter, r *http.Request) (*actor, *advisorProposal, bool) {
	ctx := r.Context()
	a, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonErr(w, errors.New("unauthorized"), http.StatusUnauthorized)
		return nil, nil, false
	}
	id := r.PathValue("id")
	if _, err := uuid.Parse(id); err != nil {
		jsonErr(w, errors.New("proposal not found"), http.StatusNotFound)
		return nil, nil, false
	}
	p, err := scanProposal(h.db.QueryRow(ctx, `SELECT `+proposalColumns+` FROM service.advisor_proposal WHERE id = $1::uuid AND user_id = $2::uuid`, id, a.UserID))
	if errors.Is(err, pgx.ErrNoRows) {
		jsonErr(w, errors.New("proposal not found"), http.StatusNotFound)
		return nil, nil, false
	}
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return nil, nil, false
	}
	if ok, err := h.actorCanAccessModel(ctx, a, p.modelID); err != nil || !ok {
		jsonErr(w, errors.New("proposal not found"), http.StatusNotFound)
		return nil, nil, false
	}
	return a, p, true
}

// advisorProposals answers GET /api/advisor/proposals?model_id=: the caller's
// proposals in a model, newest first.
func (h *handler) advisorProposals(w http.ResponseWriter, r *http.Request) {
	modelID := r.URL.Query().Get("model_id")
	a, _, ok := h.advisorPerson(w, r, modelID)
	if !ok {
		return
	}
	rows, err := h.db.Query(r.Context(), `SELECT `+proposalColumns+` FROM service.advisor_proposal
		WHERE model_id = $1::uuid AND user_id = $2::uuid ORDER BY created_at DESC LIMIT 200`, modelID, a.UserID)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	list := []*advisorProposal{}
	for rows.Next() {
		p, err := scanProposal(rows)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		list = append(list, p)
	}
	jsonOK(w, map[string]any{"proposals": list})
}

// advisorProposalAct answers POST /api/advisor/proposals/{id}/{approve,
// reject, done, reverse}: the caller decides on their own proposal.
func (h *handler) advisorProposalAct(w http.ResponseWriter, r *http.Request) {
	a, p, ok := h.advisorProposalOf(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	var sub string
	if err := h.db.QueryRow(ctx, `SELECT COALESCE(keycloak_sub, '') FROM identity.user WHERE id = $1::uuid`, a.UserID).Scan(&sub); err != nil || sub == "" {
		jsonErr(w, errors.New("your account is not one of this workspace's"), http.StatusForbidden)
		return
	}
	// Why they decided as they did, when they say (MEM-02).
	reason, err := optionalReason(r)
	if err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	act := r.PathValue("act")
	var status, note string
	switch {
	case act == "approve" && p.Kind == "values":
		if h.services == nil {
			writeStatusErr(w, &statusError{status: http.StatusServiceUnavailable, msg: "The AI Advisor is not installed on this server."})
			return
		}
		var err error
		if status, note, err = h.applyAdvisorProposal(ctx, p, a, sub, a.UserID); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
	case act == "approve" && p.Kind == "run":
		var err error
		if status, note, err = h.startProposedRun(ctx, p, a); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
	case act == "reject" || (act == "done" && p.Kind == "action"):
		next := map[string]string{"reject": "rejected", "done": "applied"}[act]
		tag, err := h.db.Exec(ctx, `UPDATE service.advisor_proposal SET status = $2, decided_by = $3::uuid, decided_at = now(),
			applied_at = CASE WHEN $2 = 'applied' THEN now() END WHERE id = $1::uuid AND status = 'proposed'`, p.ID, next, a.UserID)
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		if tag.RowsAffected() > 0 {
			h.auditProposal(ctx, a, p, next, a.UserID, "")
		}
		status = next
	case act == "reverse" && p.Kind == "values" && p.Status == "applied":
		// Reversal guidance (ACT-04): the values before, proposed back, to
		// approve like any proposal.
		cells := make([]proposalCell, 0, len(p.Cells))
		for _, c := range p.Cells {
			back := proposalCell{GridID: c.GridID, MetricID: c.MetricID, Members: c.Members, Before: c.target(), Label: c.Label}
			if c.Before == nil {
				back.Clear = true
			} else {
				back.After = *c.Before
			}
			cells = append(cells, back)
		}
		raw, _ := json.Marshal(cells)
		var id string
		if err := h.db.QueryRow(ctx, `
			INSERT INTO service.advisor_proposal (application_id, model_id, user_id, conversation_id, job_id, kind, action, title, reason, revision_id, cells, policy_mode)
			VALUES ($1::uuid, $2::uuid, $3::uuid, NULLIF($4, '')::uuid, NULLIF($9, '')::uuid, 'values', $5, $6, $7, (SELECT active_revision_id FROM core.model WHERE id = $2::uuid), $8, 'approval')
			RETURNING id::text`, p.appID, p.modelID, a.UserID, p.ConversationID, p.Action, cutText("Undo: "+p.Title, 300),
			"The values before \""+p.Title+"\" was applied.", raw, p.JobID).Scan(&id); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		status, note = "proposed", "The values before are proposed back: approve it to undo."
	default:
		jsonErr(w, errors.New("that is not something this proposal can do now"), http.StatusConflict)
		return
	}
	fresh, err := scanProposal(h.db.QueryRow(ctx, `SELECT `+proposalColumns+` FROM service.advisor_proposal WHERE id = $1::uuid`, p.ID))
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	// Their decision, kept for their later advice (MEM-02): what they chose,
	// not whether the Advisor was right.
	if verdict := map[string]string{"approve": "approved", "reject": "rejected", "done": "approved"}[act]; verdict != "" && fresh.Status != "proposed" {
		if _, err := h.keepFeedback(ctx, p.modelID, a.UserID, "proposal", p.ID, verdict, reason, "", p.Title); err != nil {
			h.log.Warn().Err(err).Str("proposal", p.ID).Msg("a decision's feedback was not kept")
		}
	}
	jsonOK(w, map[string]any{"status": status, "note": note, "proposal": fresh})
}

// proposeRun keeps a forecast or optimisation the model's policy asks the
// person to approve first (kind "run"); approved, it starts as them.
func (t *advisorTurn) proposeRun(ctx context.Context, action, title string, run map[string]any) (any, error) {
	links, err := json.Marshal([]any{run})
	if err != nil {
		return nil, err
	}
	var id string
	if err := t.s.h.db.QueryRow(ctx, `
		INSERT INTO service.advisor_proposal (application_id, model_id, user_id, conversation_id, job_id, kind, action, title, links, policy_mode)
		VALUES ($1::uuid, $2::uuid, $3::uuid, NULLIF($4, '')::uuid, $5::uuid, 'run', $6, $7, $8, 'approval') RETURNING id::text`,
		t.hj.job.ApplicationID, t.hj.job.ModelID, t.person.UserID, t.input.ConversationID, t.hj.job.ID, action,
		cutText(title, 300), links).Scan(&id); err != nil {
		return nil, err
	}
	return map[string]any{"proposal_id": id, "status": "proposed",
		"note": "The model's policy asks the person to approve this run first: tell them to approve it below your answer. Once it has run, read its result with forecast_result or optimisation_result and the job id the proposal then shows."}, nil
}

// startProposedRun starts an approved run proposal as the person, once,
// after checking the policy and the run's input again.
func (h *handler) startProposedRun(ctx context.Context, p *advisorProposal, a *actor) (string, string, error) {
	tx, err := h.db.Begin(ctx)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var status string
	if err := tx.QueryRow(ctx, `SELECT status FROM service.advisor_proposal WHERE id = $1::uuid FOR UPDATE`, p.ID).Scan(&status); err != nil {
		return "", "", err
	}
	if status == "applied" {
		return status, "It started already.", nil
	}
	if status != "proposed" {
		return status, "It is " + status + ".", nil
	}
	settle := func(status, errText, note string, result any) (string, string, error) {
		raw, _ := json.Marshal(result)
		if _, err := tx.Exec(ctx, `UPDATE service.advisor_proposal SET status = $2, error = $3, result = $4, decided_by = $5::uuid,
			decided_at = now(), applied_at = CASE WHEN $2 = 'applied' THEN now() END WHERE id = $1::uuid`, p.ID, status, errText, raw, a.UserID); err != nil {
			return "", "", err
		}
		if err := tx.Commit(ctx); err != nil {
			return "", "", err
		}
		h.auditProposal(ctx, a, p, status, a.UserID, errText)
		return status, note, nil
	}
	if mode, _, err := h.advisorPolicyFor(ctx, a.UserID, p.modelID, p.Action); err != nil {
		return "", "", err
	} else if mode == policyOff {
		return settle("failed", "the policy no longer allows it", "The model's developer no longer allows this.", nil)
	}
	var runs []struct {
		Service     string              `json:"service"`
		Input       json.RawMessage     `json:"input"`
		WidgetID    string              `json:"widget_id"`
		Filters     map[string][]string `json:"filters"`
		LimitValues map[string]float64  `json:"limit_values"`
	}
	if err := json.Unmarshal(p.Links, &runs); err != nil || len(runs) == 0 {
		return settle("failed", "the run is not readable", "The run could not be read.", nil)
	}
	run := runs[0]
	var job *services.Job
	switch run.Service {
	case "forecast":
		in, err := h.checkForecastInput(ctx, p.modelID, run.Input)
		if err != nil {
			return settle("failed", toolError(err), "It could not start: "+toolError(err), nil)
		}
		raw, _ := json.Marshal(in)
		job, err = h.services.Enqueue(ctx, a, services.NewJob{Service: services.Forecasting, Kind: "forecast",
			ApplicationID: p.appID, ModelID: p.modelID, TriggerType: "advisor", Input: raw}, false)
		if err != nil {
			return settle("failed", toolError(err), "It could not start: "+toolError(err), nil)
		}
	case "optimise":
		ow, err := h.loadOptimisationWidget(ctx, run.WidgetID)
		if err != nil || ow.Def == nil || ow.base.ModelID != p.modelID || !h.mayOpenDashboard(ctx, a, ow.base.DashboardID) {
			return settle("failed", "the optimisation is gone or not yours to run", "The optimisation is gone or not yours to run.", nil)
		}
		def, err := optimisationRunInput(ow, optimisationRunReq{Filters: run.Filters, LimitValues: run.LimitValues})
		if err != nil {
			return settle("failed", err.Error(), "It could not start: "+err.Error(), nil)
		}
		if job, err = h.startOptimisation(ctx, a, ow, def, ""); err != nil {
			return settle("failed", toolError(err), "It could not start: "+toolError(err), nil)
		}
	default:
		return settle("failed", "unknown run", "The run could not be read.", nil)
	}
	return settle("applied", "", "Started: ask the AI Advisor for its result.", map[string]any{"job_id": job.ID, "service": run.Service})
}
