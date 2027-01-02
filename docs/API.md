# HTTP API Guide

> **Last verified:** 2026-10-11 (every path, variable, route and identifier it names checked against the code)
> **Router authority:** `internal/gateway.NewHandler` (`registerRoutes`)

## Transport and context

The browser-facing API is served by `cmd/gateway` on port 8080. Development
Vite proxies `/api` requests to that port.

Request context:

- `Authorization: Bearer <Keycloak access token>` — sent by the console's API
  client on every request, and the only accepted credential when
  `DEV_MODE=false`: the gateway validates it against the realm's JWKS, and a
  gateway that cannot build its validator refuses to start. The token must
  have been issued to one of `GATEWAY_TOKEN_CLIENTS` (its `azp`; default
  `mavericks-web`): a token of any other client of the realm — a chat
  connector's above all — opens no REST route;
- `Authorization: Bearer mvx_pat_…` — a personal API token, for a script. A
  person makes it under **Account › API tokens** (`/api/me/api-tokens`), sees
  it once, and revokes it there; it expires (1–365 days, 90 by default). It
  acts as that person — their tenant, roles and access rules — and stops
  working when they are disabled. A read-only token sends GET (and
  `POST /api/forms/{id}/records/query`) and nothing else; a read and write
  token does what the person may. No token reaches `/api/me/api-tokens`, so a
  leaked one cannot make another. What a token changes is audited as the
  person, with `"via": "api_token:<name>"` in the event's metadata. Only a
  hash is kept, in the control plane next to the user directory: a token is
  resolved to its person before the request is routed to their tenant. It
  works in every edition and with `DEV_MODE` on or off;
- `X-Dev-User: <persona-or-keycloak-sub>` only when the gateway runs with
  `DEV_MODE=true`; and
- `X-App-Id: <application UUID>` to select the current application.

The server normally resolves model and active revision from the selected
application. Resource handlers check explicit model, revision, grid, form,
dashboard, widget and job IDs — from the path and from the request body —
against the actor's accessible scope.

The chat connector is served at `/mcp` when `MCP_ENABLED=true` (Model
Context Protocol, not REST; see [CHAT_CONNECTOR.md](CHAT_CONNECTOR.md)), with
its OAuth protected-resource metadata at
`/.well-known/oauth-protected-resource[/mcp]`. It accepts only tokens of the
registered host clients (`MCP_CLIENTS`), reads grid data through the grid
routes below as the token's subject, and — for a token that also carries
`grids:write`, in a tenant that has not turned chat writes off — writes cells
through `POST /api/cells/batch` and changes records through
`PUT /api/records/{id}`.

Revisions: a model's active revision is open to everyone who opens the model;
any other is its builders' (developers, tenant and platform admins with builder
reach). A business route asked for another revision — by `revision_id`, a body
field, or an object that lives in one (grid, form, dashboard, widget,
integration, rule) — answers as for a revision that does not exist (404).

Public (no actor) routes: `/healthz`; `/api/signup` and
`/api/signup/options`; `/api/legal`; `/api/branding`; `/api/sso/discover`;
and the OAuth provider callback `GET /api/integrations/oauth/callback`.
`/api/scim/v2/*` authenticates with the tenant's own SCIM bearer token, not a
user. The development persona catalog (`/api/dev/personas`) answers only when
`DEV_MODE=true`.

## Route groups

The table documents route families rather than every method and suffix;
`api/openapi.yaml` has every operation. "Authenticated" means any signed-in
user with a role; the handler then applies the scope checks above.

| Route family | Purpose | Role guard |
|---|---|---|
| `/healthz` | process health | public |
| `/api/signup`, `/api/signup/options` | self-service sign-up and the edition it offers; creates the tour (the application's default model) and three role guides | public |
| `/api/legal`, `/api/branding`, `/api/sso/discover` | legal document values, sign-in branding, SSO discovery by e-mail domain | public |
| `/api/scim/v2/*` | SCIM 2.0 user and group provisioning (enterprise) | SCIM token |
| `/api/dev/personas` | development persona catalog | development mode |
| `/api/me`, `/api/license` | actor and roles; the deployment's edition and features | authenticated |
| `/api/apps` | actor-visible applications | authenticated + app grants |
| `/api/demo` | active app/model/revision/persona context | authenticated + app/model access |
| `/api/grid`, `GET /api/grid/export` | grid definition, cells, totals, access metadata; CSV/XLSX export of input values, by name, in the shape the import reads back; with `mode=values` (and for a grid with no input metric the caller may see), every metric's values as the caller's grid shows them, by label. With `grid_def_id` the cells and totals are the grid's own metrics' (`all_metrics` still lists the model's); without it, every metric's. Every read but `meta_only` takes a turn of its tenant's: a gateway runs `HEAVY_WORK_CONCURRENCY` grid and chart reads at once, at most `TENANT_WORK_SHARE` of them for one tenant, and a tenant's reads beyond its share wait behind its own (503 if the caller leaves while waiting). A read carries an `ETag`; sent back (`If-None-Match`), it is answered `304 Not Modified` — with a newer tag, to send next — while nothing it answers for changed: no definition, person, access or workflow change in the model, no member change on a dimension it involves, and no value or result of a metric it reads at a member it reads (a read pinned to one product is not answered afresh when another product's figures change). `recalc_pending` is likewise set only when a pending recalculation can reach what the read shows; an answer still recalculating carries a tag too, answered `304` while the read is still recalculating and nothing it shows was written, and afresh once something is or the recalculation lands. The model's description (`meta_only=1`, no grid) can be read in parts: `fields=outline` (every dimension without members, every metric) and `fields=members&dimension_id=` (one dimension with the members the reader may see), each tagged apart, so a member change answers only its dimension's part afresh (and a grouping's part only for a change to the property it groups by) | authenticated + model/member/metric access |
| `GET /api/connector` | the chat connector's URL and each host's client id and secret (account menu → Connect ChatGPT or Claude) | authenticated |
| `GET /api/grids` | the selected model's grids the caller can read (a grid all of whose metrics are hidden is left out) | authenticated + model access |
| `GET /api/grid/series` | one grid's metrics resolved along one of its dimensions (the dashboard chart resolver without a dashboard); a hidden or unknown context member is refused alike | authenticated + model/member/metric access |
| `/api/metrics`, `/api/dimensions`, `/api/formula/refs` | runtime metric and dimension summaries, formula reference catalog | authenticated + model access |
| `/api/cells` | input fact writeback and recalculation | authenticated + shared write guard |
| `POST /api/cells/batch` | up to 500 cells of one model, all or nothing: every cell checked as `/api/cells` checks one, then written in one transaction with one recalculation; `dry_run` checks only; 422 lists each refused cell by index | authenticated + shared write guard |
| `GET /api/cells/history` | one input cell's change history, including archived rows (enterprise) | authenticated + metric and member access, hidden ancestors included |
| `/api/dashboards`, `/api/folders` | role-visible dashboard runtime; list, detail, folders and chart-data apply the same rule: business-role assignments, which an administrator of the dashboard's application (builder reach over the model, or `business_admin` of its workspace) passes | authenticated + business-role assignment |
| `POST /api/dashboard-widgets/{id}/chart-data` | server-resolved chart series used by every chart widget; takes a turn of its tenant's as a grid read does | dashboard + member + metric access |
| `/api/tasks`, `/api/tasks/{id}` | inbox and task decisions | authenticated + task eligibility |
| `/api/workflow/submit`, `/api/workflow/instances`, `/api/workflow/my-history` | start, inspect and act on instances | authenticated; admin status override `business_admin`, on instances `/api/workflow/history` lists (otherwise 404) |
| `/api/workflow/history` | latest instances of the applications the caller administers (its business_admin workspaces; `X-App-Id` narrows to one application), without test runs | `business_admin` |

**Which database a history reads.** With a database per tenant, an application's
runs live in its tenant's database, and a request naming the application
(`X-App-Id`, as the console always does) reads that one: the history is the
application's whole history. Without `X-App-Id`, `/api/workflow/my-history` and
`/api/workflow/history` read the tenant the request is routed to — the one
`X-Tenant-Id` names, else the person's first — not every tenant the person
belongs to; a script that wants each tenant's runs asks each in turn. The task
inbox (`GET /api/tasks`) is the one list that spans a person's tenants. A
platform administrator's audit export naming no tenant spans every database
(`tenant_id` on each row); a paged pull names the tenant.
| `/api/notifications`, `…/mark-read` | list and mark read (own notifications only) | authenticated |
| `/api/notifications/settings*` | per-tenant e-mail delivery settings and a test send | `platform_admin` or `tenant_admin` |
| `/api/advisor`, `/api/advisor/*` | the AI Advisor: conversations and their messages, what an answer read, proposals (approve, reject, undo; their cells as CSV or Excel), insights, memory and feedback, how findings reach the person; each person's own only | authenticated + model access |
| `/api/dashboard-widgets/{id}/forecast*`, `…/optimisation*`, `…/insights/research` | a Forecast or Optimisation widget's runs (start, preview, save, cancel) and saved choices; the AI Advisor insights widget's outside research | dashboard + member + metric access |
| `/api/forecasting/*` | the Library: algorithms and their settings per model, remote and custom algorithms, runs and their accuracy | `developer` |
| `/api/developer/advisor-*`, `/api/developer/action-policy` | the AI Advisor's key and limits, settings, action policy, insights added or corrected by hand, and the log of its web searches | `developer` |
| `/api/business-admin/documents*`, `…/models/{id}/description*`, `…/roles/{id}/description` | business context: a model's description, its documents and who may read them, role descriptions | `business_admin` (reading: also `developer`) |
| `/api/admin/advisor-key`, `/api/admin/service-limits` | the tenant's AI Advisor key and limits; how many forecasts and optimisations may wait or run at once | `platform_admin` or `tenant_admin` |
| `GET /api/services/status` | whether the optional services run and answer | authenticated |
| `/api/admin/security-check*` | the Security check page: a tenant's checks, or without a named tenant the installation's; confirming one that only a person can verify ([SECURITY_CHECK.md](SECURITY_CHECK.md)) | `tenant_admin` (own tenant) or `platform_admin` |
| `GET /api/workflow/definitions/{id}` | one published workflow with its steps (name, type, instructions, role names, deadlines, routing — never conditions or recipients) | authenticated + model access |
| `GET /api/workflow/definitions/{id}/start-defaults` | the values its context variables default to (`values`), and the reason of each default that could not be worked out (`errors`); only for someone who may start it |
| `/api/admin/connector-settings` | whether the tenant's people may change grid values and records from a chat connection (on by default) | `platform_admin` or `tenant_admin` |
| `/api/forms*`, `/api/records*` | tables of records (the API's "forms") and their records: record actions; CSV/XLSX export (`?query=` exports what a records query matches) and import (`POST /api/forms/{id}/import`: a client that may send a file again — after a timeout, a closed connection, a 502 — sends an `Idempotency-Key` header, new for each file: the same key from the same person for the same model answers the first import (`"replayed": true`) and creates nothing; a refused file holds no key, so its correction goes under it); `GET /api/forms/{id}/records` pages the records the caller may see (`limit` ≤ 1000, `cursor` from the `X-Next-Cursor` header), withheld records neither filling a page nor ending the list; `POST /api/forms/{id}/records/query` — read-only, a filtered, searched, sorted page of records or totals grouped by fields (what the records widget, the chat connector's `query_records` and the AI Developer's `query_records` read). A record's values are checked on save (400, every problem listed: a hidden member or metric is answered as an unknown one), and a save, status change or delete that would post into, or withdraw from, a cell the caller may not write is refused (403) — never saved without its posting. A record has a status only in a table with a status field; elsewhere it counts as soon as it is saved. An autocode field's value is the server's. In a table keeping a dimension (`keeps_dimension_id`) each record is a member of it: `GET /api/records/{id}/related` lists the other tables' records naming it, `GET /api/records/{id}/delete-plan` says what a delete would take with it (each linking field's `on_delete`: block, cascade, clear), and `DELETE` carries the plan out in one transaction (409 while a "block" field names it). `POST /api/records/delete` (`ids`, at most 5,000, and `dry_run`) deletes several records, each as `DELETE` would: every one is checked first and one that cannot go refuses them all (409 with `refusals`), and what they posted is withdrawn and recalculated once for all of them. Every record goes in one transaction: a record changed after the checks (409) or any other failure deletes none of them. They are checked together: a record named only by records of the same request (or by records their delete rules take with them) is deleted after them instead of refused, so every activity of a list goes in one request although activities name each other as predecessors; records naming each other round under "block" rules are refused. `GET /api/records/{id}/history` lists the changes of the table's history fields; `GET /api/forms/{id}/board-columns?field=` a board's columns for the caller. The records query's date filters may count from the asker's day (`before_today`, `next_days`, …, with `today`) | reach of the table's application, plus per-record permissions: the creator edits and deletes their own record while it has no status, is draft or submitted, and moves it only between draft and submitted — in a table with `edit_access` "everyone", everyone who sees a record may, unless it names a member read-only for them; business admins of the workspace, developers and tenant admins within their scope, and platform admins do everything; in a table showing each person their own records (`own_records_only`) a non-administrator reads only theirs; a record naming a member whose record (in a table keeping its dimension) the caller does not see is withheld too; `POST /api/forms/{id}/sync` is admin-only |
| table definition create/update/delete under `/api/forms` | building tables of records (fields and their options — default, required_with, hidden, core, history, on_delete, format, deadline, `multiple` (a dimension field naming several members: its value a list of codes; an update switching it converts the records' values, refused while a record names several and the field is to hold one) — `own_records_only`, `edit_access`, `keeps_dimension_id` with `member_label_field` and `member_root_label`); an update that adds an autocode field gives the records already saved their codes, and one that adds or removes the status field re-posts the table | `developer` |
| `/api/automation/rules*` | automation rules (list: authenticated; create/update/delete, including cron schedules) | `developer` |
| `/api/automation/trigger/{id}`, `/api/automation/executions` | fire a manual rule, execution log | authenticated + app scope |
| `/api/import/upload`, `/api/import/jobs*`, `/api/import/sheets/*` | CSV/XLSX/Google Sheets stage, validate, commit, jobs (`GET /api/import/jobs` lists the newest 20, or `?limit=` up to 200). `import_mode` `incremental` (the default) adds each number to the cell's value, `replace` sets the file's cells, `full_reload` first removes the typed values of the grids the file writes into — every input metric of each, and a file metric on no grid; other grids keep theirs — that the caller may write and no table's records post (403 when a running approval locks one), and the calculated metrics of what it removed are recalculated. A file is its rows entered top to bottom: rows naming one cell add up in `incremental` and the last one counts in `replace`; a text or pick-list cell takes its last row in every mode. Sent again, an `incremental` file adds again: a client that may resend (after a timeout, a closed connection, a 502) sends an `Idempotency-Key` header, new for each file — the same key from the same person for the same model answers the first import (`"replayed": true`) and applies nothing, and 409 while that import still runs. An import has 10 minutes to arrive and answer; its recalculation runs after it answers, and the grid shows calculated cells as pending until it lands | authenticated + model scope + shared write guard |
| `POST /api/import/dimension-members` | bulk member import; a `property:<name>` column fills the property declared under that name in any case (or its identifier), any other declares its identifier; `notices` name properties declared again over values members kept | `developer` |
| `/api/integrations/*` | run saved integrations: a `csv_import` run's file (`csv`, or `xlsx_base64` + `sheet`) is reshaped and mapped by the integration's saved `reshape` and `column_map`, unless sent with `"mapped": true` — csv the Import Wizard's Run Import already shaped and mapped, its columns under the model's names | authenticated + model scope |
| `/api/me/api-tokens*` | the caller's personal API tokens: list, make (`name`, `access` read or write, `expires_in_days`), revoke — signed in, never with a token | authenticated |
| `GET /api/admin/users/{id}/api-tokens`, `DELETE …/api-tokens/{token}` | a person's API tokens for whoever may disable their account (name, access, created, expiry, last use, `blocked_here`), and stopping one: with a database per tenant it stops in this tenant only and goes on in the person's other tenants (`scope: "tenant"`), with one shared database it is revoked (`scope: "token"`); audited as `api_token.revoked` | `permissions.disable` |
| `/api/me/connections*` | the chat hosts the caller connected (`available`, and per host `client_id`, `host`, `writes`, `connected_at`, `kept_open`), and `DELETE /api/me/connections/{client}` ending one: Keycloak revokes the consent, the offline tokens and the sessions; a token the host holds lasts until it expires (minutes); audited as `connector.disconnected` — signed in, never with a token | authenticated |
| `POST /api/developer/grids/{id}/clear-values`, `POST /api/developer/metrics/{id}/clear-values` | typed values cleared in bulk in the grid's or metric's revision: a grid's input metrics (`metric_ids` narrows them) or one metric, under `members` (`{"<dimension id>": ["<code>", …]}`, a parent standing for what is under it) or all; `dry_run` counts. Members the caller may only read and values a table's records post stay (`withheld`, `posted`); each cell's history keeps what was cleared (reason `cleared`) | `developer` with access to the grid or metric |
| `GET /api/developer/model-check` | the model check of a revision (`revision_id`, else the active one): findings with rule, severity, what they are about, message, fix and key, ignored ones marked; `PUT …/model-check/ignores` keeps one with a reason, `DELETE …/model-check/ignores?revision_id=&key=` brings it back. A metric create or edit answers with its `warnings` | `developer` |
| `GET /api/developer/reconciliation` | a revision's workbook reconciliation: the stored workbook (name, size, sheets), its map (rules of cells in model terms) and cases, the last run's status and report (first 500 differences), and whether this server recalculates cases (`RECONCILE_SOFFICE`); `PUT …/reconciliation/workbook` stores the .xlsx (base64, at most 25 MB), `PUT …/reconciliation/map` the map and cases, `POST …/reconciliation/propose` drafts a map from the workbook, `POST …/reconciliation/run` compares in the background (202), `GET …/reconciliation/differences.csv` lists the differences, `DELETE …/reconciliation` removes it | `developer` |
| `POST /api/developer/grids/{id}/sample-values` | a grid's input metrics filled with sample values across its writable leaf combinations (at most 500,000 cells), committed as a replace import: `metrics` (id or name → `min`/`max`/`decimals`, or `value`; every numeric input 0–1000 when omitted; a pick-list draws its options), `members`, `only_empty`, `seed` (the same seed draws the same); `dry_run` answers the count and first rows, and with `"format": "csv"` every row as a CSV the import wizard reads | `developer` with access to the grid |
| `POST /api/developer/revisions/{id}/recalculate` | every calculated metric of the revision recalculated in the background (grids report `recalc_pending` until it lands): for values a recalculation cut short left stale | `developer` with access to the revision |
| `/api/developer/applications*` | application list/create for builders | `developer`, `platform_admin` or `tenant_admin` |
| `/api/developer/*` (everything else) | models, revisions, metrics, dimensions, grids, dashboards, folders, workflows, workflow roles and trigger events, integrations and connections, table (form) integrations, migrations, debug facts | `developer` |
| `/api/ai/*` | AI sessions, documents, settings, proposals, draft promotion/discard | `developer` |
| `/api/business-admin/roles*` | business roles and their members | `business_admin` of the application's workspace, or a `developer` of its tenant |
| `/api/business-admin/*` (everything else) | users, dashboards, access rules | `business_admin` of the application's workspace |
| `/api/admin/users*`, `/api/admin/workspaces*` | user and workspace administration | `platform_admin`, `tenant_admin` or `developer` |
| `/api/admin/*` (everything else) | tenants, applications, models, revisions, grants, audit (listing, export, retention settings), usage, editions, branding, SSO, SCIM tokens, AI settings, infrastructure nodes | `platform_admin` or `tenant_admin` |
| `POST /api/admin/models` (`percent_mode`), `POST /api/developer/models/{id}/percent-conversion` (`dry_run`) | a model holds its percentages as `fractions` (0.25 is 25%; the default for a new model) or `units` (25 is 25%; every model made before 2026-12-13 and every package without `percent_mode`). Values travel as stored: a grid, chart or metrics read gives 0.25 in a fractions model and marks such a metric `percent_fraction: true` (a grid also `percent_fractions` for cells a member formats); `/api/cells` takes stored values. The conversion's dry run lists the typed values, formulas and rule thresholds it would change and what it leaves for review; without `dry_run` it converts in one transaction (409 once the model holds fractions) | `developer` (conversion), `platform_admin` or `tenant_admin` (create) |
| `GET /api/admin/models/{id}/export`, `POST /api/admin/models/import` | revision-aware model export (`?include_data=`), import | `platform_admin` or `tenant_admin` |

Enterprise and commercial features answer **403** with the feature name when
the deployment's licence does not include them. A tenant whose edition has ended
or run out of storage is read-only: mutations answer **402** (except a
person's own display preferences, `PATCH /api/me/preferences`).

## Access and error behavior

Role admission is only the first gate. Handlers also verify customer/workspace,
application/model, dashboard, dimension-member, metric, revision, and workflow
scope as applicable. A `revision_id` that is not a revision of the model the
request works in — another model's or another tenant's — answers **404**. A
malformed `?revision_id=` query parameter answers **404** as well; a
`revision_id` in a request body must be a well-formed id. With `X-App-Id`, a
revision of another model of that application the caller may open selects that
model.

Named business roles (`/api/business-admin/roles`) belong to the workspace too,
so every model of its applications shares them. The list says per role whether
the open model uses it (`used_here`) and which other models do
(`other_models`). Renaming or deleting a role other models use answers **409**
`role_used_elsewhere` (with the models) unless the request carries
`?confirm_other_models=true`. A rename carries the new name, in the same
transaction, into everything that names the role: workflow definitions of
every revision (step assignees, notification recipients, start and reopen
roles), runs' steps, tables of records' create roles and dimensions' editor
roles; the answer lists them in `renamed_in`.

Business roles (`business_admin`, `business_user`) are workspace-scoped: one
opens the applications of the workspace it is held in, and the tenant-level
applications (no workspace) of that workspace's tenant. A `developer` role
reaches every application of its tenant. A business admin of one workspace
answers **403** on another workspace's `/api/business-admin/*` routes, even
within the same tenant.

Cell, form and import mutations share `internal/writeguard.CheckWrite`, which
rejects:

- system-managed target revisions;
- hidden or read-only dimension members;
- descendants of hidden ancestors; and
- scopes locked by running or approved workflows.

A rule lookup that fails answers an error: the guard fails closed.

`POST /api/cells` names the cell with `dim_codes`, one member code per
dimension (`{dimension_id: code}`). The older single `dim_code` field is still
accepted: it writes to the one dimension of the revision that has a member
with that code, looking only at the metric's own dimensions (those of the
grids it belongs to) when it has any, and at every dimension of the model when
it has none. When no dimension has that code, or more than one does, the write
answers **400** and asks for `dim_codes`. No dimension name is
treated specially, here or in `GET /api/grid`: without a `grid_def_id`, the
grid lists the revision's dimensions ordered by name, as a grid definition's
dimensions are. Members order by time index, then sort order, then code.

Known gaps: import does not refuse a calculated (non-input) metric, and
`POST /api/cells` skips `dim_codes` member codes it cannot resolve rather than
rejecting them.

HTTP errors are returned as JSON (`{"error": "..."}`) by the gateway helpers.

## The services listener

The optional services (forecasting and the AI Advisor) reach the
gateway on a listener of its own, not the API's port: `SERVICE_PORT` (8092 in
Compose). A worker signs in with its service's token, claims a job
(`POST /v1/claim`), and then, for that job only, renews its lease, reads what
its person may read, reports changes and finishes it
(`/v1/jobs/{id}/lease`, `/read`, `/changes`, `/finish`); a remote algorithm,
the AI provider's sandbox and the AI Advisor's calls go through
`/v1/jobs/{id}/remote/{method}`, `/provider/{method}` and `/advisor/*`. These
routes are in `internal/gateway/services.go` and not in `api/openapi.yaml`.

## OpenAPI status

`api/openapi.yaml` describes every route the gateway registers (251
operations); `route_spec_parity_test.go` fails CI when the router and the spec
disagree. It generates `internal/gateway/oas`, but `cmd/gateway` serves the
hand-written router, not the generated ogen server. When adding a route,
register it and add it to the spec in the same change.

## Protobuf types

`proto/*/v1` defines a few data types the domain packages store and pass
around (workflow definitions and runs, import jobs, notifications, calculation
partitions). There are no gRPC services: the HTTP API above is the only API.

## REST API connector

Connector endpoints (developer role) follow an atomic contract: for
`type: rest_api`, `POST/PATCH /api/developer/integrations[/{id}]` carry
metadata, the typed `rest_api/v1` config document and the schedule in one
call — there is no create-then-raw-config sequence. `POST {id}/test`
(`?dry_run=1` for the mapping dry-run report) and
`POST /api/integrations/{id}/run` return **202** with a `run_id`; poll
`GET /api/developer/integration-runs/{runId}` only while it reports
`queued`/`running`, and cancel via `POST …/cancel`. Testing a non-GET method
requires `acknowledge_side_effects=1`. Activation is refused until the
CURRENT configuration hash has a successful test; editing any
request-critical field (request, auth, response, pagination, direction,
target, protocol, sftp) invalidates it.

Credential connections (`/api/developer/integration-connections`) hold
secrets write-only — `secret` absent = keep, `null` = remove, object =
replace; responses carry only `has_secret`, and a connection referenced by an
integration cannot be deleted. Secrets are sealed with mandatory AES-256-GCM
under `INTEGRATION_CRED_KEY` (32+ bytes; required by the gateway and the
integration worker, no plaintext fallback). Run rows carry a machine
`error_code` — `dns | blocked_host | tls | timeout | auth | rate_limit |
http_error | invalid_data | too_large | cancelled | internal`, and for SFTP
`host_key | not_found` — with
sanitized messages and query-stripped attempt URLs, and `switched_off` for a
run of a connector switched off (or, scheduled, still a draft) by the time it
was claimed. The gateway never executes connector requests; `cmd/integration`
claims queued runs and is the only egress path (dev-only
`INTEGRATION_ALLOW_INSECURE=1`/`DEV_MODE=true` permit loopback fixtures). A
due schedule of a draft or switched-off connector advances without a run.

**Model links** (config `protocol: "model"`, added 2026-10-09) read a grid
of another model of the same tenant: `model: {model_id, grid, metrics?,
filters?, member_display?}`, `auth.type` none, no connection, `import_mode`
`replace` or `full_reload` (which clears the link's target grid first, no other grid). The grid is named and read in the source model's
active revision through the gateway's own `/api/grid`, as the link's owner
(`link_owner`, migration 127), so the gateway — not the worker — claims these
runs. Creating one, changing its config, activating it and testing it need a
developer of both models (400 otherwise), who becomes its owner. Any caller
that may run the integration (`POST /api/integrations/{id}/run`: a developer,
or a business user's dashboard button) runs it as the owner; the owner must
still build both models, checked when the run is queued (400) and when it
runs (`auth`). Each side holds a
switch: the connector's `enabled`, and `source_enabled`, shared by every
revision copy of the link (`link_id`):
`GET /api/developer/model-links` lists the links reading the request's model
and `PATCH /api/developer/model-links/{id}` `{"source_enabled": bool}` sets
its switch (404 unless the caller builds the source model);
`GET /api/developer/model-link-sources[?model_id=&grid=]` lists the models a
link may read; `GET /api/admin/model-links` and `PATCH
/api/admin/model-links/{id}` `{"enabled"?, "source_enabled"?}` give tenant
administrators both switches. Each switch is audited as
`integration.switched`. A model package carries a link without its source
model (imported as a draft).

Connections of auth type `oauth2_authorization_code` (added 2026-09-21; the
flow the connector had reserved) are connected once by a developer: `POST
/api/developer/integration-connections/{id}/oauth/start` records a pending
authorisation (PKCE S256, 15 minutes, a row so any gateway replica can
finish it) and answers the provider URL; the provider returns the browser
to the public `GET /api/integrations/oauth/callback`, which exchanges the
code with the connection's client secret — HTTP Basic, or in the body when
`meta.token_client_auth` is `post` — seals `access_token`, `refresh_token`
and `expires_at` next to the secret, and redirects to the console with
`?oauth=connected` or `?oauth=error&oauth_error=…`, never with a token. The
tokens belong to the connection: scheduled runs use them as they use a
bearer, refreshing (and storing a rotated refresh token) when expired.
`…/oauth/disconnect` forgets the tokens and keeps the client. Register
`<CONSOLE_URL>/api/integrations/oauth/callback` with the provider.

A pull can read a spreadsheet file from an SFTP server instead of calling an
API (added 2026-10-08): `"protocol": "sftp"` with
`"sftp": {"host", "host_key", "select": "fixed" | "newest", "path" | "folder"
+ "pattern", "sheet", "reshape"}`. Request, response and pagination are
ignored. The host takes port 22 only; it passes the same destination checks
as an HTTPS URL. Auth is `basic` (password) or `ssh_key` (a connection secret
of `username`, `private_key`, optional `passphrase`). A run reads nothing
from a server whose key is not pinned in `host_key` (authorized_keys form):
it fails with `host_key` and reports the presented key in `meta.host_key`
and `meta.host_key_fingerprint`, and a pinned key that changed adds
`meta.host_key_changed`. `select: newest` reads the most recently modified
.csv/.xlsx/.xlsm file in `folder` whose name matches the glob `pattern`.
Files are left in place, capped at 16 MB, and read with the file-import
reader (`sheet`, `reshape` as for file imports). Each run records
`meta.file`, `file_size`, `file_modified`, `file_sha256` and, for workbooks,
`sheets`. A scheduled run whose file has the same SHA-256 as the last
committed import writes nothing (`meta.unchanged`); a manual run always
imports.

Google Sheets imports (`POST /api/import/sheets/fetch`, integrations of type
`google_sheets`) read a link-shared sheet through Google's CSV export, or a
PRIVATE sheet through the tenant's own Google service account once someone
who builds in the application has stored its key file
(`PUT /api/developer/integrations/google-service-account`, under
Integrations › Google Sheets; `POST …/test` proves the key by obtaining a
token; developers and the tenant's administrators, scoped to the tenant of
the application in `X-App-Id`). One account per tenant, sealed in
`core.tenant_credential` with the same mandatory encryption, AAD-bound to
the tenant; only the address and the private key are kept. The fetch is the
Sheets API under a JWT bearer grant scoped to `spreadsheets.readonly`; the
sheet's owner shares it with the account's address like any collaborator.
There is no deployment-wide account.
