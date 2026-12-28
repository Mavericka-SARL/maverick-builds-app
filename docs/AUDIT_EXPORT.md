# Audit log export and retention

> **Last verified:** 2026-10-11 (every path, variable, route and identifier it names checked against the code)

An enterprise feature (`audit_export`). Every write to the audit log goes
through `pkg/auditlog.Log`; this is how the result leaves the platform.

## Export

**Tenant admin › Audit Log › Export**: choose a format and a date range and
download. The scope is exactly the listing's: a tenant admin gets the
events of their own tenant, a platform admin everything. The download is
streamed and complete: without `limit` or `after` the gateway pages through
the whole matching log itself (100,000 events per internal page, one CSV
header), so it is bound neither by the listing's 200 rows nor by a page
size. With a database per tenant, "everything" is every database: a
platform admin who names no tenant downloads each tenant's events and the
platform's own, one after another under one header, each row naming its
tenant (`tenant_id`, `control-plane` for the platform's own). It used to be the
platform's own events alone. Naming a tenant (`X-Tenant-Id`) exports that
tenant's.

- **CSV** — one row per event with a stable column order:
  `occurred_at, category, event_type, actor_name, actor_email, actor_role,
  application_id, application_name, revision_id, revision_name,
  resource_type, resource_id, metadata (JSON), id, tenant_id`. `tenant_id`
  names the tenant whose database holds the event, with a database per
  tenant; it is empty with one shared database. People choose their own
  names, so a value that would start a formula in a spreadsheet (`=`, `+`,
  `-`, `@`) is written with an apostrophe in front, which keeps it as text.
- **JSON Lines** — one object per event, with `metadata`, `before_state`
  and `after_state` as JSON.

Every export is itself recorded (`audit.exported`: who, format, range).

## Feeding a SIEM (collector pull)

The same endpoint streams JSON Lines with a cursor, oldest first, so a
collector can pull everything and then only what is new:

```
GET /api/admin/audit/export?format=jsonl&since=2026-09-01&limit=10000
```

Passing `limit` (default 10,000, at most 100,000) or `after` makes the
request one page. When a page is full, the final line is
`{"next_cursor": "…"}`; pass it back
as `after=` for the next page and stop when a response ends without one.
The cursor is the position after an event (its time and id), so it is
stable across events with the same timestamp and across restarts. Poll on a
schedule with the last cursor you stored; nothing is missed and nothing is
repeated. Authenticate as an administrator: a **read-only API token** of an
account holding the `tenant_admin` (or `platform_admin`) role is the usual way
(the account menu, **API tokens**, access "read"; `Authorization: Bearer
mvx_…`). It reads the export and nothing it can change, and does not expire
mid-pull as a Keycloak access token does. A token acts as its person: when
they leave, make the collector a new one. With a
database per tenant a cursor follows one database, so a platform admin's
paged pull names the tenant in `X-Tenant-Id` (`control-plane` for the platform's
own events); one naming none is refused with 409. Run one collector per
tenant.

### Sign-ins

`source=sign_ins` exports the sign-in records the **Sign-ins** page shows —
sign-ins, failed ones and why, password and two-step changes, with the address
— in the same formats and the same row shape as audit events: `category`
`sign_in`, `event_type` `sign_in.login`, `sign_in.login_error` and so on, the
person as the actor, and `ip_address`, `client_id`, `error` and `username` in
`metadata`. They have a cursor of their own: a collector pulls
`source=sign_ins` beside the audit events, each with its own `after=`. A
tenant's administrators get their people's; a platform administrator naming no
tenant every account's, names nobody has included. Kept 90 days, as the sign-in
service keeps them.

```
GET /api/admin/audit/export?source=sign_ins&format=jsonl&since=2026-12-01&limit=10000
```

A collector's pages of sign-ins (with `limit` or `after`) follow the order in
which the gateway copied the records, not their own time (since 2026.12.28):
when the copy falls behind, a record that arrives late still comes after the
cursor you stored. A page holds the records copied at least 30 seconds before,
when all that come before them are written. A cursor from an earlier release
still works. A download without `limit` lists the records by their time.

## Retention

**Tenant admin › Audit Log › Retention**: how many days of events to keep. `0`
(the default) keeps them forever. Any other value is at least **30 days** —
an audit log that a setting can empty is not an audit log — and the
platform refuses less. A daily sweep removes events older than the
retention. It runs only while the licence includes the feature: if a key
lapses, events are kept, never deleted. Export before shortening retention;
the sweep does not archive.

Retention is **per tenant** (migration 091): the sweep removes each
tenant's events — those of its applications, or of its users where an
event names no application — by that tenant's own days; platform-level
events with neither are kept. A platform admin sets any tenant's retention
by naming it (`X-Tenant-Id`), and on `deployment_settings` the deployment's
default, which a tenant follows until it sets its own (`DELETE
/api/admin/audit/settings` returns it to following).

Changing retention is recorded (`audit.retention_updated`).

## Where the code lives

- `ee/auditexport` — streaming, formats, the cursor, retention and the sweep.
- `internal/gateway/audit_export.go` — the routes, behind
  `requireFeature(license.FeatureAuditExport)`; `auditScope` in
  `handler.go` is the one definition of "your events", shared with the
  listing.
- `migrations/082_audit_export.sql` — `audit.settings` and the cursor index.
- `web/src/ee/auditexport/AuditExportPanel.tsx` — the panel above the
  Audit Log table.
