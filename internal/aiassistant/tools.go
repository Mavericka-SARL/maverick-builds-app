package aiassistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mavericks-engine/mavericks/internal/aiassistant/providers"
	"github.com/mavericks-engine/mavericks/internal/metricformula"
)

// ReadTools returns the read-only tool definitions (no confirmation required).
func ReadTools() []providers.ToolDef {
	noParams := json.RawMessage(`{"type":"object","properties":{},"required":[]}`)
	tools := []providers.ToolDef{
		{
			Name:        "get_model_summary",
			Description: "Returns a high-level summary of the current application: name, active revision, and counts of metrics, dimensions, grids, dashboards, and workflows.",
			Parameters:  noParams,
		},
		{
			Name:        "list_metrics",
			Description: "Returns metric definitions of the current revision: name, formula (if calculated), format, aggregation, tags. Narrow it: \"grid\" (the metrics of one grid), \"names\" (just these), or \"search\" (a part of a name, label or formula) — a model of hundreds of metrics is long to read whole, and re-reading it after each refused plan costs the most of a build.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"grid":{"type":"string","description":"A grid's name or id: only its metrics"},"names":{"type":"array","items":{"type":"string"},"description":"Only the metrics of these names"},"search":{"type":"string","description":"Only metrics whose name, label or formula contains this (case ignored)"}},"required":[]}`),
		},
		{
			Name:        "list_dimensions",
			Description: "Returns every dimension and its members: code, label, parent hierarchy, the dimension's DECLARED properties with their data types (text | number | date — only a declared property can be read in a formula as dimension.property), and each member's property values as {key=value} — use these to group or re-parent members by a property (e.g. category). A time dimension is marked [time · granularity] and lists its leaf periods in chronological order with their dates and its aggregate periods (H1, FY26) as such; only such a dimension supports time-series formulas (PREVIOUS, LAG, LEAD, OFFSET, MOVINGSUM, CUMULATE, the *TODATE family incl. HALFYEARTODATE, YEARVALUE/HALFYEARVALUE/QUARTERVALUE/MONTHVALUE, TIMESUM, START, END, ...).",
			Parameters:  noParams,
		},
		{
			Name:        "list_grids",
			Description: "Returns all grid definitions with their metrics and dimensions (and a dimension's display level when one is set).",
			Parameters:  noParams,
		},
		{
			Name:        "list_dashboards",
			Description: "Returns the dashboard folders, then every dashboard with its folder, tags and widgets — each widget's id, type, what it shows, position and size.",
			Parameters:  noParams,
		},
		{
			Name:        "describe_dashboard",
			Description: "Returns one dashboard of the working revision as its users see it: the business roles that may open it, its selector bar, then every widget in reading order — a text widget's whole Markdown (the instructions and explanations the dashboard gives) with where each of its links leads, what each other widget reads (grid, metric, table, integration or automation rule), a button's label, and each widget's settings (widget_props, as update_dashboard_widget takes them) with the metrics, dimensions and grids their ids name. Call it to explain a dashboard or how the app is meant to be used, and before changing a text widget's content.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"dashboard_id":{"type":"string","description":"The dashboard's id from list_dashboards, or its exact name"}},"required":["dashboard_id"]}`),
		},
		{
			Name:        "list_revisions",
			Description: "Returns all revisions for the current model, indicating which is active.",
			Parameters:  noParams,
		},
		{
			Name:        "list_workflows",
			Description: "Returns every workflow definition for this application in the working revision: name, id, trigger event, status (draft/published/archived), and step count. Call get_workflow for a definition's steps.",
			Parameters:  noParams,
		},
		{
			Name:        "get_workflow",
			Description: "Returns one workflow definition in full — steps, context_schema, subject, single_active_instance, approver_may_start, start_roles (who may start it by hand), reopen_roles (who may reopen an approved run), the automation rules that start it, and the Validate verdict. Call it before update_workflow_def on an existing workflow: steps are replaced as a whole list, so you must resupply the current ones plus your change.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"workflow_def_id":{"type":"string","description":"The workflow's id from list_workflows, or its exact name"}},"required":["workflow_def_id"]}`),
		},
		{
			Name:        "validate_workflow",
			Description: "The developer's Validate button: checks a workflow the way Publish will (ids, routes, roles, reachability, loops). Pass workflow_def_id for a stored one, or name + steps (+ context_schema) for steps you are about to propose. Use it before proposing update_workflow_def so the developer is not handed a workflow they cannot publish.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"workflow_def_id":{"type":"string"},"name":{"type":"string"},"steps":{"type":"array","items":{"type":"object"}},"context_schema":{"type":"array","items":{"type":"object"}}},"required":[]}`),
		},
		{
			Name:        "list_workflow_roles",
			Description: "Returns what a step's assignee_roles and a notification's recipient_role may contain: the built-in role codes (the tenant roles and platform_admin), and this application's business roles by name with their member counts and the dashboards of this revision each may open. Call it before assigning any step; propose create_business_role when the role a developer names does not exist.",
			Parameters:  noParams,
		},
		{
			Name:        "list_automation_rules",
			Description: "Returns every automation rule in the working revision: id, name, trigger type, the workflow it starts, its source table/grid/integration, schedule and enabled state. A workflow only ever fires through one of these.",
			Parameters:  noParams,
		},
		{
			Name:        "list_forms",
			Description: "Returns every table of records (the Records tab) in the working revision: name, id, label, field count, whether its records have a status, and whether each person sees only their own. Call get_form for a table's fields.",
			Parameters:  noParams,
		},
		{
			Name:        "get_form",
			Description: "Returns one table of records in full — its fields as JSON, the integrations posting from it, and its record count. Call it before update_form_def on an existing table: fields are replaced as a whole list, so you must resupply the current ones plus your change.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"form_id":{"type":"string","description":"The table's id from list_forms, or its exact name"}},"required":["form_id"]}`),
		},
		{
			Name:        "query_records",
			Description: "Reads a table's records, read-only, as the developer may see them: a page of records matching filters, a search and a sort, or — with group_by and/or aggregates — totals over them (count, count_distinct, sum, avg, min, max; group by a field, or a date field by day/week/month/quarter/year). A filter's field is a field name, or status, created_at, updated_at or created_by (\"me\" is the developer); ops: eq, ne, in, not_in, gt, gte, lt, lte, between (values: [low, high]), contains, starts_with, empty, not_empty. Dates are YYYY-MM-DD. Use it to answer questions about the records people saved (how many, how much, by what) — never estimate from a page of records what a totals query can count.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"table_id":{"type":"string","description":"The table's id from list_forms, or its exact name"},"filters":{"type":"array","items":{"type":"object","properties":{"field":{"type":"string"},"op":{"type":"string","enum":["eq","ne","in","not_in","gt","gte","lt","lte","between","contains","starts_with","empty","not_empty"]},"value":{"description":"One value"},"values":{"type":"array","description":"Values for in, not_in and between","items":{}}},"required":["field"]}},"search":{"type":"string"},"sort":{"type":"array","items":{"type":"object","properties":{"field":{"type":"string"},"desc":{"type":"boolean"}},"required":["field"]}},"group_by":{"type":"array","items":{"type":"object","properties":{"field":{"type":"string"},"period":{"type":"string","enum":["day","week","month","quarter","year"]}},"required":["field"]}},"aggregates":{"type":"array","items":{"type":"object","properties":{"op":{"type":"string","enum":["count","count_distinct","sum","avg","min","max"]},"field":{"type":"string"}},"required":["op"]}},"limit":{"type":"integer"},"offset":{"type":"integer"}},"required":["table_id"]}`),
		},
		{
			Name:        "create_csv_file",
			Description: "Writes a CSV file and attaches it to this chat at once (no confirmation: it changes nothing in the model). The developer downloads it under \"Converted files\" as CSV or Excel, and import_file_data or preview_file_import read it like any attached file. For a load file, a template, or a small dataset you write row by row (at most 5,000 rows); draw a larger dataset on the server with fill_sample_values and as_file.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"filename":{"type":"string","description":"The file's name; .csv is added when missing"},"columns":{"type":"array","items":{"type":"string"},"description":"The header"},"rows":{"type":"array","items":{"type":"array","items":{}},"description":"The rows, each as many cells as columns"}},"required":["filename","columns","rows"]}`),
		},
		{
			Name:        "list_form_integrations",
			Description: "Returns every table integration in the working revision: which field of a table posts into which metric, with what aggregation, for which record statuses, and how its fields map to dimensions. Without one, a table's numbers never reach the model.",
			Parameters:  noParams,
		},
		{
			Name:        "list_users",
			Description: "Returns the users of this application's workspaces: email, display name, roles, and their current access rules in the active revision: member rules (dimension/member=level) and metric rules (metric=level) — the sets set_user_access_rules' rules and metric_rules replace — plus a count of member rules on members not in the active revision, which it keeps. Use before proposing set_user_access_rules.",
			Parameters:  noParams,
		},
		{
			Name:        "validate_formulas",
			Description: "Checks every calculated metric's formula in the working revision and reports any that reference a metric name which doesn't exist. Use this when the developer asks you to audit, validate, or check the model for broken formulas.",
			Parameters:  noParams,
		},
		{
			Name:        "check_grid_completeness",
			Description: "Checks every grid in the working revision and reports any that have no metrics and/or no dimensions configured. Use this when the developer asks you to audit, validate, or check the model for empty or misconfigured grids.",
			Parameters:  noParams,
		},
	}
	tools = append(tools, providers.ToolDef{
		Name:        "describe_advisor_setup",
		Description: "The AI Advisor's setup in this model and how it has done: its chat and notification switches, where its proposed values may be saved, what it may do per business role, the business roles with their descriptions, what its investigations found by rule and what people did with it (counts), and each forecasting algorithm on or off with how often it was chosen and its backtest accuracy. Read it before proposing the AI Advisor's setup.",
		Parameters:  noParams,
	})
	for _, d := range append(integrationToolDefs(), connectorToolDefs()...) {
		tools = append(tools, providers.ToolDef{Name: d.Name, Description: d.Description, Parameters: json.RawMessage(d.Parameters)})
	}
	return append(tools, taskPlanTools...)
}

// Task plan tools (task_plan.go): they write the session's plan, not the
// model, so they run at once, as reads do — the gateway runs them.
const (
	PlanTaskTool          = "plan_task"
	UpdateTaskPlanTool    = "update_task_plan"
	SetTargetModelTool    = "set_target_model"
	UpdateTargetModelTool = "update_target_model"
	// RememberTool keeps a fact, or an attachment's analysis, in the
	// session's memory (memory.go).
	RememberTool = "remember"
)

var taskPlanTools = []providers.ToolDef{
	{
		Name: SetTargetModelTool,
		Description: "Records the TO-BE model -- its architecture, which the developer sees as the Model Map, a scheme (dimensions → grids with their dimensions and metrics → dashboards) and approves with the plan. " +
			"Call it before plan_task for every build of a model or a module, from a workbook or from a description (with no workbook, one entry under sheets per area of the model, its name as sheet). " +
			"It is the design you build towards: the dimensions and their members, and for EVERY sheet " +
			"(in build order) its role, the grid it becomes, that grid's dimensions, the rows it covers and its metric names (snake_case, one per workbook row " +
			"or one per row group when a dimension replaces repeated rows), its owner and how it is verified, plus the dashboards, roles and workflows. " +
			"Agree it once, before building: the conventions every row follows (units, signs, percentages, opening balances, scenarios, monthly against annual), " +
			"the substantive choices the workbook leaves open as decisions (each with its options and the sheets it holds back until the developer chooses), " +
			"the business requirements the platform adds (scenarios, requests, access, approval, an approved revision, role dashboards) and the verification checks " +
			"beyond the saved workbook (another scenario, a switch off, a delay, actual zero against missing, a rejected approval, a restricted user). " +
			"Read the whole workbook first (analyse_workbook). It is shown in every later turn (and travels with the plan when the developer attaches it to another session); call it again to change the design (the whole target each time), " +
			"or update_target_model for decisions, requirements, checks and row notes. No confirmation needed: it changes nothing in the model.",
		Parameters: json.RawMessage(`{"type":"object","properties":{
			"summary":{"type":"string","description":"the model to build, in two or three sentences"},
			"dimensions":{"type":"array","items":{"type":"object","properties":{"name":{"type":"string"},"members":{"type":"string","description":"its members, or where they come from"}},"required":["name","members"]},
				"description":"think multidimensionally: a Version dimension (Actual, Budget, Forecast) when the model holds more than one version, the time dimension, and each breakdown that has meaning (a function for payroll, a site for capacity, a channel for sales) — never a metric per version, period or member"},
			"conventions":{"type":"object","description":"agreed once, for every row: how the workbook does it and what the model does",
				"properties":{"units":{"type":"string"},"signs":{"type":"string"},"percentages":{"type":"string","description":"the model stores percent units (5 = 5%); how the workbook stores them"},
				"opening_balances":{"type":"string"},"scenarios":{"type":"string","description":"how scenarios are held, and which one the saved workbook shows"},
				"aggregation":{"type":"string","description":"monthly against annual: sums, closings, averages"}},
				"required":["units","signs","percentages","opening_balances","scenarios","aggregation"]},
			"sheets":{"type":"array","items":{"type":"object","properties":{
				"sheet":{"type":"string"},
				"role":{"type":"string","enum":["input","calculation","report","actuals","guide","skip"]},
				"grid":{"type":"string"},
				"dimensions":{"type":"array","items":{"type":"string"}},
				"rows":{"type":"string","description":"the sheet rows it covers, e.g. 6-77"},
				"metrics":{"type":"array","items":{"type":"string"}},
				"owner":{"type":"string","description":"the business role that owns its inputs or reads its results"},
				"verification":{"type":"string","description":"how it is shown right: check_sheet of its sheet, a check below"},
				"row_notes":{"type":"array","items":{"type":"object","properties":{"row":{"type":"integer"},"meaning":{"type":"string"},
					"status":{"type":"string","enum":["","changed"]},"reason":{"type":"string"}},"required":["row"]},
					"description":"rows whose business meaning needs saying, and rows the model changes on purpose (status changed, with the reason)"},
				"notes":{"type":"string"}},"required":["sheet","role"]}},
			"pages":{"type":"array","items":{"type":"object","properties":{"name":{"type":"string"},"audience":{"type":"string","description":"the role or people who read it"},
				"grids":{"type":"array","items":{"type":"string"},"description":"the grids it shows, by their names under sheets"},
				"guide":{"type":"boolean","description":"true for a page of text only (a guide, instructions): it shows no grid"}},"required":["name","grids"]},
				"description":"the dashboards: each with who reads it and the grids it shows — the links of the architecture scheme the developer approves"},
			"roles":{"type":"array","items":{"type":"string"}},
			"workflows":{"type":"array","items":{"type":"string"}},
			"decisions":{"type":"array","items":{"type":"object","properties":{"question":{"type":"string"},"options":{"type":"array","items":{"type":"string"}},
				"choice":{"type":"string","description":"empty while the developer has not chosen"},"sheets":{"type":"array","items":{"type":"string"},"description":"the sheets that wait for it"}},
				"required":["question"]}},
			"requirements":{"type":"array","items":{"type":"object","properties":{"area":{"type":"string"},"behaviour":{"type":"string"},
				"status":{"type":"string","enum":["open","built","verified"]}},"required":["area","behaviour"]}},
			"checks":{"type":"array","items":{"type":"object","properties":{"name":{"type":"string"},"how":{"type":"string"},
				"status":{"type":"string","enum":["open","passed","failed","not_possible"]},"evidence":{"type":"string"}},"required":["name","how"]}}},
			"required":["summary","sheets"]}`),
	},
	{
		Name: UpdateTargetModelTool,
		Description: "Changes part of the target model without re-sending it: records the developer's choice on a decision (and keeps it as a decision for every later turn), " +
			"moves a requirement on (built, verified) or adds one, records a verification check (passed, failed or not_possible, with its evidence) or adds one, " +
			"and gives rows their business meaning or marks a row changed on purpose (with the reason). Items are matched by question, area, name or sheet and row. No confirmation needed.",
		Parameters: json.RawMessage(`{"type":"object","properties":{
			"pages":{"type":"array","description":"dashboards to add, or to replace by name: each with the grids it shows","items":{"type":"object","properties":{"name":{"type":"string"},"audience":{"type":"string"},
				"grids":{"type":"array","items":{"type":"string"}},"guide":{"type":"boolean"}},"required":["name","grids"]}},
			"decisions":{"type":"array","items":{"type":"object","properties":{"question":{"type":"string"},"choice":{"type":"string"},"options":{"type":"array","items":{"type":"string"}},"sheets":{"type":"array","items":{"type":"string"}}},"required":["question"]}},
			"requirements":{"type":"array","items":{"type":"object","properties":{"area":{"type":"string"},"behaviour":{"type":"string"},"status":{"type":"string","enum":["open","built","verified"]}},"required":["area"]}},
			"checks":{"type":"array","items":{"type":"object","properties":{"name":{"type":"string"},"how":{"type":"string"},"status":{"type":"string","enum":["open","passed","failed","not_possible"]},"evidence":{"type":"string"}},"required":["name"]}},
			"rows":{"type":"array","items":{"type":"object","properties":{"sheet":{"type":"string"},"row":{"type":"integer"},"meaning":{"type":"string"},"status":{"type":"string","enum":["","changed"]},"reason":{"type":"string"}},"required":["sheet","row"]}}},
			"required":[]}`),
	},
	{
		Name: PlanTaskTool,
		Description: "Plans a goal the developer delegated (build a model from this workbook, add the dashboards people need, make the numbers match) before building it: " +
			"stages in build order, each one coherent module (a few dependent sheets built and proven together, e.g. Hiring Plan, Headcount and payroll; a few dashboards by audience), " +
			"each naming the items it delivers and how you will check it. " +
			"ONE PLAN PER REQUEST: while the plan of this request is under way, work it — never plan the same request again. " +
			"replace: true re-cuts its open stages when the developer asks to change the plan (done stages stay). " +
			"new_request: true when the developer's message is a different request: the open plan is set aside (kept in this session) and this one starts. " +
			"resume_plan: n takes up earlier plan n of this session again (your memory lists them) when the developer asks. " +
			"Unsure whether a message is a new request or part of the plan under way: ask the developer. " +
			"Not for a direct order or a goal one proposal does.",
		Parameters: json.RawMessage(`{"type":"object","properties":{
			"goal":{"type":"string","description":"the goal, in the developer's words"},
			"replace":{"type":"boolean","description":"true: these stages replace the open stages of the plan under way (re-cut it, because the developer asked); done stages and decisions stay"},
			"new_request":{"type":"boolean","description":"true: the developer made a different request; the plan under way is set aside in this session and this plan starts"},
			"resume_plan":{"type":"integer","description":"take up earlier plan n of this session again (1-based, as your memory lists them); goal and stages are not needed"},
			"stages":{"type":"array","items":{"type":"object","properties":{
				"title":{"type":"string"},
				"items":{"type":"array","items":{"type":"string"},"description":"what the stage delivers, named: metrics, grids, dashboards, postings, rows"},
				"check":{"type":"string","description":"how you will check it once confirmed: check_sheet of which sheets, describe_dashboard of which dashboard"}},
				"required":["title","items"]}}},
			"required":[]}`),
	},
	{
		Name: UpdateTaskPlanTool,
		Description: "Marks a stage of the session's task plan: in_progress when you propose it, done once confirmed and checked, skipped with a note saying why. " +
			"Done needs the stage's evidence: what was built or repaired, the remaining differences and their causes (\"none\" when none) and the next bounded stage; " +
			"the server adds the rows and periods compared from the workbook map. " +
			"A stage that loads or matches values is done by its numbers: marking it done checks the sheets it names in the workbook map, and is refused while rows are not compared, differ or are not mapped. " +
			"\"decision\" records a convention the developer decided (\"percentages are stored in percent units\") so that no later turn or session asks it again; it may come alone (no stage).",
		Parameters: json.RawMessage(`{"type":"object","properties":{
			"stage":{"type":"integer","description":"1-based; omit to record only a decision"},
			"status":{"type":"string","enum":["pending","in_progress","done","skipped"]},
			"note":{"type":"string"},
			"evidence":{"type":"object","description":"with done: how the stage ended","properties":{
				"built":{"type":"string","description":"what was built or repaired"},
				"differences":{"type":"string","description":"what still differs and why, or none"},
				"next":{"type":"string","description":"the next bounded stage"}},"required":["built","differences","next"]},
			"decision":{"type":"string","description":"a convention the developer decided, in one sentence"}},
			"required":[]}`),
	},
	{
		Name: RememberTool,
		Description: "Keeps something in your memory of this session, shown to you in every later turn: a fact you will need again (what you found, a figure, " +
			"where something is, what the developer prefers), or — with attachment — your analysis of an attached file, replacing the one kept. " +
			"Your memory already holds every attachment's analysis and every part of an attachment you read: do not copy those. No confirmation needed.",
		Parameters: json.RawMessage(`{"type":"object","properties":{
			"note":{"type":"string","description":"the fact, in one or two sentences"},
			"attachment":{"type":"string","description":"with analysis: the attached file it is about"},
			"analysis":{"type":"string","description":"with attachment: your analysis of the file — what it is, its parts, what each holds, the figures, rules and formulas the work needs"}},
			"required":[]}`),
	},
}

// WriteToolNames lists every tool a proposal step may name, grouped the way
// the prompt documents them. The propose_actions schema's enum and the
// prompt's tool list are built from it, and a test checks that
// WriteExecutor.Execute runs every tool on it — the list, the schema and the
// executor once disagreed (two migration tools the schema offered did
// nothing). A tool added to Execute must be added here to be offered.
var WriteToolNames = []string{
	"create_metric", "update_metric", "delete_metric",
	"create_dimension", "update_dimension", "delete_dimension",
	"add_dimension_member", "update_dimension_member", "delete_dimension_member", "generate_time_members",
	"reorder_dimension_members",
	"add_dimension_property", "update_dimension_property", "delete_dimension_property",
	"create_grid", "update_grid", "delete_grid",
	"add_grid_metric", "remove_grid_metric", "reorder_grid_metrics", "add_grid_dimension", "update_grid_dimension", "remove_grid_dimension",
	"create_dashboard_folder", "update_dashboard_folder", "delete_dashboard_folder",
	"create_dashboard", "update_dashboard", "delete_dashboard", "reorder_dashboards", "arrange_dashboard",
	"set_date_format",
	"add_dashboard_widget", "update_dashboard_widget", "delete_dashboard_widget",
	"set_tags", "create_revision", "rename_draft",
	"create_workflow_def", "update_workflow_def", "delete_workflow_def",
	"publish_workflow_def", "archive_workflow_def", "restore_workflow_def", "duplicate_workflow_def",
	"create_form_def", "update_form_def", "delete_form_def",
	"create_automation_rule", "update_automation_rule", "delete_automation_rule",
	"create_business_role", "update_business_role", "delete_business_role", "set_role_dashboards",
	"create_form_integration", "update_form_integration", "delete_form_integration", "backfill_form_integration",
	"set_user_access_rules",
	"create_file_integration", "import_file_data", "write_input_values", "create_export_integration", "update_integration", "delete_integration",
	"create_api_integration", "update_api_integration", "create_connection", "update_connection", "run_integration", "trigger_automation_rule",
	"recalculate_revision", "clear_input_values", "fill_sample_values", "save_records", "delete_records",
	"set_advisor_settings", "set_advisor_policy", "set_forecast_algorithm",
}

// proposeActionsTool is the single write-side tool the LLM can call.
// It does not execute anything — it presents a plan for developer confirmation.
var proposeActionsTool = providers.ToolDef{
	Name: "propose_actions",
	Description: "Propose an ordered list of write operations for the developer to review and confirm. " +
		"Call this whenever you want to create, update, or delete any resource. " +
		"Do NOT attempt to execute write operations directly — always use this tool so the developer can confirm first.",
	Parameters: proposeActionsSchema(),
}

func proposeActionsSchema() json.RawMessage {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"steps": map[string]any{
				"type":        "array",
				"description": "Ordered list of write actions to perform after developer confirms",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"tool": map[string]any{"type": "string", "enum": WriteToolNames,
							"description": "Write tool name (the system prompt documents each one's params)"},
						"description": map[string]any{"type": "string",
							"description": "One-line human-readable description of this step shown to the developer"},
						"params": map[string]any{"type": "object",
							"description": "Parameters for the tool (must match the tool's required fields). create_dimension takes name, and optionally label (the display name, e.g. GL Account for gl_account), parent_dimension_name, dimension_type/time_granularity/fiscal_year_start_month, tags, members, and for a property grouping source_dimension_id (id or name) + source_property (declared on the source) + derive_members"},
					},
					"required": []string{"tool", "description", "params"},
				},
			},
		},
		"required": []string{"steps"},
	}
	b, err := json.Marshal(schema)
	if err != nil {
		panic(err)
	}
	return b
}

// AllTools returns both read tools and the propose_actions write gateway.
// This is what the LLM receives on every Phase-2 chat call.
func AllTools() []providers.ToolDef {
	return append(ReadTools(), proposeActionsTool)
}

// IsWriteTool returns true for the propose_actions meta-tool (write gateway).
func IsWriteTool(name string) bool {
	return name == "propose_actions"
}

// ToolExecutor executes read-only tools and returns a plain-text result.
type ToolExecutor struct {
	pool    *pgxpool.Pool
	modelID string
	revID   string
	hooks   ReadHooks
}

func NewToolExecutor(pool *pgxpool.Pool, modelID, revID string) *ToolExecutor {
	return &ToolExecutor{pool: pool, modelID: modelID, revID: revID}
}

// Execute dispatches a tool call by name and returns its text output.
func (e *ToolExecutor) Execute(ctx context.Context, name string, args json.RawMessage) (string, error) {
	out, err := e.execute(ctx, name, args)
	if err == nil && strings.TrimSpace(out) == "" {
		// An empty answer reads as no answer: on an empty revision the model
		// called list_dimensions three times running and was stopped as stuck.
		return fmt.Sprintf("%s: nothing yet — the working revision has none.", name), nil
	}
	return out, err
}

func (e *ToolExecutor) execute(ctx context.Context, name string, args json.RawMessage) (string, error) {
	switch name {
	case "get_workflow":
		return e.getWorkflow(ctx, args)
	case "validate_workflow":
		return e.validateWorkflow(ctx, args)
	case "list_workflow_roles":
		return e.listWorkflowRoles(ctx)
	case "list_automation_rules":
		return e.listAutomationRules(ctx)
	case "describe_advisor_setup":
		if e.hooks.AdvisorSetup == nil {
			return "", errors.New("the AI Advisor's setup is read through the gateway, which is not here")
		}
		return e.hooks.AdvisorSetup(ctx, e.modelID)
	case "get_form":
		return e.getForm(ctx, args)
	case "list_form_integrations":
		return e.listFormIntegrations(ctx)
	case "query_records":
		return e.queryRecords(ctx, args)
	case "create_csv_file":
		return e.createCSVFile(ctx, args)
	case "get_model_summary":
		return e.modelSummary(ctx)
	case "list_metrics":
		var p metricFilter
		if len(args) > 0 {
			_ = json.Unmarshal(args, &p)
		}
		return e.listMetrics(ctx, p)
	case "list_dimensions":
		return e.listDimensions(ctx)
	case "list_grids":
		return e.listGrids(ctx)
	case "list_dashboards":
		return e.listDashboards(ctx)
	case "describe_dashboard":
		return e.describeDashboard(ctx, args)
	case "list_revisions":
		return e.listRevisions(ctx)
	case "list_workflows":
		return e.listWorkflows(ctx)
	case "list_forms":
		return e.listForms(ctx)
	case "list_users":
		return e.listUsers(ctx)
	case "validate_formulas":
		return e.validateFormulas(ctx)
	case "check_grid_completeness":
		return e.checkGridCompleteness(ctx)
	case "list_integrations":
		return e.listIntegrations(ctx)
	case "preview_file_import":
		return e.previewFileImport(ctx, args)
	case "prepare_converted_file":
		return e.prepareConvertedFile(ctx, args)
	case "workbook_map":
		return e.workbookMap(ctx, args)
	case "read_attached_sheet":
		return e.readAttachedSheet(ctx, args)
	case "analyse_workbook":
		return e.analyseWorkbook(ctx, args)
	case "load_sheet":
		return e.loadSheet(ctx, args)
	case "plan_sheet":
		return e.planSheet(ctx, args)
	case "compare_with_sheet":
		return e.compareWithSheet(ctx, args)
	case "check_sheet":
		return e.checkSheetTool(ctx, args)
	case "reconcile_workbook":
		return e.reconcileWorkbook(ctx, args)
	case "preview_export":
		return e.previewExport(ctx, args)
	case "get_integration":
		return e.getIntegration(ctx, args)
	case "list_integration_runs":
		return e.listIntegrationRuns(ctx, args)
	case "test_integration":
		return e.testIntegration(ctx, args)
	case "list_model_link_sources":
		return e.listModelLinkSources(ctx, args)
	case "list_connections":
		return e.listConnections(ctx)
	case "read_manual":
		return e.readManual(ctx, args)
	case "attach_google_sheet":
		var p struct {
			SheetURL string `json:"sheet_url"`
		}
		_ = json.Unmarshal(args, &p)
		if e.hooks.AttachGoogleSheet == nil {
			return "", fmt.Errorf("a Google Sheet is fetched through the gateway, which is not available here")
		}
		return e.hooks.AttachGoogleSheet(ctx, p.SheetURL)
	default:
		return "", fmt.Errorf("unknown tool: %s", name)
	}
}

// queryRecords answers query_records through the gateway's records query,
// as the developer: the table is resolved by id or name in the working
// revision, and the rest of the arguments are the query.
func (e *ToolExecutor) queryRecords(ctx context.Context, args json.RawMessage) (string, error) {
	var q map[string]json.RawMessage
	if err := json.Unmarshal(args, &q); err != nil {
		return "", fmt.Errorf("invalid arguments: %w", err)
	}
	var ref string
	for _, key := range []string{"table_id", "form_id"} {
		if raw, ok := q[key]; ok {
			_ = json.Unmarshal(raw, &ref)
			delete(q, key)
		}
	}
	id, err := resolveFormDefRef(ctx, e.pool, e.modelID, e.revID, ref)
	if err != nil {
		return "", err
	}
	if e.hooks.QueryRecords == nil {
		return "", fmt.Errorf("records are read through the gateway, which is not available here")
	}
	query, err := json.Marshal(q)
	if err != nil {
		return "", err
	}
	return e.hooks.QueryRecords(ctx, id, query)
}

func (e *ToolExecutor) modelSummary(ctx context.Context) (string, error) {
	var appName, modelName string
	_ = e.pool.QueryRow(ctx, `
		SELECT a.name, m.name FROM core.application a
		JOIN core.model m ON m.application_id = a.id
		WHERE m.id = $1::uuid`, e.modelID,
	).Scan(&appName, &modelName)

	var activeRev string
	_ = e.pool.QueryRow(ctx, `
		SELECT COALESCE(r.name, '') FROM core.model m
		LEFT JOIN model.revision r ON r.id = m.active_revision_id
		WHERE m.id = $1::uuid`, e.modelID,
	).Scan(&activeRev)

	var metricCount, dimCount, gridCount, dashCount, wfCount, formCount int
	_ = e.pool.QueryRow(ctx, `SELECT COUNT(*) FROM model.metric_def WHERE model_id=$1::uuid AND revision_id=$2::uuid`, e.modelID, e.revID).Scan(&metricCount)
	_ = e.pool.QueryRow(ctx, `SELECT COUNT(*) FROM model.dimension_def WHERE model_id=$1::uuid`, e.modelID).Scan(&dimCount)
	// Grid/dashboard/form counts are revision-scoped like the metric count
	// above (SYNC-03): a model with three drafts otherwise reported every
	// draft's copies as if they were one revision's inventory.
	_ = e.pool.QueryRow(ctx, `SELECT COUNT(*) FROM model.grid_def WHERE model_id=$1::uuid AND (revision_id=$2::uuid OR revision_id IS NULL)`, e.modelID, e.revID).Scan(&gridCount)
	_ = e.pool.QueryRow(ctx, `SELECT COUNT(*) FROM model.dashboard_def WHERE model_id=$1::uuid AND (revision_id=$2::uuid OR revision_id IS NULL)`, e.modelID, e.revID).Scan(&dashCount)
	_ = e.pool.QueryRow(ctx, `SELECT COUNT(*) FROM model.form_def WHERE model_id=$1::uuid AND (revision_id=$2::uuid OR revision_id IS NULL)`, e.modelID, e.revID).Scan(&formCount)
	// Real bug fixed here: this previously queried the nonexistent table
	// workflow.definition (the real table is workflow.workflow_def) — the
	// error was silently swallowed (like every other count in this
	// function), so "Workflows: %d" always reported 0 regardless of how
	// many actually existed.
	_ = e.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM workflow.workflow_def wd
		JOIN core.model m ON m.application_id = wd.application_id
		WHERE m.id = $1::uuid AND (wd.revision_id IS NULL OR wd.revision_id = $2::uuid)
	`, e.modelID, e.revID).Scan(&wfCount)

	return fmt.Sprintf(
		"Application: %s | Model: %s | Active revision: %s | Working revision: %s\nMetrics: %d | Dimensions: %d | Grids: %d | Dashboards: %d | Forms: %d | Workflows: %d",
		appName, modelName, activeRev, e.revID, metricCount, dimCount, gridCount, dashCount, formCount, wfCount,
	), nil
}

// tagSuffix renders a definition's tags for the listings (", tags: a, b"),
// or nothing when it has none.
func tagSuffix(tagList []string) string {
	if len(tagList) == 0 {
		return ""
	}
	return ", tags: " + strings.Join(tagList, ", ")
}

// metricFilter narrows list_metrics: one grid's metrics, the named ones, or
// those whose name, label or formula holds a text. An AI build re-read all of
// a 250-metric model 38 times, 530 KB, after refused plans (2026-11-07).
type metricFilter struct {
	Grid   string   `json:"grid"`
	Names  []string `json:"names"`
	Search string   `json:"search"`
}

// listMetricsHint is how many metrics an unfiltered list_metrics returns
// before it says how to read fewer.
const listMetricsHint = 80

func (e *ToolExecutor) listMetrics(ctx context.Context, f metricFilter) (string, error) {
	gridID := ""
	if g := strings.TrimSpace(f.Grid); g != "" {
		id, err := e.resolveRef(ctx, "grid", g)
		if err != nil {
			return "", err
		}
		gridID = id
	}
	lower := make([]string, 0, len(f.Names))
	for _, n := range f.Names {
		if n = strings.ToLower(strings.TrimSpace(n)); n != "" {
			lower = append(lower, n)
		}
	}
	rows, err := e.pool.Query(ctx, `
		SELECT m.name, m.is_input, COALESCE(m.formula,''), m.format, m.agg_rule, m.tags, COALESCE(m.label,''),
		       COALESCE((SELECT d.name FROM model.dimension_def d WHERE d.id = m.picklist_dimension_id),''),
		       CASE WHEN m.highlight_rules = '[]'::jsonb THEN '' ELSE m.highlight_rules::text END,
		       CASE WHEN m.closed_when = '[]'::jsonb THEN '' ELSE m.closed_when::text END, m.row_style, m.approval_watch,
		       CASE WHEN m.input_rules = '{}'::jsonb THEN '' ELSE m.input_rules::text END,
		       COALESCE((SELECT jsonb_object_agg(d.name, r.rule)::text FROM model.metric_dimension_rule r
		                 JOIN model.dimension_def d ON d.id = r.dimension_id WHERE r.metric_id = m.id), '')
		FROM model.metric_def m
		WHERE m.model_id=$1::uuid AND m.revision_id=$2::uuid
		  AND ($3 = '' OR EXISTS (SELECT 1 FROM model.grid_metric gm WHERE gm.metric_id = m.id AND gm.grid_id::text = $3))
		  AND (cardinality($4::text[]) = 0 OR lower(m.name) = ANY($4::text[]))
		  AND ($5 = '' OR strpos(lower(m.name || ' ' || COALESCE(m.label,'') || ' ' || COALESCE(m.formula,'')), lower($5)) > 0)
		ORDER BY m.is_input DESC, m.name`, e.modelID, e.revID, gridID, lower, strings.TrimSpace(f.Search))
	if err != nil {
		return "", err
	}
	defer rows.Close()

	filtered := gridID != "" || len(lower) > 0 || strings.TrimSpace(f.Search) != ""
	count := 0
	var sb strings.Builder
	sb.WriteString("Metrics:\n")
	for rows.Next() {
		count++
		var name, formula, format, agg string
		var isInput bool
		var tagList []string
		var label, picklist, highlights, closed, rowStyle, inputRules, dimensionRules string
		watch := true
		_ = rows.Scan(&name, &isInput, &formula, &format, &agg, &tagList, &label, &picklist, &highlights, &closed, &rowStyle, &watch, &inputRules, &dimensionRules)
		if rowStyle != "" {
			agg += ", row_style: " + rowStyle
		}
		if !watch {
			agg += ", approval_watch: false"
		}
		if picklist != "" {
			format += " of " + picklist
		}
		if highlights != "" {
			agg += ", highlight_rules: " + highlights
		}
		if closed != "" {
			agg += ", closed_when: " + closed
		}
		if inputRules != "" {
			agg += ", input_rules: " + inputRules
		}
		if dimensionRules != "" {
			agg += ", dimension_rules: " + dimensionRules
		}
		if label != "" {
			name = fmt.Sprintf("%s \"%s\"", name, label)
		}
		if isInput {
			fmt.Fprintf(&sb, "  [INPUT]  %s  (format:%s, agg:%s%s)\n", name, format, agg, tagSuffix(tagList))
		} else {
			fmt.Fprintf(&sb, "  [CALC]   %s = %s  (format:%s, agg:%s%s)\n", name, formula, format, agg, tagSuffix(tagList))
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	switch {
	case filtered && count == 0:
		sb.WriteString("  (none match)\n")
	case !filtered && count > listMetricsHint:
		fmt.Fprintf(&sb, "(%d metrics. Next time read only what you need: list_metrics with \"grid\", \"names\" or \"search\".)\n", count)
	}
	return sb.String(), nil
}

func (e *ToolExecutor) listDimensions(ctx context.Context) (string, error) {
	parentDimByName := map[string]string{}
	pdRows, pdErr := e.pool.Query(ctx, `
		SELECT d.name, pd.name
		FROM model.dimension_def d
		JOIN model.dimension_def pd ON pd.id = d.parent_dimension_id
		WHERE d.model_id = $1::uuid AND ($2 = '' OR d.revision_id::text = $2 OR d.revision_id IS NULL)`, e.modelID, e.revID)
	if pdErr == nil {
		for pdRows.Next() {
			var name, parentName string
			if pdRows.Scan(&name, &parentName) == nil {
				parentDimByName[name] = parentName
			}
		}
		pdRows.Close()
	}

	// Property groupings: "area groups employees by area".
	groupingByName := map[string]string{}
	gRows, gErr := e.pool.Query(ctx, `
		SELECT d.name, sd.name, COALESCE(d.source_property,'')
		FROM model.dimension_def d
		JOIN model.dimension_def sd ON sd.id = d.source_dimension_id
		WHERE d.model_id = $1::uuid AND ($2 = '' OR d.revision_id::text = $2 OR d.revision_id IS NULL)`, e.modelID, e.revID)
	if gErr == nil {
		for gRows.Next() {
			var name, sourceName, prop string
			if gRows.Scan(&name, &sourceName, &prop) == nil {
				groupingByName[name] = fmt.Sprintf(" (groups %s by its property %s — a member stands for every %s member whose %s equals its code)",
					sourceName, prop, sourceName, prop)
			}
		}
		gRows.Close()
	}

	// The declared properties (model.dimension_property), which are what a
	// formula can read as dimension.property, typed by data_type. Member
	// values alone do not say that: a key no declaration names is stored but
	// refused in a formula (UNKNOWN_PROPERTY).
	declaredProps := map[string][]string{}
	dpRows, dpErr := e.pool.Query(ctx, `
		SELECT d.name, p.name, p.data_type
		FROM model.dimension_property p
		JOIN model.dimension_def d ON d.id = p.dimension_id
		WHERE d.model_id = $1::uuid AND ($2 = '' OR d.revision_id::text = $2 OR d.revision_id IS NULL)
		ORDER BY d.name, lower(p.name)`, e.modelID, e.revID)
	if dpErr == nil {
		for dpRows.Next() {
			var dname, pname, ptype string
			if dpRows.Scan(&dname, &pname, &ptype) == nil {
				declaredProps[dname] = append(declaredProps[dname], pname+" ("+ptype+")")
			}
		}
		dpRows.Close()
	}

	// The working revision's dimensions only: every revision holds its own
	// copy, and reading them all listed each member once per revision. A
	// LEFT JOIN, so a dimension with no members yet is still listed.
	rows, err := e.pool.Query(ctx, `
		SELECT d.name, COALESCE(m.code,''), COALESCE(m.label,''), COALESCE(pm.code,'') AS parent_code,
		       COALESCE(m.properties,'{}'::jsonb)::text,
		       d.dimension_type, COALESCE(d.time_granularity,''), COALESCE(d.fiscal_year_start_month,0),
		       COALESCE(m.period_start::text,''), COALESCE(m.period_end::text,''), d.tags, COALESCE(btrim(m.formula),''),
		       d.business_maintained, COALESCE(d.label,''), d.agg_rule, d.format_property
		FROM model.dimension_def d
		LEFT JOIN model.dimension_member m ON m.dimension_id = d.id
		LEFT JOIN model.dimension_member pm ON pm.id = m.parent_member_id
		WHERE d.model_id = $1::uuid AND ($2 = '' OR d.revision_id::text = $2 OR d.revision_id IS NULL)
		ORDER BY d.name, m.time_index NULLS LAST, m.sort_order`, e.modelID, e.revID)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	type member struct{ code, label, parent, props, period string }
	dims := map[string][]member{}
	timeBadge := map[string]string{}
	dimTags := map[string]string{}
	var order []string
	for rows.Next() {
		var dname, code, label, parent, propsRaw, dimType, granularity, pStart, pEnd, memberFormula string
		var fiscalStart int
		var tagList []string
		var businessMaintained bool
		var dimLabel, totalRule, formatProp string
		_ = rows.Scan(&dname, &code, &label, &parent, &propsRaw, &dimType, &granularity, &fiscalStart, &pStart, &pEnd, &tagList, &memberFormula, &businessMaintained, &dimLabel, &totalRule, &formatProp)
		if totalRule != "" && totalRule != "sum" && !strings.Contains(dimTags[dname], "agg_rule") {
			dimTags[dname] += fmt.Sprintf(" [agg_rule %s: its members total as %s]", totalRule, map[string]string{
				"first": "the first member's value", "last": "the last member's value", "none": "nothing — a read names a member"}[totalRule])
		}
		if len(tagList) > 0 {
			dimTags[dname] = " [" + strings.TrimPrefix(tagSuffix(tagList), ", ") + "]"
		}
		if dimLabel != "" && !strings.Contains(dimTags[dname], "shown as") {
			dimTags[dname] += fmt.Sprintf(" [shown as %q]", dimLabel)
		}
		if formatProp != "" && !strings.Contains(dimTags[dname], "format_property") {
			dimTags[dname] += fmt.Sprintf(" [format_property %s: a member's value of it is the number format of its cells]", formatProp)
		}
		if businessMaintained && !strings.Contains(dimTags[dname], "business-maintained") {
			dimTags[dname] += " [business-maintained: users add, rename and remove its members]"
		}
		period := ""
		if dimType == "time" {
			timeBadge[dname] = fmt.Sprintf(" [time · %s, fiscal year starts month %d]", granularity, fiscalStart)
			if pStart != "" {
				period = fmt.Sprintf(" %s..%s", pStart, pEnd)
			} else {
				period = " (aggregate period)"
			}
		}
		// Render properties as sorted key=value pairs — the AI was asked (live)
		// to re-parent members "by their category property" and couldn't,
		// because this listing never showed properties at all.
		props := ""
		var pm map[string]string
		if json.Unmarshal([]byte(propsRaw), &pm) == nil && len(pm) > 0 {
			keys := make([]string, 0, len(pm))
			for k := range pm {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			pairs := make([]string, 0, len(keys))
			for _, k := range keys {
				pairs = append(pairs, k+"="+pm[k])
			}
			props = " {" + strings.Join(pairs, ", ") + "}"
		}
		if _, ok := dims[dname]; !ok {
			order = append(order, dname)
			dims[dname] = nil
		}
		if memberFormula != "" {
			period += " = " + memberFormula + " (calculated member)"
		}
		if code != "" {
			dims[dname] = append(dims[dname], member{code, label, parent, props, period})
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}

	var sb strings.Builder
	for _, d := range order {
		if parentName, ok := parentDimByName[d]; ok {
			fmt.Fprintf(&sb, "Dimension: %s (child of: %s — members below roll up to a %s member via parent)%s\n", d, parentName, parentName, dimTags[d])
		} else {
			fmt.Fprintf(&sb, "Dimension: %s%s%s%s\n", d, timeBadge[d], groupingByName[d], dimTags[d])
		}
		if props := declaredProps[d]; len(props) > 0 {
			fmt.Fprintf(&sb, "  Declared properties: %s\n", strings.Join(props, ", "))
		} else {
			sb.WriteString("  Declared properties: none\n")
		}
		if len(dims[d]) == 0 {
			sb.WriteString("  (no members yet)\n")
		}
		for _, m := range dims[d] {
			if m.parent != "" {
				fmt.Fprintf(&sb, "  %s (%s) → parent: %s%s\n", m.code, m.label, m.parent, m.props)
			} else {
				fmt.Fprintf(&sb, "  %s (%s)%s%s\n", m.code, m.label, m.period, m.props)
			}
		}
	}
	return sb.String(), nil
}

func (e *ToolExecutor) listGrids(ctx context.Context) (string, error) {
	rows, err := e.pool.Query(ctx, `
		SELECT g.id::text, g.name, g.tags,
		       COALESCE((SELECT string_agg(md.name,', ') FROM model.grid_metric gm JOIN model.metric_def md ON md.id=gm.metric_id WHERE gm.grid_id=g.id),''),
		       COALESCE((SELECT string_agg(dd.name || COALESCE(' (display level ' || gdim.display_level || ')', '')
		                   || CASE WHEN NOT EXISTS (SELECT 1 FROM model.dimension_member dm WHERE dm.dimension_id = dd.id)
		                           THEN ' (no members yet — add members first; the grid has no rows along it until then)' ELSE '' END, ', ')
		                 FROM model.grid_dimension gdim JOIN model.dimension_def dd ON dd.id=gdim.dimension_id WHERE gdim.grid_id=g.id),'')
		FROM model.grid_def g
		WHERE g.model_id=$1::uuid
		  AND (g.revision_id = $2::uuid OR g.revision_id IS NULL)
		ORDER BY g.name`, e.modelID, e.revID)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	var sb strings.Builder
	sb.WriteString("Grids:\n")
	for rows.Next() {
		var id, name, metrics, dims string
		var tagList []string
		_ = rows.Scan(&id, &name, &tagList, &metrics, &dims)
		fmt.Fprintf(&sb, "  %s (id:%s%s)\n    metrics: %s\n    dims: %s\n", name, id, tagSuffix(tagList), metrics, dims)
	}
	return sb.String(), rows.Err()
}

// listDashboards lists the working revision's folders, then each dashboard
// with its folder and every widget — id, type, what it shows (a grid
// widget's chosen metrics too), place and size — so a widget can be named in update_dashboard_widget or
// delete_dashboard_widget.
func (e *ToolExecutor) listDashboards(ctx context.Context) (string, error) {
	var sb strings.Builder
	frows, err := e.pool.Query(ctx, `
		SELECT f.id::text, f.name, COALESCE(p.name, '')
		FROM model.dashboard_folder f LEFT JOIN model.dashboard_folder p ON p.id = f.parent_id
		WHERE f.model_id=$1::uuid AND (f.revision_id = $2::uuid OR f.revision_id IS NULL)
		ORDER BY f.name`, e.modelID, e.revID)
	if err != nil {
		return "", err
	}
	sb.WriteString("Folders:\n")
	nf := 0
	for frows.Next() {
		var id, name, parent string
		_ = frows.Scan(&id, &name, &parent)
		nf++
		if parent != "" {
			fmt.Fprintf(&sb, "  %s (id:%s, in %s)\n", name, id, parent)
		} else {
			fmt.Fprintf(&sb, "  %s (id:%s)\n", name, id)
		}
	}
	frows.Close()
	if nf == 0 {
		sb.WriteString("  none\n")
	}

	rows, err := e.pool.Query(ctx, `
		SELECT d.id::text, d.name, d.tags, COALESCE(f.name, ''), `+selectorBarSQL+`,
		       w.id::text, COALESCE(w.widget_type, ''),
		       COALESCE(md.name, gd.name, fd.name, w.ref_id, ''),
		       COALESCE(w.pos_x, 0), COALESCE(w.pos_y, 0), COALESCE(w.size_w, 0), COALESCE(w.size_h, 0), COALESCE(w.title, ''),
		       COALESCE((SELECT string_agg(m.name, ', ' ORDER BY o.ord)
		                 FROM jsonb_array_elements_text(CASE WHEN jsonb_typeof(w.widget_props->'metric_ids') = 'array'
		                                                     THEN w.widget_props->'metric_ids' ELSE '[]'::jsonb END) WITH ORDINALITY o(id, ord)
		                 JOIN model.metric_def m ON m.id::text = o.id), '')
		FROM model.dashboard_def d
		LEFT JOIN model.dashboard_folder f ON f.id = d.folder_id
		LEFT JOIN model.dashboard_widget w ON w.dashboard_id = d.id
		LEFT JOIN model.metric_def md ON w.widget_type = 'metric_kpi' AND md.id::text = w.ref_id
		LEFT JOIN model.grid_def gd ON w.widget_type IN ('chart','grid','import','forecast','optimisation') AND gd.id::text = w.ref_id
		LEFT JOIN model.form_def fd ON w.widget_type IN ('form', 'board') AND fd.id::text = w.ref_id
		WHERE d.model_id=$1::uuid
		  AND (d.revision_id = $2::uuid OR d.revision_id IS NULL)
		ORDER BY d.sort_order NULLS LAST, d.name, d.id, w.pos_y, w.pos_x`, e.modelID, e.revID)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	sb.WriteString("Dashboards:\n")
	last := ""
	for rows.Next() {
		var id, name, folder, bar string
		var tagList []string
		var wid *string
		var wtype, ref, title, shows string
		var x, y, w, h int
		if err := rows.Scan(&id, &name, &tagList, &folder, &bar, &wid, &wtype, &ref, &x, &y, &w, &h, &title, &shows); err != nil {
			return "", err
		}
		if id != last {
			last = id
			where := ""
			if folder != "" {
				where = " in folder " + folder
			}
			fmt.Fprintf(&sb, "  %s (id:%s)%s%s\n", name, id, where, tagSuffix(tagList))
			if bar != "" {
				fmt.Fprintf(&sb, "    selector bar: %s\n", bar)
			}
		}
		if wid == nil {
			sb.WriteString("    no widgets\n")
			continue
		}
		line := fmt.Sprintf("    widget (id:%s) %s", *wid, wtype)
		if ref != "" {
			line += " → " + ref
		}
		line += fmt.Sprintf(" at (%d,%d) size %dx%d", x, y, w, h)
		if title != "" {
			line += fmt.Sprintf(" title %q", title)
		}
		if shows != "" {
			line += " showing metrics " + shows
		}
		sb.WriteString(line + "\n")
	}
	return sb.String(), rows.Err()
}

func (e *ToolExecutor) listRevisions(ctx context.Context) (string, error) {
	rows, err := e.pool.Query(ctx, `
		SELECT r.id::text, r.name, to_char(r.created_at, 'YYYY-MM-DD'),
		       COALESCE(m.active_revision_id = r.id, false) AS is_active
		FROM model.revision r
		JOIN core.model m ON m.id = r.model_id
		WHERE r.model_id=$1::uuid
		ORDER BY r.created_at DESC`, e.modelID)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	var sb strings.Builder
	sb.WriteString("Revisions:\n")
	for rows.Next() {
		var id, name, date string
		var active bool
		// The date was a SQL date scanned into a string: pgx refuses that,
		// and the tool failed every time it was called (2026-11-12).
		if err := rows.Scan(&id, &name, &date, &active); err != nil {
			return "", err
		}
		tag := ""
		if active {
			tag = " [ACTIVE]"
		}
		fmt.Fprintf(&sb, "  %s — %s (id:%s)%s\n", name, date, id, tag)
	}
	return sb.String(), rows.Err()
}

// listWorkflows scopes to workflows visible in the working revision the
// same way modelSummary's (fixed) workflow count does: application-joined
// through the model, and either revision-less (legacy rows from before
// migration 056) or matching this exact revision — never another
// revision's workflow of the same name.
func (e *ToolExecutor) listWorkflows(ctx context.Context) (string, error) {
	rows, err := e.pool.Query(ctx, `
		SELECT wd.id::text, wd.name, wd.trigger_event, wd.status, jsonb_array_length(wd.steps)
		FROM workflow.workflow_def wd
		JOIN core.model m ON m.application_id = wd.application_id
		WHERE m.id=$1::uuid AND (wd.revision_id IS NULL OR wd.revision_id=$2::uuid)
		ORDER BY wd.name`, e.modelID, e.revID)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	var sb strings.Builder
	sb.WriteString("Workflows:\n")
	var count int
	for rows.Next() {
		var id, name, triggerEvent, status string
		var stepCount int
		if rows.Scan(&id, &name, &triggerEvent, &status, &stepCount) != nil {
			continue
		}
		count++
		fmt.Fprintf(&sb, "  %s (id:%s)  (trigger:%s, status:%s, steps:%d)\n", name, id, triggerEvent, status, stepCount)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if count == 0 {
		return "No workflows defined yet.", nil
	}
	return sb.String(), nil
}

func (e *ToolExecutor) listForms(ctx context.Context) (string, error) {
	rows, err := e.pool.Query(ctx, `
		SELECT id::text, name, label, jsonb_array_length(CASE WHEN jsonb_typeof(fields) = 'array' THEN fields ELSE '[]'::jsonb END),
		       EXISTS (SELECT 1 FROM jsonb_array_elements(CASE WHEN jsonb_typeof(fields) = 'array' THEN fields ELSE '[]'::jsonb END) e
		               WHERE e->>'type' = 'status'),
		       own_records_only, edit_access = 'everyone',
		       COALESCE((SELECT d.name FROM model.dimension_def d WHERE d.id = keeps_dimension_id), '')
		FROM model.form_def
		WHERE model_id=$1::uuid AND (revision_id IS NULL OR revision_id=$2::uuid)
		ORDER BY name`, e.modelID, e.revID)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	var sb strings.Builder
	sb.WriteString("Tables of records:\n")
	var count int
	for rows.Next() {
		var id, name, label string
		var fieldCount int
		var hasStatus, ownOnly, everyone bool
		var keeps string
		if rows.Scan(&id, &name, &label, &fieldCount, &hasStatus, &ownOnly, &everyone, &keeps) != nil {
			continue
		}
		count++
		notes := ""
		if hasStatus {
			notes += ", records have a status"
		}
		if ownOnly {
			notes += ", each person sees only their own"
		}
		if everyone {
			notes += ", everyone who sees a record may edit it"
		}
		if keeps != "" {
			notes += ", its records are the members of dimension " + keeps
		}
		fmt.Fprintf(&sb, "  %s (id:%s, %s) — %d field(s)%s\n", name, id, label, fieldCount, notes)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if count == 0 {
		return "No tables of records defined yet.", nil
	}
	return sb.String(), nil
}

// validateFormulas checks every calculated metric's formula references an
// existing metric name, using the same existence check createMetric already
// runs pre-flight (model-scoped, not revision-scoped).
func (e *ToolExecutor) validateFormulas(ctx context.Context) (string, error) {
	rows, err := e.pool.Query(ctx, `
		SELECT id::text, name, formula, format = 'text' FROM model.metric_def
		WHERE model_id=$1::uuid AND revision_id=$2::uuid AND is_input=false AND formula IS NOT NULL
		ORDER BY name`, e.modelID, e.revID)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	type brokenMetric struct {
		name   string
		reason string
	}
	// Collect first, then validate: metricformula queries the same pool, and
	// running those queries while this cursor is open would deadlock on a
	// single-connection pool.
	type metricRow struct {
		id, name, formula string
		text              bool
	}
	var found []metricRow
	for rows.Next() {
		var m metricRow
		if rows.Scan(&m.id, &m.name, &m.formula, &m.text) != nil {
			continue
		}
		found = append(found, m)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	rows.Close()

	var checked int
	var problems []brokenMetric
	for _, m := range found {
		checked++
		// Report exactly what the developer role's own save would reject —
		// parse errors, unknown functions, self-reference, cycles and
		// unresolved names. Splitting the formula on operators and treating
		// each piece as a metric name, which this used to do, called every
		// function name and every legacy {reference} a missing metric, so a
		// healthy model reported as broken. MetricID makes the check see the
		// metric's own place in the graph — the recurrence it belongs to
		// (contract C4) and its own grid placement.
		if _, vErr := metricformula.Validate(ctx, e.pool, metricformula.Request{
			ModelID: e.modelID, RevisionID: e.revID, MetricID: m.id, Name: m.name, Formula: m.formula, Text: m.text,
		}); vErr != nil {
			var invalid *metricformula.ValidationError
			if !errors.As(vErr, &invalid) {
				return "", vErr
			}
			problems = append(problems, brokenMetric{name: m.name, reason: invalid.Message})
		}
	}

	if len(problems) == 0 {
		return fmt.Sprintf("All %d calculated metric(s) have valid formulas.", checked), nil
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "Found %d of %d calculated metric(s) with invalid formulas:\n", len(problems), checked)
	for _, p := range problems {
		fmt.Fprintf(&sb, "  %s: %s\n", p.name, p.reason)
	}
	return sb.String(), nil
}

// checkGridCompleteness flags grids with no metrics and/or no dimensions
// configured. Matches list_grids' scoping (model-wide, not revision-filtered)
// so the two tools always agree on which grids exist.
func (e *ToolExecutor) checkGridCompleteness(ctx context.Context) (string, error) {
	rows, err := e.pool.Query(ctx, `
		SELECT g.id::text, g.name,
		       (SELECT COUNT(*) FROM model.grid_metric gm WHERE gm.grid_id=g.id),
		       (SELECT COUNT(*) FROM model.grid_dimension gd WHERE gd.grid_id=g.id)
		FROM model.grid_def g
		WHERE g.model_id=$1::uuid
		ORDER BY g.name`, e.modelID)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	type incompleteGrid struct {
		id, name                    string
		missingMetrics, missingDims bool
	}
	var checked int
	var problems []incompleteGrid
	for rows.Next() {
		var id, name string
		var metricCount, dimCount int
		if rows.Scan(&id, &name, &metricCount, &dimCount) != nil {
			continue
		}
		checked++
		if metricCount == 0 || dimCount == 0 {
			problems = append(problems, incompleteGrid{
				id: id, name: name,
				missingMetrics: metricCount == 0,
				missingDims:    dimCount == 0,
			})
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}

	if len(problems) == 0 {
		return fmt.Sprintf("All %d grid(s) have at least one metric and one dimension configured.", checked), nil
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "Found %d of %d grid(s) with missing configuration:\n", len(problems), checked)
	for _, p := range problems {
		var missing []string
		if p.missingMetrics {
			missing = append(missing, "metrics")
		}
		if p.missingDims {
			missing = append(missing, "dimensions")
		}
		fmt.Fprintf(&sb, "  %s (id:%s): missing %s\n", p.name, p.id, strings.Join(missing, " and "))
	}
	return sb.String(), nil
}

// listUsers returns the users of this application's customer (all its
// workspaces): email, display name, roles, and each user's current access
// rules with the dimension/member they point at spelled out by name — the
// shape set_user_access_rules consumes, so the model can read the current
// state and propose a replacement without ever handling a UUID. Member rules
// are shown as they resolve (by lineage) in the active revision — the slice
// set_user_access_rules replaces; metric rules and member rules on rows not
// in the active revision are shown too, as rules that tool keeps.
func (e *ToolExecutor) listUsers(ctx context.Context) (string, error) {
	rows, err := e.pool.Query(ctx, `
		SELECT u.email, u.display_name,
		       COALESCE(string_agg(DISTINCT ra.role::text, ','), ''),
		       COALESCE((
		           SELECT string_agg(DISTINCT d.name || '/' || m.code || '=' || r.access, ', ')
		           FROM identity.user_access_rule r
		           JOIN model.dimension_member m ON (m.lineage_id = r.ref_lineage_id OR m.id::text = r.ref_id)
		           JOIN model.dimension_def d ON d.id = m.dimension_id
		           WHERE r.user_id = u.id AND r.rule_type = 'dimension_member'
		             AND d.model_id = $1::uuid
		             AND (d.revision_id = act.rev OR d.revision_id IS NULL)
		       ), ''),
		       COALESCE((
		           SELECT string_agg(DISTINCT md.name || '=' || r.access, ', ')
		           FROM identity.user_access_rule r
		           JOIN model.metric_def md ON (md.lineage_id = r.ref_lineage_id OR md.id::text = r.ref_id)
		           WHERE r.user_id = u.id AND r.rule_type = 'metric'
		             AND md.model_id = $1::uuid
		             AND (md.revision_id = act.rev OR md.revision_id IS NULL)
		       ), ''),
		       (SELECT count(*) FROM identity.user_access_rule r
		        WHERE r.user_id = u.id AND r.rule_type = 'dimension_member'
		          AND NOT EXISTS (
		              SELECT 1 FROM model.dimension_member m
		              JOIN model.dimension_def d ON d.id = m.dimension_id
		              WHERE d.model_id = $1::uuid
		                AND (d.revision_id = act.rev OR d.revision_id IS NULL)
		                AND (m.lineage_id = r.ref_lineage_id OR m.id::text = r.ref_id)))
		FROM identity.user u
		CROSS JOIN (
		    SELECT COALESCE(mo.active_revision_id,
		           (SELECT id FROM model.revision WHERE model_id = mo.id ORDER BY created_at LIMIT 1)) AS rev
		    FROM core.model mo WHERE mo.id = $1::uuid
		) act
		JOIN identity.role_assignment ra ON ra.user_id = u.id
		JOIN core.workspace w ON w.id = ra.workspace_id
		WHERE w.customer_id = (
		    SELECT COALESCE(a.customer_id, ws.customer_id)
		    FROM core.model mo
		    JOIN core.application a ON a.id = mo.application_id
		    LEFT JOIN core.workspace ws ON ws.id = a.workspace_id
		    WHERE mo.id = $1::uuid
		)
		GROUP BY u.id, u.email, u.display_name, act.rev
		ORDER BY u.email
	`, e.modelID)
	if err != nil {
		return "", fmt.Errorf("list users: %w", err)
	}
	defer rows.Close()
	var b strings.Builder
	b.WriteString("Users in this application's workspaces:\n")
	n := 0
	for rows.Next() {
		var email, name, roles, rules, metricRules string
		var otherMemberRules int64
		if err := rows.Scan(&email, &name, &roles, &rules, &metricRules, &otherMemberRules); err != nil {
			return "", err
		}
		n++
		if rules == "" {
			rules = "none"
		}
		fmt.Fprintf(&b, "- %s (%s) — roles: %s — member access rules (active revision): %s", email, name, roles, rules)
		if metricRules != "" {
			fmt.Fprintf(&b, " — metric access rules (active revision; set_user_access_rules' metric_rules replaces them): %s", metricRules)
		}
		if otherMemberRules > 0 {
			fmt.Fprintf(&b, " — %d other member rule(s) on members not in this model's active revision (kept by set_user_access_rules)", otherMemberRules)
		}
		b.WriteString("\n")
	}
	if n == 0 {
		return "No users found for this application's customer.", nil
	}
	return b.String(), nil
}

// MaxProposalSteps is the most steps one propose_actions call may carry;
// the gateway rejects a larger plan before it becomes a proposal and tells
// the model to send the first batch. A whole workbook stage (a sheet's
// inputs, grids and values) fits in one at 100; it was 50.
const MaxProposalSteps = 100
