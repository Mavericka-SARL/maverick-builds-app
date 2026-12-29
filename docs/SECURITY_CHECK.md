# Security check

**Security check** is a page of the administration section. It says what is open,
unused or unconfirmed, puts what needs doing first, and leads to the page where it
is done. Opening it runs the checks.

- A **tenant administrator** sees the checks of their own tenant.
- A **platform administrator** sees the checks of the installation, or chooses a
  tenant and sees what its administrators see.

Nobody else can open it. It is part of every edition.

## What a row says

| Status | Meaning |
|---|---|
| Failed | A hole. Administrators are told when a check starts to fail |
| Needs attention | Worth looking at; nothing is broken |
| Needs confirmation | Only a person can verify it, and nobody has, or too long ago |
| Passed | Nothing to do |
| Not applicable | There is nothing of the kind here |

## The checks of a tenant

| Check | Points out |
|---|---|
| Administrator access | More than three administrators who are also more than one in five of the accounts; administrators and developers not here for 90 days; no administrator at all |
| Two-step sign-in of administrators | Administrators and developers who sign in with a password alone: attention, or failed where two-step sign-in is required (the console stops them, their API tokens are not stopped). Nobody is made to set it up unless it is required (**Sign-ins**, below). Each person turns it on for themselves, in the account menu under **Password and two-step sign-in**; **Your two-step sign-in** on this row leads there too. With single sign-on the second step is your identity provider's, and somebody confirms it is there (180 days) |
| API tokens | Tokens not used for 90 days, and tokens valid for more than 90 days |
| Who can join without an invitation | Single sign-on that makes accounts for a public e-mail domain such as gmail.com (failed), or with more than a business user's access |
| Inactive accounts | Accounts not used for 90 days, and invitations not accepted for 30 |
| Integrations and AI providers | What is connected: connections to other systems, AI keys, and who connected ChatGPT or Claude; connections not used for 90 days |
| Where the data goes: hosting and AI | Where the installation keeps data (as its operator states it, `LEGAL_HOSTING`), the workspace's AI switch ([AI_KEYS.md](AI_KEYS.md#the-ai-switch)), and each AI provider that can receive its data, through whose key or connection. Attention while providers can receive data and nobody has chosen which |
| Access reviewed by a person | A person confirms that the list of people and roles is right (90 days) |
| Webhooks | Where the tenant's notifications are posted (the address, without its path), and attention when it is reached over `http://` or the posts carry no signature. The signing secret is stored sealed under the deployment's key |
| Penetration test by an outside firm | A person records a test of the installation the workspace runs on, with the firm and where its report is in the note (a year). Not asked on the hosted Playground, a test service: [PENETRATION_TESTING.md](PENETRATION_TESTING.md) says how to have your own installation tested |

## The checks of the installation

| Check | Points out |
|---|---|
| Encryption keys | `SECRETS_ENCRYPTION_KEY`, `INTEGRATION_CRED_KEY` or `TOKEN_HASH_KEY` missing or too short; secrets stored without encryption |
| HTTPS and certificates | A certificate that browsers refuse (failed), or with less than 21 days to run (failed below 7), no redirect from `http://`, no HSTS. The gateway opens its own public addresses; one it cannot reach itself needs a look from another network, and is no failure |
| Public sign-up | `SIGNUP_ENABLED` on an installation that is not the Playground |
| Encryption keys kept apart from backups | A person confirms it (180 days) |
| Backups | The newest backup that worked and the newest that failed, as the backup job reports each run: failed when the last run failed or none has worked for two days, attention when a night was missed. Also attention when backups are not encrypted, stay on the installation's own server or cluster, or nobody is told by e-mail (`ALERT_EMAIL`). Where the watchdog runs beside the database (Compose) its verdict counts too, and where the database archives continuously (WAL-G) a failing archive fails. The tests with the private keys, which nothing on the server holds (`./setup.sh backup-test`; on Kubernetes `backup-test.sh` and `walg-test.sh`, [Testing a backup](SELF_HOSTING.md#testing-a-backup)): attention when encrypted dumps were not opened with their key in 90 days, failed when the last test of the dumps or of the archive did not open them |
| Restore tested by a person | A person restored a backup somewhere spare and checked the data, and confirms it (180 days) |
| Database and admin consoles closed to the network | From the server itself, the gateway tries its public addresses on the ports that stay inside the stack (PostgreSQL 5432, PgBouncer 5433 and 6432, Keycloak 8080 and 8443, the storage or Keycloak's management port 9000, a storage console 9001), and asks the sign-in host's `/admin`, which the proxy refuses (403) to whoever `KEYCLOAK_ADMIN_FROM` does not name. It checks the sign-in host's certificate as a browser would: behind one the server does not trust, `/admin` is not asked, and the row says so. Anything answering fails; what could not be tried needs attention. It cannot see past a firewall in front of the server, hence the next row |
| Only ports 80 and 443 open to the network | A person scans the server from another network, or reads the firewall's rules, and confirms (180 days) |
| Where the installation sends data | Every place outside the installation it sends data to, as far as the gateway knows: the e-mail relay, the backups' storage, AI providers with the installation's or the workspaces' keys, the chat connector's hosts, the update check, a telemetry collector, the workspaces' webhooks (each address, with how many workspaces post there), and the workspaces' connections to other systems. For the records of who processes the data |
| Release and updates | The release this installation runs, and its PostgreSQL. With `UPDATE_CHECK=true` the gateway asks GitHub once a day for the newest release: an older one needs attention, and one older than the newest with security fixes fails. Without it, a person compares with the releases page and confirms (30 days). A build that is not a release has nothing to compare with |
| Sign-in records | Whether the gateway reads the sign-in service's events (failed when it may not: `view-events`), and how far its copy is behind the newest: attention from 10 minutes, or when the last copy stopped with more to read; failed from an hour. Attention too when the sign-in service does not record a kind of event the page and the alerts read, as a realm made before release 2026.12.28 does not record a passkey removed (`./setup.sh keycloak` adds it) |
| E-mail relay | Attention when no mail relay is set (`SMTP_HOST`): security alerts then reach administrators only in the console, and password links and invitations are not sent |
| Penetration test by an outside firm | A person records a test of the installation, with the firm and where its report is in the note (a year): [PENETRATION_TESTING.md](PENETRATION_TESTING.md) |

On the hosted Playground a tenant cannot see or mend the servers: the page says who
looks after them and when their checks last ran.

## The report

With the Enterprise Edition (feature `security_report`, from feature schedule
`2026-12`, [LICENSING.md](LICENSING.md)) the page offers the checks as a dated
report to hand over, for auditors and procurement questionnaires:

- **Report (CSV)**: what it is of, when it was checked, the release, who
  downloaded it, then one row per check with its status, risk, what was found,
  what to do, the details and any confirmation. No cell can start a formula
  when the file is opened in a spreadsheet.
- **Report to print**: the same as a page in a tab of its own, to print or
  save as PDF. Nothing in it runs.

The checks run as the report is made, for the same people and scope as the
page, and the audit log has each download (`security_check.report`). The
checks themselves are part of every edition.

## On the server

The installation's checks also run in the gateway image, for whoever runs the
server: `./setup.sh check` prints them (with the gateway's, Keycloak's and
PostgreSQL's versions), and on Kubernetes
`kubectl -n mavericks exec deploy/gateway -- /app security-check` does. It
reads and records nothing, and exits 1 when a check failed. What only a
person can confirm shows as `ask`: it is confirmed in the console, where the
confirmation is kept.

## Confirming

**Confirm…** asks for the day it was done and an optional note. The person's name,
the day and the note are kept, and the audit log has the confirmation
(`security_check.confirmed`). When it expires the check asks again. It needs a
person signed in to the console: an API token cannot confirm.

## Sign-ins

**Tenant admin › Sign-ins** lists the sign-ins of the tenant's people, newest
first: who, when, from which address, to which application, and why a sign-in
failed (a wrong password, an account that is disabled or made to wait after too
many failures). It also shows password resets and changes, and two-step sign-in set
up or removed. Records are kept 90 days, as long as the sign-in service keeps
them. A platform administrator who chooses no tenant sees every account's,
including sign-ins tried with a name that has no account.

**Two-step sign-in required.** On the same page an administrator can require
the tenant's people to sign in with a code from an authenticator app as well as
their password; a platform administrator who chooses no tenant, everyone on the
installation. Someone who signs in with a password and has no authenticator app
or passkey is then shown how to set one up, and can use nothing else until they
have; from then on the sign-in service asks for the code every time. The page
lists who that is. An administrator without two-step sign-in cannot require it
of others. API tokens are no sign-in and are not affected, nor are people who
sign in only through Google or single sign-on: their provider's two-step
sign-in applies. Each change is in the audit log.

The gateway copies the sign-in service's events every minute. For that its
Keycloak account holds the read-only `view-events` right
(`./setup.sh keycloak`, or `scripts/keycloak-provisioning-setup.sh`); until then
the page says the events are not read.

Each copy moves forward from the newest event it holds, page after page until it
has caught up or forty seconds have passed, then reads the five minutes before
that again in part, for an event that arrived late. Only a flood larger than the
sign-in service can hand over in that time leaves the copy behind, and the next
copy goes on from there; the Security check's **Sign-in records** row says how
far behind it is meanwhile.

The alerts below look at what was copied in the last ten minutes, whatever
its own time: a burst that reaches the gateway late, because the copy was
behind or the gateway was down, is told when it arrives. The export follows the
order of the copy as well ([AUDIT_EXPORT.md](AUDIT_EXPORT.md#sign-ins)).

The sign-in service records each kind of event the page and the alerts read: a
realm made before release 2026.12.28 does not record a passkey removed
(`REMOVE_CREDENTIAL`) until `./setup.sh keycloak` (on Kubernetes,
`scripts/keycloak-realm-hardening.sh`) adds the kinds it lacks; the **Sign-in
records** row says so meanwhile.

**Too many sign-in attempts from one address.** Keycloak locks an account after
ten wrong passwords; one address trying many accounts is limited before Keycloak:
30 requests a minute to the sign-in pages (the sign-in form with a password,
a two-step code or a passkey, and the pages after it: setting up a second step,
a new password, the e-mail check, signing in with another identity provider;
their links too, such as "send the e-mail again"),
then "Too many sign-in attempts" for a minute. The "Forgot password?" form has
its own five a minute. An IPv6 address counts with its /64 block, which one
household or server holds whole, in the limits as in the alerts. With Docker
Compose, Caddy asks the gateway (`SIGN_IN_ATTEMPTS_PER_MINUTE` in `.env`); on
Kubernetes, Traefik's `sign-in-ratelimit` middleware does it. Both count each
request to those pages.

## What administrators are told by themselves

Within a minute or so, in the notification centre and by e-mail, whatever the
tenant chose for e-mail, when the installation can send it
([NOTIFICATIONS.md](NOTIFICATIONS.md)):

- **a new administrator or developer**: every other administrator is told;
- **a new API token**: every administrator and the person it acts as are told;
- **two-step sign-in reset by an administrator** (a lost phone): the person is
  signed out everywhere, and the person and every other administrator are told.
  A reset that stops part of the way is recorded and told too, and says how many
  were removed;
- **two-step sign-in reset on the server** (`./setup.sh reset-two-step`, for an
  administrator who is locked out): within a minute it is in the audit log of
  each workspace the person belongs to, with "server" as who did it, and the
  person, those workspaces' administrators and the platform administrators are
  told;
- **one address failing to sign in to five or more of the tenant's accounts within 15
  minutes** (one password tried at many accounts, which each account's own lock
  does not see), an IPv6 /64 block counting as one address: every administrator
  is told, once while it lasts. Across the installation, ten or more names from
  one address, names nobody has included, tell the platform administrators. A
  workspace with its own database that nobody is using is woken for it;
- **an administrator removing their authenticator app or passkey** on their
  account page: every administrator and the person are told, once for each
  removal (Keycloak writes two events for an app);
- **an administrator's password changed, or an authenticator app or passkey
  added** to their account (on their account page, at a sign-in that asks for
  it, or by a forgotten-password e-mail): every administrator and the person
  are told, once for each change, with the address it came from. Someone who
  holds an administrator's password could add their own second step and keep
  the account; when it was the person, nothing needs doing;
- **failed sign-ins spread over many addresses**: 30 or more within 15 minutes
  at 10 or more of the tenant's accounts, from addresses none of which tried
  enough accounts to be told of on its own (passwords tried from many
  addresses at once, a few at each account, which neither the account's alert
  nor the address's sees): every administrator is told, once while it lasts.
  The same across the installation, names nobody has included, tells the
  platform administrators. A workspace with its own database that nobody is
  using is woken for it, and for a sign-in method added or removed;
- **an administrator signing in from a new network** (Enterprise, feature
  `new_network_alert`): a network, the same /24 or /48, none of their sign-ins of
  the last 90 days came from; every administrator and the person are told. A
  first sign-in on record is not news;
- **five failed sign-ins to one account within 15 minutes**: every administrator
  and the person are told, with the addresses they came from; for the same
  account again an hour later at the soonest. A workspace with its own database
  that nobody is using is woken for it.

The gateway compares who holds access now with what it saw before, instead of
relying on the pages that give it. So a role or a token written straight into the
database is noticed too. What is there when it first looks is not reported.

The checks also run every day by themselves, and administrators are told when one
**starts** to fail — once, not every day. On the page, **E-mail the administrators when a check
starts to fail** sends that by e-mail as well, whatever the tenant chose for
e-mail; off until somebody turns it on. A tenant nobody uses is not woken for it:
its checks run when somebody comes.

## For developers

`internal/securitycheck` holds the rules and reads nothing itself;
`internal/gateway/security_check.go` gathers the facts and serves the page;
`internal/gateway/security_watch.go` is the watch. The tables are
`platform.security_confirmation`, `platform.security_result` and
`platform.security_seen` (migration 218), a tenant's rows in its own database.
`internal/gateway/sign_ins.go` copies the sign-in events into
`platform.sign_in_event` in the control database (migration 222) and serves
the Sign-ins page; each tenant's watch reads its own people's failures from there.
`internal/gateway/two_step.go` keeps the requirement in `platform.sign_in_policy`
(migration 223): a tenant's row in its own database, the installation's (no
tenant) in the control database.

The gateway cannot see the backup job or its storage, so each run reports what
it did to `platform.backup_report` in the control database (migration 220,
`deploy/docker/pg-backup/backup-report.sh`): when, whether it worked, how many
dumps and their size, whether they were encrypted, the storage's host (never
its credentials), and whether `ALERT_EMAIL` is set. A report that cannot be
written never fails the run. On Kubernetes the watchdog never touches the
database, so only the backup job reports there. The update check is
`internal/gateway/update_check.go`.
