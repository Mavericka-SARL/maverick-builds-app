# Chat connector (ChatGPT, Claude)

> **Last verified:** 2026-11-18 — `go test ./internal/gateway -run 'TestChatUpdatesRecords|TestMCPConnector|TestConnectorTokens|TestChatWritesCells'`
> (record updates, the signed-in account); 2026-10-14 — `go test ./internal/gateway -run 'TestMCPConnector|TestConnectorReachesTheRecordsQueryOnly|TestRecordTables'`
> (tables of records); 2026-10-10 — `go test ./internal/gateway -run 'TestMCPConnector|TestConnectorTokens|TestDelegatedReadGate|TestChatWritesCells|TestCellsBatchRoute|TestChatPluginReviewCases'`
> (cell writes); 2026-10-02 for the rest (shared and dedicated
> tenant databases);
> `MAVERICKS_KEYCLOAK_IT=1 go test ./internal/gateway -run TestConnectorClientsAgainstKeycloak`
> (Keycloak 24, and 26 on 2026-12-19, both hosts' sign-in flows); the in-chat view in Chromium with a
> simulated host. **Live on the hosted service** (app.maverickbuilds.app): the
> metadata, the 401 challenge and both hosts' sign-in pages checked from the
> internet. **Not yet verified inside ChatGPT or Claude themselves.**

A person connects ChatGPT or Claude to maverickbuilds.app once. The assistant
can then read the grids of the models they open, as them, and make tables,
charts, comparisons and reports in the conversation — and enter values into
the input cells they may edit, or update the records they may change, when
they ask it to. On the hosted service it
is available to every workspace, the Playground (the hosted Community
edition) included, and to
every person in it: the account menu (top right) → **Connect ChatGPT or
Claude** shows the connector URL and each host's client ID and secret.

## Tools

| Tool | What it does |
|---|---|
| `get_connection_access` | the account the connection is signed in as, your roles and what decides what you read and change |
| `list_models` | models you can open, across your workspaces |
| `list_sources` | a model's grids you can read |
| `describe_source` | a grid's metrics (input or calculated, aggregation, time summary, format) and dimensions |
| `list_members` | members of a grid dimension you can see, for filters and breakdowns |
| `query_grid` | engine totals for a filtered slice, or values per member of a dimension, or per combination of members of several (`then_by`: product by month in one read, at most 500 rows); a pick-list reads as its member (`text`), a text metric as its text where every dimension is filtered |
| `compare_grid` | two readings member by member, or combination by combination (actual vs budget, one period vs another): difference and percent change |
| `render_chart` | a bar, line, pie, scatter or histogram chart of a grid query |
| `render_report` | up to 10 sections — KPIs, tables, charts, comparisons — each a grid query |
| `list_dashboards` | a model's dashboards you can open, with folders and tags |
| `describe_dashboard` | a dashboard as a page: its text widgets' Markdown, its links to other dashboards resolved so they can be followed, and what each widget shows (grid, metrics, axis, fixed filters) or does — no numbers |
| `list_workflows` | a model's published workflows with their descriptions |
| `describe_workflow` | one workflow's start fields and steps: name, type, instructions, the roles that act on each, deadlines, which step follows |
| `list_tables` | a model's tables of records (requests, expenses, deals) with their fields, and whether their records have a status |
| `query_records` | a table's records, read-only: a page matching filters (by field, status or date), a search and a sort, with how many match; or totals over every matching record — count, count_distinct, sum, avg, min, max — grouped by up to 4 fields or a date's day, week, month, quarter or year |
| `write_cells` | enters up to 500 input cells of the active revision as you — numbers, texts, dates, pick-list choices, or clears — all or nothing; `dry_run` checks without writing |
| `update_record` | changes one record of a table as you — the fields named (the others keep their values) and/or its status — under the record form's checks; `dry_run` checks without saving |

Percentages read and write in percent units (25 for 25%) in every model: a model holding them as fractions (0.25 is 25%) answers `query_grid` with 25, and `write_cells` stores 25 as 0.25 there.

Charts and reports take **grid queries, never numbers**: each call reads the
grids as the person, now, so a chart can only show values the engine resolved
for them. Nothing is stored — no dashboard, widget or saved result. A host with
MCP Apps (Claude, ChatGPT) shows an interactive view (switch chart type,
refresh); every host also receives a text summary with the data table and a
PNG of each chart.

Not read through the connector: a widget's data, running workflow instances
and tasks, triggers, notifications, integrations, audit. Nothing but input
cells and the fields and status of existing records can be changed: not the
model, its members or tables, no record is added or deleted, and not workflows
or anyone's access.

### Reading records

A model's tables hold the records people save. `list_tables` reads
`GET /api/forms` and `query_records` the records query,
`POST /api/forms/{id}/records/query` — the route the records widget lists
records with, and the only route of a table the connector may reach (a POST
only for its body; it changes nothing). It reads exactly the records the
person sees in the console: in a table that shows each person their own
records, theirs unless they administer the application; never a record
naming a member or metric hidden from them. Totals are counted by the engine
over every such record, so the assistant never adds up a page.

### Reading the process

Dashboards and workflows explain how a model is meant to be used, so the
assistant can read them — through the console's own routes
(`GET /api/dashboards`, `/api/dashboards/{id}`, `/api/folders`,
`/api/workflow/definitions`, `/api/workflow/definitions/{id}`), with the
console's access: a dashboard is listed only when the person's business roles
give it to them, in the model's active revision.

- **No data from widgets.** `describe_dashboard` says which grid, metrics and
  fixed filters a widget shows; the numbers come from `query_grid`, the one
  path for numbers, with one set of checks.
- **What a widget names is the person's view.** A metric or member hidden
  from them is left out of a widget's description, as the grid reads leave it
  out; a widget on a grid they cannot read says only that. An image widget
  gives its alternative text, never the picture.
- **Links are followed by name**, as in the console (a `dashboard:Model/Name` link target):
  resolved against the models and dashboards the person opens, or marked as
  leading nowhere for them. A link to a page of the console's sidebar (a
  `page:Developer › Dimensions` target) is named as `page`, unchecked: which
  pages a person has depends on their roles in the console.
- **Workflow steps without machinery.** Name, type, written instructions,
  role names, deadline hours, completion label and routing — never a
  condition, a notification's recipients or anything naming a person
  (owner decision, 2026-10-10). The connector never starts, approves or
  submits a workflow.

### Entering values

`write_cells` writes through `POST /api/cells/batch`, which checks every cell
as the console checks a typed one before writing any: an input metric (never a
calculated one or a total), a leaf member of each of its dimensions, the
person's access rules (read-only and hidden members and metrics), workflow
locks, a system-managed revision, and the workspace's edition limits. One refused
cell refuses the call, listing each refused cell by its index, and nothing is
written; otherwise every cell is written in one transaction, the grid is
recalculated once, and `grid_change` automation rules fire as for a typed
cell. Each value is entered as the person (the cell history shows them), and
the audit log records one `cells.written` event per call, with the host's
client as `via`.

The tool is annotated as a write (`readOnlyHint: false`,
`destructiveHint: true`: it overwrites what a cell held), so ChatGPT and Claude
ask the person before a call unless they chose to allow it always; the
server's instructions also tell the assistant to confirm the values first.

### Updating records

`update_record` changes one record of a table in the model's active revision:
the fields it names, by field name from `list_tables` — the record's other
fields keep their values, including ones the person's access withholds — and,
for a table with a status, its status. It reads the record first
(`GET /api/records/{id}`) and refuses one that is not in the table named, then
saves through the console's own record route, `PUT /api/records/{id}` with
`fields`: the person's permissions on the record (its creator, or an
administrator of its table), the status moves they may make (a creator moves
between draft and submitted; approving is an administrator's), a parent record
already approved or rejected, and each field's rules (a select's options, a
dimension field's members the person may use, required fields). A field name
the table does not have is refused. A refusal saves nothing and says why. The
save is conditional on the status the check was made against (a record decided
in the meantime is refused), status moves fire the table's `form_submit` and
`form_approval` automation rules as in the console, and the grids the table
feeds are posted again from the record — so a pipeline grid fed by a deals
table changes by updating the deal, not the grid. The record's history keeps
the earlier values, and the audit log records a `form_record.updated` event
with the host's client as `via`. Annotated like `write_cells`
(`readOnlyHint: false`, `destructiveHint: true`).

## Security model

- **Separate tokens.** `/mcp` accepts a token only when it was issued to one
  of the registered host clients (`MCP_CLIENTS`, default `chatgpt-connector`,
  `claude-connector`), names the connector as its audience, and carries
  `models:read`. The REST API accepts only console tokens
  (`GATEWAY_TOKEN_CLIENTS`, default `mavericks-web`), so a host's token opens
  nothing but the connector.
- **Writing is a separate grant.** `write_cells` and `update_record` change
  data only for a token that also carries `grids:write`, which the person
  grants on the consent screen ("Change the grid values and records you can
  change…"). A
  connection made before that scope existed holds `models:read` only and
  writes nothing until the person disconnects and connects again.
- **The tenant decides.** A tenant administrator (or the platform
  administrator, for a tenant they pick) turns chat changes — cells and
  records alike — off under
  **Tenant admin › Chat connector** (`PUT /api/admin/connector-settings`); on
  by default. Reads through a connection, and writes in the console, are not
  affected.
- **Every read is the person's own.** A tool runs the console's own grid
  routes in-process, through the same middleware and handlers, as the token's
  subject: application and model grants, hidden and read-only members and
  metrics apply as in the console, decided again on every call. A disabled
  account or a removed grant or rule applies to the next call.
- **Listed routes only.** The gateway refuses a connector's request to
  anything but `/api/me`, `/api/apps`, `/api/demo`, `/api/grid`, `/api/grids`,
  `/api/grid/series` and the five dashboard and workflow reads above before a
  handler runs — and `POST /api/cells/batch` for
  `write_cells` and `PUT /api/records/{id}` for `update_record` alone: a model
  link's reads, which run through the same delegated path, cannot reach them.
- **Active revision only.** Reads and writes use each model's active
  revision, as every user does (the REST API enforces the same: other
  revisions are their builders').
- **The context is confirmed.** The application and model a tool names are
  checked against what the person may open. A filter on a member they cannot
  see is refused exactly like one that does not exist, never swapped for
  another member. Refusals disclose nothing; formulas and raw access rules are
  never returned.
- **Bounded.** Two requests per second per person (burst 60), 30 seconds per
  read or write, 500 members per breakdown, 500 cells per write, 5 series and
  200 categories per chart, 10 sections per report. Each call is logged with
  person, tool, duration and outcome — never arguments or results.

Anything returned to a chat stays in that chat's history; revoking access
stops later reads only.

## Setting it up

### 1. The gateway

| Variable | Meaning |
|---|---|
| `MCP_ENABLED` | `true` serves `/mcp` and its protected-resource metadata |
| `MCP_RESOURCE_URL` | the connector's public URL, default `CONSOLE_URL` + `/mcp` — what people paste into their chat app |
| `MCP_CLIENTS` | the registered host clients, default `chatgpt-connector,claude-connector` |
| `MCP_CLIENT_SECRETS` | those clients' secrets as `client-id=secret` pairs, comma-separated, from the optional secret `mavericks-connector`; shown to every signed-in person in the account menu (`GET /api/connector`) |
| `MCP_AUTHORIZATION_SERVER` | issuer named in the metadata, default this deployment's Keycloak realm |
| `MCP_SCOPE` | required scope, default `models:read` |
| `MCP_WRITE_SCOPE` | scope a token also needs for `write_cells` and `update_record`, default `grids:write` |
| `GATEWAY_TOKEN_CLIENTS` | clients whose tokens the REST API accepts, default `mavericks-web` |
| `MCP_OPENAI_APPS_CHALLENGE` | the ChatGPT plugin submission's domain-verification token, served at `/.well-known/openai-apps-challenge` when listing the connector in ChatGPT's app directory |

The ingress must route `/mcp`, `/.well-known/oauth-protected-resource` and
`/.well-known/oauth-protected-resource/mcp` on the console host to the gateway.
Use `pathType: Prefix` for `/mcp`: Traefik ranks routers by rule length, and an
`Exact` `Path(`/mcp`)` is shorter than the console's `PathPrefix(`/`)`, so the
console answered `/mcp` instead.
Keycloak must be reachable from the hosts (Anthropic's egress is
`160.79.104.0/21`).

### 2. Keycloak: one registered client per host

```sh
KEYCLOAK_ADMIN=… KEYCLOAK_ADMIN_PASSWORD=… go run ./cmd/connector-clients \
  -keycloak https://auth.example.com -resource https://app.example.com/mcp
```

The gateway image runs the same command, so a server without Go can too:

```sh
docker run --rm -e KEYCLOAK_ADMIN -e KEYCLOAK_ADMIN_PASSWORD \
  ghcr.io/mavericka-sarl/mavericks/gateway:<release> connector-clients \
  -keycloak https://auth.example.com -resource https://app.example.com/mcp
```

On a Docker Compose stack, `./setup.sh connector` does all of this section and
the next for you ([SELF_HOSTING.md](SELF_HOSTING.md), "Claude and ChatGPT").
`-secrets-env` prints only the gateway's `MCP_CLIENT_SECRETS=…` line, with
every client's secret.

It signs in as a master-realm administrator (the gateway's own service account
deliberately cannot change clients) and, idempotently, creates or updates:

- the client scope `models:read`, shown on the consent screen, whose tokens
  carry `MCP_RESOURCE_URL` as audience;
- the client scope `grids:write`, shown on the consent screen ("Change the
  grid values and records you can change…"); both scopes are default scopes of each
  client, so every new connection asks for both;
- `chatgpt-connector` — callbacks `https://chatgpt.com/connector_platform_oauth_redirect`
  and `https://chatgpt.com/connector/oauth/*`;
- `claude-connector` — callback `https://claude.ai/api/mcp/auth_callback`.

Both are confidential clients: authorization code with S256 PKCE only, consent
required, no realm roles in tokens, five-minute access tokens, refresh and
offline tokens allowed (the hosts keep the connection until the person revokes
it — in the chat app, or under the account menu's **Connect ChatGPT or Claude ›
Your connections**, which lists the hosts the person connected and ends one:
`DELETE /api/me/connections/{client}` revokes the consent, the offline tokens
and the sessions through the gateway's Keycloak administration client, so it
needs `KEYCLOAK_ADMIN_CLIENT_ID/SECRET`; without them the section is not
shown). It prints each client's id, and its secret when created (`-show-secrets`
reprints them). Put the secrets in the gateway's optional secret
`mavericks-connector` as `MCP_CLIENT_SECRETS=chatgpt-connector=…,claude-connector=…`
(sealed, in production) so the account menu can show them. The secrets
are shared by every workspace on the deployment — each person still signs in
as themselves — so treat them as a host credential, not a person's: rotating
one (Keycloak → the client → Credentials) means updating the secret and
reconnecting every chat that uses it. Run the command again after changing the
connector's URL, and once after upgrading to a release with `write_cells`: it
adds `grids:write` to both clients, and until then every connection reads only.
Run it again after upgrading to a release with `update_record`, which rewords
the `grids:write` consent text to name records; connections keep working
without it.

Offline access needs the realm's default role `offline_access`, which every
account created through the console, sign-up, SSO or SCIM has; accounts
imported from a realm file with explicit roles (the dev stack's `pat`, `sam`, …)
do not.

### 3. In each host (every user)

- **Claude** (claude.ai, Desktop, mobile): add a custom connector with the URL
  `MCP_RESOURCE_URL`, and under its advanced settings enter the
  `claude-connector` client id and secret.
- **ChatGPT** (developer mode / custom app): add the MCP server URL with OAuth,
  using the `chatgpt-connector` client id and secret.

Each person then signs in once with their own maverickbuilds.app account and
consents. Revoking that consent in Keycloak's account console, or disabling
the account, ends the connection. To allow writes on a connection made before
`grids:write` existed, remove the connector in the host and add it again.

## Local testing

With `DEV_MODE=true` and no JWKS, `/mcp` accepts `Authorization: Bearer dev:<persona>`
(an `X-Dev-User` value) instead of a real token, e.g. with the MCP Inspector
against `http://localhost:8080/mcp`; `dev-read:<persona>` stands for a
connection granted reading only.
