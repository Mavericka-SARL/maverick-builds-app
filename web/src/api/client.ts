import { liveEditAllowed } from "./liveEdit";
import keycloak from "../auth/keycloak";

/** Which typed values a Clear values or sample fill touches. */
export interface ValuesBody {
  metric_ids?: string[];
  /** dimension id → member codes; under these members only. */
  members?: Record<string, string[]>;
  dry_run?: boolean;
}
export interface ClearValuesResult { cells: number; withheld: number; posted: number; dry_run: boolean }
export interface SampleSpec { min?: number; max?: number; decimals?: number; value?: number }
export interface SampleValuesBody {
  /** metric id or name → how its values are drawn; all numeric inputs 0–1000 when omitted. */
  metrics?: Record<string, SampleSpec>;
  members?: Record<string, string[]>;
  only_empty?: boolean;
  seed?: number;
  dry_run?: boolean;
}
export interface SampleValuesResult { cells: number; withheld: number; dry_run?: boolean; columns?: string[]; sample?: string[][] }

/** A personal API token as its owner's list shows it (never the token). */
export interface ApiToken {
  id: string;
  name: string;
  hint: string;
  access: "read" | "write";
  created_at: string;
  expires_at: string;
  last_used_at: string | null;
  expired: boolean;
}

/** One of a person's API tokens as their administrator sees it (O140). */
/** A chat host the person connected (GET /api/me/connections, O043). */
export interface ConnectorConnection {
  client_id: string;
  /** The chat app, as people know it. */
  host: string;
  /** Allowed to change grid values and records. */
  writes: boolean;
  connected_at: string;
  updated_at: string;
  /** The host keeps the connection open (an offline token). */
  kept_open: boolean;
}

export interface AdminApiToken extends ApiToken {
  /** Stopped in this tenant by an administrator; it works in the person's other tenants. */
  blocked_here: boolean;
}

export interface DevMetric {
  id: string;
  name: string;
  // The display name: the stored one when label_set, otherwise derived from name.
  label: string;
  label_set?: boolean;
  is_input: boolean;
  formula?: string;
  agg_rule?: string;
  // Operands for agg_rule "rate": the total is numerator ÷ denominator.
  agg_numerator_metric_id?: string;
  agg_denominator_metric_id?: string;
  format: string;           // "number" | "percentage" | "currency" | "boolean" | "text" | "picklist"
  format_decimals: number;
  format_currency: string;
  /** A percentage of a model holding fractions (0.25 is 25%, migration 208): shown and typed ×100. */
  percent_fraction?: boolean;
  // How the metric aggregates ACROSS a time dimension (agg_rule stays the rule
  // for every other dimension): sum for flows, last for a closing balance.
  time_summary?: TimeSummary;
  // format "picklist": the dimension whose members the metric's cells hold.
  picklist_dimension_id?: string;
  // Its cells may hold a member with members under it; off, a leaf.
  picklist_allow_parents?: boolean;
  // How its cells are tinted (conditional highlighting).
  highlight_rules?: HighlightRule[];
  // Where its cells take no input.
  closed_when?: ClosedRule[];
  // "total": its row is drawn as a total in every grid (bold, a rule above).
  row_style?: RowStyle;
  // false: approved runs do not keep its figures (a view moving with the calendar).
  approval_watch?: boolean;
  /** An input recorded only where something happened (a promotion flag) reads as 0 where its cell is empty,
   *  for charts, the AI Advisor and forecasting; the cell stays empty (migration 227). */
  blank_as_zero?: boolean;
  // The values its cells accept; {} for any.
  input_rules?: InputRules;
  // Its own total rules by dimension id; {} for none (the dimensions' apply).
  dimension_rules?: Record<string, TotalRule>;
  depends_on: string[];
  depended_by: string[];
  calc_error?: string;
  tags?: string[];
}

export type DimensionType = "standard" | "time";
export type TimeGranularity = "day" | "week" | "month" | "quarter" | "half_year" | "year" | "custom";
export type TimeSummary = "sum" | "average" | "min" | "max" | "first" | "last" | "none";
export const TIME_GRANULARITIES: TimeGranularity[] = ["day", "week", "month", "quarter", "half_year", "year", "custom"];
export const TIME_SUMMARIES: TimeSummary[] = ["sum", "average", "min", "max", "first", "last", "none"];

export interface DevModel {
  app_name: string;
  model_name: string;
  model_id: string;
  /** How the model's percentages hold their values: "units" (25 is 25%) or "fractions" (0.25 is 25%; migration 208). */
  percent_mode?: "units" | "fractions";
  metrics: DevMetric[];
}

export interface Department {
  code: string;
  label: string;
}

/**
 * A workflow lock over some of a grid's metrics. A cell is inside it when its
 * metric is in metric_ids and, for every field whose dimensions the cell has,
 * its member on one of them is listed — with at least one field's dimensions
 * in the cell.
 */
export interface WorkflowLock {
  fields: Record<string, string[]>[]; // per Dimension member field: dimension id → the codes it covers
  metric_ids: string[];
  reason: string; // as a refused write says it: "Europe · Budget is locked: …"
}

export interface DimMember {
  id: string;
  code: string;
  label: string;
  period_start?: string; // leaf periods of a time dimension only (YYYY-MM-DD); an undated time member is an aggregate period (H1, FY26)
  period_end?: string;
  time_index?: number;   // leaf periods only: server-owned chronological ordinal
  parent_code?: string; // set if this member rolls up to a parent; empty/absent = root
  readonly?: boolean;   // true = "read" access rule — visible but not editable
  properties?: Record<string, string>; // arbitrary per-member key/values (e.g. {"region":"LUX"}); consumed by dimensions with source_property set
  /** A calculated member: its value, for every metric, is this formula over the dimension's other members ({RF} - {LY}). */
  formula?: string;
}

/** What a person reads for a dimension: its display name, else its name
 *  (formulas, criteria and every API keep the name). */
export const dimLabel = (d: { name: string; label?: string | null }) => d.label || d.name;

export interface DimInfo {
  id: string;
  name: string;
  /** Display name ("Plan case" for plan_case); absent: the name is shown. */
  label?: string;
  dimension_type?: DimensionType;      // "time" only when explicitly created as such — a name like "month" never implies it
  time_granularity?: TimeGranularity;  // time dimensions only
  fiscal_year_start_month?: number;    // time dimensions only
  display_level: number | null; // null=all, 0=roots, -1=leaves, n=depth n
  parent_dimension_id?: string | null; // set when this whole dimension is a declared child of another (e.g. Cabinet -> Department)
  source_dimension_id?: string | null; // set when this dimension's members are a grouping of source_dimension_id's members by their properties[source_property] value
  source_property?: string | null;
  // In a grid read's all_dimensions: a large dimension unrelated to the grid
  // comes without its members (members is empty); the model-wide read
  // (metaOnly) carries them all.
  members_omitted?: boolean;
  member_count?: number;
  // Business users add, rename and remove its members (from the grid).
  business_maintained?: boolean;
  /** The property whose value at a member (percentage, number, currency) is the number format of its cells (migration 190). */
  format_property?: string;
  members: DimMember[];
  /** How its members total (migration 174): "first", "last" or "none";
   *  absent, they add up. metric_rules: the metrics' own rules over it, by
   *  metric id, which win (memberTotalRule). */
  total_rule?: TotalRule;
  metric_rules?: Record<string, TotalRule>;
}

/** How a dimension's members total: "sum" adds them up (each metric by its
 *  own agg_rule); "first"/"last" read the first/last member (Base of
 *  scenarios); "none" gives no total — a read names a member. */
export type TotalRule = "sum" | "first" | "last" | "none";

/** A metric's total rule over a dimension: its own, else the dimension's. */
export function memberTotalRule(dim: { total_rule?: TotalRule; metric_rules?: Record<string, TotalRule>; dimension_type?: string }, metricId: string): TotalRule {
  if (dim.dimension_type === "time") return "sum";
  return dim.metric_rules?.[metricId] ?? dim.total_rule ?? "sum";
}

export interface GridData {
  /** The model holds percentages as fractions (0.25 is 25%, migration 208): a cell formatted as a percentage by its member shows and takes ×100. */
  percent_fractions?: boolean;
  revision_id: string;
  revision: string;
  metrics: Metric[];
  all_metrics: Metric[];           // every metric in the revision, regardless of grid membership
  dimensions: DimInfo[];           // all configured dims, ordered
  all_dimensions: DimInfo[];       // every dimension in the revision, regardless of grid — needed to resolve cross-dimension formula refs
  /** The grid's dimensions with no member yet (left out of `dimensions`): what to do about each. */
  dimensions_without_members?: { id: string; name: string; label?: string; kept_by?: string; guidance: string }[];
  departments: Department[];       // = first dim members (compat)
  cells: Record<string, number>;   // "metricId:code1[:code2...]" composite key, keyed per each metric's OWN grid dims
  totals: Record<string, number>;  // "metricId" -> aggregate
  /** Text metrics' cells (format "text"), keyed as `cells`; a dimensionless one by its bare id. */
  texts?: Record<string, string>;
  // Each metric a table of records posts into, to that table: its cells take
  // no typed value — the records change them.
  posted_from?: Record<string, string>;
  /**
   * Cells the server refuses to show this viewer because computing them reads
   * a member the viewer cannot see (fail-closed, FORMULA_CALCULATION_INSTRUCTIONS
   * C7). Keys use the `cells` format ("metricId:code1[:code2...]", in the
   * metric's own dimension order); a withheld total is the bare metric id, the
   * key `totals` uses. Omitted when nothing is withheld. A withheld cell is
   * absent from `cells`/`totals` and must render blank, never 0 — and nothing
   * built from it (a parent, a total) may be shown as a partial sum.
   */
  withheld?: string[];
  /** A cells read with collapse: the context dimensions the server added up at their selected member, each with the
      sum metrics whose cells under it became one cell at it — read where the grid would expand the member. */
  collapsed?: Record<string, { code: string; metric_ids: string[] }>;
  /** The viewer's own rules, hidden ones left out (they would name what is hidden). */
  access_rules: {
    dim_members: Record<string, string>; // memberID → "write"|"read"
    metrics:     Record<string, string>; // metricID  → "write"|"read"
  };
  rollup_source_grid_id?: string | null; // set = this grid mirrors another grid's metrics via cross-dimension rollup; its cells are read-only
  recalc_pending?: boolean; // a write's dependents are still being recalculated: calculated cells are about to change
  /** Workflow locks in force over the grid's input metrics: a cell inside one is read-only (writeguard refuses it). */
  workflow_locks?: WorkflowLock[];
}

export interface Actor {
  user_id: string;
  email: string;
  display_name: string;
  roles: string[];
}

/** Whether a tenant's people may change grid data from a chat connection
 *  — ChatGPT or Claude (GET/PUT /api/admin/connector-settings). On unless an
 *  administrator turned it off; reads through a connection are not affected. */
export interface ConnectorSettings {
  chat_writes: boolean;
  scope?: SettingsScope;
}

/** Outbound notification delivery for this tenant (GET/PUT /api/notifications/settings).
 *  webhook_secret is write-only: it never comes back, and sending an empty one
 *  keeps the stored value. mailer_configured says whether the deployment has an
 *  SMTP relay at all. */
/**
 * Whose settings a per-tenant settings response shows: one tenant, or the
 * deployment's own row — the defaults a tenant inherits until it sets its
 * own (enterprise `deployment_settings`).
 */
export interface SettingsScope {
  customer_id?: string;
  deployment: boolean;
  inherited: boolean;
  deployment_settings_available: boolean;
}

export interface NotificationSettings {
  email_enabled: boolean;
  webhook_enabled: boolean;
  webhook_url: string;
  webhook_secret?: string;
  has_webhook_secret?: boolean;
  reminders_enabled: boolean;
  reminder_lead_hours: number;
  mailer_configured?: boolean;
  scope?: SettingsScope;
}

/** A tenant's single sign-on provider (enterprise `sso`). client_secret is
 *  write-only; broker_endpoint / sp_entity_id are what the tenant registers
 *  at their identity provider. */
export interface SsoSettings {
  alias?: string;
  protocol: "oidc" | "saml";
  display_name: string;
  metadata_url: string;
  client_id: string;
  client_secret?: string;
  allowed_domains: string[];
  jit_provisioning: boolean;
  default_role: string;
  enabled: boolean;
  configured?: boolean;
  broker_endpoint?: string;
  sp_entity_id?: string;
  registry_configured?: boolean;
}

export interface SsoDiscovery {
  sso: boolean;
  alias?: string;
  display_name?: string;
}

/** A SCIM bearer token; `token` is present only in the creation response. */
export interface ScimToken {
  id: string;
  name: string;
  default_role: string;
  workspace_id?: string;
  created_at: string;
  last_used_at?: string;
  revoked_at?: string;
  token?: string;
  base_url?: string;
}

/** One value a cell held (enterprise `cell_history`), newest first from the API. */
/** A cell as its writer read it: one of value, text or blank (cell_conflict.go). */
export type CellExpected = { value?: number; text?: string; blank?: boolean };

export interface CellHistoryEntry {
  id: string;
  value: number;
  entered_at: string;
  entered_by: { id: string; name: string; email: string };
  source: { kind: "typed" | "form" | "copied"; ref?: string; label?: string };
  current: boolean;
  deleted_at?: string;
  delete_reason?: string;
}

/** One row of Admin › Security check (internal/securitycheck). */
/** A tenant's AI switch (GET/PUT /api/admin/ai-policy). */
export interface AIPolicy {
  mode: "on" | "off" | "only";
  providers: string[] | null;
  updated_by?: string;
  updated_at?: string;
  catalog: { key: string; name: string }[];
}

export interface SecurityCheckRow {
  key: string;
  title: string;
  risk: "high" | "medium" | "low";
  status: "passed" | "attention" | "failed" | "confirm" | "not_applicable";
  found: string;
  fix?: string;
  items: { label: string; detail: string }[];
  /** How many more there are than the items listed. */
  more?: number;
  /** The administration tab that fixes it. */
  link?: string;
  doc?: string;
  /** A page elsewhere that helps (https only), and what to call it. */
  url?: string;
  url_text?: string;
  /** For what only a person can verify: how long their word counts, and what it says. */
  confirm_days?: number;
  confirm_text?: string;
  confirmation?: { by: string; on: string; note?: string; expires_at: string };
}

/** Whether two-step sign-in is required (GET/PUT /api/admin/sign-in-policy). */
/** GET/PUT /api/admin/security-alerts. */
export interface SecurityAlertSettings {
  scope: "tenant" | "installation";
  failed_checks_by_email: boolean;
}

export interface SignInPolicy {
  scope: "tenant" | "installation";
  require_two_step: boolean;
  installation_requires?: boolean;
  without_two_step: { id: string; name: string; email: string }[];
  unknown?: number;
}

/** One sign-in record (GET /api/admin/sign-ins): the sign-in service's event. */
export interface SignInRecord {
  id: string;
  at: string;
  type: string;
  person_id?: string;
  name?: string;
  email?: string;
  username?: string;
  client?: string;
  ip_address?: string;
  error?: string;
}
export interface SignInRecordsPage {
  scope: "tenant" | "installation";
  records: SignInRecord[];
  next?: string;
  people?: { id: string; name: string; email: string }[];
  kept_days: number;
  read_at?: string;
  read_error?: string;
}

export interface SecurityCheckPage {
  scope: "tenant" | "installation";
  checked_at: string;
  checks: SecurityCheckRow[];
  /** Who runs the installation, on the hosted Playground. */
  managed_by?: string;
  installation_checked_at?: string;
}

/** Audit retention (enterprise `audit_export`): 0 keeps events forever. */
export interface AuditSettings {
  retention_days: number;
  min_retention_days?: number;
  updated_at?: string;
  scope?: SettingsScope;
}

/** One tenant's usage (enterprise `usage_analytics`). */
export interface TenantUsage {
  customer_id: string;
  name: string;
  plan: string;
  created_at: string;
  users: number;
  active_users: number;
  applications: number;
  models: number;
  revisions: number;
  fact_rows: number;
  calc_rows: number;
  form_records: number;
  object_bytes: number;
  db_bytes: number;
  integration_runs: number;
  workflow_instances: number;
  ai_messages: number;
  audit_events: number;
  last_activity_at?: string;
  /** Why the tenant could not be counted: its database is not ready, or counting failed. */
  status?: string;
  error?: string;
}

export interface UsageReport {
  period_days: number;
  since: string;
  tenants: TenantUsage[];
}

/** What the console applies (GET /api/branding, public). */
export interface BrandView {
  product_name: string;
  tagline: string;
  logo_data_url: string;
  favicon_data_url: string;
  brand_color: string;
  configured: boolean;
  source: "tenant" | "host" | "default";
}

/** A tenant's branding as its admin edits it (feature `white_label`). */
export interface Branding {
  product_name: string;
  tagline: string;
  logo_data_url: string;
  favicon_data_url: string;
  brand_color: string;
  email_from_name: string;
  custom_domain: string;
  configured?: boolean;
  updated_at?: string;
}

/** Product tier a deployment runs in (GET /api/license). */
export type Edition = "community" | "commercial" | "enterprise";
/** expired: the key's period is over and the deployment runs the Community
 *  Edition — at once, there is no transition period (owner, 2026-11-22). */
export type LicenseState = "community" | "active" | "expired" | "invalid";
export interface LicenseFeature {
  key: string;
  name: string;
  description: string;
  min_edition: Edition;
}
/** Mirrors pkg/license.Status: edition is the EFFECTIVE one (community when
 *  no key, or the key is invalid or expired); the key's own details stay
 *  filled so the console can say what ran out. */
// ── Editions and sign-up (internal/plan, docs/EDITIONS_AND_SIGNUP.md) ───────────

/** What a plan allows; 0 means unlimited. Keys are the server's. */
export interface PlanLimits {
  max_users: number;
  max_applications: number;
  max_models: number;
  max_metrics_per_model: number;
  max_members_per_dimension: number;
  max_fact_rows_per_model: number;
  max_ai_messages_per_day: number;
  max_integration_runs_per_day: number;
  /** Bytes of data, in MB: exact per dedicated tenant database, estimated in a shared one. */
  max_storage_mb: number;
}

export interface PlanDef {
  key: string;
  name: string;
  description: string;
  self_service: boolean;
  limits: PlanLimits;
  /** What a tenant is told when a limit stops it; "" means "change the plan". */
  limit_note: string;
  /**
   * Retiring workspaces nobody uses: after dormant_warn_days without use its
   * administrators are told, at dormant_delete_days it is deleted. 0 and 0:
   * never.
   */
  dormant_warn_days: number;
  dormant_delete_days: number;
  sort_order: number;
  updated_at?: string;
  /** The edition a new tenant starts on when none is chosen (plan.DefaultKey). */
  default?: boolean;
}

/** One dedicated tenant's use (GET /api/admin/dormancy). */
export interface DormancyRow {
  customer_id: string;
  last_used_at: string;
  /** When its administrators were told it will be deleted. */
  warned_at?: string;
  /** When they will be told, while not yet told. */
  warn_on?: string;
  /** When it will be deleted, once they have been told. */
  delete_on?: string;
}

/** A tenant's plan as it applies right now (GET /api/me, tenant listing). */
export interface PlanState {
  plan: PlanDef;
  plan_known: boolean;
  read_only: boolean;
  code?: "over_limit";
  reason?: string;
  limit_state: string;
  limit_reason?: string;
  usage_checked_at?: string;
  /** The tenant's data as of usage_checked_at; absent until measured. */
  storage_bytes?: number;
}

export interface Me {
  user_id: string;
  email: string;
  display_name: string;
  roles: string[];
  customer_id?: string;
  plan?: PlanState;
  contact_url?: string;
  /** The person's own display choices, kept on their account. An absent key
   *  means the console default; null means they could not be read (unknown,
   *  not "nothing chosen"). */
  preferences?: Preferences | null;
  /** A tenant this person creates can be their own, with every tenant role:
   *  a platform administrator with no tenant yet, in a single-database
   *  deployment — a self-hosted deployment's first administrator. */
  join_new_tenant?: boolean;
  /** This deployment gives every new account a temporary password instead of
   *  an invitation e-mail (TEMPORARY_PASSWORDS): there is no choice to offer. */
  temporary_passwords?: boolean;
  /** This person must set up two-step sign-in before anything else works. */
  two_step_required?: boolean;
  /** A platform administrator's installation lacks security fixes a newer release has. */
  security_update?: { running: string; fixed_in: string; newest: string; url: string };
}

export interface Preferences {
  theme?: "light" | "dark" | "system";
}

export interface LegalInfo {
  /** Both documents exist on this deployment; only then does /signup claim agreement to them. */
  published: boolean;
  /** The shipped documents are rendered at /terms and /privacy, rather than the operator's own elsewhere. */
  builtin: boolean;
  terms_url: string;
  privacy_url: string;
  entity: string;
  address: string;
  email: string;
  jurisdiction: string;
  hosting: string;
  /** YYYY-MM-DD, shown on both documents. */
  updated: string;
  /** The chat connector (ChatGPT, Claude) runs here, so the privacy notice describes it. */
  chat_connector?: boolean;
}

/** A paragraph, or a list of points rendered as bullets. */
export type LegalBlock = string | string[];

/**
 * The terms of service or the privacy notice as the gateway writes it
 * (internal/gateway/legal_documents.go — the one copy of the text, also
 * served as plain HTML at /terms and /privacy).
 */
export interface LegalDocument {
  title: string;
  /** The line under the title: what this document is. */
  intro: string;
  sections: { heading: string; body: LegalBlock[] }[];
}

export interface SignupOptions {
  enabled: boolean;
  /** The realm offers Google: "Sign up with Google" (a first Google sign-in signs up). */
  google?: boolean;
  /** The hosted Playground: the one deployment that retires unused workspaces. */
  playground?: boolean;
  reason?: string;
  contact_url?: string;
  plan?: {
    key: string; name: string; description: string; limits: PlanLimits; limit_note: string;
    /** Retiring unused workspaces, quoted in the terms; 0 never. */
    dormant_warn_days?: number; dormant_delete_days?: number;
    /** How long backups keep a deleted workspace. */
    backup_retention_days?: number;
  };
}

export interface SignupRequest {
  company: string;
  first_name: string;
  last_name: string;
  email: string;
}

export interface SignupResult {
  /** invitation_delayed: the workspace exists, the mail server answered too
      slowly to confirm the invitation; invitation_resent: the address had an
      account whose invitation was never completed, and it went out again. */
  status: "created" | "invited" | "invitation_delayed" | "invitation_resent";
  invited: boolean;
  email: string;
  tenant_id?: string;
  application_id?: string;
  model_id?: string;
  plan?: string;
  /** Dev stack only: the persona the new account is reachable as. */
  dev_persona?: string;
}

export interface LicenseInfo {
  edition: Edition;
  state: LicenseState;
  features: string[];
  catalog: LicenseFeature[];
  /** Where the key came from: the server's configuration, the console (Platform › License), or none. */
  source: "env" | "file" | "console" | "none";
  license_id?: string;
  customer?: string;
  contact?: string;
  /** Feature schedule the key was sold under (YYYY-MM). */
  schedule?: string;
  /** Order number and agreement reference of the contract the key implements. */
  order?: string;
  agreement?: string;
  deployment?: string;
  issued_at?: string;
  expires_at?: string;
  /** An active key within 30 days of expiry. */
  renewal_due?: boolean;
  error?: string;
}

export interface AppModelInfo {
  id: string;
  name: string;
  description?: string;
  is_default: boolean;
  active_revision: string;
}

export interface AppInfo {
  id: string;
  name: string;
  description?: string;
  mode: string;
  workspace_name: string;
  model_name: string;
  active_revision: string;
  models?: AppModelInfo[];
  /** The tenant the application belongs to: a person's applications span every database that holds them. */
  tenant_id?: string;
  tenant_name?: string;
  /** Whether the person builds here (the developer screens) and administers it (the tenant admin screens). */
  can_build?: boolean;
  can_admin?: boolean;
}

export interface DemoContext {
  app_id: string;
  model_id: string;
  revision_id: string;
  revision: string;
  actor: Actor;
  // How the model writes dates (DD/MM/YYYY, MM/DD/YYYY, YYYY-MM-DD, DD.MM.YYYY,
  // D MMM YYYY); absent: the reader's browser decides.
  date_format?: string;
  /** The model has no revision yet (a developer starts it); revision_id is then empty. */
  no_revision?: boolean;
}

export interface Metric {
  id: string;
  name: string;
  label: string;
  is_input: boolean;
  formula?: string; // /api/grid and /api/metrics: only to a developer of the model
  agg_rule: string;
  format: string;           // "number" | "percentage" | "currency" | "boolean" | "text" | "picklist"
  format_decimals: number;
  format_currency: string;
  /** A percentage of a model holding fractions (0.25 is 25%, migration 208): shown and typed ×100. */
  percent_fraction?: boolean;
  time_summary?: TimeSummary;
  // format "picklist" (/api/grid): the dimension whose members the cells
  // hold, and those members with the key a cell stores for each.
  picklist_dimension_id?: string;
  picklist_options?: PicklistOption[];
  picklist_allow_parents?: boolean; // parents are offered too (else leaves only)
  // How its cells are tinted: the first rule that holds gives the tone.
  highlight_rules?: HighlightRule[];
  // Where its cells take no input: shown read-only, refused by every write.
  closed_when?: ClosedRule[];
  // "total": the grid draws its row as a total (bold label, a rule above).
  row_style?: RowStyle;
  // false: approved runs do not keep its figures nor report their changes.
  approval_watch?: boolean;
  /** An input recorded only where something happened (a promotion flag) reads as 0 where its cell is empty,
   *  for charts, the AI Advisor and forecasting; the cell stays empty (migration 227). */
  blank_as_zero?: boolean;
  // The values its cells accept (absent: any); every write refuses others.
  input_rules?: InputRules;
  value: number | null;
  readonly?: boolean;   // true = "read" access rule — visible but not editable
  dimension_ids?: string[]; // this metric's OWN grid's dimension IDs, ordered (populated by /api/metrics and /api/grid's all_metrics)
  // /api/grid only: above the leaves this calculated metric is its formula
  // evaluated AT the aggregate (agg_rule formula or rate, or a pure-ratio
  // average), as the scheduler computes it — never a combination of the
  // cells below, so its parents are read from the server's rows.
  aggregate_evaluated?: boolean;
}

// One member a pick-list cell can hold: the key the cell stores, the code
// formulas read and the label people see.
export interface PicklistOption {
  key: number;
  code: string;
  label: string;
  parent?: boolean; // has members under it: offered only where the metric allows parents
}

export interface Task {
  id: string;
  step_def_id: string;
  step_name: string;
  step_type: string;
  instructions: string;
  sla_hours?: number;
  required_comment: boolean;
  completion_label: string;
  workflow_name: string;
  instance_id: string;
  context: Record<string, string>;
  status: string;
  due_at?: string;
  created_at: string;
  requested_by?: string;
  context_display?: TaskContextEntry[];
  /** Set on a condition step that waits for a human to pick the branch. */
  condition?: StepCondition | null;
  /** > 0 when a later decision sent this step back; the note says which step and why. */
  rework_count?: number;
  rework_note?: string;
  /** The tenant of the task's application; completing it addresses this tenant. */
  tenant_id?: string;
  /** The model the task's run works on, and its application: the Inbox spans every application. */
  model_id?: string;
  model_name?: string;
  application_id?: string;
}

// One human-readable context line: value is the stable code, display the
// resolved name ("CA" → "Canada"), dimension_name the dimension it lives in.
export interface TaskContextEntry {
  key: string;
  value: string;
  display: string;
  dimension_name?: string;
  /** "date": value and display are yyyy-mm-dd. */
  kind?: string;
}

export interface WorkflowContextVar {
  key: string;
  label?: string;
  data_type?: string;
  dimension_id?: string;
  /** The variable has a default; GET …/start-defaults gives its value. */
  has_default?: boolean;
}

/** One thing the model check found (GET /api/developer/model-check). */
export interface ModelCheckFinding {
  rule: string;
  severity: "error" | "warning" | "info";
  title: string;
  object: { kind: "metric" | "mapping" | "widget" | "dashboard" | "role" | "automation_rule"; id: string; name: string; dashboard?: string };
  message: string;
  fix: string;
  /** Names the finding across revision copies; what an ignore keeps. */
  key: string;
  ignored: boolean;
  ignore_reason?: string;
  ignored_by?: string;
  ignored_at?: string;
}

export interface ModelCheckReport {
  revision_id: string;
  findings: ModelCheckFinding[];
  /** error, warning, info (not ignored) and ignored. */
  counts: Record<string, number>;
}

/** A revision's workbook reconciliation (Integrations › Workbook reconciliation). The map and cases are edited as JSON. */
export interface ReconciliationCounts { name: string; compared: number; matched: number }
export interface ReconciliationReport {
  ran_at: string;
  compared: number;
  matched: number;
  cases: Array<{ name: string; status: "compared" | "skipped"; reason?: string; compared: number; matched: number; by_sheet: ReconciliationCounts[]; by_metric: ReconciliationCounts[] }>;
  mapping_problems: string[];
  differences: Array<{ case: string; sheet: string; cell: string; metric: string; members: Record<string, string>; expected: string; actual: string }>;
  differences_total: number;
}
export interface Reconciliation {
  revision_id: string;
  file_name: string;
  workbook_size: number;
  sheets?: string[];
  uploaded_at?: string;
  map: { rules: unknown[]; [k: string]: unknown };
  cases: unknown[];
  status: "idle" | "running" | "done" | "failed";
  started_at?: string;
  finished_at?: string;
  error?: string;
  report?: ReconciliationReport;
}

export interface WorkflowStartDefaults {
  values: Record<string, string>;
  /** Variables whose default could not be worked out, with the reason. */
  errors: Record<string, string>;
}

export interface WorkflowDefPublic {
  id: string;
  name: string;
  description: string;
  trigger_event: string;
  context_schema: WorkflowContextVar[];
  /** Whether the caller may start it by hand (its start roles; an approver's separation of duties). */
  may_start?: boolean;
}

export interface HistoryStep {
  id: string;
  step_def_id: string;
  step_name: string;
  step_type: string;
  status: string;
  decision?: string;
  comment?: string;
  completed_at?: string;
}

export interface HistoryInstance {
  id: string;
  workflow_name: string;
  status: string;
  context: Record<string, string>;
  started_at: string;
  completed_at?: string;
  steps: HistoryStep[];
  context_display?: TaskContextEntry[];
  /** The application the run belongs to (GET /api/workflow/my-history). */
  application_id?: string;
  /** Who started the run: name, else e-mail. */
  submitted_by?: string;
  /** The model the run is about. */
  model_name?: string;
  /** Finished and approved: only Reopen, with a reason, takes it out of completed. */
  reopenable?: boolean;
}

export interface DevDimensionMember {
  id: string;
  code: string;
  label: string;
  parent_member_id?: string | null;
  // Leaf periods of a time dimension only: the dates and the server-owned
  // chronological ordinal. An undated time member is an aggregate period
  // (H1, FY26) whose value is its leaves reduced by the metric's time summary.
  period_start?: string;
  period_end?: string;
  time_index?: number;
  // Per-member property values (dimension_member.properties).
  properties?: Record<string, string>;
  // A calculated member: its value, for every metric, is this formula over
  // the dimension's other members ({RF} - {LY}).
  formula?: string;
  /** GET /api/dimensions: "read" for a member the caller may only read. A
      record's picker cannot offer it for a save that would post into it. */
  access?: "read";
}

export interface DimProperty {
  id: string;
  dimension_id: string;
  name: string;
  data_type: string;
  /** What the console shows (an imported column's header); absent: the name. */
  label?: string;
}

export interface DevDimension {
  id: string;
  name: string;
  label?: string;
  agg_rule: string;
  parent_dimension_id?: string | null; // set when this whole dimension is a declared child of another (e.g. Cabinet -> Department)
  dimension_type: DimensionType;       // explicit and immutable after creation
  time_granularity?: TimeGranularity;  // time dimensions only
  fiscal_year_start_month?: number;    // time dimensions only
  tags?: string[];                     // omitted when empty
  // A property grouping: members group source_dimension_id's members by
  // their value of the declared property source_property.
  source_dimension_id?: string;
  source_property?: string;
  // Business users add, rename and remove its members.
  business_maintained?: boolean;
  /** The property whose value at a member (percentage, number, currency) is the number format of its cells (migration 190). */
  format_property?: string;
  // The business roles that may change its members ([]: anyone who may).
  editor_roles?: string[];
  members: DevDimensionMember[];       // time members in chronological order
}


export interface GridDef {
  id: string;
  name: string;
  revision_id: string;
  tags?: string[];
  metric_ids: string[];
  dimension_ids: string[];
  dimension_levels: Record<string, number | null>; // dim_id → display_level
  rollup_source_grid_id?: string | null; // the grid it mirrors, if any
}

// A layout saved over the API may leave a zone out; readers treat a missing
// zone as empty.
export interface GridDefaultView {
  rows: string[];     // ordered IDs: "__metrics__" or dimension id
  cols: string[];
  context: string[];
  filter_sel?: Record<string, string>; // dim_id → default member code
}

// ── Chart widget types ────────────────────────────────────────────────────────

export type GridChartType = "bar" | "line" | "pie" | "scatter" | "histogram";

export type WidgetBackground = "white" | "none";
/** A button widget's corners: the card rounding (default), square, or fully round. */
export type ButtonCorners = "rounded" | "sharp" | "pill";
export type SelectorsPosition = "top" | "bottom" | "left" | "right";

export interface GridChartConfig {
  chart_type: GridChartType;
  dimension_id: string;
  metric_ids: string[];
  x_metric_id?: string;
  y_metric_id?: string;
  context_defaults: Record<string, string>;
  bin_count?: number;
  show_legend?: boolean;
  /** A bar or line series' name in the legend and tooltip, by metric id; the metric's label otherwise. */
  series_names?: Record<string, string>;
  /** The plotted dimension's member codes the chart draws, in this order; none = all. */
  plotted_members?: string[];
  show_values?: boolean;
  value_format?: "number" | "currency" | "percent" | "compact";
  refresh_seconds?: 2 | 5 | 10 | 30;
  // Drop the plotted dimension's rollup members ("All Regions" and the like).
  // A total is the sum of everything beside it, so plotting one next to its
  // own children produces a bar that dwarfs the rest. Context selectors keep
  // theirs — choosing "All Regions" there is meaningful, not a distortion.
  hide_rollup_members?: boolean;
  // Line charts: false fits the value axis to the data instead of starting
  // it at 0, so plan and last year a few percent apart do not read as two
  // flat lines (owner request, 2026-10-18). Bars always start at 0.
  y_axis_from_zero?: boolean;
  // Bar charts: the series stacked (a mix: revenue by segment).
  stacked?: boolean;
  // A metric of the chart's grid that is 1 in the periods holding actuals:
  // those are drawn solid, the others as forecast (hatched bars, a dashed
  // line) — IBCS's actual against forecast.
  actual_metric_id?: string;
}

export interface GridChartCategory {
  key: string;
  label: string;
}

export interface ChartMetricFormat {
  format: string;
  format_decimals: number;
  format_currency: string;
  /** A percentage of a model holding fractions (0.25 is 25%, migration 208): shown and typed ×100. */
  percent_fraction?: boolean;
}

export interface GridChartSeries extends ChartMetricFormat {
  metric_id: string;
  label: string;
  values: Array<number | null>;
}

// ChartContextMember/ChartContextDim are the lean, server-resolved shape for
// a chart's context selectors — no id or other hierarchy internals, since
// rollup now happens server-side (see internal/rollup and chart.go). Still
// structurally compatible with dashboardLayout.ts's defaultLeafCode, which
// only ever reads code/parent_code.
export interface ChartContextMember {
  code: string;
  label: string;
  parent_code?: string;
}

export interface ChartContextDim {
  id: string;
  name: string;
  label?: string;
  members: ChartContextMember[];
}

export interface CategoryChartData {
  chart_type: "bar" | "line" | "pie";
  as_of: string;
  categories: GridChartCategory[];
  series: GridChartSeries[];
  context_dims: ChartContextDim[];
  /** Per category: the period holds actuals (the chart's actual_metric_id is nonzero there). */
  actual?: boolean[];
  /** The context the data was resolved for — differs from the request when a
      requested member is hidden from this viewer and the server substituted
      the dimension's default visible member. */
  context?: Record<string, string>;
}

export interface ScatterChartData {
  chart_type: "scatter";
  as_of: string;
  x_metric: { id: string; label: string } & ChartMetricFormat;
  y_metric: { id: string; label: string } & ChartMetricFormat;
  points: Array<{ key: string; label: string; x: number; y: number }>;
  context_dims: ChartContextDim[];
  /** The context the data was resolved for — differs from the request when a
      requested member is hidden from this viewer and the server substituted
      the dimension's default visible member. */
  context?: Record<string, string>;
}

export interface HistogramChartData {
  chart_type: "histogram";
  as_of: string;
  metric: { id: string; label: string } & ChartMetricFormat;
  observation_count: number;
  bins: Array<{ min: number; max: number; count: number }>;
  context_dims: ChartContextDim[];
  /** The context the data was resolved for — differs from the request when a
      requested member is hidden from this viewer and the server substituted
      the dimension's default visible member. */
  context?: Record<string, string>;
}

export type ChartData = CategoryChartData | ScatterChartData | HistogramChartData;

/** A grid widget's row order: by the figure of one of its grid's metrics in each row — the metric's column, or
    its last one when a dimension also runs across the columns — smallest first, or largest first with desc. Rows
    under a parent sort among themselves; rows with no figure go last. */
export interface RowSort {
  metric_id: string;
  desc?: boolean;
}

export interface WidgetProps {
  // Where a grid/chart/KPI widget shows its context selectors: along the
  // top edge (default), the bottom edge, or as a column on the left/right.
  selectors_position?: SelectorsPosition;
  /** Grid widgets: parent rows start collapsed; a viewer opens one by click. */
  rows_collapsed?: boolean;
  /** Grid widgets: a context selector takes several members (Region 1 +
      Region 3), and the grid shows their aggregate, read-only. */
  multi_select?: boolean;
  /** Grid widgets: no "Find a row or column…" box (a grid of a few rows needs none). Shown by default. */
  hide_search?: boolean;
  /** Grid widgets: no Total row under flat rows (prices, rates and dates add up to nothing). */
  hide_total_row?: boolean;
  /** Rows whose every shown cell is blank or zero at the selected context are left out. */
  hide_empty_rows?: boolean;
  /** Grid widgets: the row-label column's width in pixels (120–480). */
  label_width?: number;
  /** Grid widgets: no legend and hints under the grid. */
  hide_legend?: boolean;
  /** Grid widgets: no INPUT / CALC tags beside metric labels. */
  hide_badges?: boolean;
  /** Grid widgets: a line of text under the grid (a source, a unit, a note). */
  footer?: string;
  /** Grid widgets: the rows / columns show only what is under the member the dashboard has selected — the member and
      its descendants, a child dimension's members under it, a grouping's members — as another widget selected it
      (a department clicked in one grid, its cabinets in this one). Nothing selected: every member. */
  follow_rows?: boolean;
  follow_columns?: boolean;
  /** Records widgets: offer "+ New record" (to people who may create one). Off by default. */
  new_record_button?: boolean;
  /** Records widgets and boards: filters the viewer cannot remove (relative dates count from their day). */
  record_filters?: RecordFilter[];
  /** Records widgets: the columns shown, in order (all fields when absent). */
  record_columns?: string[];
  /** Records widgets: the order the records are listed in. */
  record_sort?: { field: string; desc?: boolean };
  /** Grid widgets: the rows in the order of one metric's figure (see RowSort). Absent: the members' own order. */
  row_sort?: RowSort;
  /** Records widgets over a table that keeps a dimension: a record clicked selects its member for the whole
      dashboard, as the selector bar does; widgets following that dimension follow it. */
  record_selects?: boolean;
  /** Records widgets and boards: dimension fields that must hold the dashboard's selected member of their dimension
      (a journal clicked above, its lines below). Nothing selected: every record. */
  record_follows?: string[];
  /** Board widgets: the records as cards in columns. */
  board?: BoardSettings;
  /** A Gantt widget's settings. */
  gantt?: GanttSettings;
  /** Widget surface: "white" draws the widget on a card (surface + border),
      "none" draws it straight on the page. Absent = the type's default
      (KPI tiles are cards, everything else is bare). */
  background?: WidgetBackground;
  font_size?: number;
  font_weight?: string;
  color?: string;
  font_family?: string;
  // A text widget's horizontal alignment; left when unset.
  text_align?: "left" | "center" | "right";
  /** Image widgets: the alternative text, and how the picture fills the box. */
  alt?: string;
  image_fit?: "contain" | "cover";
  button_color?: string;
  /** Button widgets: "rounded" (default), "sharp" or "pill" (buttonRadius). */
  button_corners?: ButtonCorners;
  default_view?: GridDefaultView;
  /** Grid widgets: the metrics shown, in this order. Absent or empty = all of the grid's. */
  metric_ids?: string[];
  /** AI Advisor insights widgets: people may ask for outside news about the
   *  dashboard (web research), with what to look out for. Off when absent. */
  research?: { enabled?: boolean; brief?: string };
  chart?: GridChartConfig;
  context?: Record<string, string>; // static workflow context merged in by automation_button widgets, e.g. {"target_revision_id": "<uuid>"}
  // metric_kpi: scope the shown value to one dimension member instead of
  // the metric's whole-model grand total, e.g. {dimension_id: region_id,
  // member_code: "APAC"} -> sums only cells where the metric's region
  // dimension equals APAC (other dimensions the metric has, if any, are
  // still summed over in full).
  kpi_scope?: { dimension_id: string; member_code: string };
  // metric_kpi: how the tile picks its default context, set by the developer
  // in the widget editor. "total" = whole-model grand total; "sync" = follow
  // the dashboard's shared context selectors; "pin" = fixed to kpi_scope's
  // member. Absent falls back to the legacy behaviour (pin if kpi_scope set,
  // else sync unless sync_context===false, else total).
  // "bar": the dashboard's selector bar for the dimensions on it, the total
  // over every other dimension.
  kpi_context_mode?: "total" | "sync" | "pin" | "bar";
  // metric_kpi: the member the value is compared with (Budget, Prior year):
  // the tile shows it and the difference, toned by kpi_good.
  kpi_compare?: { dimension_id: string; member_code: string; label?: string };
  // "up": more than the comparison is good (revenue); "down": less is (costs).
  kpi_good?: "up" | "down";
  // metric_kpi and grid: how amounts are written — "auto" (a tile's default:
  // €20.1M), "k" thousands, "m" millions, "none" every digit (a grid's default).
  number_scale?: NumberScale;
  // metric_kpi, grid and chart: the decimals every number and currency amount
  // is written with, whatever its size and its metric's own decimals (a
  // reconciliation's cents on €20,418,650.00). Absent: automatic — the
  // metric's decimals, an amount of 1,000 or more whole, a scaled one with 1.
  // Percentages keep their own.
  decimals?: number;
  // automation_button: when set, clicking asks for confirmation with this
  // message before firing the rule. Empty/absent fires immediately.
  confirm_text?: string;
  // chart/grid: when true, this widget's context-selector choices are
  // shared with every other sync_context widget on the same dashboard,
  // matched by dimension id (see DashboardContextSyncProvider).
  sync_context?: boolean;
  // grid: the members a row or column dimension shows, in that order, by
  // dimension id. A dimension not listed shows all of its members.
  show_members?: Record<string, string[]>;
  // grid and chart: a rolling window on a time dimension — from the period
  // holding the date from_metric_id holds, `periods` periods (`before`
  // ahead of it); members show_members / plotted_members list besides
  // follow it (a total). Moves when the date does.
  time_window?: TimeWindow;
  /** A Forecast widget's settings (ref_id is the grid forecast from). */
  forecast?: ForecastWidgetConfig;
  /** An Optimisation widget's settings (ref_id is the grid it plans on). */
  optimisation?: OptimisationWidgetConfig;
}

/** What the model holds now in the cells a widget's run would write: per series (or cell key) and period. */
export interface WidgetPlanValues {
  destination?: { label: string; metric_label: string };
  values: { key: Record<string, string>; period: string; value: number | null }[];
}

/** An optimisation a rule or a workflow's "Run optimisation" step runs: its grid, its definition, and whether the plan is saved. */
export interface OptimisationAutomationDefinition {
  grid_id: string;
  definition: OptimisationDefinition;
  save: boolean;
}

/** An Optimisation widget's settings (D23): the optimisation, what a person may narrow, whether they may change limits' numbers. */
export interface OptimisationWidgetConfig {
  definition: OptimisationDefinition;
  filter_dimension_ids?: string[];
  allow_limit_values?: boolean;
}

/** A number or a metric, as the Optimisation widget names it to a person. */
/** How a metric's values are written: grids, KPI tiles and the service widgets alike. */
export interface ValueFormat {
  format?: string;
  format_decimals?: number;
  format_currency?: string;
  percent_fraction?: boolean;
}

export type OptimisationShownValue = { value: number } | { metric_id: string; metric_label: string; value_format?: ValueFormat } | null;

/** An Optimisation widget as the person may run it. */
export interface OptimisationWidgetSetup {
  widget_id: string;
  model_id: string;
  revision_id: string;
  configured: boolean;
  service_status: ServiceStatusInfo;
  decision?: { metric_id: string; label: string; format: string; value_format?: ValueFormat; integer: boolean; lower: OptimisationShownValue; upper: OptimisationShownValue };
  objective?: { sense: "maximise" | "minimise"; coefficient: OptimisationShownValue };
  limits?: { index: number; label: string; op: "<=" | ">=" | "="; bound: OptimisationShownValue; coefficient: OptimisationShownValue; group_by: string[]; adjustable: boolean }[];
  solver?: string;
  /** The solver as the library names it. */
  solver_name?: string;
  time_limit_seconds?: number;
  time?: { dimension_id: string; name: string };
  filters?: { dimension_id: string; name: string; members: { code: string; label: string; parent?: string }[]; default: string[] }[];
  fixed_filters?: { dimension_id: string; name: string; members: string[] }[];
  /** The grid's dimensions, and their members' labels (not time's). */
  dimensions?: { id: string; name: string; time: boolean }[];
  labels?: Record<string, Record<string, string>>;
}

// ── Forecasting Engine (docs/ADVISOR_FORECASTING_PLAN.md) ──────────────────

/** An optional service's state (GET /api/services/status). */
export interface ServiceStatusInfo {
  service: string;
  installed: boolean;
  state: "not_installed" | "running" | "stopped";
  workers?: number;
  last_seen_seconds_ago?: number;
  message?: string;
}

/** Where a Forecast widget saves a forecast of source_metric_id: the input
 *  metric metric_id, at the forecast's members and the fixed ones. */
export interface ForecastDestination {
  label: string;
  source_metric_id: string;
  metric_id: string;
  fixed_members?: Record<string, string>;
}

/** widget_props.forecast: what a developer offers in a Forecast widget. */
export interface ForecastWidgetConfig {
  metric_ids: string[];
  time_dimension_id?: string;
  filter_dimension_ids?: string[];
  default_filters?: Record<string, string[]>;
  history_from?: string;
  horizon: number;
  max_horizon: number;
  method_ids?: string[];
  auto_selection: boolean;
  levels?: number[];
  validation_windows?: number;
  features?: { metric_id: string; blank?: "refuse" | "zero" }[];
  reconcile?: string;
  destinations: ForecastDestination[];
  /** "previous_period": learn up to the period before the one the run is made in (D21). */
  history_to?: "" | "previous_period";
  /** People may drag forecast points on the chart before saving (D22). */
  allow_adjust?: boolean;
  /** Accuracy figures saved with a forecast, each into an existing input metric (D20). */
  accuracy?: ForecastAccuracyDest[];
}

/** An accuracy figure's id, as the engine's library lists them (ForecastLibrary.accuracy). */
export type ForecastKPI = string;

export interface ForecastAccuracyDest {
  kpi: ForecastKPI;
  source_metric_id: string;
  metric_id: string;
  fixed_members?: Record<string, string>;
}

/** A forecast that runs by itself (a rule, a schedule, a workflow step, a
    dashboard button, the developers' API): the grid it reads, settings in
    the shape of a Forecast widget's (one metric; its default filters, horizon
    and methods are what runs) and where it is saved. */
export interface ForecastDefinition {
  grid_id: string;
  forecast: ForecastWidgetConfig;
  save?: { destination: number; values?: "selected" | "reconciled" };
}

export interface ForecastMethodChange {
  at: string;
  by: string;
  revision_id?: string;
  revision_name?: string;
  change: { method: string; enabled_before: string; enabled: string; pinned_before?: string; pinned?: string };
}

export interface ForecastAccuracySums {
  values: number;
  wape: number | null;
  bias: number | null;
  mae: number | null;
  coverage?: Record<string, number>;
}

export interface ForecastAccuracy {
  runs: {
    job_id: string;
    created_at: string;
    trigger_type: string;
    requested_by: string;
    applications?: { destination: string; cells: number; at: string; rule?: string; workflow_step?: string }[];
    measured_at?: string;
    error?: string;
    measurement?: { periods: string[]; of: number; methods: Record<string, ForecastAccuracySums>; note?: string };
  }[];
  methods: { method: string; accuracy: ForecastAccuracySums }[];
}

export interface ForecastMethodInfo {
  id: string;
  name: string;
  category: string;
  description?: string;
  version?: string;
  intervals?: string;
  covariates?: boolean;
}

/** GET /api/dashboard-widgets/{id}/forecast: the widget as the person may use it. */
export interface ForecastWidgetSetup {
  widget_id: string;
  model_id: string;
  revision_id: string;
  configured: boolean;
  service_status: ServiceStatusInfo;
  metrics?: { id: string; label: string; format: string; value_format?: ValueFormat }[];
  /** The dimensions a forecast runs by besides time: each combination of their members is forecast on its own. */
  series_dimensions?: string[];
  time?: { dimension_id: string; history_from: string; periods: { code: string; label: string; start?: string }[] };
  filters?: { dimension_id: string; name: string; members: { code: string; label: string; parent?: string }[]; default: string[] }[];
  horizon?: { default: number; max: number };
  methods?: ForecastMethodInfo[];
  auto_selection?: boolean;
  levels?: number[];
  features?: { metric_id: string; label: string; blank?: string }[];
  reconcile?: ForecastMethodInfo | null;
  destinations?: (ForecastDestination & { index: number; metric_label: string; value_format?: ValueFormat })[];
  /** People may drag forecast points on the chart (D22). */
  allow_adjust?: boolean;
  /** How many accuracy figures a save writes with each metric's forecast (D20). */
  accuracy?: Record<string, number>;
}

/** A person's choices in a Forecast widget. */
export interface ForecastRunRequest {
  metric_id: string;
  filters?: Record<string, string[]>;
  history_from?: string;
  horizon: number;
  methods?: string[];
  selection?: "auto" | "best_overall" | "fixed";
  features?: string[];
  reconcile?: boolean;
}

export interface ForecastValues {
  mean: (number | null)[];
  lo?: Record<string, (number | null)[]>;
  hi?: Record<string, (number | null)[]>;
}

export interface ForecastScore {
  mae: number;
  rmse: number;
  wape: number | null;
  bias: number;
  bias_pct: number | null;
  series?: number;
}

export interface ForecastIssue {
  code: string;
  severity: "refused" | "excluded" | "filled" | "warning" | "info";
  message: string;
  count: number;
  series?: Record<string, string>[];
}

export interface ForecastSeries {
  key: Record<string, string>;
  start: string;
  values: number;
  history: (number | null)[];
  selected: string | null;
  selected_by: string;
  scores: Record<string, ForecastScore>;
  forecasts: Record<string, ForecastValues>;
  reconciled?: ForecastValues;
  outliers?: string[];
  outliers_capped?: boolean;
  filled?: number;
}

/** A forecast job's result (forecasting/mvx_forecasting/forecast.py). */
export interface ForecastResult {
  kind: "forecast";
  status: "ok" | "partial" | "validated";
  metric: { id: string; lineage_id?: string; name: string; label: string; format: string; agg_rule: string; is_input: boolean };
  time: { dimension_id: string; name?: string; grain: string; season_length: number; history_from: string; cutoff: string; periods: { code: string; label: string; start?: string }[] };
  dimensions: { id: string; name: string; label?: string }[];
  settings: { methods: string[]; baseline: string; selection: string; selection_metric: string; levels: number[]; min_history: number };
  data: { series_read: number; series_usable: number; features_used: string[] };
  series?: ForecastSeries[];
  aggregates?: { key: Record<string, string>; selected: string | null; start?: string; history?: (number | null)[]; forecast: ForecastValues | null; reconciled: ForecastValues | null }[];
  reconciliation?: { method: string; done: boolean; coherent?: boolean; series?: number; totals?: number; intervals?: boolean };
  backtest?: { windows: number; step: number; series: number; compared_on: number; overall: Record<string, ForecastScore>; best_overall: string | null; baseline: string; selected: Record<string, number> };
  methods?: { id: string; name: string; category: string; version: string; package_version: string; intervals: boolean; features: string[]; series: number; failed?: string }[];
  issues: ForecastIssue[];
  assumptions: string[];
  provenance: { job_id: string; attempt: number; started_at: string; revision_id: string; data_cutoff: string; engine_version: string; adapter_version: string; packages: Record<string, string>; runtime_ms: Record<string, number>; peak_memory_mb: number; pretrained_on?: { device: "cpu" | "gpu"; gpu?: string; cuda?: string } };
}

// ── What the AI Advisor knows and may do (stage 6) ─────────────────────────

/** A description (a model's, a business role's) with every text saved before. */
export interface DescriptionWithHistory {
  description: string;
  max_length: number;
  history: { description: string; changed_by: string; changed_at: string }[];
}

export interface AdvisorDocumentVersion {
  version: number;
  filename: string;
  mime_type: string;
  effective_from: string;
  size_bytes: number;
  truncated: boolean;
  created_by: string;
  created_at: string;
}

export interface AdvisorDocument {
  id: string;
  title: string;
  owner: string;
  role_ids: string[];
  /** People who may read it; with no roles and no people, everyone who can open a linked model. */
  user_ids: string[];
  model_ids: string[];
  in_effect: number;
  versions: AdvisorDocumentVersion[];
  updated_at: string;
}

/** A model's documents, and the workspace's others it may link. */
export interface AdvisorDocuments { documents: AdvisorDocument[]; others?: { id: string; title: string }[]; max_bytes?: number; formats?: string[] }

/** The AI Advisor's key settings: never the key itself. */
export interface AdvisorKeySettings {
  has_key: boolean;
  /** The application the key is for, with its models (a developer's key is per application). */
  application?: { name: string; models: string[] };
  provider: string;
  model: string;
  enforced?: boolean;
  daily_limit: number | null;
  monthly_limit: number | null;
  updated_by: string;
  providers: string[];
  /** The model each provider runs when the model is left empty. */
  default_models?: Record<string, string>;
  server: { daily_limit: number; monthly_limit: number };
  in_use?: {
    source: "tenant_enforced" | "application" | "tenant" | "server" | "none";
    provider: string; model: string; server_pays: boolean;
    daily_limit: number; daily_limit_by: string; monthly_limit: number; monthly_limit_by: string;
    used_today: number; used_this_month: number;
  };
  error?: string;
}

export interface AdvisorKeyUpdate {
  provider?: string;
  model?: string;
  api_key?: string;
  enforced?: boolean;
  daily_limit?: number;
  monthly_limit?: number;
  clear_daily_limit?: boolean;
  clear_monthly_limit?: boolean;
}

export type AdvisorPolicyMode = "automatic" | "limited" | "approval" | "off";
export interface AdvisorPolicyLimits { max_values?: number; max_change_percent?: number }

export interface AdvisorSettings {
  chat_enabled: boolean;
  /** Whether investigations may notify people (UX-03), apart from the chat. */
  notify_enabled: boolean;
  destinations: AdvisorDestination[];
}

/** How one person hears of the AI Advisor's findings in a model (stage 8). */
export interface AdvisorNotifyPref {
  notify_enabled: boolean;
  delivery: "now" | "digest" | "off";
  digest_hour: number;
  time_zone: string;
  /** Findings waiting for their digest. */
  waiting?: number;
}

/** Where a notification about a finding opens (UX-04): its dashboard with
 * its members chosen, or why it cannot be opened any more. */
export interface AdvisorInsightLink {
  stale?: string;
  model_id: string;
  model_name?: string;
  application_id?: string;
  insight_id?: string;
  status?: string;
  dashboard?: { id: string; name: string };
  filters?: Record<string, string>;
}

export interface AdvisorConversation {
  id: string;
  title: string;
  created_at: string;
  updated_at: string;
  /** Searched: the first message holding the text, cut around it. */
  match?: string;
}

export interface AdvisorChatState {
  ready: boolean;
  reason: string;
  provider: string;
  conversations: AdvisorConversation[];
}

export interface AdvisorAskContext {
  dashboard_id?: string;
  dashboard?: string;
  widget_id?: string;
  widget?: string;
  widget_type?: string;
  grid_id?: string;
  filters?: Record<string, string>;
  /** Asked about a finding: its text goes with the question (server side). */
  insight_id?: string;
}

export interface AdvisorProposalCell {
  grid_id: string;
  metric_id: string;
  members: Record<string, string>;
  before: number | null;
  after: number;
  label?: string;
  clear?: boolean;
}

export interface AdvisorProposal {
  id: string;
  kind: "values" | "action" | "run";
  action?: string;
  title: string;
  reason: string;
  assumptions: string[];
  effect: string;
  cells: AdvisorProposalCell[];
  status: "proposed" | "applied" | "rejected" | "stale" | "failed";
  policy_mode: string;
  error?: string;
  /** A run started on approval: its job. */
  result?: { job_id?: string; service?: string } | null;
  created_at: string;
  decided_at?: string;
  applied_at?: string;
}

export interface AdvisorDestination {
  metric_id: string;
  members?: Record<string, string[]>;
}

export interface AdvisorInsight {
  id: string;
  kind: "fact" | "forecast" | "hypothesis" | "recommendation" | "risk";
  title: string;
  body: string;
  metric_ids: string[];
  members: Record<string, string[]>;
  status: "new" | "read" | "acknowledged" | "dismissed" | "resolved";
  as_of: string;
  created_at: string;
  proposal?: AdvisorProposal;
  /** Where a finding from web research is from (EXT-02). */
  sources?: { source: string; title?: string; published?: string }[];
  /** The outside name the AI Advisor was not sure of, for the person to confirm. */
  needs_review?: string;
  /** The members it asks about (absent on older findings: then all of its members). */
  review_members?: Record<string, string[]>;
  /** The names of the members a finding that asks is about, by code. */
  member_names?: Record<string, string>;
  /** The developer who wrote it, or corrected it last (D31). */
  added_by?: string;
  corrected_by?: string;
  corrected_at?: string;
}

/** One row of Developer › AI Advisor › Insights (D31): an insight of one
 * person from a rule, or a developer's own with a copy for each person. */
export interface DevAdvisorInsight {
  id: string;
  kind: AdvisorInsight["kind"];
  title: string;
  body: string;
  metric_ids: string[];
  members: Record<string, string[]>;
  /** What it is about, in words. */
  about: string;
  source: "investigation" | "research" | "developer";
  rule?: string;
  added_by?: string;
  corrected_by?: string;
  corrected_at?: string;
  /** What it said before the first correction. */
  original?: { kind: string; title: string; body: string } | null;
  sources: { source: string; title?: string; published?: string }[];
  /** What its latest notification says, "" when nobody was told. */
  summary: string;
  action: string;
  created_at: string;
  as_of: string;
  people: {
    user_id: string; name: string; insight_id: string;
    status: AdvisorInsight["status"] | "withdrawn";
    told: "" | "sent" | "queued"; told_at?: string;
  }[];
}

export interface DevAdvisorInsights {
  insights: DevAdvisorInsight[];
  roles: { id: string; name: string }[];
  people: { id: string; name: string }[];
  notify_enabled: boolean;
}

export interface DevInsightInput {
  kind: AdvisorInsight["kind"];
  title: string;
  body?: string;
  metric_ids?: string[];
  members?: Record<string, string[]>;
  role_ids?: string[];
  user_ids?: string[];
  notify?: boolean;
  summary?: string;
  action?: string;
}

export interface DevInsightTold { sent?: number; queued?: number; off?: number; failed?: number }

/** One web search an investigation sent (D5: every one is logged). */
export interface AdvisorSearch {
  id: string;
  started_at: string;
  finished_at: string;
  person: string;
  rule: string;
  query: string;
  why: string;
  status: "ok" | "failed";
  attempts: number;
  findings: number;
  dropped: number;
  error: string;
  /** The findings of the same search sent in this model within the hour: no call made. */
  reused: boolean;
}

/** A kpi_threshold's or a workflow_event's settings (stage 8, G5). */
export interface TriggerConfig {
  metric_id?: string;
  slice?: { dimension_id: string; code: string }[];
  comparison?: ">" | ">=" | "<" | "<=";
  threshold?: number;
  cooldown_minutes?: number;
  workflow_def_id?: string;
  events?: string[];
}

export interface AdvisorRuleSettings {
  role_ids: string[];
  brief: string;
  research: boolean;
  notify: boolean;
  /** A follow-up: only for people with something open, and about it. */
  follow_up?: boolean;
}

export interface AdvisorChatMessage {
  id: string;
  role: "user" | "assistant";
  content: string;
  status: "done" | "pending" | "held_back" | "failed";
  job_id?: string;
  context?: AdvisorAskContext;
  progress?: { step?: string };
  evidence: number;
  created_at: string;
  proposals?: AdvisorProposal[];
  /** What the person said of this answer (MEM-02). */
  feedback?: { id: string; verdict: "helpful" | "not_helpful"; reason: string; correction: string };
}

/** One piece of what a person thought of the AI Advisor's advice (MEM-02). */
export interface AdvisorFeedbackItem {
  id: string;
  subject: "answer" | "proposal" | "insight";
  subject_id: string;
  verdict: "helpful" | "not_helpful" | "approved" | "rejected" | "acknowledged" | "dismissed" | "resolved";
  reason: string;
  correction: string;
  about: string;
  created_at: string;
}

export interface AdvisorThread {
  conversation: AdvisorConversation;
  messages: AdvisorChatMessage[];
}

export interface AdvisorEvidence {
  seq: number;
  tool: string;
  arguments: Record<string, unknown>;
  result?: unknown;
  error?: string;
  at: string;
}

export interface AdvisorMemoryItem {
  id: string;
  kind: string;
  kind_name: string;
  text: string;
  /** suggested: the AI Advisor suggests it from the person's feedback; used once they keep it. declined: not suggested again. */
  state: "active" | "stopped" | "suggested" | "declined";
  /** For a suggestion: the feedback it comes from. */
  why?: string;
  created_at: string;
  updated_at: string;
}

export interface AdvisorMemory {
  memory: AdvisorMemoryItem[];
  kinds: { id: string; name: string }[];
  /** What the person told it outside names mean (EXT-02). */
  names?: { id: string; external: string; dimension: string; code: string; label: string; status: "confirmed" | "rejected" }[];
  /** What the person thought of its advice, newest first. */
  feedback?: AdvisorFeedbackItem[];
}

export interface AdvisorActionPolicy {
  actions: { id: string; name: string; default: AdvisorPolicyMode; fixed: boolean; limitable: boolean;
    settings: { role_id: string; role_name: string; mode: AdvisorPolicyMode; limits: AdvisorPolicyLimits }[] }[];
  roles: { id: string; name: string }[];
  changes: { action: string; role: string; before: string; after: string; by: string; at: string }[];
  modes: AdvisorPolicyMode[];
}

/** GET /api/admin/service-limits: how many open jobs of each optional service one person and the whole tenant may have. */
export interface ServiceJobLimits {
  /** The installation's: the default, and the most a tenant may allow. */
  installation: { max_open_per_user: number; max_open_per_tenant: number };
  services: {
    service: "forecasting" | "advisor";
    name: string;
    installed: boolean;
    /** The tenant's own; null is the installation's. */
    own: { max_open_per_user: number | null; max_open_per_tenant: number | null };
    /** What counts now. */
    max_open_per_user: number;
    max_open_per_tenant: number;
    open_now: number;
  }[];
  scope: Record<string, unknown>;
}

/** What a developer sets on a remote method (stage 5c). The secret is write-only. */
export interface RemoteMethodFields {
  name: string;
  description: string;
  provider: string;
  retention: string;
  licence: string;
  endpoint: string;
  auth_header: string;
  timeout_seconds: number;
  max_series_per_call: number;
  max_horizon: number;
  min_history: number;
  levels: number[];
  backtest: boolean;
}

/** What a developer sets on a custom method (stage 5d). */
export interface CustomMethodFields {
  name: string;
  description: string;
  code: string;
  timeout_seconds: number;
  memory_mb: number;
  max_horizon: number;
  min_history: number;
  levels: number[];
  backtest: boolean;
  /** Where it runs, chosen when it is registered: this server's sandbox, or the AI provider's (D19). */
  runs_in?: "sandbox" | "provider";
}

/** A custom method: the tenant's own code, run in the sandbox. */
export interface CustomMethod extends CustomMethodFields {
  id: string;
  method_id: string;
  version: number;
  tested_version?: number;
  tested_at?: string;
  test_result?: { passed?: boolean; error?: string; error_kind?: string; ms?: number };
  test_job_id?: string;
  status: "active" | "retired";
  updated_at: string;
}

/** A remote method: a forecasting service outside this server the tenant registered. */
export interface RemoteMethod extends RemoteMethodFields {
  id: string;
  method_id: string;
  credential_set: boolean;
  version: number;
  tested_version?: number;
  tested_at?: string;
  test_result?: { status?: number; ms?: number; error?: string; series?: number; horizon?: number; version?: number };
  status: "active" | "retired";
  updated_at: string;
}

export interface RemoteMethodCall {
  job_id?: string;
  version: number;
  at: string;
  status: number;
  ms: number;
  bytes_out: number;
  bytes_in: number;
  series: number;
  error?: string;
}

/** A number, or a metric: its value at the decision's cell (a limit's bound: its total over the group). */
export type OptimisationValue = { value: number } | { metric_id: string };

/** An optimisation's definition (stage 5a), as an Optimisation widget holds it (D23): its grid is the widget's. */
export interface OptimisationDefinition {
  grid_id?: string;
  time_dimension_id?: string;
  filters?: Record<string, string[]>;
  decision: { metric_id: string; integer?: boolean; lower: OptimisationValue; upper?: OptimisationValue };
  objective: { sense: "maximise" | "minimise"; coefficient?: OptimisationValue };
  limits?: { label: string; group_by?: string[]; coefficient?: OptimisationValue; op: "<=" | ">=" | "="; bound: OptimisationValue }[];
  /** A solver of the engine's library (ForecastLibrary.optimisation). */
  solver: string;
  time_limit_seconds: number;
  blank?: "refuse" | "zero";
}

export type OptimisationStatus = "optimal" | "feasible" | "infeasible" | "unbounded" | "infeasible_or_unbounded" | "no_solution_in_time";

/** A run's result (forecasting/mvx_forecasting/optimise.py). */
export interface OptimisationResult {
  kind: "optimise";
  status: OptimisationStatus;
  status_text: string;
  proven_optimal: boolean;
  solver: { id: string; version: string; time_limit_seconds: number; best_bound: number | null; gap: number | null };
  objective: { sense: string; value: number | null; before: number | null };
  decisions: { metric_id: string; cells: { key: Record<string, string>; period: string; before: number | null; after: number | null; lower: number; upper: number | null }[] };
  limits: { label: string; op: string; groups: { group: Record<string, string>; bound: number; before: number | null; after: number | null; slack: number | null; binding: boolean; cannot_be_met: boolean; reachable: { lowest: number; highest: number } }[] }[];
  time: { dimension_id: string; periods: string[] };
  notes: string[];
  provenance: { runtime_ms?: Record<string, number>; engine_version?: string; read_etag?: string };
}

/** A save's preview or answer. */
export interface OptimisationSaveAnswer {
  cells: number;
  refused?: { index: number; error: string; code?: string }[];
  can_save?: boolean;
  status: OptimisationStatus;
  data_changed: boolean;
  data_changed_warning: string;
}

/** A Forecasting Engine job (service.job). */
export interface ServiceJob {
  id: string;
  service: string;
  kind: string;
  model_id: string;
  revision_id?: string;
  /** The revision it read from, and saves into. */
  revision_name?: string;
  trigger_type: string;
  input: Record<string, unknown>;
  status: "queued" | "running" | "succeeded" | "failed" | "cancelled";
  cancel_requested: boolean;
  attempt_count: number;
  progress?: { stage?: string; method?: string; done?: number; of?: number; series?: number };
  result?: ForecastResult;
  error_code?: string;
  error?: string;
  created_at: string;
  started_at?: string;
  finished_at?: string;
  /** When its worker last read the model's values: its result learnt from the data as of then. */
  data_read_at?: string;
  source_widget_id?: string;
  /** The methods it needs: only an engine holding them all runs it. */
  requires?: string[];
  applications?: ({ at: string; by: string; destination: string; method: string; cells: number; data_cutoff: string; automation?: boolean; rule?: string; workflow_step?: string } & Partial<ForecastRunRecord>)[];
  /** A job automation started: what follows its end, and what came of it. */
  follow_up?: { caller: string; rule_name?: string; step_name?: string; run_as_reason?: "started" | "saved"; save?: { destination: { label: string } } };
  follow_up_state?: "" | "pending" | "running" | "done" | "failed";
  follow_up_note?: string;
  service_status?: ServiceStatusInfo;
}

/** A value dragged on the chart: a series' key, a period, the value saved in its place. */
export interface ForecastAdjustment { key: Record<string, string>; period: string; value: number }

export interface ForecastPreview {
  destination: { label: string; metric_id: string; metric_label: string; fixed_members?: Record<string, string> };
  method: string;
  cells: number;
  accuracy_values?: number;
  adjusted_by_hand?: number;
  rows: { members: Record<string, string>; value: number; current?: number }[];
  shown: number;
  skipped_series: number;
  dimensions: { id: string; name: string }[];
  labels: Record<string, Record<string, string>>;
  total: number;
  current_total: number;
  refused: { index: number; error: string; code?: string }[];
  can_save: boolean;
  data_cutoff: string;
  run: ForecastRunRecord;
  /** Whether the data the forecast learnt from changed since the engine read it (checked again by values): a warning, never a refusal. */
  data_changed: boolean;
  data_changed_warning: string;
}

/** When a forecast run was queued, started, read its data and finished, and its revision: kept with each of its saves. */
export interface ForecastRunRecord {
  run_queued_at: string;
  run_started_at: string;
  data_read_at: string;
  run_finished_at: string;
  revision_id: string;
  revision: string;
  /** Kept with a save: whether that data had changed by then ("unknown": it could not be checked). */
  data_changed_since_read?: "yes" | "no" | "unknown";
}

export interface ForecastPreset { id: string; name: string; settings: ForecastRunRequest; updated_at: string }

/** GET /api/forecasting/library: the engine's methods with the model's settings. */
export interface ForecastLibrary {
  service_status: ServiceStatusInfo;
  engine?: { version: string; python?: string; packages?: Record<string, string> };
  engine_versions?: number;
  methods: ForecastLibraryEntry[];
  reconciliation: ForecastLibraryEntry[];
  /** The optimisation solvers (stage 5a), as the engine's library lists them. */
  optimisation?: ForecastLibraryEntry[];
  /** The accuracy figures its backtest scores, by id, with their names. */
  accuracy?: { id: string; name: string; description?: string }[];
  /** The latest changes of the model's settings, newest first. */
  changes?: ForecastMethodChange[];
}

export interface ForecastLibraryEntry {
  id: string;
  name: string;
  category: string;
  description?: string;
  version: string;
  package?: string;
  package_version?: string;
  licence?: string;
  source?: string;
  runtime?: string;
  owner?: string;
  default_candidate?: boolean;
  capabilities?: { intervals?: string; covariates?: boolean; global?: boolean; intermittent?: boolean; min_history?: string; interval_levels?: number[] };
  /** A solver's abilities, in words. */
  abilities?: string;
  /** A solver's needs, as the library says them. */
  needs_upper_bound?: boolean;
  whole_numbers_only?: boolean;
  /** "pretrained": only the forecasting-pretrained engine runs it; "remote": called through the gateway. */
  requires_engine?: string;
  /** A remote method's: who processes the data, and what they keep. */
  provider?: string;
  retention?: string;
  data_leaves?: boolean;
  /** False for a custom algorithm run in the AI provider's sandbox (D19). */
  reproducible?: boolean;
  resources?: { cost?: string };
  setting: { method_id: string; enabled: boolean; pinned_version?: string; updated_at?: string };
  usable: boolean;
}

export interface TimeWindow {
  dimension_id: string;
  from_metric_id: string;
  periods: number;
  before?: number;
}


// ── REST API connector (developer console → Integrations → REST API) ──────────
// Discriminated, typed DTOs mirroring internal/integration's Config document.

export type ApiDirection = "pull" | "push";
export type ApiTargetType = "grid" | "form" | "dimension";
export type ApiBodyMode = "none" | "json" | "form" | "raw";
export type ApiPaginationMode = "none" | "page_number" | "offset_limit" | "cursor" | "link_header";
export type ApiAuthType = "none" | "api_key" | "bearer" | "basic" | "oauth2_client_credentials" | "oauth2_authorization_code" | "ssh_key";
export type ApiImportMode = "incremental" | "replace" | "full_reload";

export interface ApiKV { key: string; value: string; enabled: boolean }
export interface ApiTransform { kind: string; value?: string; lookup?: Record<string, string> }
export interface ApiFieldMap { source: string; target: string; target_kind?: string; transforms?: ApiTransform[] }

/** A spreadsheet file read from an SFTP server (port 22), left in place. */
export interface ApiSFTPSource {
  host: string;
  /** The trusted server key in authorized_keys form; empty until trusted. */
  host_key?: string;
  select: "fixed" | "newest";
  path?: string;
  folder?: string;
  pattern?: string;
  sheet?: string;
  reshape?: FileReshape;
}

/** A grid of another model of the same tenant, read in that model's active
 *  revision as the developer who runs the link. Named, not referenced by id:
 *  a grid's id changes with every revision. */
export interface ApiModelSource {
  model_id: string;
  grid: string;
  /** Metric names; empty = every metric of the grid. */
  metrics?: string[];
  /** Dimension name -> member codes; a parent stands for its leaves. */
  filters?: Record<string, string[]>;
  member_display?: "code" | "label";
}

export interface ApiIntegrationConfig {
  kind: "rest_api/v1";
  /** Empty = HTTPS API; "sftp" reads a file instead (pull only); "model"
   *  reads a grid of another model of this tenant (pull only). */
  protocol?: "" | "sftp" | "model";
  sftp?: ApiSFTPSource;
  model?: ApiModelSource;
  direction: ApiDirection;
  target_type: ApiTargetType;
  target_id: string;
  import_mode?: ApiImportMode;
  // A pull into a table: the field whose values each run replaces (the
  // table's records holding one the run's rows hold are deleted first).
  replace_by?: string;
  request: {
    method: string; url: string;
    query?: ApiKV[]; headers?: ApiKV[];
    body_mode: ApiBodyMode; body_json?: string; body_form?: ApiKV[]; body_raw?: string; content_type?: string;
    timeout_seconds?: number; max_retries?: number; retry_backoff_ms?: number;
    rate_limit_rps?: number; idempotency_key_header?: string;
  };
  auth: { type: ApiAuthType; header_name?: string; query_param?: string };
  response?: { format: "json" | "csv"; records_path?: string };
  pagination?: { mode: ApiPaginationMode; start_page?: number; page_size?: number; cursor_path?: string; max_pages?: number };
  mapping: {
    fields: ApiFieldMap[]; shape?: "wide" | "long";
    metric_name_source?: string; value_source?: string;
    batch?: boolean; batch_property?: string; batch_size?: number;
  };
  limits?: { max_records?: number; max_requests?: number; failure_threshold?: number };
}

export interface ApiSchedule {
  integration_id?: string;
  kind: "manual" | "interval" | "cron";
  interval_seconds?: number; cron_expr?: string; timezone?: string;
  enabled: boolean; overlap_policy?: string; misfire_policy?: string;
  next_fire_at?: string | null; last_fire_at?: string | null;
}

export interface ApiIntegrationDetail {
  id: string; model_id: string; revision_id?: string;
  name: string; description: string; status: "draft" | "active";
  tags: string[]; direction: ApiDirection; enabled: boolean;
  connection_id?: string; config?: ApiIntegrationConfig;
  config_version: number; last_tested_at?: string | null;
  created_at: string; tested: boolean; schedule?: ApiSchedule;
  /** A model link's source side: the model it reads and that side's switch. */
  link_id?: string; source_model_id?: string; source_enabled?: boolean;
  source_switched_by?: string; source_switched_at?: string | null;
}

/** One end of a model link. */
export interface ModelLinkEnd {
  application_id: string; application_name: string;
  model_id: string; model_name: string;
  revision?: string; active_revision?: boolean; grid?: string;
}

/** One revision copy of a model link, with both sides' switches. */
export interface ModelLink {
  id: string; link_id: string; name: string; status: "draft" | "active";
  enabled: boolean; source_enabled: boolean;
  source_switched_by?: string; source_switched_at?: string | null;
  schedule: string;
  /** The developer of both models every run reads the source as. */
  owner?: string;
  target: ModelLinkEnd; source: ModelLinkEnd;
  last_run?: { status: string; finished_at?: string | null; error_code?: string; message?: string; records_written: number };
}

/** A model a link may read, with its active revision's grids. */
export interface ModelLinkSource {
  application_id: string; application_name: string;
  model_id: string; model_name: string; revision: string;
  grids: {
    name: string;
    metrics: { name: string; label?: string }[];
    dimensions: { name: string; members?: { code: string; label: string; parent_code?: string }[] }[];
  }[];
}

export interface IntegrationConnection {
  id: string; application_id: string; name: string; auth_type: ApiAuthType;
  meta: Record<string, unknown>; has_secret: boolean; created_at: string; updated_at: string;
}

export interface ApiRun {
  id: string; integration_id: string;
  status: "queued" | "running" | "success" | "partial" | "failed" | "cancelled";
  trigger_type: string; dry_run: boolean; run_by?: string;
  created_at: string; started_at?: string; finished_at?: string;
  http_status?: number; duration_ms: number; pages: number; requests: number; retries: number;
  records_read: number; records_written: number; records_skipped: number;
  error_code?: string; message?: string; meta?: Record<string, string>;
}

export interface DashboardWidget {
  id: string;
  widget_type: string;
  ref_id: string | null;
  content: string | null;
  title: string | null;
  show_title: boolean;
  widget_props: WidgetProps | null;
  sort_order: number;
  col_start: number;
  col_span: number;
  pos_x: number;
  pos_y: number;
  size_w: number;
  size_h: number;
  /** A chart widget's grid's dimensions (business dashboard answer): the page's selector values it sends are those
      on these, known without reading the grid's description first. */
  grid_dimension_ids?: string[];
}

export interface DashboardFolder {
  id: string;
  name: string;
  parent_id: string | null;
}

// One selector of a dashboard's selector bar: drawn once at the top of the
// dashboard; every widget following the shared selection follows it.
export interface SelectorBarEntry {
  dimension_id: string;
  /** Member code the selector opens on; empty = the dimension's first member. */
  default?: string;
  /** Member codes the selector offers, in this order; none = every member. */
  members?: string[];
  /** The default follows this metric: the last member offered (its leaves when
      every member is) where it holds a value other than 0 — served as `default` —
      moved `default_offset` members on (1: the first open month). */
  default_metric_id?: string;
  default_offset?: number;
  /** The member a person picks opens the next dashboard whose selector on the
      same dimension keeps its choice too, for the browser session. */
  keep_choice?: boolean;
}

export interface DashboardDef {
  id: string;
  name: string;
  tags: string[];
  folder_id: string | null;
  selector_bar?: SelectorBarEntry[];
  widgets: DashboardWidget[];
}

export interface AdminRevision {
  id: string;
  name: string;
  created_at: string;
}

export interface DevRevision {
  id: string;
  name: string;
  description: string;
  created_at: string;
  is_active: boolean;
}

export interface AdminModel {
  id: string;
  name: string;
  /** What the model is for, as its creator wrote it; empty when none. */
  description?: string;
  storage_type: string;
  active_revision: string | null;
  // The app's business-default model — what business consoles resolve.
  is_default?: boolean;
  revisions: AdminRevision[];
  /** How the model's dates read (DD/MM/YYYY, …); "" for each reader's browser format. */
  date_format?: string;
  /** How its percentages hold values: "units" (25 is 25%) or "fractions" (0.25 is 25%; migration 208). */
  percent_mode?: "units" | "fractions";
  /** Its share of the tenant's storage as last measured; absent on an edition without a storage limit. */
  storage_bytes?: number;
}

// A switchable dev-mode persona: every user in the database. `key` is the
// value to send as X-Dev-User (legacy short key or keycloak_sub).
export interface DevPersona {
  key: string;
  label: string;
  email: string;
  roles: string[];
  tenant: string;
}

// Self-contained model-at-a-revision package produced by exportModel and
// accepted by importModel. Entity payloads are opaque to the frontend.
export interface ModelExportPackage {
  format: string;
  version: number;
  model_name: string;
  revision_name: string;
  include_data?: boolean;
  [key: string]: unknown;
}

export interface AdminApp {
  id: string;
  name: string;
  /** What the application is for, as its creator wrote it; empty when none. */
  description?: string;
  mode: string;
  status: string;
  models: AdminModel[];
  /** Whether the person builds here: false for an application of a tenant it administers but is no developer of. */
  can_build?: boolean;
  can_admin?: boolean;
}

export interface AdminTenant {
  id: string;
  name: string;
  plan: string;
  created_at: string;
  /** The tenant holds the Getting started application; without it, its administrator can add it (O141). */
  getting_started?: boolean;
  applications: AdminApp[];
  /** The plan as it applies right now: read-only and why. */
  plan_state?: PlanState;
  /** Has a database of its own: the platform console addresses it by id to act on its people. */
  dedicated?: boolean;
  /** Why a dedicated tenant's database could not be read (provisioning, failed, disabled); absent when it was. */
  status?: string;
  error?: string;
}

export interface UserAssignment {
  role: string;
  workspace_id: string;   // empty string = platform-level (no workspace)
  workspace_name: string;
  customer_name: string;
}

/**
 * What the signed-in administrator may do to an account as a whole, computed
 * by the server with the same function its mutations check. A tenant admin
 * changes only accounts of its own tenant; for anyone else's it may only
 * remove what the account holds in its tenant (remove_from_tenant).
 */
export interface AdminUserPermissions {
  rename: boolean;
  delete: boolean;
  disable: boolean;
  reinvite: boolean;
  remove_from_tenant: boolean;
  /** In reinvite's place on a deployment that gives new accounts a
   *  temporary password instead of an invitation e-mail. */
  temporary_password?: boolean;
  /** Remove the account's authenticator apps and passkeys (a lost phone). */
  reset_two_step?: boolean;
}

export interface AdminUser {
  id: string;
  email: string;
  display_name: string;
  created_at: string;
  /** Set when the account has been deactivated (SCIM); such a user cannot sign in. */
  disabled_at?: string | null;
  assignments: UserAssignment[];
  app_ids: string[];
  model_ids: string[];
  /**
   * Absent from a server older than these fields: the console then offers no
   * account-level action, rather than ones every request might refuse.
   */
  permissions?: AdminUserPermissions;
  /** Whose account this is, seen from the signed-in administrator's tenant. */
  home_tenant?: "own" | "other" | "none";
  /** Roles this caller may give the account without a workspace (the server's grantable_roles). */
  grantable_roles?: string[];
  /** A platform admin's or platform-wide builder's account: only a platform admin changes its roles. */
  platform_account?: boolean;
  /**
   * The database the row lives in, as the console addresses it (X-Tenant-Id):
   * a dedicated tenant's id, CONTROL_PLANE, or "" with a single database. The
   * same person has a row, and an id, in each database that holds them.
   */
  tenant_id?: string;
  tenant_name?: string;
}

/** A grant a removal took away with it (see AccessRemovalResult). */
export interface RevokedGrant {
  user_id: string;
  email: string;
  role: string;
}

/**
 * What removing access answers — revoking an application or model grant, or
 * deleting the application or model. When that took the last grant narrowing
 * a developer with no tenant, the server revokes that developer grant in the
 * same step, so the account never becomes a builder of every tenant, and
 * lists it in revoked; message, when sent, says it in words.
 */
export interface AccessRemovalResult {
  status: string;
  message?: string;
  revoked?: RevokedGrant[];
}

export interface AdminWorkspace {
  id: string;
  name: string;
  customer_name: string;
  customer_id: string;
  grantable_roles?: string[];
  manage_access?: boolean;
  /** The database the workspace lives in, as AdminUser.tenant_id: a role in it is granted there. */
  tenant_id?: string;
}

export interface AdminAuditEvent {
  id: string;
  category: string;
  event_type: string;
  actor_name: string;
  actor_role: string;
  application_id: string;
  application_name: string;
  resource_type: string;
  resource_id: string;
  revision_id: string;
  revision_name: string;
  metadata: Record<string, unknown>;
  occurred_at: string;
  /** The database the event was recorded in, as AdminUser.tenant_id. */
  tenant_id?: string;
  tenant_name?: string;
}

export interface Notification {
  id: string;
  template_id: string;
  status: string;
  template_vars: Record<string, string> | null;
  created_at: string;
  delivered_at?: string;
  resource_type?: string;
  resource_id?: string;
}

/** A field of a table of records. */
export interface FormField {
  name: string;
  label: string;
  /** autocode: a code the server gives each new record; status: the records'
      status (draft, submitted, approved, rejected), set by a workflow. */
  type: "text" | "longtext" | "url" | "number" | "select" | "date" | "boolean" | "dimension" | "metric" | "autocode" | "status" | "person";
  required: boolean;
  options?: string[];
  // dimension type
  dimension_id?: string;
  allowed_members?: string[];
  /** A dimension field holding several members (a deal's contacts): its value is a list of codes. */
  multiple?: boolean;
  // metric type
  metric_id?: string;
  value_field?: string;
  // autocode type: the code is the prefix and the next number, padded to
  // code_digits (0 = 4).
  code_prefix?: string;
  code_digits?: number;
  /** A new record's value when it is given none; a date's may be "today". */
  default?: string | number | boolean;
  /** Another field this one is filled in together with: either asks for both. */
  required_with?: string;
  /** Kept and saved, not shown in forms, lists and boards. */
  hidden?: boolean;
  /** Cannot be removed from the table while marked core. */
  core?: boolean;
  /** A text field holding the record's code, typed by the person (a ledger's account number): required, unique, unchanged once saved. */
  code?: boolean;
  /** Each change is kept and shown with the record. */
  history?: boolean;
  /** A dimension field naming a member a table keeps: what deleting that record does to this one. */
  on_delete?: "block" | "cascade" | "clear";
  /** A number shown as money. */
  format?: "money";
  /** A number field's accepted values: none below min, none above max, whole numbers only. */
  min?: number;
  max?: number;
  whole?: boolean;
  /** A date shown as overdue once past — unless done_field holds one of done_values. */
  deadline?: boolean;
  done_field?: string;
  done_values?: string[];
  /** A select or dimension field's moves once set: from any of from to any of to, by the holders of roles (none: anyone who may change the record). */
  transitions?: FieldTransition[];
  /** Values of this field in which the record is read-only: only this field moves. */
  locks_in?: string[];
  /** Required while the record meets the condition (a resolution once Resolved). */
  required_when?: FieldCondition;
  /** A date the server sets to the day the record comes to meet the condition. */
  stamp_when?: FieldCondition;
  /** A boolean in a table keeping a dimension: unticked, the record's member is inactive (not offered for new choices). */
  active_flag?: boolean;
  /** A person field: the roles whose holders it may name (none: anyone who uses the application). */
  roles?: string[];
  /** A person field: tell the person a save names, in their notifications; a dimension field: the person the chosen record names in its person field. */
  notify?: boolean;
}

/** GET /api/forms/{id}/choices. */
export interface RecordChoices {
  people: Record<string, { id: string; name: string }[]>;
  named: Record<string, string>;
  inactive: Record<string, string[]>;
}

/** A move a field's value may make. */
export interface FieldTransition {
  from: string[];
  to: string[];
  roles?: string[];
}

/** A condition on another field of the record: it holds one of is, or none of is_not. */
export interface FieldCondition {
  field: string;
  is?: string[];
  is_not?: string[];
}

/** Who may change and delete a table's records. */
export type EditAccess = "creator" | "everyone";

/** A table of records (the API still says "form"). */
export interface FormDef {
  id: string;
  model_id: string;
  name: string;
  label: string;
  fields: FormField[];
  /** Each person who does not administer the application sees only the records they created. */
  own_records_only?: boolean;
  /** The dimension whose members this table's records are (its auto-code their codes), and the field labelling them. */
  keeps_dimension_id?: string;
  member_label_field?: string;
  /** The label of a total member (code ALL) the records' members sit under. */
  member_root_label?: string;
  /** Members named code first ("IC03 · Intragroup loan principal"). */
  member_label_with_code?: boolean;
  /** Who may change and delete its records: their creator and administrators (default), or everyone who sees them. */
  edit_access?: EditAccess;
  /** Who may add records, by role name; none: anyone who opens the application. */
  create_roles?: string[];
  /** "admins": only administrators, and editors holding one of delete_roles, delete records; absent: whoever may change a record. */
  delete_access?: "" | "admins";
  delete_roles?: string[];
  /** "open": everyone who opens the table sees every record, and a save is checked against the saver's access; "" (default): members' access rules narrow the records. */
  record_scope?: "" | "open";
  /** What a file row naming the auto code does: "refuse" or "update"; "" — a table made before the choice — ignores it and adds a record. */
  existing_codes?: "" | "refuse" | "update";
  created_at: string;
  /** Served by GET /api/forms; absent from an older server, which the UI then treats as no permission. */
  permissions?: FormPermissions;
  /** Each field a live mapping takes a member from, with the statuses in
      which a record posts ("" for a record without a status). */
  posting_fields?: Record<string, string[]>;
  /** The table has a live mapping posting its records into a grid. */
  posts?: boolean;
  /** A person field: to holders of editor_roles, members whose record names someone else are read-only (migration 200). */
  editor_field?: string;
  editor_roles?: string[];
}

/** The table's status field, when it has one. */
export function statusFieldOf(form: FormDef | null | undefined): FormField | undefined {
  return form?.fields.find(f => f.type === "status");
}

// What the caller may do with a form's records as a whole, computed
// server-side from the same scope that authorises POST /api/forms/{id}/sync
// and POST /api/forms/{id}/records.
export interface FormPermissions {
  /** May re-post every record of the form into its metrics ("Sync to grid"). */
  sync: boolean;
  /** May create records (absent from an older server: then create_statuses decides). */
  create?: boolean;
  /** In a table with a status field, the statuses a new record may take, in lifecycle order; empty otherwise. */
  create_statuses: string[];
}

// What the caller may do with one form record, computed server-side by the
// same function that authorises PUT/DELETE /api/records/{id}: the person who
// created it (while undecided) or an administrator of its application.
export interface FormRecordPermissions {
  edit: boolean;
  delete: boolean;
  /** Statuses the caller may move the record to; empty when none. */
  set_status: string[];
  /** For each field with transitions holding a value, the values the caller may move it to. */
  moves?: Record<string, string[]>;
  /** The field whose value makes the record read-only: only it may change. */
  locked_by?: string;
}

export interface FormRecord {
  id: string;
  form_id: string;
  data: Record<string, unknown>;
  /** "" for a record without a status (its table has no status field). */
  status: string;
  /** The creating user's id; null for records that predate it being kept. */
  created_by: string | null;
  created_at: string;
  updated_at: string;
  /** Absent from an older server: the UI then offers no edit or delete. */
  permissions?: FormRecordPermissions;
}

/** A board widget's layout: columns are the members of a dimension field (any
    dimension) or the choices of a select field; moving a card sets that field. */
/** A Gantt widget's settings (widget_props.gantt): a table's records as bars on a timeline. */
export interface GanttSettings {
  /** The date field a bar starts on. */
  start_field: string;
  /** The date field it ends on; empty (or the same day): a milestone. */
  end_field?: string;
  /** Names each row (the table's member label, else its first text field, when absent). */
  label_field?: string;
  /** Date fields of the baseline, drawn under the bar. */
  baseline_start_field?: string;
  baseline_end_field?: string;
  /** Rows grouped under this field's values (a project, a work package). */
  group_field?: string;
  /** Bars coloured by this field's value (a status, a priority). */
  color_field?: string;
  /** A number field, 0–100: the part of the bar done. */
  progress_field?: string;
  /** A field naming the record (by code) this one follows: drawn as an arrow, red when it starts before that one ends. */
  predecessor_field?: string;
  /** People move a bar, or stretch either end, to change the start and end dates of records they may edit. Off when absent. */
  drag_dates?: boolean;
}

export interface BoardSettings {
  column_field: string;
  /** Titles each card (the table's first text field when absent). */
  title_field?: string;
  card_fields?: string[];
  /** A number field totalled per column. */
  sum_field?: string;
  /** The column dimension's member property holding each column's CSS colour. */
  color_property?: string;
  /** Leave out the columns no card is in. */
  hide_empty?: boolean;
  /** Each card's background (a CSS colour); the card's text is made readable on it. */
  card_color?: string;
  /** Each column's background (a CSS colour). */
  column_background?: string;
  /** Every column's width in pixels (160–640); unset, the columns share the widget's width. */
  column_width?: number;
}

/** One column of a board, for the viewer. */
export interface BoardColumn {
  key: string;
  label: string;
  color?: string;
  /** Its cards are the viewer's to see; nothing moves into it. */
  read_only?: boolean;
}

/** A table's settings beyond its fields; each omitted keeps what the table has. */
export interface TableSettings {
  /** The dimension whose members the records are ("" to stop keeping one). */
  keeps_dimension_id?: string;
  member_label_field?: string;
  member_root_label?: string;
  /** Members named code first ("IC03 · Intragroup loan principal"). */
  member_label_with_code?: boolean;
  edit_access?: EditAccess;
  /** The roles whose people may add records; [] for anyone who opens the application. */
  create_roles?: string[];
  /** "admins": only administrators (and editors holding delete_roles) delete records; "": whoever may change one. */
  delete_access?: "" | "admins";
  delete_roles?: string[];
  record_scope?: "" | "open";
  existing_codes?: "refuse" | "update";
  /** A person field: to holders of editor_roles, the members whose record names someone else are read-only ("" stops it). */
  editor_field?: string;
  editor_roles?: string[];
}

/** How many records of a table a delete touches through one of its fields. */
export interface RecordDeleteRef {
  table_id: string;
  table_label: string;
  field: string;
  field_label: string;
  count: number;
}

/** What deleting a record would do. */
export interface RecordDeletePlan {
  can_delete: boolean;
  /** Why it cannot be deleted, when it cannot. */
  refusal?: string;
  blocked: RecordDeleteRef[];
  cascade: RecordDeleteRef[];
  clear: RecordDeleteRef[];
}

/** One table's records naming a record (an account's deals). */
export interface RelatedRecords {
  table: { id: string; name: string; label: string };
  field: string;
  field_label: string;
  columns: RecordColumn[];
  records: FormRecord[];
  total: number;
  can_create: boolean;
}

/** One value a history field of a record took. */
export interface RecordHistoryEntry {
  field: string;
  field_label: string;
  /** null for empty; {hidden: true} for a member hidden from the viewer. */
  old: unknown;
  new: unknown;
  changed_by: string | null;
  changed_by_name: string;
  changed_at: string;
}

/** Every record status, in the order a record moves through them. */
export const RECORD_STATUSES = ["draft", "submitted", "approved", "rejected"] as const;

/** A filter of the records query. */
export interface RecordFilter {
  /** A field name, or status, created_at, updated_at, created_by ("me" is the caller). */
  field: string;
  op?: "eq" | "ne" | "in" | "not_in" | "gt" | "gte" | "lt" | "lte" | "between" | "contains" | "starts_with" | "empty" | "not_empty"
    | RelativeDateOp;
  value?: unknown;
  values?: unknown[];
}

/** Date filters counted from the asker's day; next_days and last_days take a number of days. */
export type RelativeDateOp = "before_today" | "on_or_before_today" | "today" | "on_or_after_today" | "after_today" | "next_days" | "last_days";

/** Today in the viewer's own time zone (YYYY-MM-DD): what relative date filters count from. */
export function localToday(): string {
  const d = new Date();
  return `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, "0")}-${String(d.getDate()).padStart(2, "0")}`;
}

/** The records query: a page of records, or with group_by/aggregates totals over them. */
export interface RecordsQuery {
  filters?: RecordFilter[];
  search?: string;
  sort?: { field: string; desc?: boolean }[];
  group_by?: { field: string; period?: "day" | "week" | "month" | "quarter" | "year" }[];
  aggregates?: { op: "count" | "count_distinct" | "sum" | "avg" | "min" | "max"; field?: string }[];
  limit?: number;
  offset?: number;
  /** The day relative date filters count from (the server's UTC day when omitted). */
  today?: string;
}

/** A column a records query names: a field, or one every record has. */
export interface RecordColumn {
  key: string;
  label: string;
  kind: "text" | "number" | "date" | "boolean" | "datetime" | "status" | "user";
  type?: string;
  dimension_id?: string;
}

export interface RecordsQueryResult {
  kind: "records" | "totals";
  table: { id: string; name: string; label: string };
  columns: RecordColumn[];
  records?: FormRecord[];
  total?: number;
  rows?: Record<string, unknown>[];
  total_groups?: number;
  statuses?: string[];
}

/**
 * The statuses to offer for a record: the current one plus the ones the
 * server says the caller may move it to (which never include the current
 * one), in lifecycle order whatever the record's status; a status this list
 * does not know goes last. Empty when the caller may set none — the status
 * control is then not shown at all. `changeable` is false when the only
 * option is the current status.
 */
export function recordStatusOptions(rec: FormRecord): { options: string[]; changeable: boolean } {
  const allowed = rec.permissions?.set_status ?? [];
  if (allowed.length === 0) return { options: [], changeable: false };
  const known: readonly string[] = RECORD_STATUSES;
  const wanted = new Set([rec.status, ...allowed]);
  const options = [...known.filter(s => wanted.has(s)), ...[...wanted].filter(s => !known.includes(s))];
  return { options, changeable: options.some(s => s !== rec.status) };
}

/**
 * A change to one record. A part left out is kept as the server has it: a
 * status change alone does not resend the fields (and so cannot undo someone
 * else's edit), and a change of fields alone does not resend the status.
 */
export interface FormRecordChange {
  status?: string;
  data?: Record<string, unknown>;
}

export interface InfraNode {
  node: string;
  disk_total_gb: number;
  disk_used_gb: number;
  disk_pct: number;
  mem_total_mb: number;
  mem_available_mb: number;
  load1: number;
  collected_at: string;
  stale: boolean;
}

export interface IntegrationRun {
  id: string;
  status: string;
  rows_imported: number;
  error_rows: number;
  message: string;
  created_at: string;
  run_by: string;
}

/** A loader or export saved for every model of the tenant; its target found by name where it is made. */
export interface IntegrationTemplate {
  id: string;
  name: string;
  type: string;
  target_type: string;
  target_name: string;
  config: Record<string, unknown>;
  created_at: string;
}

export interface IntegrationDef {
  /** On the business list: whether the caller could load anything with it (an export always may). */
  may_run?: boolean;
  id: string;
  name: string;
  type: string;
  target_type: string;
  target_id: string;
  // "draft" = saved work-in-progress from the Import Wizard, not runnable;
  // "active" = complete. Tags are free-form labels for organizing the list.
  status?: string;
  tags?: string[];
  config: {
    column_map?: Record<string, string>;
    // How each file is reshaped before the column map (set up by the AI
    // Developer; the wizard shows and keeps it but has no editor for it).
    reshape?: FileReshape;
    // google_sheets integrations only: the link-shared sheet re-fetched on
    // every run, and the commit mode (server defaults to "replace" so that
    // re-syncing converges instead of double-counting).
    sheet_url?: string;
    import_mode?: ImportModeParam;
    // csv_import from a workbook: the sheet a run reads when its workbook
    // names none (a dashboard's Integration button, Run with a file).
    sheet?: string;
    // A table's loader: the field whose values each file replaces — the
    // table's records holding one the file holds are deleted as its records
    // are added (a month's file loaded again replaces that month). Several
    // fields — a list, or a comma-joined string — replace that combination.
    replace_by?: string | string[];
    /** A table loader: the field each row's record is found by; a row updates that record (O044). */
    match_by?: string;
    // Values a run asks for at each upload, stamped as fixed-value columns.
    parameters?: { column: string; label?: string; type?: "date" | "text"; required?: boolean }[];
  } & Partial<ExportSpec>;
}

/** internal/importpkg.Reshape: a sheet laid out for people, made importable. */
export interface FileReshape {
  delimiter?: string;
  header_row?: number;
  fill_down?: string[];
  skip_rows?: { column?: string; equals?: string; contains?: string; blank?: boolean }[];
  unpivot?: { columns?: string[]; from?: string; to?: string; name_column: string; value_column: string };
  constants?: Record<string, string>;
  value_map?: Record<string, Record<string, string>>;
  number_columns?: string[];
  decimal_comma?: boolean;
  scale?: Record<string, number>;
}

/** isEmptyReshape reports whether a reshape changes nothing. */
export function isEmptyReshape(r: FileReshape): boolean {
  return !r.delimiter && !(r.header_row && r.header_row > 1) && !r.fill_down?.length && !r.skip_rows?.length && !r.unpivot &&
    !Object.keys(r.constants ?? {}).length && !Object.keys(r.value_map ?? {}).length && !r.number_columns?.length &&
    !r.decimal_comma && !Object.keys(r.scale ?? {}).length;
}

/** cleanReshape drops empty entries, so a saved reshape holds only what does something. */
export function cleanReshape(r: FileReshape): FileReshape {
  const out: FileReshape = {};
  if (r.delimiter && r.delimiter !== ",") out.delimiter = r.delimiter;
  if (r.header_row && r.header_row > 1) out.header_row = r.header_row;
  const fill = (r.fill_down ?? []).filter(Boolean);
  if (fill.length) out.fill_down = fill;
  const skip = (r.skip_rows ?? []).filter(f => f.blank ? !!f.column : !!(f.equals || f.contains));
  if (skip.length) out.skip_rows = skip;
  if (r.unpivot && r.unpivot.name_column && r.unpivot.value_column && (r.unpivot.columns?.length || (r.unpivot.from && r.unpivot.to))) out.unpivot = r.unpivot;
  const constants = Object.fromEntries(Object.entries(r.constants ?? {}).filter(([k]) => k.trim()));
  if (Object.keys(constants).length) out.constants = constants;
  const valueMap = Object.fromEntries(Object.entries(r.value_map ?? {})
    .map(([c, m]) => [c, Object.fromEntries(Object.entries(m).filter(([from]) => from.trim()))] as const)
    .filter(([c, m]) => c.trim() && Object.keys(m).length));
  if (Object.keys(valueMap).length) out.value_map = valueMap;
  const numbers = (r.number_columns ?? []).filter(Boolean);
  if (numbers.length) out.number_columns = numbers;
  if (r.decimal_comma) out.decimal_comma = true;
  const scale = Object.fromEntries(Object.entries(r.scale ?? {}).filter(([k, f]) => k.trim() && f && Number.isFinite(f)));
  if (Object.keys(scale).length) out.scale = scale;
  return out;
}

/** describeReshape says in a line what a saved reshape does to each file. */
export function describeReshape(r: FileReshape): string {
  const parts: string[] = [];
  if (r.delimiter && r.delimiter !== ",") parts.push(`fields separated by "${r.delimiter === "\t" || r.delimiter === "\\t" ? "tab" : r.delimiter}"`);
  if (r.header_row && r.header_row > 1) parts.push(`header on row ${r.header_row}`);
  if (r.fill_down?.length) parts.push(`fills down ${r.fill_down.join(", ")}`);
  if (r.skip_rows?.length) parts.push(`skips ${r.skip_rows.length} kind${r.skip_rows.length > 1 ? "s" : ""} of row`);
  if (r.unpivot) {
    const cols = r.unpivot.columns?.length ? r.unpivot.columns.join(", ") : `${r.unpivot.from}…${r.unpivot.to}`;
    parts.push(`turns ${cols} into rows (${r.unpivot.name_column}, ${r.unpivot.value_column})`);
  }
  if (r.constants && Object.keys(r.constants).length) parts.push(`adds ${Object.entries(r.constants).map(([k, v]) => `${k} = ${v}`).join(", ")}`);
  if (r.value_map && Object.keys(r.value_map).length) parts.push(`renames values in ${Object.keys(r.value_map).join(", ")}`);
  if (r.scale && Object.keys(r.scale).length) parts.push(Object.entries(r.scale).map(([k, f]) => `${k} ×${f}`).join(", "));
  if (r.decimal_comma) parts.push("decimal comma");
  return parts.join(" · ");
}

// ExportSpec is a "file_export" integration's config (internal/dataexport):
// one grid's leaf-level values written in a chosen format and layout.
// Everything is named by metric/dimension NAME and member CODE.
export interface ExportSpec {
  format?: "csv" | "xlsx" | "json";
  layout?: "wide" | "long" | "pivot";
  pivot_dimension?: string;
  metrics?: string[];
  dimensions?: string[];
  member_display?: "code" | "label" | "code_and_label";
  metric_display?: "name" | "label";
  filters?: Record<string, string[]>;
  column_names?: Record<string, string>;
  decimals?: number;
  delimiter?: "," | ";" | "tab" | "|";
  decimal_separator?: "." | ",";
  include_header?: boolean;
  include_empty_rows?: boolean;
  sheet_name?: string;
  file_name?: string;
  // Parent members too, with their totals; a filter's parent is then its
  // total, not its leaves.
  include_totals?: boolean;
  // A dashboard download narrows to the members its selector bar shows.
  follow_selector?: boolean;
  // Excel only: more grids of the revision, one sheet each (a pack).
  sheets?: ExportPackSheet[];
}

/** One more sheet of an Excel pack: a grid by name, with its own layout. */
export type ExportPackSheet = { grid: string } & Omit<ExportSpec, "sheets" | "format" | "follow_selector">;

export interface ExportPreview {
  header: string[];
  default_header: string[]; // before column_names renamed them — its keys
  rows: string[][];
  total_rows: number;
  warnings: string[];
  file_name: string;
  summary: string;
}

export interface FormMetricMapping {
  id: string;
  form_id: string;
  grid_id?: string;
  name: string;
  source_field: string;
  target_metric_id: string;
  aggregation: string;
  posting_statuses: string[];
  dimension_mappings: Record<string, string>;
  live_posting: boolean;
  // The conditions a record meets to post (migration 161); none: every record.
  row_filter?: RowCondition[];
}

// One condition of a posting's row filter: the field holds one of `is`, or
// none of `is_not` (text, ignoring case).
export interface RowCondition {
  field: string;
  is?: string[];
  is_not?: string[];
}

export interface FormRecordPosting {
  form_record_id: string;
  target_metric_id: string;
  revision_id: string;
  dim_members: Record<string, string>;
  posted_value: number | null;
  posted_at: string;
}

export interface AutomationRule {
  /** On the list: whether the caller may run it by hand (the start roles of the workflow it starts). */
  may_run?: boolean;
  id: string;
  application_id: string;
  name: string;
  description: string;
  trigger_type: string;
  workflow_name: string;
  workflow_def_id?: string;
  source_form_id?: string;
  source_grid_id?: string;
  /** integration_completed / integration_failed rules: one integration, or any when empty. */
  source_integration_id?: string;
  enabled: boolean;
  created_at: string;
  /** schedule rules: a 5-field cron expression, its IANA time zone and what a missed tick does. */
  cron_expr?: string;
  timezone?: string;
  misfire_policy?: "skip" | "fire_now";
  next_fire_at?: string;
  last_fire_at?: string;
  /** form_submit / form_approval rules: also for the records a file import creates. */
  fires_on_import?: boolean;
  /** record_updated: the record's fields whose change fires it (status included); empty, any change. */
  watch_fields?: string[];
  /** What it does when it fires: start its workflow, run its forecast or optimisation, or ask the AI Advisor to investigate. */
  action?: "workflow" | "forecast" | "optimise" | "advisor";
  /** An "optimise" rule's optimisation (owner, 2026-12-30). */
  optimisation?: OptimisationAutomationDefinition;
  /** An "advisor" rule's investigation (stage 8): whose people, the brief, research and notifications. */
  advisor?: AdvisorRuleSettings;
  /** A kpi_threshold's or workflow_event's settings (stage 8, G5). */
  trigger_config?: TriggerConfig;
  forecast?: ForecastDefinition;
  /** The developer who saved it last: a forecast no person started runs as them. */
  saved_by?: string;
}

// ── Workflow Definitions ──────────────────────────────────────────────────────

export type WorkflowStatus = "draft" | "published" | "archived" | "invalid";

export type StepType = "task" | "approval" | "notification" | "condition" | "join" | "forecast" | "optimise";

// A condition tests a context field ({left, operator, right}) or, with
// formula, the model: "ABS(company_var_pct) > variance_threshold" — metrics
// read at the workflow's members, context fields by name.
export interface StepCondition {
  left?: string;
  operator?: string;
  right?: string | number | boolean;
  formula?: string;
}

export interface StepNotification {
  recipient_type: "role" | "requester";
  recipient_role?: string;
  subject?: string;
  message?: string;
}

export interface WorkflowStepDef {
  id: string;
  name: string;
  type: StepType;
  instructions?: string;
  assignee_roles?: string[];
  /** The run's data naming the step's person, e.g. "project.country.manager" (internal/workflow/named_assignee.go). */
  assignee_field?: string;
  sla_hours?: number;
  required_comment?: boolean;
  completion_label?: string;
  condition?: StepCondition;
  routes?: Record<string, string>;
  notification?: StepNotification;
  /** "Run forecast": the forecast it runs; it goes on when done, or when failed. */
  forecast?: ForecastDefinition;
  /** "Run optimisation": the optimisation it runs, the same way. */
  optimisation?: OptimisationAutomationDefinition;
}

export interface ContextVariable {
  key: string;
  label: string;
  data_type: string;
  required: boolean;
  default_value?: string;
  // A formula worked out when a start brings no value — a schedule never
  // brings one: metric names of the revision, variables before this one,
  // TODAY(). The start dialog shows it filled in.
  default?: string;
  // How this variable's value is populated when the workflow starts.
  // "manual" (default) = caller/widget supplies it. "raci_responsible" =
  // server-resolved (and enforced) from the caller's security.raci_rule
  // "responsible" grant, overriding any client-supplied value — only
  // meaningful when data_type is "Dimension member".
  source_hint?: string;
  // Which dimension this variable refers to, when data_type is
  // "Dimension member" — lets the platform generically resolve/validate
  // the value against model.dimension_member and (for source_hint
  // "raci_responsible") derive it from RACI, and lets a running instance's
  // context be matched against a dimension_member's ancestor chain to
  // determine whether a write should be locked while the workflow runs.
  dimension_id?: string;
}

export interface WorkflowDefSummary {
  id: string;
  application_id: string;
  name: string;
  description: string;
  trigger_event: string;
  status: WorkflowStatus;
  step_count: number;
  created_at: string;
  updated_at: string;
  published_at?: string;
  archived_at?: string;
}

export type WorkflowSubjectType = "" | "grid" | "grid_metric" | "form_records" | "form_record";

export interface WorkflowDef {
  id: string;
  application_id: string;
  name: string;
  description: string;
  trigger_event: string;
  subject_type: WorkflowSubjectType;
  subject_config: Record<string, string>;
  status: WorkflowStatus;
  steps: WorkflowStepDef[];
  context_schema: ContextVariable[];
  /** One running instance per dimension-member scope (a second start with the
      same members is refused as a duplicate). Default true. */
  single_active_instance: boolean;
  /** A business admin who decides its approval may also start it (a planning
      round). Default false: approvers do not submit what they approve. */
  approver_may_start?: boolean;
  /** Who may start it by hand (Start button, inbox, automation button): role
      names as a step's assignee_roles; empty, anyone. */
  start_roles?: string[];
  /** Who may reopen an approved run (role names, as start_roles); empty,
      the application's business admins and developers. */
  reopen_roles?: string[];
  created_at: string;
  updated_at: string;
  published_at?: string;
  archived_at?: string;
}

export interface WorkflowDefUsage {
  rule_id: string;
  rule_name: string;
  trigger_type: string;
  enabled: boolean;
}

export interface WorkflowValidationResult {
  valid: boolean;
  errors: string[];
}

export interface TriggerPayloadField {
  key: string;
  type: string;
  required: boolean;
}

export interface TriggerEventCatalogItem {
  key: string;
  label: string;
  description: string;
  category: "manual" | "api" | "form" | "integration" | "planning";
  source_type: string;
  source_id?: string;
  source_name?: string;
  payload_schema: TriggerPayloadField[];
  enabled: boolean;
  created_from: string;
}

export interface Execution {
  id: string;
  rule_id: string;
  application_id: string;
  status: string;
  trigger_payload: Record<string, string>;
  instance_id?: string;
  /** A forecast rule's run: its forecast; the run ends when the forecast does. */
  service_job_id?: string;
  error?: string;
  started_at: string;
  completed_at?: string;
  /** Instance rows (GET /api/developer/workflows/{id}/instances) also carry
      the instance's resolved context and whether it was a developer test run. */
  context?: Record<string, string>;
  test_run?: boolean;
  reopenable?: boolean;
}

export interface ImportJob {
  id: string;
  model_id: string;
  revision_name?: string;
  // A refused import's first problem ("row 4, product: …").
  error?: string;
  status: number;
  total_rows: number;
  valid_rows: number;
  error_rows: number;
  // Go serialises protobuf Timestamp as {seconds, nanos} via encoding/json
  created_at: string | { seconds: number; nanos: number };
  // How the import came: "upload" (the Import Wizard), "csv_import" or
  // "google_sheets" (a saved integration), "rest_api", "ai_attachment", …
  source?: string;
  // What it wrote into, named as it was then. Someone else's import is
  // described to the model's builders only: the rest see counts and status.
  target_type?: "grid" | "dimension" | "table";
  target_name?: string;
  import_mode?: ImportModeParam;
  file_name?: string;
  by?: string;
  duration_ms?: number;
}

// What a file import says about itself for Recent Imports; it changes
// nothing about what is imported.
export interface ImportAbout {
  gridId?: string;
  fileName?: string;
}

export type ImportModeParam = "incremental" | "replace" | "full_reload";

// newImportKey names one import for its Idempotency-Key: a file sent again
// under it — Commit clicked again after a 502 or a closed connection — is
// answered from the first and not applied twice. crypto.randomUUID needs a
// secure context; a self-hosted server on plain http has getRandomValues.
export function newImportKey(): string {
  return Array.from(crypto.getRandomValues(new Uint8Array(16)), b => b.toString(16).padStart(2, "0")).join("");
}

export interface ImportUploadResult {
  job_id: string;
  status: string;
  // total_rows and valid_rows count values: a row of a wide file is one
  // value per metric. rows counts the file's rows.
  total_rows: number;
  valid_rows: number;
  error_rows: number;
  revision_id?: string;
  rows?: number;
  values?: number;
}

// A dry run's answer (dry_run: true): what the import would read, and every
// row it would refuse, by its line in the file sent. Nothing is imported.
export interface ImportCheck {
  dry_run: true;
  rows: number;
  // A table load replacing by a field: the earlier records it would replace.
  rows_replaced?: number;
  // A table whose records have a typed code: rows whose code a record holds
  // update it (rows_updated) or leave it as it is (rows_unchanged).
  rows_updated?: number;
  rows_unchanged?: number;
  values?: number;
  error_rows: number;
  errors: Array<{ row: number; column: string; message: string; code?: string; raw_value?: string }>;
}

// Body of the 422 atomic-rejection response from /api/import/upload — every
// row that failed validation; nothing was staged or committed.
export interface ImportRowError {
  row: number;
  column: string;
  code: string;
  message: string;
  raw_value?: string;
}

export interface FormImportRowError {
  row: number;
  column: string;
  message: string;
}

export interface BARole {
  id: string;
  name: string;
  /** The role's free-text description for the AI Advisor (ROL-01). */
  description?: string;
  member_count: number;
  dashboard_ids: string[];
  /** Whether the open model uses the role: its dashboards, access rules,
   *  workflows, records tables or dimensions, in any revision. */
  used_here: boolean;
  /** The other models that use it — roles belong to the workspace, so
   *  every model of its applications shares them. */
  other_models: BARoleModelUse[];
}

/** What a role's rename carried the new name into. */
export interface BARoleRenamedIn {
  workflows: string[];
  runs: number;
  tables: string[];
  dimensions: string[];
}

export interface BARoleModelUse {
  model_id: string;
  model_name: string;
  application_name: string;
}

export interface BARoleMember {
  user_id: string;
  display_name: string;
  email: string;
}

export interface BAUser {
  id: string;
  display_name: string;
  email: string;
  role: string;
}

export interface UserAccessRule {
  rule_type: "dimension" | "metric";
  ref_id: string;
  ref_name: string;
  // "only" / "only_read": the member is on the allow-list for its dimension (migration 168).
  access: "write" | "read" | "hidden" | "only" | "only_read";
}

export interface BAAvailableItem {
  id: string;
  name: string;
  group?: string; // dimension name for dimension_members type
}

/** An attachment converted to the layout an import reads (prepare_converted_file). */
export interface AIConversion {
  id: string;
  session_id: string;
  document_id: string;
  sheet?: string;
  filename: string;
  row_count: number;
  columns: string[];
  created_at: string;
}

/** What an AI session's calls to the provider were billed for (migration 160). */
export interface AISessionUsage {
  llm_calls: number;
  input_tokens: number;
  output_tokens: number;
  cache_read_tokens: number;
  cache_write_tokens: number;
  /** What the calls cost, when the deployment prices the model (AI_MODEL_PRICES). */
  estimated_cost_usd?: number;
}

export interface AISession {
  id: string;
  deleted_at?: string; // only in the list of deleted sessions
  app_id: string;
  model_id: string;
  llm_provider: string;
  llm_model: string;
  // The session's AI draft: a session is its draft. Made by its first
  // confirmed proposal from the working revision; every later proposal of
  // the session writes there until it is promoted or discarded.
  draft_revision_id?: string;
  // Auto-generated from the first request; renameable. Empty = unnamed.
  title?: string;
  created_at: string;
  // When its draft was last taken as the working revision; the session goes
  // on, its next confirmed plan in a fresh draft.
  promoted_at?: string;
  /** The developer's cap on this session's provider calls; absent = the deployment's. */
  call_budget?: number;
  /** The session's model calls, and its task plan's stages done of all (in the list). */
  llm_calls?: number;
  plan_done?: number;
  plan_stages?: number;
}

export interface AIMessage {
  id: string;
  session_id: string;
  role: "user" | "assistant" | "tool";
  content: string;
  tool_calls?: { id: string; name: string }[];
  created_at: string;
}

// The chat connector's connection details (GET /api/connector): what a
// builder enters when adding maverickbuilds.app to ChatGPT or Claude.
export interface ConnectorHost {
  name: string;
  client_id: string;
  client_secret?: string;
}
export interface ConnectorInfo {
  enabled: boolean;
  url?: string;
  scope?: string;
  hosts: ConnectorHost[];
}

export interface AISettings {
  provider: string;
  model: string;
  has_key: boolean;
  /** True when this tenant supplies a key (enterprise `tenant_ai_keys`). */
  tenant_key?: boolean;
  /** True when the tenant key is the only key used and personal keys are ignored. */
  tenant_enforced?: boolean;
  tenant_provider?: string;
  /** The model each provider runs when the model setting is blank. */
  default_models?: Record<string, string>;
  /** Sent with every OpenAI call when set: "", none, minimal, low, medium, high, xhigh. */
  reasoning_effort?: string;
  /** Whether the model and effort suit building a model from a workbook (server rule); absent when they do. */
  build_advice?: string;
  /** The developer's own limit on model calls per UTC day; absent when none. */
  daily_call_limit?: number;
  /** The tenant admin's limit for every developer of the tenant (AI keys, enterprise); absent when none. */
  tenant_daily_call_limit?: number;
  /** The server's default for a developer with no limit set (AI_MAX_CALLS_PER_DAY). */
  server_daily_call_limit?: number;
  /** The limit that applies now, and who set it ("server_key": the server's ceiling on its own key). */
  daily_limit?: number;
  daily_limit_by?: "own" | "tenant" | "server" | "server_key";
}

/** The tenant-level AI provider key (enterprise). `api_key` is write-only:
 *  it is never returned, and sending an empty one keeps the stored key. */
/** The tenant's Google service account, public half — Integrations › Google Sheets
 *  (GET /api/developer/integrations/google-service-account, scoped by X-App-Id). */
export interface GoogleServiceAccount {
  configured: boolean;
  client_email?: string;
  project_id?: string;
  updated_at?: string;
}

export interface TenantAISettings {
  provider: string;
  model: string;
  api_key?: string;
  has_key: boolean;
  enforced: boolean;
  /** Model calls each developer of the tenant may make per UTC day; absent when none. Send null to clear. */
  daily_call_limit?: number | null;
  scope?: SettingsScope;
}

/** Result of a live probe that a provider/model/key can actually call tools. */
export interface ProviderProbeResult {
  ok: boolean;
  provider: string;
  model: string;
  reply?: string;
  error?: string;
}

export interface AIDocument {
  id: string;
  session_id: string;
  filename: string;
  mime_type: string;
  char_count: number;
  truncated: boolean;
  // A spreadsheet kept whole: the assistant can import it.
  importable?: boolean;
  created_at: string;
}

export interface AITestResult {
  ok: boolean;
  provider: string;
  model: string;
  reply?: string;
  error?: string;
}

export interface AIProposalStep {
  tool: string;
  description: string;
  params: Record<string, unknown>;
  // set after execution:
  // "skipped": not run because an earlier step of the proposal failed.
  status?: "pending" | "success" | "failed" | "skipped";
  result?: string;
  created_id?: string;
}

export interface AIProposal {
  id: string;
  session_id: string;
  steps: AIProposalStep[];
  status: "pending" | "confirmed" | "rejected" | "executed" | "partial";
  created_at: string;
  executed_at?: string;
  /** The plan check's warnings the proposal was shown with. */
  warnings?: string[];
}

// AIProposal plus a human-readable one-liner — what GET .../proposals (the
// Activity panel's data source) returns for every proposal in a session,
// not just the still-pending ones.
export interface AIProposalWithSummary extends AIProposal {
  summary: string;
}

// A highlight rule (conditional highlighting, metricformula.HighlightRule):
// compares the cell's value — or, with metric, another metric's at the same
// cell — with value or with metric than (its value at the cell when it is
// on the grid, else its total), and tints the cell with tone.
export type HighlightTone = "negative" | "warning" | "positive" | "info";
export interface WorkflowStatusStep {
  id: string;
  name: string;
  type: string;
  roles: string[];
  state: "done" | "current" | "sent_back" | "rejected" | "skipped" | "pending";
  since?: string;
  due_at?: string;
  completed_at?: string;
}

export interface WorkflowRunStatus {
  workflow: string;
  found: boolean;
  instance: { status: string; started_at: string; completed_at?: string | null; changed_since_approval?: number } | null;
  steps: WorkflowStatusStep[];
}

/** An approved run whose approved figures changed since its approval
 *  (GET /api/workflow/approval-changes): an input outside the lock moved them. */
export interface ApprovalChangeRun {
  instance_id: string;
  workflow: string;
  scope: string;
  approved_at: string;
  changed: number;
  examples: { metric_id: string; metric: string; members: Record<string, string>; approved?: number; now?: number;
    approved_text?: string; now_text?: string }[];
  /** The reader may reopen the run; otherwise reopen_roles (or the application's administrators) can. */
  can_reopen?: boolean;
  reopen_roles?: string[];
}

/** A metric's row style (metric.row_style): "total" draws its row as a total; "" as any row. */
export type RowStyle = "" | "total";

/** The values a number, percentage or currency input metric's cells accept
 *  (metric.input_rules): none below min, none above max, whole numbers only
 *  when whole — in stored units (a percentage stores 15 for 15%). Every write
 *  of another value is refused; a clear is always accepted. */
export interface InputRules {
  min?: number;
  max?: number;
  whole?: boolean;
}

/** A cell of an input metric where this holds takes no input (metric.closed_when):
 *  a calculated metric of the same grid compared with a number (a blank is 0). */
export interface ClosedRule {
  metric: string;
  op: "=" | "<>" | ">" | ">=" | "<" | "<=";
  value: number;
}

export type NumberScale = "auto" | "k" | "m" | "none";

export interface HighlightRule {
  metric?: string;
  abs?: boolean;
  op: ">" | ">=" | "<" | "<=" | "=" | "<>" | "between" | "not_between" | "blank" | "not_blank";
  value?: number | string;
  value2?: number;
  than?: string;
  tone: HighlightTone;
  /** Only at these members (codes) — of `dimension` when it is named, else of any dimension: a variance column. */
  members?: string[];
  dimension?: string;
}

// One SSE event from the streaming /messages endpoint. Fields are populated
// according to `type` — see internal/gateway/ai_handler.go's sendSSE calls
// for the exact payload shape per event type.
/** The task plan of a goal the AI Developer was delegated (migration 162). */
export interface AITaskStage {
  title: string;
  items: string[];
  check?: string;
  status: "pending" | "in_progress" | "done" | "skipped";
  note?: string;
  /** The workbook sheets the stage builds and proves together (a module). */
  sheet?: string;
  sheets?: string[];
  /** How the stage ended: what was built, the server's comparison count, what still differs, the next stage. */
  evidence?: { built: string; compared?: string; differences?: string; next?: string };
  /** What the stage took, turn by turn. */
  measure?: { turns: number; minutes: number; calls: number; input_tokens: number; cached_tokens: number; output_tokens: number; tool_calls: number; corrections: number };
}
/** The agreed target design of a build from a workbook (the parts the console shows). */
export interface AITargetModel {
  summary: string;
  /** The architecture (owner, 2026-11-13): dimensions → grids → dashboards. */
  dimensions?: { name: string; members?: string }[];
  sheets?: { sheet: string; role: string; grid?: string; dimensions?: string[]; metrics?: string[]; owner?: string }[];
  /** A dashboard: a name alone in targets saved before dashboards named their grids. */
  pages?: (string | { name: string; audience?: string; grids?: string[]; guide?: boolean;
    /** Grids its widgets save into: a Forecast widget's destinations and accuracy metrics, an Optimisation widget's plan. */
    saves?: string[] })[];
  roles?: string[];
  workflows?: string[];
  decisions?: { question: string; options?: string[]; choice?: string; sheets?: string[] }[];
  requirements?: { area: string; behaviour: string; status?: string }[];
  checks?: { name: string; how: string; status?: string; evidence?: string }[];
}
export interface AITaskPlan {
  goal: string;
  stages: AITaskStage[];
  updated_at?: string;
  /** What the developer decided in answer to the AI, kept for every later turn and session. */
  decisions?: string[];
  target?: AITargetModel;
  /** The plan waits for the developer's approval before anything is built. */
  pending_approval?: boolean;
  approved_at?: string;
}

/** A plan of the session no longer under way: one plan per request. */
export interface AIEarlierPlan {
  plan: AITaskPlan;
  state: "finished" | "set_aside";
  at: string;
}

/** The AI Developer's memory of a session: what it learned, and how full it is. */
export interface AIMemoryStatus {
  capacity_tokens: number;
  used_tokens: number;
  percent: number;
  conversation_tokens: number;
  attachment_tokens: number;
  notes_tokens: number;
  summary_tokens: number;
  attachments: { file: string; by: "server" | "ai"; at: string; tokens: number }[];
  reads: number;
  notes: string[];
  summary?: string;
  compactions: number;
  compacted_at?: string;
  compact_at_percent: number;
}

/** A plan of one of the developer's sessions, offered to attach to another. */
export interface AIPlanRef {
  session_id: string;
  session_title: string;
  session_created_at: string;
  index: number;
  goal: string;
  stages: number;
  done: number;
  state: "current" | "finished" | "set_aside";
  updated_at: string;
  attachments: string[];
}

/** The workbook map: which metric each compared workbook row became. */
export interface AIWorkbookMap {
  sheets: { file: string; sheet: string; mapped: number; match: number; differ: number[]; not_mapped: number[]; not_mapped_labels?: Record<string, string> }[];
  rows: { file: string; sheet: string; row: number; label?: string; metric: string; members?: Record<string, string>; first_column: string; matched: number; compared: number }[];
}

// The step an AI developer turn is on ("status" event): sent at every change
// and every 5 seconds while a step runs, so a console that hears nothing for
// longer knows the stream is gone.
export interface AITurnStatus {
  phase: "ai" | "server" | ""; // a call to the AI provider, a step on the server, between steps
  step_s: number; // how long the step has run when sent
  recent: { label: string; ms: number }[]; // the steps before it, oldest first
  label?: string; // server: the step
  call?: number; // ai: the session's call number, as its usage counts calls
  attempt?: number; // ai: 2 when the call is asked again
  note?: string; // ai: why it was asked again
  stage?: "sending" | "connected" | "reasoning" | "writing"; // ai: how far the provider has got
  quiet_s?: number; // ai: since the provider's last output (or the call's start)
  idle_limit_s?: number; // ai: silence after which the call is asked again
  max_s?: number; // ai: longest a call may run
  context_tokens?: number; // ai: about how many tokens the call sent
}

export interface AISendMessageEvent extends Partial<AITurnStatus> {
  type: "delta" | "tool_status" | "status" | "progress" | "proposal" | "done" | "error" | "task_plan" | "memory" | "usage";
  task_plan?: AITaskPlan | null; // task_plan | done: the session's plan
  earlier_plans?: AIEarlierPlan[]; // done: the session's plans no longer under way
  memory?: AIMemoryStatus; // memory | proposal | done: how full the session's memory is
  content?: string; // delta
  tool?: string; // tool_status | progress
  chars?: number; // progress: how much of the tool call is written
  steps?: number; // progress: steps of a proposal written so far
  warnings?: string[]; // proposal: formulas the plan check thinks look wrong
  usage?: AISessionUsage; // usage (after every call) | proposal | done: what the session was billed for so far
  error?: string; // error
  proposal?: AIProposal; // proposal
  reply?: AIMessage; // done
  messages?: AIMessage[]; // proposal | done
  session?: AISession; // proposal | done
}

function persona(): string {
  return localStorage.getItem("dev_persona") ?? "dept_head";
}

// The tenant a request acts on, when it is not the caller's own. Only a
// platform admin has no tenant of their own, so only the platform console
// sets this — for everyone else the server routes by membership. Read
// synchronously while the request headers are built, so withTenant can wrap
// one call without leaking into concurrent ones.
let actingTenantId = "";

/**
 * Run `fn` with requests addressed to `tenantId`. Used by the platform
 * console, where one admin acts across tenants that each have their own
 * database and the id cannot be inferred from the request body.
 */
export function withTenant<T>(tenantId: string, fn: () => Promise<T>): Promise<T> {
  const previous = actingTenantId;
  actingTenantId = tenantId;
  try {
    return fn();
  } finally {
    actingTenantId = previous;
  }
}

// The scope the platform console's per-tenant settings tabs act on
// (SettingsScopePicker): a tenant, or "" for the deployment's own row.
// Sticky, unlike withTenant, because those tabs make their own calls.
let scopedTenantId = "";

/**
 * The X-Tenant-Id that names the control plane, where platform accounts and
 * tenants without a database of their own live. Lists that span databases
 * give their control-plane rows this address.
 */
export const CONTROL_PLANE = "control-plane";

/** Address every following request to `tenantId` ("" = the deployment). */
export function setScopedTenant(tenantId: string) {
  scopedTenantId = tenantId;
}

/** The tenant the platform console's settings tabs act on ("" = none chosen). */
export function scopedTenant(): string {
  return scopedTenantId;
}

function tenantHeader(): Record<string, string> {
  const id = actingTenantId || scopedTenantId;
  return id ? { "X-Tenant-Id": id } : {};
}

// KPI tiles' totals, read together (api.getGridTotals). Each tile used to
// read its own metric: on a dashboard of twelve figure cards over one
// selection that was twelve reads, each working out the selection alone —
// twelve times the server's work of one read naming all twelve (95 ms
// either way in the kit, 2026-11-28), and on a 2-CPU gateway that takes
// each tenant's reads in turns, a page filling card by card. Tiles asking
// within TOTALS_BATCH_MS for the same revision, selection, tenant and model
// now share one read of every metric they asked for, sorted, so the polls
// that follow ask the same URL and come back as 304s (apiFetchRevalidated).
// A tile that goes away leaves the read to the others; it is cancelled only
// when every tile that asked has gone.
type TotalsWaiter = { metricId: string; resolve: (g: GridData) => void; reject: (e: unknown) => void; signal?: AbortSignal };
const totalsBatches = new Map<string, { revisionId: string; scope?: Record<string, string>; tenantId: string; waiters: TotalsWaiter[] }>();
const TOTALS_BATCH_MS = 10;

function batchedTotals(revisionId: string, metricId: string, scope: Record<string, string> | undefined, signal?: AbortSignal): Promise<GridData> {
  if (signal?.aborted) return Promise.reject(new DOMException("Aborted", "AbortError"));
  // The tenant a caller names only for the moment it calls (withTenant) is
  // read now: the read itself is sent later.
  const tenantId = actingTenantId || scopedTenantId;
  const key = JSON.stringify([revisionId, scope ?? {}, tenantId, localStorage.getItem("selected_app_id") ?? "", localStorage.getItem("selected_model_id") ?? ""]);
  return new Promise((resolve, reject) => {
    let batch = totalsBatches.get(key);
    if (!batch) {
      batch = { revisionId, scope, tenantId, waiters: [] };
      totalsBatches.set(key, batch);
      setTimeout(() => sendTotalsBatch(key), TOTALS_BATCH_MS);
    }
    batch.waiters.push({ metricId, resolve, reject, signal });
  });
}

function sendTotalsBatch(key: string) {
  const batch = totalsBatches.get(key);
  totalsBatches.delete(key);
  if (!batch) return;
  const aborted = () => new DOMException("Aborted", "AbortError");
  const live = batch.waiters.filter((w) => !w.signal?.aborted);
  for (const w of batch.waiters) if (w.signal?.aborted) w.reject(aborted());
  if (live.length === 0) return;
  const controller = new AbortController();
  let waiting = live.length;
  for (const w of live) w.signal?.addEventListener("abort", () => { if (--waiting === 0) controller.abort(); }, { once: true });
  const metricIds = [...new Set(live.map((w) => w.metricId))].sort();
  const read = () => api.getGrid(batch.revisionId, undefined, { totalsOnly: true, fields: "totals", metricIds, ...(batch.scope ? { scope: batch.scope } : {}), signal: controller.signal });
  (batch.tenantId ? withTenant(batch.tenantId, read) : read()).then(
    (g) => { for (const w of live) { if (w.signal?.aborted) w.reject(aborted()); else w.resolve(g); } },
    (e) => { for (const w of live) w.reject(w.signal?.aborted ? aborted() : e); },
  );
}

// authHeader reads the Keycloak singleton's token directly (see
// ../auth/keycloak) rather than through React context, so it always has the
// latest value — including a token ProdAuthProvider's background refresh
// (AuthProvider.tsx) just rotated in — with no extra plumbing. In dev mode
// the singleton is never initialized, so this is always {} there.
function authHeader(): Record<string, string> {
  return keycloak.token ? { Authorization: `Bearer ${keycloak.token}` } : {};
}

// exportQuery builds the query string shared by the model export endpoints.
function exportQuery(revisionId?: string, includeData = true): string {
  const q = new URLSearchParams();
  if (revisionId) q.set("revision_id", revisionId);
  if (!includeData) q.set("include_data", "false");
  const str = q.toString();
  return str ? `?${str}` : "";
}

// noAnswer explains an error response that carries no JSON: a proxy's own
// page, which over HTTP/2 has no status text either — the AI Developer
// showed "502:" and nothing else (reported live, 2026-10-24).
function noAnswer(res: Response): string {
  if (res.statusText) return res.statusText;
  return res.status >= 500
    ? "the server's answer did not arrive — the connection was cut on the way. What was asked may still have finished: reload to see."
    : "no details";
}

// A read the gateway tags (an ETag: /api/grid) is kept here with its tag, so
// the next poll of it sends the tag back (If-None-Match) and a 304 Not
// Modified — nothing it depends on changed — returns the kept answer, the
// same object, without the server working it out again. In memory only (the
// gateway marks the answers no-store), newest last, at most 64.
const revalidated = new Map<string, { tag: string; data: unknown }>();
// The model's description is read per dimension (modelMetaQuery): a page
// holds one tag per dimension besides its grids' and tiles'.
const REVALIDATED_MAX = 512;

async function apiFetchRevalidated<T>(path: string, signal?: AbortSignal, body?: string): Promise<T> {
  // A POST read (a chart's data) is kept per body: the context it asks for.
  const key = JSON.stringify([path, body ?? "", tenantHeader(), localStorage.getItem("selected_app_id") ?? "", localStorage.getItem("selected_model_id") ?? ""]);
  const held = revalidated.get(key);
  let tag = "";
  const data = await apiFetch<T>(
    path,
    { ...(body !== undefined ? { method: "POST", body } : {}), ...(signal ? { signal } : {}), ...(held ? { headers: { "If-None-Match": held.tag } } : {}) },
    false,
    { held, onTag: (t) => { tag = t; } },
  );
  revalidated.delete(key);
  if (tag) {
    revalidated.set(key, { tag, data });
    if (revalidated.size > REVALIDATED_MAX) revalidated.delete(revalidated.keys().next().value as string);
  }
  return data;
}

async function apiFetch<T>(
  path: string,
  init?: RequestInit,
  retrying = false,
  revalidate?: { held?: { tag: string; data: unknown }; onTag: (tag: string) => void },
): Promise<T> {
  const appId = localStorage.getItem("selected_app_id") ?? "";
  const modelId = localStorage.getItem("selected_model_id") ?? "";
  // Read before anything is awaited: a caller may name the tenant only for
  // the synchronous moment it calls (UsersPanel's atUser).
  const tenant = tenantHeader();
  // A retry below runs after that moment: it carries the tenant along, or
  // it went to the person's default database instead of the row's.
  const retry = () => apiFetch<T>(path, { ...init, headers: { ...tenant, ...(init?.headers ?? {}) } }, true);
  const headers = {
    "Content-Type": "application/json",
    "X-Dev-User": persona(),
    ...tenant,
    ...authHeader(),
    ...(appId ? { "X-App-Id": appId } : {}),
    ...(modelId ? { "X-Model-Id": modelId } : {}),
    ...(init?.headers ?? {}),
  };
  if (!retrying && !(await liveEditAllowed(init?.method, path))) {
    throw new Error("Not changed: you chose to leave the live revision as it is. Make a new revision under Developer › Models to build in.");
  }
  const res = await fetch(path, { ...init, headers });
  if (res.status === 304 && revalidate?.held) {
    // A grid read's 304 names a newer tag (the database's snapshot now):
    // sent back next, the gateway checks only what was written since.
    revalidate.onTag(res.headers.get("ETag") || revalidate.held.tag);
    return revalidate.held.data as T;
  }
  if (!res.ok) {
    const body = await res.json().catch(() => ({ error: noAnswer(res) }));
    // A stale selected_app_id (e.g. after the database was reseeded) makes the
    // backend fail app/model scoping on every request. Drop it and retry once
    // without the header so the app re-resolves the user's primary application.
    // Only the scoping errors self-heal — genuine permission 403s must surface.
    const scopingError = typeof body.error === "string" && /resolve (model|app)/.test(body.error);
    if (res.status === 403 && appId && !retrying && scopingError) {
      localStorage.removeItem("selected_app_id");
      noteSelectionReplaced("application");
      return retry();
    }
    // A selected model the caller may not open (deleted, its access
    // revoked, another account signed in) is refused rather than silently
    // replaced by the application's default: drop it and retry once, which
    // opens the default as before.
    if (res.status === 404 && modelId && !retrying && body.code === "MODEL_NOT_OPEN") {
      localStorage.removeItem("selected_model_id");
      noteSelectionReplaced("model");
      return retry();
    }
    // Two-step sign-in became required while this page was open: the
    // console shows how to set it up (AuthProvider) instead of an error.
    if (res.status === 403 && body.code === "two_step_required") window.dispatchEvent(new Event(TWO_STEP_REQUIRED_EVENT));
    // Structured error bodies (e.g. import's per-row validation errors) are
    // attached to the thrown Error rather than discarded, so any caller that
    // needs more than the message can read err.body — generic to every
    // endpoint, not special-cased per response shape.
    throw Object.assign(new Error(`${res.status}: ${body.error ?? res.statusText}`), { status: res.status, body });
  }
  revalidate?.onTag(res.headers.get("ETag") ?? "");
  // No Content has no body to read: a delete that answers 204 succeeded.
  if (res.status === 204) return undefined as T;
  return res.json() as Promise<T>;
}

/** Sent on window when the gateway refuses a request until two-step sign-in is set up. */
export const TWO_STEP_REQUIRED_EVENT = "mvx:two-step-required";

/** Fired when the stored application or model was gone (deleted, access
 *  ended, the database rebuilt) and the console opened another in its place:
 *  the shell says so (SelectionReplacedBanner) rather than leave the next
 *  change to land somewhere unnoticed. */
export const SELECTION_REPLACED_EVENT = "mvx:selection-replaced";
const SELECTION_REPLACED_KEY = "mvx_selection_replaced";

function noteSelectionReplaced(kind: "application" | "model") {
  // An application replaced takes its model along: say the larger change.
  if (kind === "model" && sessionStorage.getItem(SELECTION_REPLACED_KEY) === "application") return;
  sessionStorage.setItem(SELECTION_REPLACED_KEY, kind);
  window.dispatchEvent(new Event(SELECTION_REPLACED_EVENT));
}

/** What the console replaced since its notice was last closed: "application", "model" or "". */
export function selectionReplaced(): "application" | "model" | "" {
  const v = sessionStorage.getItem(SELECTION_REPLACED_KEY);
  return v === "application" || v === "model" ? v : "";
}

export function dismissSelectionReplaced() {
  sessionStorage.removeItem(SELECTION_REPLACED_KEY);
  window.dispatchEvent(new Event(SELECTION_REPLACED_EVENT));
}

/** Thrown by apiFetch on a non-2xx response; carries the parsed JSON error body. */
export interface ApiError extends Error {
  status: number;
  body: Record<string, unknown>;
}

// apiFetchBlob is apiFetch's counterpart for file-download endpoints (CSV/
// XLSX export): same auth headers, but returns the raw Blob plus whatever
// filename the server chose (Content-Disposition), instead of parsing JSON.
// inApp names an application and its model for one call, in place of the
// ones open.
function inApp(appId: string | undefined, modelId: string): Record<string, string> {
  return appId ? { "X-App-Id": appId, "X-Model-Id": modelId } : {};
}

// uploadForm posts a multipart form (the browser sets its boundary) with the
// headers apiFetch sends.
async function uploadForm<T>(path: string, form: FormData, headers: Record<string, string> = {}): Promise<T> {
  const appId = localStorage.getItem("selected_app_id") ?? "";
  const modelId = localStorage.getItem("selected_model_id") ?? "";
  const res = await fetch(path, {
    method: "POST",
    headers: {
      "X-Dev-User": persona(),
      ...tenantHeader(),
      ...authHeader(),
      ...(appId ? { "X-App-Id": appId } : {}),
      ...(modelId ? { "X-Model-Id": modelId } : {}),
      ...headers,
    },
    body: form,
  });
  if (!res.ok) {
    const body = await res.json().catch(() => ({ error: noAnswer(res) }));
    throw new Error(body.error ?? res.statusText);
  }
  return res.json() as Promise<T>;
}

async function apiFetchBlob(path: string, body?: unknown): Promise<{ blob: Blob; filename: string }> {
  const appId = localStorage.getItem("selected_app_id") ?? "";
  const modelId = localStorage.getItem("selected_model_id") ?? "";
  const res = await fetch(path, {
    ...(body !== undefined ? { method: "POST", body: JSON.stringify(body) } : {}),
    headers: {
      ...(body !== undefined ? { "Content-Type": "application/json" } : {}),
      "X-Dev-User": persona(),
      ...tenantHeader(),
      ...authHeader(),
      ...(appId ? { "X-App-Id": appId } : {}),
      ...(modelId ? { "X-Model-Id": modelId } : {}),
    },
  });
  if (!res.ok) {
    const body = await res.json().catch(() => ({ error: noAnswer(res) }));
    throw Object.assign(new Error(`${res.status}: ${body.error ?? res.statusText}`), { status: res.status, body });
  }
  const match = /filename="?([^"]+)"?/.exec(res.headers.get("Content-Disposition") ?? "");
  return { blob: await res.blob(), filename: match?.[1] ?? "export" };
}

// parseSSEFrame parses one "event: <type>\ndata: <json>" block (already
// split on the blank-line delimiter) into a typed event, or null for a
// frame with no data line (e.g. a bare comment/keepalive).
function parseSSEFrame(frame: string): AISendMessageEvent | null {
  let eventType = "message";
  let data = "";
  for (const line of frame.split("\n")) {
    if (line.startsWith("event:")) eventType = line.slice(6).trim();
    else if (line.startsWith("data:")) data += line.slice(5).trim();
  }
  if (!data) return null;
  const parsed = JSON.parse(data) as Record<string, unknown>;
  return { type: eventType as AISendMessageEvent["type"], ...parsed };
}

// streamSSE POSTs a JSON body and invokes onEvent for each SSE frame in the
// response as it arrives. Bypasses apiFetch since that assumes a single
// buffered JSON response.
async function streamSSE(
  path: string,
  body: unknown,
  onEvent: (event: AISendMessageEvent) => void,
  signal?: AbortSignal,
): Promise<void> {
  const appId = localStorage.getItem("selected_app_id") ?? "";
  const modelId = localStorage.getItem("selected_model_id") ?? "";
  const res = await fetch(path, {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      "X-Dev-User": persona(),
      ...tenantHeader(),
      ...authHeader(),
      ...(appId ? { "X-App-Id": appId } : {}),
      ...(modelId ? { "X-Model-Id": modelId } : {}),
    },
    body: JSON.stringify(body),
    signal,
  });
  if (!res.ok) {
    const errBody = await res.json().catch(() => ({ error: noAnswer(res) }));
    throw Object.assign(new Error(`${res.status}: ${errBody.error ?? res.statusText}`), { code: errBody.code as string | undefined });
  }
  if (!res.body) {
    throw new Error("streaming is not supported in this browser");
  }

  const reader = res.body.getReader();
  const decoder = new TextDecoder();
  let buffer = "";
  for (;;) {
    const { done, value } = await reader.read();
    if (done) break;
    buffer += decoder.decode(value, { stream: true });
    let sep: number;
    while ((sep = buffer.indexOf("\n\n")) !== -1) {
      const frame = buffer.slice(0, sep);
      buffer = buffer.slice(sep + 2);
      const evt = parseSSEFrame(frame);
      if (evt) onEvent(evt);
    }
  }
}

/**
 * What a Sync (POST /api/forms/{id}/sync) or a mapping's Post records answers:
 * "partial" when a workflow lock, a closed period or the creators' access kept
 * postings out, with why (an "ok" used to hide a released period's lock).
 */
export interface SyncResult {
  status: "ok" | "partial";
  mappings?: number;
  records_processed: number;
  postings_skipped?: number;
  skipped_reasons?: { reason: string; postings: number }[];
}

export const api = {
  getApps: () => apiFetch<AppInfo[]>("/api/apps"),

  // revisionId: the server answers for that revision's model (a developer
  // tab's working revision); without it, the selection's default.
  getDemo: (revisionId?: string) =>
    apiFetch<DemoContext>(`/api/demo${revisionId ? `?revision_id=${encodeURIComponent(revisionId)}` : ""}`),

  getMetrics: (revisionId?: string) =>
    apiFetch<Metric[]>(revisionId ? `/api/metrics?revision_id=${encodeURIComponent(revisionId)}` : "/api/metrics"),

  submitBudget: (body: { model_id: string; revision_id: string }) =>
    apiFetch<{ instance_id: string; status: string }>("/api/workflow/submit", {
      method: "POST",
      body: JSON.stringify(body),
    }),

  // A business-maintained dimension's members, kept by business users.
  addBusinessMember: (dimId: string, body: { label: string; code?: string; parent_member_id?: string; properties?: Record<string, string> }) =>
    apiFetch<{ id: string; code: string }>(`/api/dimensions/${dimId}/members`, { method: "POST", body: JSON.stringify(body) }),
  updateBusinessMember: (dimId: string, memberId: string, body: { label?: string; properties?: Record<string, string> }) =>
    apiFetch<{ status: string }>(`/api/dimensions/${dimId}/members/${memberId}`, { method: "PATCH", body: JSON.stringify(body) }),
  deleteBusinessMember: (dimId: string, memberId: string) =>
    apiFetch<{ status: string }>(`/api/dimensions/${dimId}/members/${memberId}`, { method: "DELETE" }),
  getCellHistory: (params: { model_id: string; revision_id: string; metric_id: string; dim_codes: Record<string, string> }) =>
    apiFetch<CellHistoryEntry[]>(`/api/cells/history?model_id=${params.model_id}&revision_id=${params.revision_id}&metric_id=${params.metric_id}&dim_codes=${encodeURIComponent(JSON.stringify(params.dim_codes))}`),
  // A number in value, a text metric's note in text, or clear: true to empty the cell (blank, not 0).
  // recalc "background": answer once stored; the grid read reports
  // recalc_pending until the dependents are recalculated.
  // Up to 500 cells of one model, all or nothing, one recalculation: a
  // block pasted into a grid.
  writebackBatch: (body: { model_id: string; revision_id: string; recalc?: "background"; cells: { metric_id: string; dim_codes: Record<string, string>; value?: number; text?: string; member?: string; clear?: boolean; expected?: CellExpected }[] }) =>
    apiFetch<{ status: string; cells?: number; cleared?: number; recalculating?: boolean }>("/api/cells/batch", { method: "POST", body: JSON.stringify(body) }),
  // expected: the cell as read — a cell someone changed since is refused,
  // 409 cell_changed (internal/gateway/cell_conflict.go).
  writeback: (body: { model_id: string; revision_id: string; metric_id: string; dim_code?: string; dim_codes?: Record<string, string>; value?: number; text?: string; clear?: boolean; recalc?: "background"; expected?: CellExpected }) =>
    apiFetch<{ status: string; recalculating?: boolean }>("/api/cells", {
      method: "POST",
      body: JSON.stringify(body),
    }),

  // opts.metaOnly returns dimensions/metrics/access with NO cells (fast — the
  // client learns its context selectors first). opts.scope is a {dimId:code}
  // map of the pinned context; the server returns only that slice's cells
  // (each pinned member expanded to its subtree), keeping a 500-member grid
  // sub-second instead of returning the whole cross-product.
  // signal: React Query's, so a read nobody waits for any more (a tab left,
  // a filter changed) is cancelled and the server stops working it out.
  // fields "totals" (with totalsOnly): only the totals and what qualifies them
  // (texts, withheld, recalc_pending) — metrics, dimensions and cells come
  // back empty. For a reader that has its metadata already (a KPI tile).
  // metricIds (with totalsOnly, no grid): only these metrics' totals, and a
  // scoped read works out only them and what they read.
  // fields "cells" (a grid's read, not totalsOnly): only the cells and what
  // qualifies them (texts, totals, posted_from, withheld, recalc_pending) —
  // for a grid widget that has its metadata from a metaOnly read; with
  // metricIds, only those metrics' (the ones the widget shows).
  // fields "grid" (metaOnly, a grid): the grid's own description, without the
  // model's dimensions and metrics (all_dimensions and all_metrics are empty)
  // — a dashboard widget, which takes those from modelMetaQuery's answer.
  // fields "model" (metaOnly, no grid): the model's dimensions and metrics in
  // all_dimensions and all_metrics only (dimensions and metrics are empty).
  getGrid: (revisionId: string, gridDefId?: string, opts?: { metaOnly?: boolean; totalsOnly?: boolean; fields?: "totals" | "cells" | "grid" | "model" | "outline" | "members"; dimensionId?: string; metricIds?: string[]; scope?: Record<string, string>; members?: Record<string, string[]>; collapse?: string[]; signal?: AbortSignal }) => {
    const params = new URLSearchParams({ revision_id: revisionId });
    if (gridDefId) params.set("grid_def_id", gridDefId);
    if (opts?.metaOnly) params.set("meta_only", "1");
    if (opts?.metaOnly && gridDefId && opts?.fields === "grid") params.set("fields", "grid");
    if (opts?.metaOnly && !gridDefId && opts?.fields === "model") params.set("fields", "model");
    // fields "outline": "model" without members; "members": one dimension's
    // members (dimensionId) — read apart, each with its own tag, so a member
    // change reads only its dimension again (modelMetaQuery).
    if (opts?.metaOnly && !gridDefId && opts?.fields === "outline") params.set("fields", "outline");
    if (opts?.metaOnly && !gridDefId && opts?.fields === "members" && opts.dimensionId) {
      params.set("fields", "members");
      params.set("dimension_id", opts.dimensionId);
    }
    if (opts?.totalsOnly) params.set("totals_only", "1");
    if (opts?.totalsOnly && opts?.fields === "totals") params.set("fields", "totals");
    if (!opts?.totalsOnly && !opts?.metaOnly && gridDefId && opts?.fields === "cells") {
      params.set("fields", "cells");
      // A widget showing some of its grid's metrics reads those alone.
      if (opts?.metricIds?.length) params.set("metric_ids", [...opts.metricIds].sort().join(","));
      // Context dimensions added up at their selected member by the server (GridData.collapsed).
      if (opts?.collapse?.length) params.set("collapse", [...opts.collapse].sort().join(","));
    }
    if (opts?.totalsOnly && opts?.metricIds?.length) params.set("metric_ids", opts.metricIds.join(","));
    if (opts?.scope && Object.keys(opts.scope).length > 0) params.set("scope", JSON.stringify(opts.scope));
    // The members a grid following the dashboard's selection shows on an axis: read only those when the server can.
    if (opts?.members && Object.keys(opts.members).length > 0) params.set("members", JSON.stringify(opts.members));
    // Polled every two seconds by grids and KPI tiles: an unchanged answer
    // comes back as a 304 and is not worked out again (apiFetchRevalidated).
    return apiFetchRevalidated<GridData>(`/api/grid?${params.toString()}`, opts?.signal);
  },

  // One metric's totals for a KPI tile, read together with every other tile
  // asking for the same revision and selection at the same moment
  // (batchedTotals): a dashboard of twelve figure cards sends one read, not
  // twelve. The answer holds every asked metric; the tile picks its own.
  getGridTotals: (revisionId: string, metricId: string, scope?: Record<string, string>, signal?: AbortSignal) =>
    batchedTotals(revisionId, metricId, scope, signal),

  // Exports this grid's raw input-metric values (one row per dimension-member
  // combination, dimension/metric names as columns) — the same shape
  // uploadImport/uploadImportXlsx expect back, so the file round-trips.
  // mode "values" exports what the grid shows instead: every metric, calculated
  // ones too, by label — a file to read, not to load back.
  exportGrid: (gridDefId: string, revisionId: string, format: "csv" | "xlsx" = "xlsx", mode: "" | "values" = "") =>
    apiFetchBlob(`/api/grid/export?grid_def_id=${encodeURIComponent(gridDefId)}&revision_id=${encodeURIComponent(revisionId)}&format=${format}${mode ? `&mode=${mode}` : ""}`),

  getTasks: () => apiFetch<Task[]>("/api/tasks"),
  // Published workflow definitions with their context schemas — the
  // Planning workspace renders its start-workflow dialog from these.
  listWorkflowDefinitions: () => apiFetch<WorkflowDefPublic[]>("/api/workflow/definitions"),
  // Where the latest run of a published workflow stands (the workflow-status widget).
  workflowStatus: (name: string) => apiFetch<WorkflowRunStatus>(`/api/workflow/status?name=${encodeURIComponent(name)}`),
  approvalChanges: () => apiFetch<{ runs: ApprovalChangeRun[] }>(`/api/workflow/approval-changes`),

  /**
   * `tenantId` is the task's own tenant (Task.tenant_id): an inbox spans every
   * database that holds the person, and the step is completed in its own.
   */
  completeTask: (stepId: string, decision: string, comment: string, tenantId = "") => {
    const call = () => apiFetch<{ status: string }>(`/api/tasks/${stepId}/complete`, {
      method: "POST",
      body: JSON.stringify({ decision, comment }),
    });
    return tenantId ? withTenant(tenantId, call) : call();
  },

  getDevApplications: () => apiFetch<AdminTenant[]>("/api/developer/applications"),
  setDefaultModel: (modelId: string) =>
    apiFetch<{ status: string }>(`/api/developer/models/${modelId}/set-default`, { method: "POST" }),

  getDevRevisions: (modelId?: string) =>
    apiFetch<DevRevision[]>(`/api/developer/revisions${modelId ? `?model_id=${modelId}` : ""}`),

  // The model is named explicitly: without it the server resolves the
  // selected/default model, so "New revision" on another model's row created
  // the revision in the wrong model.
  createDevRevision: (modelId: string, name: string, sourceRevisionId?: string) =>
    apiFetch<{ id: string }>(`/api/developer/revisions?model_id=${encodeURIComponent(modelId)}`, { method: "POST", body: JSON.stringify({ name, source_revision_id: sourceRevisionId }) }),

  // The live revision too: the model's header follows. 409 when another
  // revision of the model has the name.
  renameDevRevision: (id: string, name: string) =>
    apiFetch<{ id: string; name: string }>(`/api/developer/revisions/${id}`, { method: "PATCH", body: JSON.stringify({ name }) }),

  deleteDevRevision: (id: string) =>
    apiFetch<{ status: string }>(`/api/developer/revisions/${id}`, { method: "DELETE" }),

  activateDevRevision: (id: string) =>
    apiFetch<{ status: string }>(`/api/developer/revisions/${id}/activate`, { method: "PUT" }),

  // Every calculated metric of the revision recalculated in the background
  // (for values a recalculation cut short left stale).
  recalculateDevRevision: (id: string) =>
    apiFetch<{ recalculating: boolean; metrics: number }>(`/api/developer/revisions/${id}/recalculate`, { method: "POST" }),

  // Typed values in bulk: a grid's input metrics (or one metric) cleared,
  // or filled with sample values, under chosen members or all. A dry run
  // counts; the sample CSV is what a fill would write.
  clearGridValues: (gridId: string, body: ValuesBody) =>
    apiFetch<ClearValuesResult>(`/api/developer/grids/${gridId}/clear-values`, { method: "POST", body: JSON.stringify(body) }),
  clearMetricValues: (metricId: string, body: ValuesBody) =>
    apiFetch<ClearValuesResult>(`/api/developer/metrics/${metricId}/clear-values`, { method: "POST", body: JSON.stringify(body) }),
  sampleGridValues: (gridId: string, body: SampleValuesBody) =>
    apiFetch<SampleValuesResult>(`/api/developer/grids/${gridId}/sample-values`, { method: "POST", body: JSON.stringify(body) }),
  sampleGridValuesCSV: (gridId: string, body: SampleValuesBody) =>
    apiFetchBlob(`/api/developer/grids/${gridId}/sample-values`, { ...body, dry_run: true, format: "csv" }),

  // Personal API tokens: made, listed and revoked by the signed-in person
  // (Account › API tokens). The token itself is in createApiToken's answer
  // alone.
  listApiTokens: () => apiFetch<ApiToken[]>("/api/me/api-tokens"),
  createApiToken: (body: { name: string; access: "read" | "write"; expires_in_days: number }) =>
    apiFetch<{ token: string; api_token: ApiToken }>("/api/me/api-tokens", { method: "POST", body: JSON.stringify(body) }),
  revokeApiToken: (id: string) =>
    apiFetch<{ revoked: boolean }>(`/api/me/api-tokens/${id}`, { method: "DELETE" }),

  getDevModel: (revisionId?: string) =>
    apiFetch<DevModel>(`/api/developer/model${revisionId ? `?revision_id=${revisionId}` : ""}`),

  getDevDimensions: (revisionId?: string) =>
    apiFetch<DevDimension[]>(`/api/developer/dimensions${revisionId ? `?revision_id=${revisionId}` : ""}`),

  addMetric: (body: { name: string; label?: string; is_input: boolean; formula: string; revision_id?: string; agg_rule?: string; agg_numerator_metric_id?: string; agg_denominator_metric_id?: string; format?: string; format_decimals?: number; format_currency?: string; blank_as_zero?: boolean; time_summary?: TimeSummary; tags?: string[]; picklist_dimension_id?: string; picklist_allow_parents?: boolean; highlight_rules?: HighlightRule[]; closed_when?: ClosedRule[]; input_rules?: InputRules }) =>
    apiFetch<{ id: string; status: string; warnings?: ModelCheckFinding[] }>("/api/developer/metrics", {
      method: "POST",
      body: JSON.stringify(body),
    }),

  // A page of runs, newest first; before: the id of the last run shown.
  getWorkflowHistory: (before?: string) =>
    apiFetch<HistoryInstance[]>(`/api/workflow/history${before ? `?before=${encodeURIComponent(before)}` : ""}`),
  // The person's runs in the selected application (X-App-Id), a page at a time.
  getMyWorkflowHistory: (before?: string) =>
    apiFetch<HistoryInstance[]>(`/api/workflow/my-history${before ? `?before=${encodeURIComponent(before)}` : ""}`),
  // One run of the person's, in whichever application it is, with its application_id.
  findMyWorkflowRun: (instanceId: string) =>
    apiFetch<HistoryInstance[]>(`/api/workflow/my-history?instance_id=${encodeURIComponent(instanceId)}`),
  updateWorkflowInstance: (id: string, status: string) =>
    apiFetch<{ status: string }>(`/api/workflow/instances/${id}`, {
      method: "PATCH",
      body: JSON.stringify({ status }),
    }),
  getWorkflowStartDefaults: (workflowDefId: string) =>
    apiFetch<WorkflowStartDefaults>(`/api/workflow/definitions/${encodeURIComponent(workflowDefId)}/start-defaults`),
  startWorkflow: (workflowDefId: string, context?: Record<string, string>) =>
    apiFetch<{ instance_id: string }>("/api/workflow/instances", {
      method: "POST",
      body: JSON.stringify({ workflow_def_id: workflowDefId, context: context ?? {} }),
    }),

  getNotifications: () => apiFetch<Notification[]>("/api/notifications"),

  markRead: (ids: string[]) =>
    apiFetch<{ updated: number }>("/api/notifications/mark-read", {
      method: "POST",
      body: JSON.stringify({ ids }),
    }),
  deleteNotification: (id: string) =>
    apiFetch<{ deleted: number }>(`/api/notifications/${id}`, { method: "DELETE" }),
  deleteAllNotifications: () =>
    apiFetch<{ deleted: number }>("/api/notifications", { method: "DELETE" }),

  getAdminMe: () => apiFetch<{ user_id: string; email: string; display_name: string; roles: string[] }>("/api/admin/me"),
  getMe: () => apiFetch<Me>("/api/me"),
  /** A partial update of the caller's own preferences; null resets a key. */
  updateMyPreferences: (patch: { [K in keyof Preferences]?: Preferences[K] | null }) =>
    apiFetch<{ preferences: Preferences }>("/api/me/preferences", { method: "PATCH", body: JSON.stringify(patch) }),
  // Public: no account yet. The sign-up page reads the terms, then registers.
  signupOptions: () => apiFetch<SignupOptions>("/api/signup/options"),
  /** Public: who operates this deployment and which documents it publishes. */
  legal: () => apiFetch<LegalInfo>("/api/legal"),
  legalDocument: (doc: "terms" | "privacy") => apiFetch<LegalDocument>(`/api/legal/documents/${doc}`),
  signup: (body: SignupRequest) => apiFetch<SignupResult>("/api/signup", { method: "POST", body: JSON.stringify(body) }),
  // The plan catalog: read by administrators, written by the platform admin.
  getPlans: () => apiFetch<PlanDef[]>("/api/admin/plans"),
  updatePlan: (key: string, body: Omit<PlanDef, "key" | "updated_at">) =>
    apiFetch<PlanDef>(`/api/admin/plans/${encodeURIComponent(key)}`, { method: "PUT", body: JSON.stringify(body) }),
  adminDormancy: () => apiFetch<DormancyRow[]>("/api/admin/dormancy"),
  getLicense: () => apiFetch<LicenseInfo>("/api/license"),
  /** Install a pasted license key (platform administrators); it is in force at once. */
  installLicense: (key: string) => apiFetch<LicenseInfo>("/api/admin/license", { method: "PUT", body: JSON.stringify({ key }) }),
  /** Remove the key installed in the console: the deployment runs the Community Edition. */
  removeLicense: () => apiFetch<LicenseInfo>("/api/admin/license", { method: "DELETE" }),
  /** Admin › Job limits: the tenant's limits on open Forecasting Engine and AI Advisor jobs. */
  getServiceJobLimits: () => apiFetch<ServiceJobLimits>("/api/admin/service-limits"),
  // What the AI Advisor knows and may do (stage 6).
  getRoleDescription: (roleId: string) => apiFetch<DescriptionWithHistory>(`/api/business-admin/roles/${roleId}/description`),
  setRoleDescription: (roleId: string, description: string) =>
    apiFetch<DescriptionWithHistory>(`/api/business-admin/roles/${roleId}/description`, { method: "PUT", body: JSON.stringify({ description }) }),
  // appId: the model's application when it is not the one open (the Models
  // tab lists every application's models).
  getModelDescription: (modelId: string, appId?: string) =>
    apiFetch<DescriptionWithHistory>(`/api/business-admin/models/${modelId}/description`, { headers: inApp(appId, modelId) }),
  suggestModelDescription: (modelId: string, appId?: string) =>
    apiFetch<{ job_id: string; status: string }>(`/api/business-admin/models/${modelId}/description/suggest`, { method: "POST", headers: inApp(appId, modelId) }),
  getModelDescriptionSuggestion: (modelId: string, jobId: string, appId?: string) =>
    apiFetch<{ status: string; draft?: string; note?: string; progress?: { step?: string } }>(
      `/api/business-admin/models/${modelId}/description/suggest/${jobId}`, { headers: inApp(appId, modelId) }),
  setModelDescription: (modelId: string, description: string, appId?: string) =>
    apiFetch<DescriptionWithHistory>(`/api/business-admin/models/${modelId}/description`,
      { method: "PUT", body: JSON.stringify({ description }), headers: inApp(appId, modelId) }),
  // A model's Business context (D27): its documents, named with its
  // application (My models lists every application's models).
  listAdvisorDocuments: (modelId: string, appId?: string) =>
    apiFetch<AdvisorDocuments>(`/api/business-admin/documents?model_id=${modelId}`, { headers: inApp(appId, modelId) }),
  uploadAdvisorDocument: (path: string, form: FormData, modelId: string, appId?: string) =>
    uploadForm<AdvisorDocuments>(`${path}?model_id=${modelId}`, form, inApp(appId, modelId)),
  updateAdvisorDocument: (id: string, body: { title?: string; model_ids?: string[]; role_ids?: string[]; user_ids?: string[] }, modelId: string, appId?: string) =>
    apiFetch<AdvisorDocuments>(`/api/business-admin/documents/${id}?model_id=${modelId}`, { method: "PATCH", body: JSON.stringify(body), headers: inApp(appId, modelId) }),
  removeAdvisorDocument: (id: string, modelId: string, appId?: string) =>
    apiFetch<AdvisorDocuments>(`/api/business-admin/documents/${id}?model_id=${modelId}`, { method: "DELETE", headers: inApp(appId, modelId) }),
  downloadAdvisorDocument: (id: string, version: number) => apiFetchBlob(`/api/business-admin/documents/${id}/versions/${version}/file`),
  getDeveloperAdvisorKey: (modelId: string) => apiFetch<AdvisorKeySettings>(`/api/developer/advisor-key?model_id=${modelId}`),
  setDeveloperAdvisorKey: (modelId: string, body: AdvisorKeyUpdate) =>
    apiFetch<AdvisorKeySettings>(`/api/developer/advisor-key?model_id=${modelId}`, { method: "PUT", body: JSON.stringify(body) }),
  removeDeveloperAdvisorKey: (modelId: string) => apiFetch<AdvisorKeySettings>(`/api/developer/advisor-key?model_id=${modelId}`, { method: "DELETE" }),
  getTenantAdvisorKey: () => apiFetch<AdvisorKeySettings>("/api/admin/advisor-key"),
  setTenantAdvisorKey: (body: AdvisorKeyUpdate) => apiFetch<AdvisorKeySettings>("/api/admin/advisor-key", { method: "PUT", body: JSON.stringify(body) }),
  removeTenantAdvisorKey: () => apiFetch<AdvisorKeySettings>("/api/admin/advisor-key", { method: "DELETE" }),
  getAdvisorSettings: (modelId: string) => apiFetch<AdvisorSettings>(`/api/developer/advisor-settings?model_id=${modelId}`),
  setAdvisorSettings: (modelId: string, body: { chat_enabled?: boolean; notify_enabled?: boolean; destinations?: AdvisorDestination[] }) =>
    apiFetch<AdvisorSettings>(`/api/developer/advisor-settings?model_id=${modelId}`, { method: "PUT", body: JSON.stringify(body) }),
  // The AI Advisor's chat (stage 7): the caller's own conversations and memory.
  getAdvisorChat: (modelId: string, q?: string) =>
    apiFetch<AdvisorChatState>(`/api/advisor?model_id=${modelId}${q ? `&q=${encodeURIComponent(q)}` : ""}`),
  createAdvisorConversation: (modelId: string) =>
    apiFetch<AdvisorConversation>("/api/advisor/conversations", { method: "POST", body: JSON.stringify({ model_id: modelId }) }),
  getAdvisorConversation: (id: string) => apiFetch<AdvisorThread>(`/api/advisor/conversations/${id}`),
  renameAdvisorConversation: (id: string, title: string) =>
    apiFetch<AdvisorThread>(`/api/advisor/conversations/${id}`, { method: "PATCH", body: JSON.stringify({ title }) }),
  deleteAdvisorConversation: (id: string) => apiFetch<void>(`/api/advisor/conversations/${id}`, { method: "DELETE" }),
  postAdvisorMessage: (id: string, text: string, context?: AdvisorAskContext | null) =>
    apiFetch<AdvisorThread>(`/api/advisor/conversations/${id}/messages`, { method: "POST", body: JSON.stringify({ text, ...(context ? { context } : {}) }) }),
  getAdvisorEvidence: (messageId: string) => apiFetch<{ evidence: AdvisorEvidence[] }>(`/api/advisor/messages/${messageId}/evidence`),
  /** A value proposal's cells as a CSV or Excel file: metric, a column per
   *  dimension (name and code), now, proposed and the change. */
  downloadAdvisorProposalCells: (id: string, format: "csv" | "xlsx") =>
    apiFetchBlob(`/api/advisor/proposals/${id}/cells?format=${format}`),
  actOnAdvisorProposal: (id: string, act: "approve" | "reject" | "done" | "reverse", reason?: string) =>
    apiFetch<{ status: string; note: string; proposal: AdvisorProposal }>(`/api/advisor/proposals/${id}/${act}`,
      { method: "POST", ...(reason ? { body: JSON.stringify({ reason }) } : {}) }),
  /** Outside news for the dashboard of an insights widget (its research
   *  setting on): an investigation for the caller, with web research. */
  startInsightsResearch: (widgetId: string, filters: Record<string, string>) =>
    apiFetch<{ job_id: string; status: string; about: string }>(`/api/dashboard-widgets/${widgetId}/insights/research`, { method: "POST", body: JSON.stringify({ filters }) }),
  getInsightsResearch: (widgetId: string, jobId: string) =>
    apiFetch<{ job_id: string; status: string; kept: number; searches: number; error?: string }>(`/api/dashboard-widgets/${widgetId}/insights/research?job=${jobId}`),
  getAdvisorInsights: (modelId: string, metricIds: string[], filters: Record<string, string>, closed: boolean) =>
    apiFetch<{ insights: AdvisorInsight[] }>(`/api/advisor/insights?model_id=${modelId}&metric_ids=${metricIds.join(",")}` +
      `&filters=${encodeURIComponent(JSON.stringify(filters))}${closed ? "&closed=1" : ""}`),
  actOnAdvisorInsight: (id: string, act: "read" | "acknowledge" | "dismiss" | "resolve" | "reopen", reason?: string) =>
    apiFetch<{ status: string }>(`/api/advisor/insights/${id}/${act}`, { method: "POST", ...(reason ? { body: JSON.stringify({ reason }) } : {}) }),
  giveAdvisorFeedback: (modelId: string, messageId: string, verdict: "helpful" | "not_helpful", reason = "", correction = "") =>
    apiFetch<AdvisorFeedbackItem>("/api/advisor/feedback", { method: "POST",
      body: JSON.stringify({ model_id: modelId, message_id: messageId, verdict, reason, correction }) }),
  deleteAdvisorFeedback: (id: string) => apiFetch<void>(`/api/advisor/feedback/${id}`, { method: "DELETE" }),
  getAdvisorInsightLink: (id: string) => apiFetch<AdvisorInsightLink>(`/api/advisor/insights/${id}/link`),
  answerAdvisorMapping: (id: string, answer: "yes" | "no") =>
    apiFetch<{ status: string }>(`/api/advisor/insights/${id}/mapping`, { method: "POST", body: JSON.stringify({ answer }) }),
  listAdvisorSearches: (modelId: string) => apiFetch<{ searches: AdvisorSearch[] }>(`/api/developer/advisor-searches?model_id=${modelId}`),
  listDeveloperInsights: (modelId: string) => apiFetch<DevAdvisorInsights>(`/api/developer/advisor-insights?model_id=${modelId}`),
  addDeveloperInsight: (modelId: string, body: DevInsightInput) =>
    apiFetch<{ id: string; people: number; skipped: { name: string; reason: string }[] } & DevInsightTold>(
      `/api/developer/advisor-insights?model_id=${modelId}`, { method: "POST", body: JSON.stringify(body) }),
  correctDeveloperInsight: (modelId: string, id: string,
    body: Partial<Pick<DevInsightInput, "kind" | "title" | "body" | "metric_ids" | "members" | "summary" | "action">> & { tell_again?: boolean }) =>
    apiFetch<{ people: number; no_longer_for: { name: string; reason: string }[]; notifications_off: boolean } & DevInsightTold>(
      `/api/developer/advisor-insights/${id}?model_id=${modelId}`, { method: "PATCH", body: JSON.stringify(body) }),
  actOnDeveloperInsight: (modelId: string, id: string, act: "withdraw" | "restore" | "notify", body?: { summary?: string; action?: string }) =>
    apiFetch<{ withdrawn?: number; restored?: number } & DevInsightTold>(
      `/api/developer/advisor-insights/${id}/${act}?model_id=${modelId}`, { method: "POST", ...(body ? { body: JSON.stringify(body) } : {}) }),
  getAdvisorNotifyPref: (modelId: string) => apiFetch<AdvisorNotifyPref>(`/api/advisor/notify-pref?model_id=${modelId}`),
  setAdvisorNotifyPref: (modelId: string, body: { delivery: AdvisorNotifyPref["delivery"]; digest_hour: number; time_zone: string }) =>
    apiFetch<AdvisorNotifyPref>(`/api/advisor/notify-pref?model_id=${modelId}`, { method: "PUT", body: JSON.stringify(body) }),
  getAdvisorMemory: (modelId: string) => apiFetch<AdvisorMemory>(`/api/advisor/memory?model_id=${modelId}`),
  addAdvisorMemory: (modelId: string, kind: string, text: string) =>
    apiFetch<AdvisorMemory>("/api/advisor/memory", { method: "POST", body: JSON.stringify({ model_id: modelId, kind, text }) }),
  updateAdvisorMemory: (id: string, body: { text?: string; state?: "active" | "stopped" | "declined" }) =>
    apiFetch<AdvisorMemoryItem>(`/api/advisor/memory/${id}`, { method: "PATCH", body: JSON.stringify(body) }),
  deleteAdvisorMemory: (id: string) => apiFetch<void>(`/api/advisor/memory/${id}`, { method: "DELETE" }),
  deleteAdvisorName: (id: string) => apiFetch<void>(`/api/advisor/names/${id}`, { method: "DELETE" }),
  getAdvisorActionPolicy: (modelId: string) => apiFetch<AdvisorActionPolicy>(`/api/developer/action-policy?model_id=${modelId}`),
  setAdvisorActionPolicy: (modelId: string, body: { role_id?: string; action: string; mode: AdvisorPolicyMode | ""; limits?: AdvisorPolicyLimits }) =>
    apiFetch<AdvisorActionPolicy>(`/api/developer/action-policy?model_id=${modelId}`, { method: "PUT", body: JSON.stringify(body) }),
  updateServiceJobLimits: (body: { service: string; max_open_per_user: number | null; max_open_per_tenant: number | null }) =>
    apiFetch<ServiceJobLimits>("/api/admin/service-limits", { method: "PUT", body: JSON.stringify(body) }),
  getConnectorSettings: () => apiFetch<ConnectorSettings>("/api/admin/connector-settings"),
  updateConnectorSettings: (body: { chat_writes: boolean }) =>
    apiFetch<ConnectorSettings>("/api/admin/connector-settings", { method: "PUT", body: JSON.stringify(body) }),
  /** The Security check page: the checks run as it is asked. */
  getSecurityCheck: () => apiFetch<SecurityCheckPage>("/api/admin/security-check"),
  // Whether a check that starts to fail is e-mailed too (GET/PUT, the
  // tenant's or, a platform admin with no tenant chosen, the installation's).
  getSecurityAlerts: () => apiFetch<SecurityAlertSettings>("/api/admin/security-alerts"),
  updateSecurityAlerts: (body: { failed_checks_by_email: boolean }) =>
    apiFetch<SecurityAlertSettings>("/api/admin/security-alerts", { method: "PUT", body: JSON.stringify(body) }),
  getSignInPolicy: () => apiFetch<SignInPolicy>("/api/admin/sign-in-policy"),
  updateSignInPolicy: (body: { require_two_step: boolean }) =>
    apiFetch<SignInPolicy>("/api/admin/sign-in-policy", { method: "PUT", body: JSON.stringify(body) }),
  /** Sign-in records, newest first: a tenant's people's, or every account's for a platform administrator. */
  getSignIns: (q: { person?: string; failed?: boolean; before?: string }) => {
    const p = new URLSearchParams();
    if (q.person) p.set("person", q.person);
    if (q.failed) p.set("failed", "1");
    if (q.before) p.set("before", q.before);
    const qs = p.toString();
    return apiFetch<SignInRecordsPage>(`/api/admin/sign-ins${qs ? `?${qs}` : ""}`);
  },
  /** The Security check as a dated report (Enterprise): a CSV, or a page to print. */
  downloadSecurityReport: (format: "csv" | "html") => apiFetchBlob(`/api/admin/security-check/report?format=${format}`),
  confirmSecurityCheck: (key: string, body: { on: string; note: string }) =>
    apiFetch<SecurityCheckPage>(`/api/admin/security-check/${encodeURIComponent(key)}/confirm`, { method: "POST", body: JSON.stringify(body) }),
  getNotificationSettings: () => apiFetch<NotificationSettings>("/api/notifications/settings"),
  updateNotificationSettings: (body: NotificationSettings) =>
    apiFetch<NotificationSettings>("/api/notifications/settings", { method: "PUT", body: JSON.stringify(body) }),
  /** Drops the tenant's own delivery settings so it inherits the deployment's again. */
  clearNotificationSettings: () => apiFetch<NotificationSettings>("/api/notifications/settings", { method: "DELETE" }),
  /** Mails the caller through the deployment's relay; the relay's verdict is the response. */
  sendNotificationTestMail: () => apiFetch<{ sent_to: string }>("/api/notifications/settings/test", { method: "POST" }),
  getSsoSettings: () => apiFetch<SsoSettings>("/api/admin/sso"),
  updateSsoSettings: (body: SsoSettings) => apiFetch<SsoSettings>("/api/admin/sso", { method: "PUT", body: JSON.stringify(body) }),
  removeSso: () => apiFetch<SsoSettings>("/api/admin/sso", { method: "DELETE" }),
  testSsoProvider: (body: { protocol: string; metadata_url: string }) =>
    apiFetch<{ ok: boolean; details?: Record<string, string>; error?: string }>("/api/admin/sso/test", { method: "POST", body: JSON.stringify(body) }),
  listScimTokens: () => apiFetch<ScimToken[]>("/api/admin/scim/tokens"),
  createScimToken: (body: { name: string; default_role?: string; workspace_id?: string }) =>
    apiFetch<ScimToken>("/api/admin/scim/tokens", { method: "POST", body: JSON.stringify(body) }),
  revokeScimToken: (id: string) => apiFetch<{ status: string }>(`/api/admin/scim/tokens/${id}`, { method: "DELETE" }),
  // A tenant's own Google service account (Admin › Connections): private
  // sheets are readable once shared with its address.
  getGoogleServiceAccount: () => apiFetch<GoogleServiceAccount>("/api/developer/integrations/google-service-account"),
  putGoogleServiceAccount: (keyFile: string) =>
    apiFetch<GoogleServiceAccount>("/api/developer/integrations/google-service-account", { method: "PUT", body: JSON.stringify({ key_file: keyFile }) }),
  deleteGoogleServiceAccount: () => apiFetch<GoogleServiceAccount>("/api/developer/integrations/google-service-account", { method: "DELETE" }),
  testGoogleServiceAccount: () => apiFetch<{ status: string; client_email: string }>("/api/developer/integrations/google-service-account/test", { method: "POST" }),
  /** A tenant's AI switch: on, off, or only through chosen providers (every edition). */
  getAIPolicy: () => apiFetch<AIPolicy>("/api/admin/ai-policy"),
  setAIPolicy: (body: { mode: AIPolicy["mode"]; providers: string[] }) =>
    apiFetch<AIPolicy>("/api/admin/ai-policy", { method: "PUT", body: JSON.stringify(body) }),
  getTenantAISettings: () => apiFetch<TenantAISettings>("/api/admin/ai-settings"),
  updateTenantAISettings: (body: TenantAISettings) =>
    apiFetch<TenantAISettings>("/api/admin/ai-settings", { method: "PUT", body: JSON.stringify(body) }),
  testTenantAISettings: (body: Partial<TenantAISettings>) =>
    apiFetch<ProviderProbeResult>("/api/admin/ai-settings/test", { method: "POST", body: JSON.stringify(body) }),
  clearTenantAIKey: () => apiFetch<TenantAISettings>("/api/admin/ai-settings/key", { method: "DELETE" }),
  getAdminTenants: () => apiFetch<AdminTenant[]>("/api/admin/tenants"),
  getAdminUsers: () => apiFetch<AdminUser[]>("/api/admin/users"),
  getAdminAudit: () => apiFetch<AdminAuditEvent[]>("/api/admin/audit"),
  getBranding: () => apiFetch<BrandView>("/api/branding"),
  getAdminBranding: () => apiFetch<Branding>("/api/admin/branding"),
  updateBranding: (body: Branding) => apiFetch<Branding>("/api/admin/branding", { method: "PUT", body: JSON.stringify(body) }),
  removeBranding: () => apiFetch<Branding>("/api/admin/branding", { method: "DELETE" }),
  getUsage: (period: string) => apiFetch<UsageReport>(`/api/admin/usage?period=${encodeURIComponent(period)}`),
  getAuditSettings: () => apiFetch<AuditSettings>("/api/admin/audit/settings"),
  updateAuditSettings: (body: { retention_days: number }) =>
    apiFetch<AuditSettings>("/api/admin/audit/settings", { method: "PUT", body: JSON.stringify(body) }),
  /** Drops the tenant's own retention so it inherits the deployment's again. */
  clearAuditSettings: () => apiFetch<AuditSettings>("/api/admin/audit/settings", { method: "DELETE" }),
  /** Download the audit export; the server names the file. */
  exportAudit: (params: { format: "csv" | "jsonl"; source?: "audit" | "sign_ins"; since?: string; until?: string; category?: string }) => {
    const q = new URLSearchParams({ format: params.format });
    if (params.source && params.source !== "audit") q.set("source", params.source);
    if (params.since) q.set("since", params.since);
    if (params.until) q.set("until", params.until);
    if (params.category) q.set("category", params.category);
    return apiFetchBlob(`/api/admin/audit/export?${q}`);
  },

  // rowLines: the line in the person's file of each data row of csv, when
  // csv was written out of it (the Import Wizard's) — every answer, and the
  // import's history, then names a row by its line in that file.
  // key: the import's Idempotency-Key (newImportKey) — sent again under it,
  // after a 502 or a closed connection, the import is answered from the
  // first and applied once.
  uploadImport: (csv: string, revisionId?: string, importMode?: ImportModeParam, rowLines?: number[], about?: ImportAbout, key?: string) =>
    apiFetch<ImportUploadResult>(
      "/api/import/upload",
      { method: "POST", body: JSON.stringify({ csv, revision_id: revisionId, import_mode: importMode ?? "incremental", row_lines: rowLines, grid_id: about?.gridId, file_name: about?.fileName }),
        ...(key ? { headers: { "Idempotency-Key": key } } : {}) },
    ),
  checkImport: (csv: string, revisionId?: string, rowLines?: number[]) =>
    apiFetch<ImportCheck>("/api/import/upload", { method: "POST", body: JSON.stringify({ csv, revision_id: revisionId, dry_run: true, row_lines: rowLines }) }),
  // Native .xlsx upload — the file is sent as-is (base64) and parsed
  // server-side (column headers map to metric/dimension names there), not
  // transcoded to CSV client-side.
  uploadImportXlsx: (xlsxBase64: string, revisionId?: string, importMode?: ImportModeParam, key?: string) =>
    apiFetch<ImportUploadResult>(
      "/api/import/upload",
      { method: "POST", body: JSON.stringify({ xlsx_base64: xlsxBase64, revision_id: revisionId, import_mode: importMode ?? "incremental" }),
        ...(key ? { headers: { "Idempotency-Key": key } } : {}) },
    ),
  // Server-side fetch of a link-shared Google Sheet as CSV text — Google's
  // export endpoint sends no CORS headers, so the browser cannot fetch it
  // directly. The returned CSV then flows through the normal import path.
  // The Import Wizard's Shape step: a reshape applied to a sample file by
  // the server's own code (POST /api/import/reshape-preview).
  reshapePreview: (body: { csv?: string; xlsx_base64?: string; sheet?: string; reshape: FileReshape }) =>
    apiFetch<{ sheets?: string[]; raw: (string[] | null)[]; header: string[]; rows: string[][]; lines?: number[]; row_count: number }>("/api/import/reshape-preview", {
      method: "POST",
      body: JSON.stringify(body),
    }),
  // A workbook's sheets and one sheet's cells, read by the gateway as the
  // upload reads them — the browser parses no workbook.
  parseWorkbook: (xlsxBase64: string, sheet?: string) =>
    apiFetch<{ sheets: string[]; sheet: string; headers: string[]; rows: string[][] }>("/api/import/parse-workbook", {
      method: "POST",
      body: JSON.stringify({ xlsx_base64: xlsxBase64, ...(sheet ? { sheet } : {}) }),
    }),
  // The given rows (header first) as a one-sheet .xlsx, written by the gateway.
  importTemplateWorkbook: (rows: (string | number)[][], filename?: string) =>
    apiFetchBlob("/api/import/template-workbook", { rows, ...(filename ? { filename } : {}) }),
  fetchSheetPreview: (sheetUrl: string) =>
    apiFetch<{ csv: string; spreadsheet_id: string; gid: string }>("/api/import/sheets/fetch", {
      method: "POST",
      body: JSON.stringify({ sheet_url: sheetUrl }),
    }),
  // revisionId: the history of that revision's model (the Build working
  // revision's), not the application's default model's.
  /** The newest imports: 20, or limit (at most 200). */
  getImportJobs: (revisionId?: string, limit?: number) => {
    const q = new URLSearchParams();
    if (revisionId) q.set("revision_id", revisionId);
    if (limit) q.set("limit", String(limit));
    const qs = q.toString();
    return apiFetch<ImportJob[]>(`/api/import/jobs${qs ? `?${qs}` : ""}`);
  },
  deleteImportJob: (id: string) =>
    apiFetch<{ status: string }>(`/api/import/jobs/${id}`, { method: "DELETE" }),

  listFormMappings: (revisionId?: string) =>
    apiFetch<FormMetricMapping[]>(`/api/developer/form-integrations${revisionId ? `?revision_id=${encodeURIComponent(revisionId)}` : ""}`),
  createFormMapping: (body: Omit<FormMetricMapping, "id">, revisionId?: string) =>
    apiFetch<{ id: string; typed_set_aside?: number }>(`/api/developer/form-integrations${revisionId ? `?revision_id=${encodeURIComponent(revisionId)}` : ""}`, { method: "POST", body: JSON.stringify(body) }),
  // typed_set_aside: the target metric's cells holding a typed value, set
  // aside now that records feed it (on create, and on a new target).
  updateFormMapping: (id: string, body: Omit<FormMetricMapping, "id">) =>
    apiFetch<{ status: string; typed_set_aside?: number }>(`/api/developer/form-integrations/${id}`, { method: "PATCH", body: JSON.stringify(body) }),
  deleteFormMapping: (id: string) =>
    apiFetch<{ status: string }>(`/api/developer/form-integrations/${id}`, { method: "DELETE" }),
  backfillFormMapping: (id: string) =>
    apiFetch<SyncResult>(`/api/developer/form-integrations/${id}/backfill`, { method: "POST" }),
  previewFormMapping: (id: string) =>
    apiFetch<FormRecordPosting[]>(`/api/developer/form-integrations/${id}/preview`),

  listDevIntegrations: (revisionId?: string) =>
    apiFetch<IntegrationDef[]>(`/api/developer/integrations${revisionId ? `?revision_id=${encodeURIComponent(revisionId)}` : ""}`),
  createIntegration: (body: { name: string; type: string; target_type: string; target_id: string; status?: string; tags?: string[] }, revisionId?: string) =>
    apiFetch<{ id: string }>(`/api/developer/integrations${revisionId ? `?revision_id=${encodeURIComponent(revisionId)}` : ""}`, { method: "POST", body: JSON.stringify(body) }),
  updateIntegration: (id: string, body: { name: string; target_type: string; target_id: string; status?: string; tags?: string[] }) =>
    apiFetch<{ status: string }>(`/api/developer/integrations/${id}`, { method: "PATCH", body: JSON.stringify(body) }),
  deleteIntegration: (id: string) =>
    apiFetch<{ status: string }>(`/api/developer/integrations/${id}`, { method: "DELETE" }),
  getInfraNodes: () => apiFetch<InfraNode[]>("/api/admin/infra/nodes"),
  listIntegrationRuns: (id: string) =>
    apiFetch<IntegrationRun[]>(`/api/developer/integrations/${id}/runs`),
  // A dimension file imports whole: a refusal (422) lists each failing row
  // by its line in the person's file (rowLines).
  // notices: a property the file declared again, whose name members not in
  // the file already held values under — formulas read those now.
  importDimensionMembers: (dimensionId: string, csv: string, about?: ImportAbout, rowLines?: number[]) =>
    apiFetch<{ rows_imported: number; error_rows: number; notices?: string[] }>("/api/import/dimension-members", {
      method: "POST",
      body: JSON.stringify({ dimension_id: dimensionId, csv, file_name: about?.fileName, row_lines: rowLines }),
    }),
  createExportIntegration: (body: { name: string; target_id: string; status?: string; tags?: string[]; config: ExportSpec }, revisionId?: string) =>
    apiFetch<{ id: string }>(`/api/developer/integrations${revisionId ? `?revision_id=${encodeURIComponent(revisionId)}` : ""}`, {
      method: "POST", body: JSON.stringify({ ...body, type: "file_export", target_type: "grid" }),
    }),
  previewExport: (body: { target_id: string; name?: string; config: ExportSpec; rows?: number }) =>
    apiFetch<ExportPreview>("/api/developer/integrations/export-preview", { method: "POST", body: JSON.stringify(body) }),
  // The file is built for the caller, from their own view of the grid.
  /** bar: the dashboard's selector bar (dimension id → member code); an
   *  export that follows the selector is narrowed to it. */
  downloadIntegrationExport: (id: string, bar?: Record<string, string>) =>
    apiFetchBlob(`/api/integrations/${encodeURIComponent(id)}/export${bar && Object.keys(bar).length ? `?bar=${encodeURIComponent(JSON.stringify(bar))}` : ""}`),
  aiListConversions: (sessionId: string) => apiFetch<AIConversion[]>(`/api/ai/sessions/${sessionId}/conversions`),
  aiDownloadConversion: (sessionId: string, id: string, format: "csv" | "xlsx") =>
    apiFetchBlob(`/api/ai/sessions/${sessionId}/conversions/${encodeURIComponent(id)}?format=${format}`),
  updateIntegrationConfig: (id: string, config: Record<string, unknown>) =>
    apiFetch<{ status: string }>(`/api/developer/integrations/${id}/config`, { method: "PATCH", body: JSON.stringify({ config }) }),
  listIntegrationTemplates: () => apiFetch<IntegrationTemplate[]>("/api/developer/integration-templates"),
  saveIntegrationTemplate: (integrationId: string, name?: string) =>
    apiFetch<{ id: string }>("/api/developer/integration-templates", { method: "POST", body: JSON.stringify({ integration_id: integrationId, name }) }),
  useIntegrationTemplate: (templateId: string, name: string, revisionId?: string) =>
    apiFetch<{ id: string }>(`/api/developer/integration-templates/${templateId}/use${revisionId ? `?revision_id=${encodeURIComponent(revisionId)}` : ""}`, {
      method: "POST", body: JSON.stringify({ name }),
    }),
  deleteIntegrationTemplate: (templateId: string) =>
    apiFetch<{ status: string }>(`/api/developer/integration-templates/${templateId}`, { method: "DELETE" }),
  listIntegrations: (revisionId?: string) =>
    apiFetch<IntegrationDef[]>(`/api/integrations${revisionId ? `?revision_id=${encodeURIComponent(revisionId)}` : ""}`),
  // A csv_import run carries its file — CSV text, or a workbook as
  // xlsx_base64 (+ sheet); google_sheets ones carry no body — the server
  // re-fetches the configured sheet at run time. The integration's saved
  // column map is applied server-side, so a file of metric and member names
  // runs as it is. mapped: the csv is the Import Wizard's, already shaped and
  // mapped by its own steps, so the saved reshape and column map are not
  // applied a second time (they would read the model's names as source
  // columns). key: the run's Idempotency-Key (useImportKey) — sent again
  // under it, a run into a grid or a table is answered from the first and
  // loads nothing.
  runIntegration: (id: string, file?: string | { csv?: string; xlsx_base64?: string; sheet?: string; parameters?: Record<string, string> }, rowLines?: number[], about?: ImportAbout, mapped?: boolean, key?: string) =>
    apiFetch<{ rows_imported: number; rows_replaced?: number; rows_updated?: number; rows_unchanged?: number; values_imported?: number; error_rows: number; errors?: ImportRowError[]; notices?: string[]; replayed?: boolean }>(`/api/integrations/${id}/run`, {
      method: "POST",
      body: JSON.stringify({ ...(typeof file === "string" ? { csv: file } : (file ?? {})), ...(rowLines ? { row_lines: rowLines } : {}), ...(about?.fileName ? { file_name: about.fileName } : {}), ...(mapped ? { mapped: true } : {}) }),
      ...(key ? { headers: { "Idempotency-Key": key } } : {}),
    }),
  checkIntegrationRun: (id: string, csv: string, rowLines?: number[], mapped?: boolean) =>
    apiFetch<ImportCheck>(`/api/integrations/${id}/run?dry_run=true`, { method: "POST", body: JSON.stringify({ csv, row_lines: rowLines, ...(mapped ? { mapped: true } : {}) }) }),

  getDimensions: () => apiFetch<DevDimension[]>("/api/dimensions"),
  listForms: (revisionId?: string) =>
    apiFetch<FormDef[]>(`/api/forms${revisionId ? `?revision_id=${encodeURIComponent(revisionId)}` : ""}`),
  createForm: (body: { name: string; label: string; fields: FormField[]; own_records_only?: boolean } & TableSettings, revisionId?: string) =>
    apiFetch<FormDef>(`/api/forms${revisionId ? `?revision_id=${encodeURIComponent(revisionId)}` : ""}`, { method: "POST", body: JSON.stringify(body) }),
  updateForm: (id: string, body: { name: string; label: string; fields: FormField[]; own_records_only?: boolean } & TableSettings) =>
    apiFetch<{ status: string; codes_assigned?: number; status_field_changed?: boolean }>(`/api/forms/${id}`, { method: "PATCH", body: JSON.stringify(body) }),
  deleteForm: (id: string) =>
    apiFetch<{ status: string }>(`/api/forms/${id}`, { method: "DELETE" }),
  listRecords: (formId: string) => apiFetch<FormRecord[]>(`/api/forms/${formId}/records`),
  /** The records query: a filtered, searched, sorted page of records, or totals. */
  // Polled every two seconds by the records widgets: an unchanged answer comes
  // back as a 304 and is not worked out again (apiFetchRevalidated,
  // records_change_scope.go).
  queryRecords: (formId: string, query: RecordsQuery) =>
    apiFetchRevalidated<RecordsQueryResult>(`/api/forms/${formId}/records/query`, undefined, JSON.stringify(query)),
  // Without a status the server creates a draft — or, in a table without a
  // status field, a record without one.
  createRecord: (formId: string, data: Record<string, unknown>, revisionId?: string, status?: string) =>
    apiFetch<FormRecord>(`/api/forms/${formId}/records`, { method: "POST", body: JSON.stringify({ data, revision_id: revisionId, status }) }),
  /** expectedUpdatedAt (the record's updated_at as read): a record someone changed since is not written over (409). */
  updateRecord: (recordId: string, change: FormRecordChange, expectedUpdatedAt?: string) =>
    apiFetch<{ status: string; record?: FormRecord }>(`/api/records/${recordId}`, { method: "PUT", body: JSON.stringify({ data: change.data, status: change.status, expected_updated_at: expectedUpdatedAt }) }),
  /** Copies of records with a date field moved (POST /api/forms/{id}/records/copy). */
  copyRecords: (formId: string, recordIds: string[], field: string, value: string) =>
    apiFetch<{ status: string; copied: number }>(`/api/forms/${formId}/records/copy`, { method: "POST", body: JSON.stringify({ record_ids: recordIds, field, value }) }),
  syncForm: (formId: string) =>
    apiFetch<SyncResult>(`/api/forms/${formId}/sync`, { method: "POST" }),
  deleteRecord: (recordId: string) =>
    apiFetch<{ status: string; deleted?: number; cleared?: number }>(`/api/records/${recordId}`, { method: "DELETE" }),
  /** Deletes records at once, all or none (POST /api/records/delete), recalculating once; dryRun only checks. deleted counts the records the delete rules take with them too. */
  deleteRecords: (recordIds: string[], dryRun = false) =>
    apiFetch<{ status: string; deleted: number; cleared?: number }>(`/api/records/delete`, { method: "POST", body: JSON.stringify({ ids: recordIds, dry_run: dryRun }) }),
  /** One record, as the caller may see it (404 when they may not). */
  getRecord: (recordId: string) => apiFetch<FormRecord>(`/api/records/${recordId}`),
  /** What deleting a record would do: refused, or the records deleted or cleared with it. */
  recordDeletePlan: (recordId: string) => apiFetch<RecordDeletePlan>(`/api/records/${recordId}/delete-plan`),
  /** The records of other tables naming a record of a table that keeps a dimension. */
  recordRelated: (recordId: string) => apiFetch<{ related: RelatedRecords[] }>(`/api/records/${recordId}/related`),
  /** A board's columns for the viewer: the choices of a select field, or the leaf members of a dimension field in order. */
  boardColumns: (formId: string, field: string, colorProperty?: string) =>
    apiFetch<{ columns: BoardColumn[] }>(`/api/forms/${formId}/board-columns?field=${encodeURIComponent(field)}${colorProperty ? `&color_property=${encodeURIComponent(colorProperty)}` : ""}`),
  /** What a record form offers beyond its fields: each person field's people (names only), the names of the people records name, and the members each dimension field no longer offers. */
  recordChoices: (formId: string) => apiFetch<RecordChoices>(`/api/forms/${formId}/choices`),
  /** The changes of a record's history fields, oldest first. */
  recordHistory: (recordId: string) => apiFetch<{ history: RecordHistoryEntry[] }>(`/api/records/${recordId}/history`),

  // Exports this form's records — one row per record, field names as columns
  // (plus id/status/created_at) — the shape importFormRecords/
  // importFormRecordsXlsx expect back.
  // Given a query (without totals), the export holds what it matches, in its order.
  exportFormRecords: (formId: string, format: "csv" | "xlsx" = "xlsx", query?: RecordsQuery) =>
    apiFetchBlob(`/api/forms/${formId}/export?format=${format}${query ? `&query=${encodeURIComponent(JSON.stringify(query))}` : ""}`),
  // replaceBy: the field whose values the file replaces (IntegrationDef
  // config.replace_by); omitted, the file's records are added.
  // key: the import's Idempotency-Key (newImportKey), as for uploadImport.
  // matchBy: the field each row's record is found by (match_by, O044): a
  // row updates the record holding its value. Exclusive with replaceBy.
  importFormRecords: (formId: string, csv: string, rowLines?: number[], about?: ImportAbout, replaceBy?: string, key?: string, matchBy?: string) =>
    apiFetch<{ status: string; records_created: number; records_updated?: number; records_unchanged?: number; records_replaced?: number; job_id?: string; replayed?: boolean }>(`/api/forms/${formId}/import`, {
      method: "POST",
      body: JSON.stringify({ csv, row_lines: rowLines, file_name: about?.fileName, ...(replaceBy ? { replace_by: replaceBy } : {}), ...(matchBy ? { match_by: matchBy } : {}) }),
      ...(key ? { headers: { "Idempotency-Key": key } } : {}),
    }),
  checkFormRecords: (formId: string, csv: string, rowLines?: number[], replaceBy?: string, matchBy?: string) =>
    apiFetch<ImportCheck>(`/api/forms/${formId}/import`, { method: "POST", body: JSON.stringify({ csv, dry_run: true, row_lines: rowLines, ...(replaceBy ? { replace_by: replaceBy } : {}), ...(matchBy ? { match_by: matchBy } : {}) }) }),
  importFormRecordsXlsx: (formId: string, xlsxBase64: string) =>
    apiFetch<{ status: string; records_created: number }>(`/api/forms/${formId}/import`, {
      method: "POST",
      body: JSON.stringify({ xlsx_base64: xlsxBase64 }),
    }),

  /** withIds: metrics deleted together with this one (they may read each other). */
  deleteMetric: (id: string, withIds: string[] = []) =>
    apiFetch<{ status: string }>(`/api/developer/metrics/${id}${withIds.length ? `?with=${encodeURIComponent(withIds.join(","))}` : ""}`, { method: "DELETE" }),
  updateMetric: (id: string, body: { name: string; label?: string; formula: string; agg_rule?: string; agg_numerator_metric_id?: string; agg_denominator_metric_id?: string; format?: string; format_decimals?: number; format_currency?: string; blank_as_zero?: boolean; time_summary?: TimeSummary; tags?: string[]; picklist_dimension_id?: string; picklist_allow_parents?: boolean; highlight_rules?: HighlightRule[];
    closed_when?: ClosedRule[]; input_rules?: InputRules; dimension_rules?: Record<string, TotalRule>; row_style?: RowStyle; approval_watch?: boolean; is_input?: boolean; drop_values?: boolean }) =>
    apiFetch<{ status: string; recalc: Array<{ revision_id: string; metric: string; value: number | null }>; warnings?: ModelCheckFinding[] }>(
      `/api/developer/metrics/${id}`, { method: "PATCH", body: JSON.stringify(body) }),

  getReconciliation: (revisionId: string) =>
    apiFetch<{ reconciliation: Reconciliation; recalculation: boolean }>(`/api/developer/reconciliation?revision_id=${encodeURIComponent(revisionId)}`),
  putReconciliationWorkbook: (revisionId: string, fileName: string, dataBase64: string) =>
    apiFetch<{ file_name: string; sheets: string[]; workbook_size: number }>("/api/developer/reconciliation/workbook", { method: "PUT", body: JSON.stringify({ revision_id: revisionId, file_name: fileName, data_base64: dataBase64 }) }),
  putReconciliationMap: (revisionId: string, map: unknown, cases: unknown) =>
    apiFetch<{ saved: boolean }>("/api/developer/reconciliation/map", { method: "PUT", body: JSON.stringify({ revision_id: revisionId, map, cases }) }),
  proposeReconciliationMap: (revisionId: string) =>
    apiFetch<{ map: Reconciliation["map"]; notes: string[] }>("/api/developer/reconciliation/propose", { method: "POST", body: JSON.stringify({ revision_id: revisionId }) }),
  runReconciliation: (revisionId: string) =>
    apiFetch<{ status: string }>("/api/developer/reconciliation/run", { method: "POST", body: JSON.stringify({ revision_id: revisionId }) }),
  downloadReconciliationCSV: (revisionId: string) =>
    apiFetchBlob(`/api/developer/reconciliation/differences.csv?revision_id=${encodeURIComponent(revisionId)}`),
  getModelCheck: (revisionId?: string) =>
    apiFetch<ModelCheckReport>(`/api/developer/model-check${revisionId ? `?revision_id=${encodeURIComponent(revisionId)}` : ""}`),
  ignoreModelCheckFinding: (revisionId: string, key: string, reason: string) =>
    apiFetch<{ ignored: boolean }>("/api/developer/model-check/ignores", { method: "PUT", body: JSON.stringify({ revision_id: revisionId, key, reason }) }),
  unignoreModelCheckFinding: (revisionId: string, key: string) =>
    apiFetch<{ ignored: boolean }>(`/api/developer/model-check/ignores?revision_id=${encodeURIComponent(revisionId)}&key=${encodeURIComponent(key)}`, { method: "DELETE" }),

  createDimension: (body: { name: string; agg_rule?: string; revision_id?: string; parent_dimension_id?: string | null; dimension_type: DimensionType; time_granularity?: TimeGranularity; fiscal_year_start_month?: number; tags?: string[];
    source_dimension_id?: string; source_property?: string; derive_members?: boolean }) =>
    apiFetch<{ id: string; status: string; derived_members?: string[] }>("/api/developer/dimensions", { method: "POST", body: JSON.stringify(body) }),
  // A partial update: a field left out keeps its value; parent_dimension_id: null detaches,
  // source_dimension_id: null clears a property grouping.
  updateDimension: (id: string, body: { name?: string; label?: string; agg_rule?: string; parent_dimension_id?: string | null; tags?: string[];
    source_dimension_id?: string | null; source_property?: string; derive_members?: boolean; business_maintained?: boolean; editor_roles?: string[]; format_property?: string }) =>
    apiFetch<{ status: string; derived_members?: string[] }>(`/api/developer/dimensions/${id}`, { method: "PATCH", body: JSON.stringify(body) }),
  deleteDimension: (id: string) =>
    apiFetch<{ status: string }>(`/api/developer/dimensions/${id}`, { method: "DELETE" }),
  addDimMember: (dimId: string, body: { code: string; label: string; parent_member_id?: string; period_start?: string; period_end?: string; formula?: string }) =>
    apiFetch<{ id: string }>(`/api/developer/dimensions/${dimId}/members`, { method: "POST", body: JSON.stringify(body) }),
  generateDimPeriods: (dimId: string, body: { start: string; end: string; parent_member_id?: string }) =>
    apiFetch<{ created: number }>(`/api/developer/dimensions/${dimId}/members/generate`, { method: "POST", body: JSON.stringify(body) }),
  updateDimMember: (dimId: string, memberId: string, body: { code: string; label: string; parent_member_id?: string | null; period_start?: string; period_end?: string; properties?: Record<string, string>; formula?: string }) =>
    apiFetch<{ status: string }>(`/api/developer/dimensions/${dimId}/members/${memberId}`, { method: "PATCH", body: JSON.stringify(body) }),
  deleteDimMember: (dimId: string, memberId: string) =>
    apiFetch<{ status: string }>(`/api/developer/dimensions/${dimId}/members/${memberId}`, { method: "DELETE" }),
  // Sets the order of one parent's children (null = the roots): memberIds must
  // be exactly those children, each once. The server then renumbers the whole
  // dimension's sort_order in tree order. Like the other member edits, the
  // dimension id already fixes the revision; the working revision, when
  // known, travels as ?revision_id= the way getDevDimensions sends it.
  reorderDimensionMembers: (dimensionId: string, parentMemberId: string | null, memberIds: string[], revisionId?: string) =>
    apiFetch<{ status: string }>(
      `/api/developer/dimensions/${dimensionId}/members/order${revisionId ? `?revision_id=${encodeURIComponent(revisionId)}` : ""}`,
      { method: "PUT", body: JSON.stringify({ parent_member_id: parentMemberId, member_ids: memberIds }) }),

  listDimProperties: (dimId: string) =>
    apiFetch<DimProperty[]>(`/api/developer/dimensions/${dimId}/properties`),
  // existing_values: members that already held a value under the name
  // (kept from a declaration deleted before, or set before) — formulas read
  // them now; notice says so, and the panel offers to clear them.
  addDimProperty: (dimId: string, body: { name: string; data_type: string; label?: string }) =>
    apiFetch<{ id: string; existing_values?: number; notice?: string }>(`/api/developer/dimensions/${dimId}/properties`, { method: "POST", body: JSON.stringify(body) }),
  // clear_values removes the property's value from every member.
  updateDimProperty: (dimId: string, propId: string, body: { name?: string; data_type?: string; label?: string; clear_values?: boolean }) =>
    apiFetch<{ status: string; values_cleared?: number }>(`/api/developer/dimensions/${dimId}/properties/${propId}`, { method: "PATCH", body: JSON.stringify(body) }),
  deleteDimProperty: (dimId: string, propId: string) =>
    apiFetch<{ status: string }>(`/api/developer/dimensions/${dimId}/properties/${propId}`, { method: "DELETE" }),

  formulaRefs: (formulaStr: string) =>
    apiFetch<{ refs: string[]; error?: string }>("/api/formula/refs", { method: "POST", body: JSON.stringify({ formula: formulaStr }) }),

  deleteAutomationRule: (ruleId: string) =>
    apiFetch<{ status: string }>(`/api/automation/rules/${ruleId}`, { method: "DELETE" }),
  updateAutomationRule: (ruleId: string, body: { name?: string; description?: string; trigger_type?: string; workflow_name?: string; workflow_def_id?: string; source_form_id?: string; source_grid_id?: string; source_integration_id?: string; enabled?: boolean; cron_expr?: string; timezone?: string; misfire_policy?: string; fires_on_import?: boolean; watch_fields?: string[]; action?: "workflow" | "forecast" | "optimise" | "advisor"; forecast?: ForecastDefinition; optimisation?: OptimisationAutomationDefinition; advisor?: AdvisorRuleSettings; trigger_config?: TriggerConfig }) =>
    apiFetch<AutomationRule>(`/api/automation/rules/${ruleId}`, { method: "PATCH", body: JSON.stringify(body) }),

  // Answers the same whether the address already had an account (which is
  // then only given the role, in a workspace) or not. Only the reply is
  // alike: the refreshed users list shows an existing account as it is,
  // and a role or workspace left out is refused only
  // for an existing account.
  // A deployment with no e-mail returns a new account's temporary_password
  // instead of inviting it: shown once, to be handed over. Elsewhere a
  // platform admin asks for one with temporary_password (a demo account).
  // tenantId addresses another tenant than the console's (X-Tenant-Id): a
  // tenant just created, whose database holds its workspace.
  createAdminUser: (body: { email: string; first_name: string; last_name: string; role: string; workspace_id?: string; temporary_password?: boolean }, tenantId?: string) =>
    apiFetch<{ id: string; status: string; invited?: boolean; temporary_password?: string }>("/api/admin/users", {
      method: "POST", body: JSON.stringify(body), ...(tenantId ? { headers: { "X-Tenant-Id": tenantId } } : {}) }),
  resendAdminUserInvite: (id: string) =>
    apiFetch<{ status: string; email: string }>(`/api/admin/users/${id}/invite`, { method: "POST" }),
  issueAdminUserTemporaryPassword: (id: string) =>
    apiFetch<{ status: string; email: string; temporary_password: string }>(`/api/admin/users/${id}/temporary-password`, { method: "POST" }),
  // Removes every role and grant the account holds in the caller's tenant —
  // for an account that belongs to another tenant or none. An account with no
  // tenant whose developer role those grants were the last to narrow also
  // loses that role, listed in revoked (AccessRemovalResult).
  removeAdminUserFromTenant: (id: string) =>
    apiFetch<AccessRemovalResult>(`/api/admin/users/${id}/tenant-access`, { method: "DELETE" }),
  updateAdminUser: (id: string, body: { email: string; display_name: string }) =>
    apiFetch<{ status: string }>(`/api/admin/users/${id}`, { method: "PATCH", body: JSON.stringify(body) }),
  getAdminWorkspaces: () => apiFetch<AdminWorkspace[]>("/api/admin/workspaces"),
  addAdminUserRole: (id: string, role: string, workspaceId?: string) =>
    apiFetch<{ status: string }>(`/api/admin/users/${id}/roles`, { method: "POST", body: JSON.stringify({ role, workspace_id: workspaceId ?? "" }) }),
  removeAdminUserRole: (id: string, role: string, workspaceId?: string) =>
    apiFetch<{ status: string }>(`/api/admin/users/${id}/roles/${role}${workspaceId ? `?workspace_id=${workspaceId}` : ""}`, { method: "DELETE" }),
  deleteAdminUser: (id: string) =>
    apiFetch<{ status: string }>(`/api/admin/users/${id}`, { method: "DELETE" }),
  // A person's personal API tokens and stopping one (O140) — where
  // permissions.disable says. With a database per tenant a stopped token
  // goes on in the person's other tenants (scope "tenant").
  // The outcome of a run the caller started (a REST API or model-link run
  // queued from a dashboard button, O109).
  getMyIntegrationRun: (runId: string) =>
    apiFetch<{ id: string; status: string; finished: boolean; records_written: number; records_skipped: number; message?: string; error_code?: string }>(`/api/integration-runs/${runId}`),
  addTenantGettingStarted: (tenantId: string) =>
    apiFetch<{ application_id: string; model_id: string }>(`/api/admin/tenants/${tenantId}/getting-started`, { method: "POST" }),
  listAdminUserApiTokens: (id: string) =>
    apiFetch<AdminApiToken[]>(`/api/admin/users/${id}/api-tokens`),
  revokeAdminUserApiToken: (id: string, tokenId: string) =>
    apiFetch<{ revoked: boolean; scope: "tenant" | "token" }>(`/api/admin/users/${id}/api-tokens/${tokenId}`, { method: "DELETE" }),
  // Suspend an account (it cannot sign in; roles and data stay), or let it
  // sign in again — where permissions.disable says.
  setAdminUserEnabled: (id: string, enabled: boolean) =>
    apiFetch<{ status: string; disabled: boolean }>(`/api/admin/users/${id}/${enabled ? "enable" : "disable"}`, { method: "POST" }),
  // A lost phone: the account's authenticator apps and passkeys are removed,
  // where permissions.reset_two_step says.
  resetAdminUserTwoStep: (id: string) =>
    apiFetch<{ status: string; removed: number }>(`/api/admin/users/${id}/two-step`, { method: "DELETE" }),
  grantUserAppAccess: (id: string, appId: string) =>
    apiFetch<{ status: string }>(`/api/admin/users/${id}/access/apps/${appId}`, { method: "POST" }),
  revokeUserAppAccess: (id: string, appId: string) =>
    apiFetch<AccessRemovalResult>(`/api/admin/users/${id}/access/apps/${appId}`, { method: "DELETE" }),
  grantUserModelAccess: (id: string, modelId: string) =>
    apiFetch<{ status: string }>(`/api/admin/users/${id}/access/models/${modelId}`, { method: "POST" }),
  revokeUserModelAccess: (id: string, modelId: string) =>
    apiFetch<AccessRemovalResult>(`/api/admin/users/${id}/access/models/${modelId}`, { method: "DELETE" }),
  // getting_started (default on) installs the tour and the role guides, as
  // sign-up does; join makes the tenant the caller's own, with every tenant
  // role (only when Me.join_new_tenant).
  createAdminTenant: (body: { name: string; plan: string; getting_started?: boolean; join?: boolean }) =>
    apiFetch<{ id: string; workspace_id: string; application_id?: string; model_id?: string }>("/api/admin/tenants", { method: "POST", body: JSON.stringify(body) }),
  // name renames; the plan is the platform admin's to change.
  updateAdminTenant: (id: string, body: { name?: string; plan?: string }) =>
    apiFetch<{ status: string }>(`/api/admin/tenants/${id}`, { method: "PATCH", body: JSON.stringify(body) }),
  deleteAdminTenant: (id: string) =>
    apiFetch<{ status: string }>(`/api/admin/tenants/${id}`, { method: "DELETE" }),
  createAdminApplication: (body: { customer_id: string; name: string; mode: string }) =>
    apiFetch<{ id: string }>("/api/admin/applications", { method: "POST", body: JSON.stringify(body) }),
  // Rename an application or change its description; a field left out stays.
  updateAdminApplication: (id: string, body: { name?: string; description?: string }) =>
    apiFetch<{ status: string }>(`/api/admin/applications/${id}`, { method: "PATCH", body: JSON.stringify(body) }),
  deleteAdminApplication: (id: string) =>
    apiFetch<{ status: string }>(`/api/admin/applications/${id}`, { method: "DELETE" }),
  createAdminModel: (body: { application_id: string; name: string; storage_type: string }) =>
    apiFetch<{ id: string }>("/api/admin/models", { method: "POST", body: JSON.stringify(body) }),
  // Rename a model or change its description; a field left out stays.
  updateAdminModel: (id: string, body: { name?: string; description?: string }) =>
    apiFetch<{ status: string }>(`/api/admin/models/${id}`, { method: "PATCH", body: JSON.stringify(body) }),
  deleteAdminModel: (id: string) =>
    apiFetch<{ status: string }>(`/api/admin/models/${id}`, { method: "DELETE" }),
  setActiveRevision: (modelId: string, body: { revision_name: string }) =>
    apiFetch<{ status: string }>(`/api/admin/models/${modelId}/active-revision`, { method: "PUT", body: JSON.stringify(body) }),
  listDevPersonas: () => apiFetch<DevPersona[]>("/api/dev/personas"),

  // Model export/import — tenant_admin only (403 for every other role).
  // includeData=false exports definitions only (no entered values, no form records).
  exportModel: (modelId: string, revisionId?: string, includeData = true) =>
    apiFetch<ModelExportPackage>(`/api/admin/models/${modelId}/export${exportQuery(revisionId, includeData)}`),
  importModel: (body: { application_id: string; model_name?: string; revision_name?: string; package: ModelExportPackage }) =>
    // notes: what the import left out of the package, one each (absent when nothing was).
    apiFetch<{ model_id: string; revision_id: string; notes?: string[] }>("/api/admin/models/import", { method: "POST", body: JSON.stringify(body) }),

  createAdminRevision: (body: { model_id: string; name: string }) =>
    apiFetch<{ id: string }>("/api/admin/revisions", { method: "POST", body: JSON.stringify({ ...body, description: "" }) }),
  deleteAdminRevision: (id: string) =>
    apiFetch<{ status: string }>(`/api/admin/revisions/${id}`, { method: "DELETE" }),

  listAutomationRules: (revisionId?: string) => apiFetch<AutomationRule[]>(`/api/automation/rules${revisionId ? `?revision_id=${encodeURIComponent(revisionId)}` : ""}`),
  createAutomationRule: (body: { name: string; description: string; trigger_type: string; workflow_name: string; workflow_def_id?: string; source_form_id?: string; source_grid_id?: string; source_integration_id?: string; cron_expr?: string; timezone?: string; misfire_policy?: string; fires_on_import?: boolean; watch_fields?: string[]; action?: "workflow" | "forecast" | "optimise" | "advisor"; forecast?: ForecastDefinition; optimisation?: OptimisationAutomationDefinition; advisor?: AdvisorRuleSettings; trigger_config?: TriggerConfig }, revisionId?: string) =>
    apiFetch<AutomationRule>(`/api/automation/rules${revisionId ? `?revision_id=${encodeURIComponent(revisionId)}` : ""}`, { method: "POST", body: JSON.stringify(body) }),
  triggerRule: (ruleId: string, payload?: Record<string, string>) =>
    apiFetch<Execution>(`/api/automation/trigger/${ruleId}`, { method: "POST", body: JSON.stringify({ payload: payload ?? {} }) }),
  listExecutions: () => apiFetch<Execution[]>("/api/automation/executions"),
  // Stops a running instance: its open steps are withdrawn, it and its
  // execution read "cancelled", and its assignees and starter are told.
  getTimeWindow: (revisionId: string, w: TimeWindow) =>
    apiFetch<{ codes: string[] | null }>(`/api/time-window?${new URLSearchParams({ revision_id: revisionId, dimension_id: w.dimension_id, from_metric_id: w.from_metric_id, periods: String(w.periods), before: String(w.before ?? 0) })}`),
  freezeBAValues: (body: { pairs: { from: string; to: string }[]; at?: Record<string, string>; dry_run?: boolean }) =>
    apiFetch<{ cells: number; dry_run: boolean; values?: { to: string; members: Record<string, string>; value: number }[] }>("/api/business-admin/freeze-values", { method: "POST", body: JSON.stringify(body) }),
  // ── Forecasting Engine ──
  servicesStatus: () => apiFetch<Record<string, ServiceStatusInfo>>("/api/services/status"),
  forecastWidgetSetup: (widgetId: string) => apiFetch<ForecastWidgetSetup>(`/api/dashboard-widgets/${widgetId}/forecast`),
  forecastWidgetRuns: (widgetId: string) => apiFetch<{ runs: ServiceJob[] }>(`/api/dashboard-widgets/${widgetId}/forecast/runs`),
  startForecastWidgetRun: (widgetId: string, body: ForecastRunRequest) =>
    apiFetch<ServiceJob>(`/api/dashboard-widgets/${widgetId}/forecast/runs`, { method: "POST", body: JSON.stringify(body) }),
  forecastWidgetRun: (widgetId: string, jobId: string) => apiFetch<ServiceJob>(`/api/dashboard-widgets/${widgetId}/forecast/runs/${jobId}`),
  cancelForecastWidgetRun: (widgetId: string, jobId: string) =>
    apiFetch<ServiceJob>(`/api/dashboard-widgets/${widgetId}/forecast/runs/${jobId}/cancel`, { method: "POST" }),
  previewForecastSave: (widgetId: string, jobId: string, body: { destination: number; method: string; adjustments?: ForecastAdjustment[] }) =>
    apiFetch<ForecastPreview>(`/api/dashboard-widgets/${widgetId}/forecast/runs/${jobId}/preview`, { method: "POST", body: JSON.stringify(body) }),
  saveForecast: (widgetId: string, jobId: string, body: { destination: number; method: string; adjustments?: ForecastAdjustment[] }) =>
    apiFetch<{ cells: number; recalculating: boolean; destination: string; job_id: string; data_cutoff: string }>(
      `/api/dashboard-widgets/${widgetId}/forecast/runs/${jobId}/save`, { method: "POST", body: JSON.stringify(body) }),
  /** What a destination holds now in the cells a run's forecast would fill: the chart's plan line, kept in step. */
  forecastWidgetPlan: (widgetId: string, jobId: string, destination: number) =>
    apiFetch<WidgetPlanValues>(`/api/dashboard-widgets/${widgetId}/forecast/runs/${jobId}/plan?destination=${destination}`),
  forecastPresets: (widgetId: string) => apiFetch<{ presets: ForecastPreset[] }>(`/api/dashboard-widgets/${widgetId}/forecast/presets`),
  saveForecastPreset: (widgetId: string, name: string, settings: ForecastRunRequest) =>
    apiFetch<ForecastPreset>(`/api/dashboard-widgets/${widgetId}/forecast/presets`, { method: "POST", body: JSON.stringify({ name, settings }) }),
  deleteForecastPreset: (widgetId: string, presetId: string) =>
    apiFetch<{ deleted: boolean }>(`/api/dashboard-widgets/${widgetId}/forecast/presets/${presetId}`, { method: "DELETE" }),
  forecastLibrary: (modelId: string) => apiFetch<ForecastLibrary>(`/api/forecasting/library?model_id=${encodeURIComponent(modelId)}`),
  setForecastMethod: (modelId: string, methodId: string, body: { enabled: boolean; pinned_version?: string }) =>
    apiFetch<ForecastLibraryEntry["setting"]>(`/api/forecasting/library/${methodId}?model_id=${encodeURIComponent(modelId)}`, { method: "PUT", body: JSON.stringify(body) }),
  forecastJobs: (modelId: string) => apiFetch<{ jobs: ServiceJob[] }>(`/api/forecasting/jobs?model_id=${encodeURIComponent(modelId)}`),
  /** Custom methods (stage 5d): the tenant's own code, where the server allows it. */
  listCustomMethods: (modelId: string) =>
    apiFetch<{ allowed: boolean; reason: string; sandbox_allowed?: boolean; provider_allowed?: boolean; provider_reason?: string; custom_methods: CustomMethod[] }>(
      `/api/forecasting/custom-methods?model_id=${encodeURIComponent(modelId)}`),
  registerCustomMethod: (modelId: string, body: CustomMethodFields) =>
    apiFetch<CustomMethod>("/api/forecasting/custom-methods", { method: "POST", body: JSON.stringify({ model_id: modelId, ...body }) }),
  updateCustomMethod: (modelId: string, id: string, body: CustomMethodFields) =>
    apiFetch<CustomMethod>(`/api/forecasting/custom-methods/${id}?model_id=${encodeURIComponent(modelId)}`, { method: "PUT", body: JSON.stringify(body) }),
  customMethodAction: (modelId: string, id: string, action: "test" | "retire" | "restore") =>
    apiFetch<{ job_id?: string; custom_method?: CustomMethod } & Partial<CustomMethod>>(
      `/api/forecasting/custom-methods/${id}/${action}?model_id=${encodeURIComponent(modelId)}`, { method: "POST", body: "{}" }),
  /** Remote methods (stage 5c): the tenant's registrations, by its developers. */
  listRemoteMethods: (modelId: string) =>
    apiFetch<{ remote_methods: RemoteMethod[]; protocol: string }>(`/api/forecasting/remote-methods?model_id=${encodeURIComponent(modelId)}`),
  registerRemoteMethod: (modelId: string, body: RemoteMethodFields & { secret?: string }) =>
    apiFetch<RemoteMethod>("/api/forecasting/remote-methods", { method: "POST", body: JSON.stringify({ model_id: modelId, ...body }) }),
  updateRemoteMethod: (modelId: string, id: string, body: RemoteMethodFields & { secret?: string; clear_secret?: boolean }) =>
    apiFetch<RemoteMethod>(`/api/forecasting/remote-methods/${id}?model_id=${encodeURIComponent(modelId)}`, { method: "PUT", body: JSON.stringify(body) }),
  remoteMethodAction: (modelId: string, id: string, action: "test" | "retire" | "restore") =>
    apiFetch<{ passed?: boolean; result?: RemoteMethod["test_result"]; remote_method?: RemoteMethod } & Partial<RemoteMethod>>(
      `/api/forecasting/remote-methods/${id}/${action}?model_id=${encodeURIComponent(modelId)}`, { method: "POST", body: "{}" }),
  remoteMethodCalls: (modelId: string, id: string) =>
    apiFetch<{ calls: RemoteMethodCall[] }>(`/api/forecasting/remote-methods/${id}/calls?model_id=${encodeURIComponent(modelId)}`),
  /** Optimisation widgets (D23): a widget's setup, the person's runs, and a plan's save as them. */
  optimisationWidgetSetup: (widgetId: string) => apiFetch<OptimisationWidgetSetup>(`/api/dashboard-widgets/${widgetId}/optimisation`),
  optimisationWidgetRuns: (widgetId: string) => apiFetch<{ runs: ServiceJob[] }>(`/api/dashboard-widgets/${widgetId}/optimisation/runs`),
  optimisationWidgetRun: (widgetId: string, jobId: string) => apiFetch<ServiceJob>(`/api/dashboard-widgets/${widgetId}/optimisation/runs/${jobId}`),
  startOptimisationWidgetRun: (widgetId: string, body: { filters?: Record<string, string[]>; limit_values?: Record<string, number> }) =>
    apiFetch<ServiceJob>(`/api/dashboard-widgets/${widgetId}/optimisation/runs`, { method: "POST", body: JSON.stringify(body) }),
  cancelOptimisationWidgetRun: (widgetId: string, jobId: string) =>
    apiFetch<ServiceJob>(`/api/dashboard-widgets/${widgetId}/optimisation/runs/${jobId}/cancel`, { method: "POST" }),
  optimisationWidgetPlan: (widgetId: string, jobId: string) =>
    apiFetch<WidgetPlanValues>(`/api/dashboard-widgets/${widgetId}/optimisation/runs/${jobId}/plan`),
  previewOptimisationSave: (widgetId: string, jobId: string) =>
    apiFetch<OptimisationSaveAnswer>(`/api/dashboard-widgets/${widgetId}/optimisation/runs/${jobId}/preview`, { method: "POST", body: "{}" }),
  saveOptimisation: (widgetId: string, jobId: string) =>
    apiFetch<OptimisationSaveAnswer>(`/api/dashboard-widgets/${widgetId}/optimisation/runs/${jobId}/save`, { method: "POST", body: "{}" }),
  forecastAccuracy: (modelId: string) => apiFetch<ForecastAccuracy>(`/api/forecasting/accuracy?model_id=${encodeURIComponent(modelId)}`),
  startForecastRun: (def: ForecastDefinition) =>
    apiFetch<ServiceJob>("/api/forecasting/runs", { method: "POST", body: JSON.stringify(def) }),
  copyBAValues: (body: { dimension_id: string; from: string; to: string; metric_ids?: string[]; only?: Record<string, string[]>; dry_run?: boolean }) =>
    apiFetch<{ cells: number; dry_run: boolean; recalculating?: boolean }>("/api/business-admin/copy-values", { method: "POST", body: JSON.stringify(body) }),
  reopenWorkflowInstance: (instanceId: string, reason: string) =>
    apiFetch<{ status: string; notified: number }>(`/api/workflow/instances/${instanceId}/reopen`, {
      method: "POST",
      body: JSON.stringify({ reason }),
    }),
  cancelWorkflowInstance: (instanceId: string, reason?: string) =>
    apiFetch<{ status: string; notified: number }>(`/api/workflow/instances/${instanceId}/cancel`, {
      method: "POST", body: JSON.stringify({ reason: reason ?? "" }),
    }),

  listGrids: (revisionId?: string) =>
    apiFetch<GridDef[]>(`/api/developer/grids${revisionId ? `?revision_id=${revisionId}` : ""}`),
  createGrid: (body: { name: string; revision_id?: string; tags?: string[] }) =>
    apiFetch<{ id: string }>("/api/developer/grids", { method: "POST", body: JSON.stringify(body) }),
  // Partial: a field left out keeps the grid's own; tags replace the list.
  updateGrid: (id: string, body: { name?: string; tags?: string[]; rollup_source_grid_id?: string }) =>
    apiFetch<{ status: string }>(`/api/developer/grids/${id}`, { method: "PATCH", body: JSON.stringify(body) }),
  deleteGrid: (id: string) =>
    apiFetch<{ status: string }>(`/api/developer/grids/${id}`, { method: "DELETE" }),
  // members: for each grid dimension the metric's stored values lack, the
  // member (code) they belong to (asked on 409 VALUES_NEED_MEMBER). combined:
  // values the grid has no dimension for, combined by the metric's own rule.
  addGridMetric: (gridId: string, metricId: string, members?: Record<string, string>) =>
    apiFetch<{ status: string; moved?: number; combined?: number }>(`/api/developer/grids/${gridId}/metrics/${metricId}`, {
      method: "POST", ...(members ? { body: JSON.stringify({ members }) } : {}),
    }),
  reorderGridMetrics: (gridId: string, metricIds: string[]) =>
    apiFetch<{ status: string }>(`/api/developer/grids/${gridId}/metrics/order`, { method: "PUT", body: JSON.stringify({ metric_ids: metricIds }) }),
  removeGridMetric: (gridId: string, metricId: string) =>
    apiFetch<{ status: string }>(`/api/developer/grids/${gridId}/metrics/${metricId}`, { method: "DELETE" }),
  // member: the member (code) of the dimension the grid's stored values
  // belong to; required while its metrics hold any (409 VALUES_NEED_MEMBER).
  addGridDimension: (gridId: string, dimId: string, member?: string) =>
    apiFetch<{ status: string; moved?: number }>(`/api/developer/grids/${gridId}/dimensions/${dimId}`, {
      method: "POST", ...(member ? { body: JSON.stringify({ member }) } : {}),
    }),
  removeGridDimension: (gridId: string, dimId: string) =>
    apiFetch<{ status: string }>(`/api/developer/grids/${gridId}/dimensions/${dimId}`, { method: "DELETE" }),
  setGridDimLevel: (gridId: string, dimId: string, display_level: number | null) =>
    apiFetch<{ status: string }>(`/api/developer/grids/${gridId}/dimensions/${dimId}`, {
      method: "PATCH", body: JSON.stringify({ display_level }),
    }),

  listDashboards: (revisionId?: string) =>
    apiFetch<DashboardDef[]>(`/api/developer/dashboards${revisionId ? `?revision_id=${revisionId}` : ""}`),
  // Another model's dashboards (its live revision), for the designer's
  // dashboard-link picker: the same route, asked for that model, which the
  // gateway answers only if the caller may open it.
  listModelDashboards: (appId: string, modelId: string) =>
    apiFetch<DashboardDef[]>("/api/developer/dashboards", { headers: { "X-App-Id": appId, "X-Model-Id": modelId } }),
  createDashboard: (body: { name: string; tags?: string[]; revision_id?: string; folder_id?: string }) =>
    apiFetch<{ id: string }>("/api/developer/dashboards", { method: "POST", body: JSON.stringify(body) }),
  // Partial: a field left out keeps the dashboard's own; tags replace the
  // list. folder_id: omit to leave the dashboard where it is, "" or null to
  // move it to the root, an id to file it under that folder.
  updateDashboard: (id: string, body: { name?: string; tags?: string[]; folder_id?: string | null; selector_bar?: SelectorBarEntry[] }) =>
    apiFetch<{ status: string }>(`/api/developer/dashboards/${id}`, { method: "PATCH", body: JSON.stringify(body) }),
  // The order of a revision's dashboards: every one of them, once, in the
  // order the Dashboards page shows its tabs (the first is where people land).
  reorderDashboards: (dashboardIds: string[]) =>
    apiFetch<{ status: string }>("/api/developer/dashboards/order", { method: "PUT", body: JSON.stringify({ dashboard_ids: dashboardIds }) }),
  // How a model writes dates for its readers ("" = each reader's browser).
  // Moving a model from percent units to fractions: a dry run lists what would change.
  percentConversion: (modelId: string, dryRun: boolean) =>
    apiFetch<{ status: string; conversion: PercentConversion }>(`/api/developer/models/${modelId}/percent-conversion`, { method: "POST", body: JSON.stringify({ dry_run: dryRun }) }),
  setModelDateFormat: (modelId: string, dateFormat: string) =>
    apiFetch<{ status: string; date_format: string }>(`/api/developer/models/${modelId}/date-format`, { method: "PUT", body: JSON.stringify({ date_format: dateFormat }) }),
  // Every widget placed in rows from the top: side by side in a row, equal
  // widths with 20px between, each as tall as what it shows.
  arrangeDashboard: (dashboardId: string, rows: string[][]) =>
    apiFetch<{ status: string; widgets: number }>(`/api/developer/dashboards/${dashboardId}/arrange`, { method: "POST", body: JSON.stringify({ rows }) }),

  // ── Dashboard folders ────────────────────────────────────────────────────
  listFolders: (revisionId?: string) =>
    apiFetch<DashboardFolder[]>(`/api/developer/folders${revisionId ? `?revision_id=${revisionId}` : ""}`),
  // Into revisionId, as listFolders reads it; omitted, the model's open revision.
  createFolder: (body: { name: string; parent_id?: string }, revisionId?: string) =>
    apiFetch<{ id: string }>(`/api/developer/folders${revisionId ? `?revision_id=${encodeURIComponent(revisionId)}` : ""}`, { method: "POST", body: JSON.stringify(body) }),
  updateFolder: (id: string, body: { name?: string; parent_id?: string | null }) =>
    apiFetch<{ status: string }>(`/api/developer/folders/${id}`, { method: "PATCH", body: JSON.stringify(body) }),
  deleteFolder: (id: string) =>
    apiFetch<{ status: string }>(`/api/developer/folders/${id}`, { method: "DELETE" }),
  listUserFolders: () => apiFetch<DashboardFolder[]>("/api/folders"),
  deleteDashboard: (id: string) =>
    apiFetch<{ status: string }>(`/api/developer/dashboards/${id}`, { method: "DELETE" }),
  addDashboardWidget: (dashId: string, body: { widget_type: string; ref_id?: string; content?: string; sort_order?: number; col_start?: number; col_span?: number; pos_x?: number; pos_y?: number; size_w?: number; size_h?: number; widget_props?: WidgetProps | null }) =>
    apiFetch<{ id: string }>(`/api/developer/dashboards/${dashId}/widgets`, { method: "POST", body: JSON.stringify(body) }),
  updateDashboardWidget: (dashId: string, widgetId: string, body: { sort_order?: number; col_start?: number; col_span?: number; ref_id?: string; content?: string; title?: string | null; show_title?: boolean; widget_props?: WidgetProps | null; pos_x?: number; pos_y?: number; size_w?: number; size_h?: number }) =>
    apiFetch<{ status: string }>(`/api/developer/dashboards/${dashId}/widgets/${widgetId}`, { method: "PATCH", body: JSON.stringify(body) }),
  removeDashboardWidget: (dashId: string, widgetId: string) =>
    apiFetch<{ status: string }>(`/api/developer/dashboards/${dashId}/widgets/${widgetId}`, { method: "DELETE" }),

  listUserDashboards: () => apiFetch<DashboardDef[]>("/api/dashboards"),
  getUserDashboard: (id: string) => apiFetch<DashboardDef>(`/api/dashboards/${id}`),

  // shared: the dashboard's selector values; the server applies those on the
  // chart's own dimensions (a first request, before the chart knows them).
  // signal: React Query's — leaving the dashboard tab cancels the request and
  // the server stops working the chart out (2026-11-18).
  // Polled every two seconds: an unchanged chart comes back as a 304 and is not worked out again.
  getChartData: (widgetId: string, context: Record<string, string>, shared?: Record<string, string>, signal?: AbortSignal) =>
    apiFetchRevalidated<ChartData>(`/api/dashboard-widgets/${widgetId}/chart-data`, signal,
      JSON.stringify(shared ? { context, shared } : { context })).then(percentsAsShown),


  // ── REST API connector ──────────────────────────────────────────────────────
  listIntegrationConnections: () =>
    apiFetch<IntegrationConnection[]>("/api/developer/integration-connections"),
  createIntegrationConnection: (body: { name: string; auth_type: ApiAuthType; meta?: Record<string, unknown>; secret?: Record<string, string> }) =>
    apiFetch<IntegrationConnection>("/api/developer/integration-connections", { method: "POST", body: JSON.stringify(body) }),
  // Secret semantics: omit `secret` = keep, null = remove, object = replace.
  updateIntegrationConnection: (id: string, body: { name?: string; auth_type?: ApiAuthType; meta?: Record<string, unknown>; secret?: Record<string, string> | null }) =>
    apiFetch<IntegrationConnection>(`/api/developer/integration-connections/${id}`, { method: "PATCH", body: JSON.stringify(body) }),
  deleteIntegrationConnection: (id: string) =>
    apiFetch<{ status: string }>(`/api/developer/integration-connections/${id}`, { method: "DELETE" }),
  /** OAuth 2.0 authorization code: where to send the browser; the provider returns it to the gateway's callback. */
  startIntegrationOAuth: (id: string, returnTo: string) =>
    apiFetch<{ authorization_url: string; redirect_uri: string }>(`/api/developer/integration-connections/${id}/oauth/start`, { method: "POST", body: JSON.stringify({ return_to: returnTo }) }),
  disconnectIntegrationOAuth: (id: string) =>
    apiFetch<IntegrationConnection>(`/api/developer/integration-connections/${id}/oauth/disconnect`, { method: "POST" }),
  testIntegrationConnection: (id: string) =>
    apiFetch<{ ok: boolean; error?: string }>(`/api/developer/integration-connections/${id}/test`, { method: "POST" }),

  createApiIntegration: (body: { name: string; description?: string; tags?: string[]; status?: string; connection_id?: string; config: ApiIntegrationConfig; schedule?: ApiSchedule }, revisionId?: string) =>
    apiFetch<ApiIntegrationDetail>(`/api/developer/integrations${revisionId ? `?revision_id=${encodeURIComponent(revisionId)}` : ""}`, { method: "POST", body: JSON.stringify({ ...body, type: "rest_api" }) }),
  getApiIntegration: (id: string) =>
    apiFetch<ApiIntegrationDetail>(`/api/developer/integrations/${id}`),
  updateApiIntegration: (id: string, body: { name?: string; description?: string; tags?: string[]; status?: string; enabled?: boolean; connection_id?: string; config?: ApiIntegrationConfig; schedule?: ApiSchedule }) =>
    apiFetch<ApiIntegrationDetail>(`/api/developer/integrations/${id}`, { method: "PATCH", body: JSON.stringify(body) }),
  duplicateApiIntegration: (id: string) =>
    apiFetch<ApiIntegrationDetail>(`/api/developer/integrations/${id}/duplicate`, { method: "POST" }),
  validateApiIntegration: (id: string) =>
    apiFetch<{ valid: boolean; config_hash?: string; errors: string[] }>(`/api/developer/integrations/${id}/validate`, { method: "POST" }),
  testApiIntegration: (id: string, opts?: { dryRun?: boolean; acknowledgeSideEffects?: boolean }) => {
    const p = new URLSearchParams();
    if (opts?.dryRun) p.set("dry_run", "1");
    if (opts?.acknowledgeSideEffects) p.set("acknowledge_side_effects", "1");
    const qs = p.toString();
    return apiFetch<{ run_id: string; status: string }>(`/api/developer/integrations/${id}/test${qs ? "?" + qs : ""}`, { method: "POST" });
  },
  listApiIntegrationRuns: (id: string) =>
    apiFetch<ApiRun[]>(`/api/developer/integrations/${id}/runs`),
  getApiIntegrationRun: (runId: string) =>
    apiFetch<ApiRun>(`/api/developer/integration-runs/${runId}`),
  cancelApiIntegrationRun: (runId: string) =>
    apiFetch<{ status: string }>(`/api/developer/integration-runs/${runId}/cancel`, { method: "POST" }),

  // ── Model links ──────────────────────────────────────────────────────────────
  /** The models a link in the current model may read; with modelId and grid,
   *  that grid alone with its dimensions' members. */
  listModelLinkSources: (opts?: { modelId?: string; grid?: string }) => {
    const p = new URLSearchParams();
    if (opts?.modelId) p.set("model_id", opts.modelId);
    if (opts?.grid) p.set("grid", opts.grid);
    const qs = p.toString();
    return apiFetch<ModelLinkSource[]>(`/api/developer/model-link-sources${qs ? "?" + qs : ""}`);
  },
  /** The links that read the current model (its source side). */
  listModelLinksReadingModel: (revisionId?: string) =>
    apiFetch<ModelLink[]>(`/api/developer/model-links${revisionId ? `?revision_id=${encodeURIComponent(revisionId)}` : ""}`),
  switchModelLinkSource: (id: string, sourceEnabled: boolean) =>
    apiFetch<{ id: string; source_enabled: boolean }>(`/api/developer/model-links/${id}`, { method: "PATCH", body: JSON.stringify({ source_enabled: sourceEnabled }) }),
  adminListModelLinks: () => apiFetch<ModelLink[]>("/api/admin/model-links"),
  adminSwitchModelLink: (id: string, body: { enabled?: boolean; source_enabled?: boolean }) =>
    apiFetch<{ status: string }>(`/api/admin/model-links/${id}`, { method: "PATCH", body: JSON.stringify(body) }),

  // ── Business-Admin: roles ────────────────────────────────────────────────────
  listBARoles: () => apiFetch<BARole[]>("/api/business-admin/roles"),
  createBARole: (name: string) =>
    apiFetch<{ id: string }>("/api/business-admin/roles", { method: "POST", body: JSON.stringify({ name }) }),
  // confirmOtherModels: the person agreed that the change reaches the other
  // models using the role; without it the server answers 409
  // role_used_elsewhere for such a role.
  // A rename carries the new name into what names the role (renamed_in).
  updateBARole: (id: string, name: string, confirmOtherModels = false) =>
    apiFetch<{ status: string; renamed_in?: BARoleRenamedIn }>(`/api/business-admin/roles/${id}${confirmOtherModels ? "?confirm_other_models=true" : ""}`, { method: "PATCH", body: JSON.stringify({ name }) }),
  deleteBARole: (id: string, confirmOtherModels = false) =>
    apiFetch<{ status: string }>(`/api/business-admin/roles/${id}${confirmOtherModels ? "?confirm_other_models=true" : ""}`, { method: "DELETE" }),
  // revisionId: the revision whose dashboards the list covers (the developer's
  // working revision in Developer › Roles). Omitted, the server uses the live
  // revision of the selected model (Business Admin › Roles).
  setRoleDashboards: (roleId: string, dashboard_ids: string[], revisionId?: string) =>
    apiFetch<{ status: string }>(
      `/api/business-admin/roles/${roleId}/dashboards${revisionId ? `?revision_id=${encodeURIComponent(revisionId)}` : ""}`,
      { method: "PUT", body: JSON.stringify({ dashboard_ids }) },
    ),
  listRoleMembers: (roleId: string) =>
    apiFetch<BARoleMember[]>(`/api/business-admin/roles/${roleId}/members`),
  addRoleMember: (roleId: string, user_id: string) =>
    apiFetch<{ status: string }>(`/api/business-admin/roles/${roleId}/members`, { method: "POST", body: JSON.stringify({ user_id }) }),
  removeRoleMember: (roleId: string, userId: string) =>
    apiFetch<{ status: string }>(`/api/business-admin/roles/${roleId}/members/${userId}`, { method: "DELETE" }),

  // ── Business-Admin: users + access rules ────────────────────────────────────
  listBAUsers: () => apiFetch<BAUser[]>("/api/business-admin/users"),
  getRoleAccessRules: (roleId: string) =>
    apiFetch<UserAccessRule[]>(`/api/business-admin/roles/${roleId}/access-rules`),
  putRoleAccessRules: (roleId: string, rules: UserAccessRule[]) =>
    apiFetch<{ status: string }>(`/api/business-admin/roles/${roleId}/access-rules`, { method: "PUT", body: JSON.stringify({ rules }) }),
  /** The rules a person holds through this workspace's roles, each with its role. */
  getUserRoleAccessRules: (userId: string) =>
    apiFetch<Array<UserAccessRule & { role_id: string; role_name: string }>>(`/api/business-admin/users/${userId}/role-access-rules`),
  getUserAccessRules: (userId: string) =>
    apiFetch<UserAccessRule[]>(`/api/business-admin/users/${userId}/access-rules`),
  putUserAccessRules: (userId: string, rules: UserAccessRule[]) =>
    apiFetch<{ status: string }>(`/api/business-admin/users/${userId}/access-rules`, { method: "PUT", body: JSON.stringify({ rules }) }),

  // ── Business-Admin: available resources ─────────────────────────────────────
  getBAAvailable: (type: "dashboards" | "metrics" | "dimensions" | "dimension_members") =>
    apiFetch<BAAvailableItem[]>(`/api/business-admin/available?type=${type}`),

  // ── Developer: Workflow Definitions ─────────────────────────────────────────
  listWorkflowDefs: (applicationId: string, revisionId?: string) =>
    apiFetch<WorkflowDefSummary[]>(`/api/developer/workflows?application_id=${encodeURIComponent(applicationId)}${revisionId ? `&revision_id=${encodeURIComponent(revisionId)}` : ""}`),
  getWorkflowDef: (id: string) =>
    apiFetch<WorkflowDef>(`/api/developer/workflows/${id}`),
  createWorkflowDef: (applicationId: string, body: { name: string; description?: string; trigger_event?: string }, revisionId?: string) =>
    apiFetch<WorkflowDef>(`/api/developer/workflows?application_id=${encodeURIComponent(applicationId)}${revisionId ? `&revision_id=${encodeURIComponent(revisionId)}` : ""}`, {
      method: "POST", body: JSON.stringify(body),
    }),
  updateWorkflowDef: (id: string, body: { name?: string; description?: string; trigger_event?: string; subject_type?: WorkflowSubjectType; subject_config?: Record<string, string>; steps?: WorkflowStepDef[]; context_schema?: ContextVariable[]; single_active_instance?: boolean; approver_may_start?: boolean; start_roles?: string[]; reopen_roles?: string[] }) =>
    apiFetch<WorkflowDef>(`/api/developer/workflows/${id}`, {
      method: "PATCH", body: JSON.stringify(body),
    }),
  deleteWorkflowDef: (id: string) =>
    apiFetch<{ status: string }>(`/api/developer/workflows/${id}`, { method: "DELETE" }),
  duplicateWorkflowDef: (id: string, name: string) =>
    apiFetch<WorkflowDef>(`/api/developer/workflows/${id}/duplicate`, {
      method: "POST", body: JSON.stringify({ name }),
    }),
  // draft: validate the editor's UNSAVED definition instead of the stored one (nothing is persisted).
  validateWorkflowDef: (id: string, draft?: { name?: string; steps?: WorkflowStepDef[]; context_schema?: ContextVariable[] }) =>
    apiFetch<WorkflowValidationResult>(`/api/developer/workflows/${id}/validate`, { method: "POST", ...(draft ? { body: JSON.stringify(draft) } : {}) }),
  publishWorkflowDef: (id: string) =>
    apiFetch<WorkflowDef>(`/api/developer/workflows/${id}/publish`, { method: "POST" }),
  archiveWorkflowDef: (id: string) =>
    apiFetch<WorkflowDef>(`/api/developer/workflows/${id}/archive`, { method: "POST" }),
  restoreWorkflowDef: (id: string) =>
    apiFetch<WorkflowDef>(`/api/developer/workflows/${id}/restore`, { method: "POST" }),
  getWorkflowDefUsage: (id: string) =>
    apiFetch<WorkflowDefUsage[]>(`/api/developer/workflows/${id}/usage`),
  getWorkflowInstances: (id: string) =>
    apiFetch<Execution[]>(`/api/developer/workflows/${id}/instances`),
  // test_run is always true here; current_step_* name the step the run
  // stopped on, so the designer can see where it got to.
  testRunWorkflowDef: (id: string, context?: Record<string, string>) =>
    apiFetch<{ instance_id: string; status: string; test_run: boolean; current_step_id?: string; current_step_status?: string }>(`/api/developer/workflows/${id}/test-run`, {
      method: "POST", body: JSON.stringify({ context: context ?? {} }),
    }),
  // revisionId limits the form and integration events to that revision's
  // forms and integrations (none: the application's working model's live one).
  listWorkflowTriggerEvents: (applicationId?: string, revisionId?: string) => {
    const params = new URLSearchParams();
    if (applicationId) params.set("application_id", applicationId);
    if (revisionId) params.set("revision_id", revisionId);
    const qs = params.toString() ? `?${params}` : "";
    return apiFetch<TriggerEventCatalogItem[]>(`/api/developer/workflow-trigger-events${qs}`);
  },

  listWorkflowRoles: (applicationId: string) =>
    apiFetch<{ id: string; name: string }[]>(
      `/api/developer/workflow-roles?application_id=${encodeURIComponent(applicationId)}`
    ),

  // ── AI Assistant ─────────────────────────────────────────────────────────────
  // A session belongs to one model: the console's revision names it.
  aiListSessions: (revisionId?: string) =>
    apiFetch<AISession[]>(`/api/ai/sessions${revisionId ? `?revision_id=${encodeURIComponent(revisionId)}` : ""}`),
  // A new session starts a fresh draft from the working revision on its
  // first confirmed proposal: a session is its draft.
  aiCreateSession: (revisionId?: string) => {
    const q = new URLSearchParams();
    if (revisionId) q.set("revision_id", revisionId);
    const qs = q.toString();
    return apiFetch<AISession>(`/api/ai/sessions${qs ? `?${qs}` : ""}`, { method: "POST" });
  },
  /** Deletes a session: it is kept 30 days, and aiRestoreSession brings it back. */
  aiDeleteSession: (id: string) =>
    apiFetch<{ status: string }>(`/api/ai/sessions/${id}`, { method: "DELETE" }),
  /** The caller's deleted sessions in the model that can still be restored, the last deleted first. */
  aiListDeletedSessions: (revisionId?: string) =>
    apiFetch<AISession[]>(`/api/ai/sessions?deleted=true${revisionId ? `&revision_id=${encodeURIComponent(revisionId)}` : ""}`),
  aiRestoreSession: (id: string) =>
    apiFetch<AISession>(`/api/ai/sessions/${id}/restore`, { method: "POST" }),
  /** n caps the session's provider calls; null returns it to the deployment's cap. */
  aiSetCallBudget: (id: string, n: number | null) =>
    apiFetch<{ id: string; call_budget: number | null }>(`/api/ai/sessions/${id}`, { method: "PATCH", body: JSON.stringify({ call_budget: n }) }),
  aiRenameSession: (id: string, title: string) =>
    apiFetch<{ id: string; title: string }>(`/api/ai/sessions/${id}`, {
      method: "PATCH",
      body: JSON.stringify({ title }),
    }),
  aiGetSession: (id: string) =>
    apiFetch<{ session: AISession; messages: AIMessage[]; documents: AIDocument[]; usage?: AISessionUsage; task_plan?: AITaskPlan | null;
      earlier_plans?: AIEarlierPlan[]; memory?: AIMemoryStatus }>(`/api/ai/sessions/${id}`),
  /** Compacts the session's memory now (the earlier conversation becomes a summary). */
  aiCompactMemory: (id: string) =>
    apiFetch<{ memory: AIMemoryStatus; messages: AIMessage[]; note: string }>(`/api/ai/sessions/${id}/memory/compact`, { method: "POST" }),
  /** The plans of the developer's other sessions in the model, to attach one. */
  aiListPlans: (excludeSessionId?: string) =>
    apiFetch<AIPlanRef[]>(`/api/ai/plans${excludeSessionId ? `?exclude=${encodeURIComponent(excludeSessionId)}` : ""}`),
  /** Approves the session's plan, which waits for it; the console then goes on (stage 1). */
  aiApprovePlan: (id: string) =>
    apiFetch<{ task_plan: AITaskPlan }>(`/api/ai/sessions/${id}/plan/approve`, { method: "POST" }),
  /** Attaches a plan of another session to this one (optional, never automatic). */
  aiAttachPlan: (id: string, from: { session_id: string; index: number; attachments: boolean }) =>
    apiFetch<{ task_plan: AITaskPlan; earlier_plans: AIEarlierPlan[]; messages: AIMessage[]; documents: AIDocument[]; memory: AIMemoryStatus }>(
      `/api/ai/sessions/${id}/attach-plan`, { method: "POST", body: JSON.stringify(from) }),
  aiUploadDocument: async (sessionId: string, file: File): Promise<AIDocument> => {
    // multipart — bypass apiFetch so the browser sets the Content-Type boundary
    const appId = localStorage.getItem("selected_app_id") ?? "";
    const modelId = localStorage.getItem("selected_model_id") ?? "";
    const form = new FormData();
    form.append("file", file);
    const res = await fetch(`/api/ai/sessions/${sessionId}/documents`, {
      method: "POST",
      headers: {
        "X-Dev-User": persona(),
      ...tenantHeader(),
        ...authHeader(),
        ...(appId ? { "X-App-Id": appId } : {}),
      ...(modelId ? { "X-Model-Id": modelId } : {}),
      },
      body: form,
    });
    if (!res.ok) {
      const body = await res.json().catch(() => ({ error: noAnswer(res) }));
      throw new Error(`${res.status}: ${body.error ?? res.statusText}`);
    }
    return res.json() as Promise<AIDocument>;
  },
  aiDeleteDocument: (sessionId: string, documentId: string) =>
    apiFetch<{ status: string }>(`/api/ai/sessions/${sessionId}/documents/${documentId}`, { method: "DELETE" }),
  aiTestSettings: (body: { provider?: string; model?: string; api_key?: string; reasoning_effort?: string }) =>
    apiFetch<AITestResult>("/api/ai/settings/test", { method: "POST", body: JSON.stringify(body) }),
  /** The models the typed (else saved, else deployment) key reaches at the provider. */
  aiListModels: (body: { provider?: string; api_key?: string }) =>
    apiFetch<{ provider: string; models: string[]; error?: string }>("/api/ai/settings/models", { method: "POST", body: JSON.stringify(body) }),
  // Streams the assistant's reply: onEvent fires for each SSE frame ("delta"
  // while text is generated, "tool_status" while a read tool runs, then a
  // terminal "proposal", "done", or "error"). Resolves once the stream ends.
  // revisionId pins WHICH model+revision the assistant works in (multi-model
  // apps resolve to the newest model otherwise) — pass the console's working
  // revision so the session touches what the console shows.
  // signal stops the turn: the server sees the request close and saves "Stopped".
  /** goOn: the turn goes on by itself after a confirmed plan ran; the server writes its message. */
  aiSendMessage: (sessionId: string, content: string, onEvent: (event: AISendMessageEvent) => void, revisionId?: string, signal?: AbortSignal, goOn = false) =>
    streamSSE(`/api/ai/sessions/${sessionId}/messages${revisionId ? `?revision_id=${encodeURIComponent(revisionId)}` : ""}`,
      goOn ? { content, continue: true } : { content }, onEvent, signal),
  /** secrets: what the developer typed into the card for sign-in connection
   *  steps, by 1-based step — sent with the confirmation only, never stored. */
  aiConfirmProposal: (sessionId: string, proposalId: string, revisionId?: string, secrets?: Record<number, Record<string, string>>) =>
    apiFetch<{ proposal: AIProposal; messages: AIMessage[]; session?: AISession }>(
      `/api/ai/sessions/${sessionId}/proposals/${proposalId}/confirm${revisionId ? `?revision_id=${encodeURIComponent(revisionId)}` : ""}`,
      { method: "POST", ...(secrets && Object.keys(secrets).length > 0 ? { body: JSON.stringify({ secrets }) } : {}) },
    ),
  aiRejectProposal: (sessionId: string, proposalId: string) =>
    apiFetch<{ proposal: AIProposal; messages: AIMessage[] }>(
      `/api/ai/sessions/${sessionId}/proposals/${proposalId}/reject`,
      { method: "POST" },
    ),
  // The draft becomes the developer's working revision (not the active one).
  // A name given renames the draft as it is taken; blank keeps its own.
  aiPromoteDraft: (sessionId: string, name = "") =>
    apiFetch<{ session: AISession; messages: AIMessage[]; revision?: { id: string; name: string } }>(
      `/api/ai/sessions/${sessionId}/promote-draft`,
      { method: "POST", body: JSON.stringify({ name }) },
    ),
  // Replaces the old deleteDevRevision(draftId) + local-state-only approach:
  // this clears session.draft_revision_id server-side too, so a reload (or
  // the session's next confirmed proposal) doesn't see a dangling draft id.
  aiDiscardDraft: (sessionId: string) =>
    apiFetch<{ session: AISession; messages: AIMessage[] }>(
      `/api/ai/sessions/${sessionId}/discard-draft`,
      { method: "POST" },
    ),
  aiListProposals: (sessionId: string) =>
    apiFetch<AIProposalWithSummary[]>(`/api/ai/sessions/${sessionId}/proposals`),
  aiGetSettings: () => apiFetch<AISettings>("/api/ai/settings"),
  aiWorkbookMap: (sessionId: string) => apiFetch<AIWorkbookMap>(`/api/ai/sessions/${sessionId}/workbook-map`),
  getConnectorInfo: () => apiFetch<ConnectorInfo>("/api/connector"),
  // The chat hosts the caller connected, and ending one (O043).
  listConnectorConnections: () =>
    apiFetch<{ available: boolean; connections: ConnectorConnection[] }>("/api/me/connections"),
  endConnectorConnection: (clientId: string) =>
    apiFetch<{ disconnected: boolean }>(`/api/me/connections/${encodeURIComponent(clientId)}`, { method: "DELETE" }),
  aiSaveSettings: (body: { provider: string; model: string; api_key?: string; reasoning_effort?: string; daily_call_limit?: number | null }) =>
    apiFetch<{ status: string }>("/api/ai/settings", { method: "PUT", body: JSON.stringify(body) }),

};

/** A chart's percentages held as fractions (percent_fraction: 0.25 is 25%,
    migration 208) scaled ×100, so every axis, tooltip and label reads them as
    the grid shows them — in percent units, as every chart formats a percentage. */
export function percentsAsShown(data: ChartData): ChartData {
  const x100 = (v: number | null) => (v == null ? v : v * 100);
  switch (data.chart_type) {
    case "scatter": {
      const sx = data.x_metric.format === "percentage" && data.x_metric.percent_fraction ? 100 : 1;
      const sy = data.y_metric.format === "percentage" && data.y_metric.percent_fraction ? 100 : 1;
      if (sx === 1 && sy === 1) return data;
      return { ...data, points: data.points.map(p => ({ ...p, x: p.x * sx, y: p.y * sy })) };
    }
    case "histogram":
      if (!(data.metric.format === "percentage" && data.metric.percent_fraction)) return data;
      return { ...data, bins: data.bins.map(b => ({ ...b, min: b.min * 100, max: b.max * 100 })) };
    default:
      if (!data.series?.some(s => s.format === "percentage" && s.percent_fraction)) return data;
      return { ...data, series: data.series.map(s => (s.format === "percentage" && s.percent_fraction ? { ...s, values: s.values.map(x100) } : s)) };
  }
}

/** What moving a model's percentages from percent units to fractions changes (modeledit.PercentConversion). */
export interface PercentConversion {
  values: { metric: string; revision: string; cells: number }[];
  formulas: { metric: string; revision: string; before: string; after: string }[];
  rules: { metric: string; revision: string; rule: string }[];
  review: { metric?: string; revision?: string; formula?: string; reason: string }[];
}
