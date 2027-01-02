package gateway

// The AI Advisor's tools (docs/ADVISOR_FORECASTING_PLAN.md, stage 7). Every
// tool runs here, in the gateway, as the person the turn is for: the reads
// are the chat connector's own (internal/reporting through the in-process
// route reader, so the person's access rules apply as in the console), the
// others are the gateway's. The model is the turn's own; no tool takes
// another (SEC-01: no cross-model Advisor access).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/mavericks-engine/mavericks/internal/advisorfig"
	"github.com/mavericks-engine/mavericks/internal/aiassistant/providers"
	"github.com/mavericks-engine/mavericks/internal/reporting"
)

// advisorTurn is one turn being answered: its job, its person and their
// pinned reading session.
type advisorTurn struct {
	s      *Services
	hj     heldJob
	person *actor
	sess   *reporting.Session
	pin    reporting.Pinned
	input  advisorTurnInput
	refs   advisorRefs // names taken as ids (advisor_refs.go)
}

type advisorTurnInput struct {
	ConversationID string `json:"conversation_id"`
	QuestionID     string `json:"question_id"`
	AnswerID       string `json:"answer_id"`
}

type advisorTool struct {
	def providers.ToolDef
	run func(ctx context.Context, t *advisorTurn, args json.RawMessage) (any, error)
}

// schema is a tool's parameters: an object of the given properties, of which
// required must be given.
func schema(props string, required ...string) json.RawMessage {
	req, _ := json.Marshal(required)
	if required == nil {
		req = []byte("[]")
	}
	return json.RawMessage(`{"type":"object","properties":{` + props + `},"required":` + string(req) + `,"additionalProperties":false}`)
}

const (
	propSearch    = `"search":{"type":"string","description":"optional text to match in names"}`
	propGridID    = `"grid_id":{"type":"string","description":"grid id from list_grids"}`
	propQueryBody = `"grid_id":{"type":"string","description":"grid id from list_grids"},` +
		`"metric_ids":{"type":"array","items":{"type":"string"},"description":"metric ids from describe_grid; all the grid's when left out"},` +
		`"filters":{"type":"object","additionalProperties":{"type":"string"},"description":"dimension id to one member code (from list_members); a parent member covers its whole subtree"},` +
		`"group_by":{"type":"string","description":"dimension id to break values down by (up to 500 members); one total per metric when left out. Also filtered by this dimension, the rows are the filtered member and the members under it (a year by month, a category by product)"},` +
		`"then_by":{"type":"array","items":{"type":"string"},"description":"more dimension ids after group_by: each of its members broken down by these too, one row per combination (member_code_2 and member_2 name the second dimension, and so on), so product by month is one read; at most 500 rows"},` +
		`"leaves_only":{"type":"boolean","description":"with group_by: leaf members only"}`
)

func decodeArgs(args json.RawMessage, v any) error {
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage(`{}`)
	}
	if err := json.Unmarshal(args, v); err != nil {
		return fmt.Errorf("the arguments are not valid: %w", err)
	}
	return nil
}

// advisorTools is every tool a turn may offer, in the order they are offered.
var advisorTools = []advisorTool{
	{def: providers.ToolDef{Name: "list_grids",
		Description: "Grids of the model the person can read, with their dimensions and how many metrics they can see.",
		Parameters:  schema(propSearch)},
		run: func(ctx context.Context, t *advisorTurn, args json.RawMessage) (any, error) {
			var in struct{ Search string }
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			grids, err := t.sess.ListGrids(ctx, t.pin, in.Search)
			return map[string]any{"grids": grids}, err
		}},
	{def: providers.ToolDef{Name: "describe_grid",
		Description: "A grid's metrics (input or calculated, unit, format, how totals add up) and dimensions.",
		Parameters:  schema(propGridID, "grid_id")},
		run: func(ctx context.Context, t *advisorTurn, args json.RawMessage) (any, error) {
			var in struct {
				GridID string `json:"grid_id"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			return t.sess.DescribeGrid(ctx, t.pin, t.gridRef(ctx, in.GridID))
		}},
	{def: providers.ToolDef{Name: "list_members",
		Description: "Members of one grid dimension the person can see, in the dimension's order (calendar order for time), for filters and group_by.",
		Parameters: schema(propGridID+`,"dimension_id":{"type":"string","description":"dimension id from describe_grid"},`+propSearch+
			`,"parent_code":{"type":"string","description":"only the children of this member"},"limit":{"type":"integer"},"cursor":{"type":"string","description":"from the previous page"}`,
			"grid_id", "dimension_id")},
		run: func(ctx context.Context, t *advisorTurn, args json.RawMessage) (any, error) {
			var in struct {
				GridID      string `json:"grid_id"`
				DimensionID string `json:"dimension_id"`
				Search      string `json:"search"`
				ParentCode  string `json:"parent_code"`
				Limit       int    `json:"limit"`
				Cursor      string `json:"cursor"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			grid := t.gridRef(ctx, in.GridID)
			return t.sess.ListMembers(ctx, t.pin, reporting.MemberQuery{GridID: grid, DimensionID: t.dimRef(ctx, grid, in.DimensionID),
				Search: in.Search, ParentCode: in.ParentCode, Limit: in.Limit, Cursor: in.Cursor})
		}},
	{def: providers.ToolDef{Name: "query_grid",
		Description: "Metric values of a grid, calculated live by the model: one total per metric for the filtered slice, or values per member of a group_by dimension. Each value has a state: only \"ok\" values are numbers; missing, hidden or not-yet-calculated values are not zero.",
		Parameters:  schema(propQueryBody, "grid_id")},
		run: func(ctx context.Context, t *advisorTurn, args json.RawMessage) (any, error) {
			var in gridQueryArgs
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			res, err := t.sess.QueryGrid(ctx, t.pin, t.resolved(ctx, in).query())
			if err != nil {
				return nil, err
			}
			return compactGrid(res), nil
		}},
	{def: providers.ToolDef{Name: "compare_grid",
		Description: "Two readings of a grid compared value by value: actual against budget, one period against another, one scenario against another. Each takes one metric and the same group_by.",
		Parameters: schema(`"current":{"type":"object","properties":{`+propQueryBody+`},"required":["grid_id"]},`+
			`"baseline":{"type":"object","properties":{`+propQueryBody+`},"required":["grid_id"]}`, "current", "baseline")},
		run: func(ctx context.Context, t *advisorTurn, args json.RawMessage) (any, error) {
			var in struct {
				Current  gridQueryArgs `json:"current"`
				Baseline gridQueryArgs `json:"baseline"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			res, err := t.sess.Compare(ctx, t.pin, t.resolved(ctx, in.Current).query(), t.resolved(ctx, in.Baseline).query())
			if err != nil {
				return nil, err
			}
			return compactComparison(res), nil
		}},
	{def: providers.ToolDef{Name: "list_tables",
		Description: "Tables of records of the model the person can open (requests, deals, expenses and other records people save), with their fields.",
		Parameters:  schema(propSearch)},
		run: func(ctx context.Context, t *advisorTurn, args json.RawMessage) (any, error) {
			var in struct{ Search string }
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			tables, err := t.sess.ListTables(ctx, t.pin, in.Search)
			return map[string]any{"tables": tables}, err
		}},
	{def: providers.ToolDef{Name: "query_records",
		Description: "Records of one table, or totals over them (count, sum, avg, min, max) grouped by fields or a date's period.",
		Parameters: schema(`"table_id":{"type":"string","description":"table id from list_tables"},`+
			`"filters":{"type":"array","items":{"type":"object","properties":{"field":{"type":"string"},"op":{"type":"string","description":"eq (default), ne, in, not_in, gt, gte, lt, lte, between, contains, starts_with, empty, not_empty"},"value":{},"values":{"type":"array","items":{}}},"required":["field"]}},`+
			`"search":{"type":"string"},`+
			`"sort":{"type":"array","items":{"type":"object","properties":{"field":{"type":"string"},"desc":{"type":"boolean"}},"required":["field"]}},`+
			`"group_by":{"type":"array","items":{"type":"object","properties":{"field":{"type":"string"},"period":{"type":"string","description":"for a date: day, week, month, quarter or year"}},"required":["field"]}},`+
			`"aggregates":{"type":"array","items":{"type":"object","properties":{"op":{"type":"string","description":"count, count_distinct, sum, avg, min or max"},"field":{"type":"string"}},"required":["op"]}},`+
			`"limit":{"type":"integer"},"offset":{"type":"integer"}`, "table_id")},
		run: func(ctx context.Context, t *advisorTurn, args json.RawMessage) (any, error) {
			var in struct {
				TableID string `json:"table_id"`
				reporting.RecordsQuery
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			return t.sess.QueryRecords(ctx, t.pin, in.TableID, in.RecordsQuery)
		}},
	{def: providers.ToolDef{Name: "list_dashboards",
		Description: "Dashboards of the model the person can open, with their folders.",
		Parameters:  schema(propSearch)},
		run: func(ctx context.Context, t *advisorTurn, args json.RawMessage) (any, error) {
			var in struct{ Search string }
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			list, err := t.sess.ListDashboards(ctx, t.pin, in.Search)
			return map[string]any{"dashboards": list}, err
		}},
	{def: providers.ToolDef{Name: "describe_dashboard",
		Description: "A dashboard's text (its instructions and explanations), its links, and which grid, metrics and filters each widget shows.",
		Parameters:  schema(`"dashboard_id":{"type":"string","description":"from list_dashboards"}`, "dashboard_id")},
		run: func(ctx context.Context, t *advisorTurn, args json.RawMessage) (any, error) {
			var in struct {
				DashboardID string `json:"dashboard_id"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			return t.sess.DescribeDashboard(ctx, t.pin, in.DashboardID)
		}},
	{def: providers.ToolDef{Name: "list_workflows",
		Description: "The model's published workflows (approvals, submissions) the person can see.",
		Parameters:  schema(propSearch)},
		run: func(ctx context.Context, t *advisorTurn, args json.RawMessage) (any, error) {
			var in struct{ Search string }
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			list, err := t.sess.ListWorkflows(ctx, t.pin, in.Search)
			return map[string]any{"workflows": list}, err
		}},
	{def: providers.ToolDef{Name: "describe_workflow",
		Description: "A workflow's steps and the roles that act on each.",
		Parameters:  schema(`"workflow_id":{"type":"string","description":"from list_workflows"}`, "workflow_id")},
		run: func(ctx context.Context, t *advisorTurn, args json.RawMessage) (any, error) {
			var in struct {
				WorkflowID string `json:"workflow_id"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			return t.sess.DescribeWorkflow(ctx, t.pin, in.WorkflowID)
		}},
	{def: providers.ToolDef{Name: "search_documents",
		Description: "Searches the business documents of the model the person may read (strategy, methods, policies): passages with any of the words, those with all or more of them first, with their document. Search once with the key words, then read only the documents you need.",
		Parameters:  schema(`"query":{"type":"string","description":"words to look for"}`, "query")},
		run: func(ctx context.Context, t *advisorTurn, args json.RawMessage) (any, error) {
			var in struct {
				Query string `json:"query"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			hits, err := t.s.h.searchAdvisorDocuments(ctx, t.person, t.hj.job.ModelID, in.Query, 8)
			return map[string]any{"passages": hits}, err
		}},
	{def: providers.ToolDef{Name: "read_document",
		Description: "The text of one business document the person may read, in the version in effect, from a character position on (12,000 characters at a time).",
		Parameters:  schema(`"document_id":{"type":"string"},"from":{"type":"integer","description":"character to start at, 0 first"}`, "document_id")},
		run: func(ctx context.Context, t *advisorTurn, args json.RawMessage) (any, error) {
			var in struct {
				DocumentID string `json:"document_id"`
				From       int    `json:"from"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			return t.readDocument(ctx, in.DocumentID, in.From)
		}},
	{def: providers.ToolDef{Name: "calculate",
		Description: "Works out a figure from figures you read: + - * / ^, parentheses, round(x, digits), abs, min, max, sum, avg, pct_change(from, to). Write numbers without thousands separators. Every figure you give that you did not read must come from here.",
		Parameters: schema(`"expression":{"type":"string"},"what":{"type":"string","description":"what the figure is, in a few words"},` +
			`"figures":{"type":"array","maxItems":30,"description":"several figures at once (a table's columns for each product, say), each with what it is: one call, not one call each","items":{"type":"object","properties":{"what":{"type":"string"},"expression":{"type":"string"}},"required":["what","expression"],"additionalProperties":false}}`)},
		run: func(_ context.Context, _ *advisorTurn, args json.RawMessage) (any, error) {
			return calculateFigures(args)
		}},
	{def: providers.ToolDef{Name: "remember",
		Description: "Keeps something about this person for later conversations in this model: an objective, a preference, a responsibility, a decision, feedback, a finding, or a follow-up they asked for. They can see, correct and remove it. Keep only what they said or clearly agreed to.",
		Parameters: schema(`"kind":{"type":"string","enum":["objective","preference","responsibility","decision","feedback","finding","follow_up"]},`+
			`"text":{"type":"string","description":"one or two sentences"}`, "kind", "text")},
		run: func(ctx context.Context, t *advisorTurn, args json.RawMessage) (any, error) {
			var in struct {
				Kind string `json:"kind"`
				Text string `json:"text"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			if err := t.s.h.addAdvisorMemory(ctx, t.hj.job.ModelID, t.person.UserID, in.Kind, in.Text, t.input.QuestionID); err != nil {
				return nil, err
			}
			return map[string]any{"kept": true}, nil
		}},
}

type gridQueryArgs struct {
	GridID     string            `json:"grid_id"`
	MetricIDs  []string          `json:"metric_ids"`
	Filters    map[string]string `json:"filters"`
	GroupBy    string            `json:"group_by"`
	ThenBy     []string          `json:"then_by"`
	LeavesOnly bool              `json:"leaves_only"`
}

func (a gridQueryArgs) query() reporting.GridQuery {
	return reporting.GridQuery{GridID: a.GridID, MetricIDs: a.MetricIDs, Filters: a.Filters, GroupBy: a.GroupBy, ThenBy: a.ThenBy, LeavesOnly: a.LeavesOnly}
}

func advisorToolByName(name string) (advisorTool, bool) {
	for _, t := range advisorTools {
		if t.def.Name == name {
			return t, true
		}
	}
	return advisorTool{}, false
}

// readDocument is a document's text in the version in effect, if the person
// may read it (the same rule as the list of their documents).
func (t *advisorTurn) readDocument(ctx context.Context, documentID string, from int) (any, error) {
	k, err := t.s.h.advisorKnowledgeFor(ctx, t.person, t.hj.job.ModelID)
	if err != nil {
		return nil, err
	}
	var doc *advisorKnowledgeDoc
	for i := range k.Documents {
		if k.Documents[i].ID == documentID {
			doc = &k.Documents[i]
		}
	}
	if doc == nil {
		return nil, errors.New("not_found: no document of this model the person may read has that id")
	}
	var text string
	if err := t.s.h.db.QueryRow(ctx, `SELECT text FROM service.document_version WHERE document_id = $1::uuid AND version = $2`,
		documentID, doc.Version).Scan(&text); err != nil {
		return nil, err
	}
	r := []rune(text)
	from = min(max(from, 0), len(r))
	to := min(from+12000, len(r))
	out := map[string]any{"document_id": doc.ID, "title": doc.Title, "version": doc.Version,
		"effective_from": doc.EffectiveFrom, "from": from, "text": string(r[from:to]), "length": len(r)}
	if to < len(r) {
		out["next_from"] = to
	}
	return out, nil
}

// toolError is what a tool's failure tells the Advisor: the read's own code
// and message, never an internal error's detail.
func toolError(err error) string {
	var re *reporting.Error
	if errors.As(err, &re) {
		return re.Code + ": " + re.Message
	}
	var se *statusError
	if errors.As(err, &se) {
		return se.msg
	}
	msg := err.Error()
	if strings.Contains(msg, "SQLSTATE") || strings.Contains(msg, "pgx") {
		return "unavailable: the call could not be completed; try again"
	}
	return msg
}

// advisorMaxFigures is how many figures one calculate call works out.
const advisorMaxFigures = 30

// calculateFigures is the calculate tool: one expression, or several at once
// (demo video 17, 2027-01-01: a campaign's five products took 29 calls, one
// figure each, and ran into the turn's 36 tool calls before the returns were
// worked out). A figure that cannot be worked out says why, beside the rest.
func calculateFigures(args json.RawMessage) (any, error) {
	var in struct {
		Expression string `json:"expression"`
		What       string `json:"what"`
		Figures    []struct {
			What       string `json:"what"`
			Expression string `json:"expression"`
		} `json:"figures"`
	}
	if err := decodeArgs(args, &in); err != nil {
		return nil, err
	}
	if len(in.Figures) == 0 {
		if strings.TrimSpace(in.Expression) == "" {
			return nil, errors.New("invalid_request: give an expression, or figures (several at once)")
		}
		v, err := advisorfig.Calculate(in.Expression)
		if err != nil {
			return nil, err
		}
		return map[string]any{"what": in.What, "expression": in.Expression, "result": v}, nil
	}
	if len(in.Figures) > advisorMaxFigures {
		return nil, fmt.Errorf("invalid_request: at most %d figures in one call", advisorMaxFigures)
	}
	out := make([]map[string]any, 0, len(in.Figures))
	for _, f := range in.Figures {
		v, err := advisorfig.Calculate(f.Expression)
		if err != nil {
			out = append(out, map[string]any{"what": f.What, "expression": f.Expression, "error": err.Error()})
			continue
		}
		out = append(out, map[string]any{"what": f.What, "expression": f.Expression, "result": v})
	}
	return map[string]any{"figures": out}, nil
}
