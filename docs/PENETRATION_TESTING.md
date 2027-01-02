# Having your installation tested

A penetration test is a firm trying to break into your installation as an
attacker would. The Security check shows what the software can see for itself;
a firm finds what such checks do not: a mistake in your network, a weak
password policy, or a fault in the software.

## Not the hosted Playground

The Playground at maverickbuilds.app is a test service, shared with other
organisations and holding no real data. Its terms do not allow testing it
(section 4, "What you may not do"). Install the release you use on your own
servers, as [the self-hosting guide](SELF_HOSTING.md) describes, and have that
tested. Nobody needs to ask us first.

## Before the test

1. **Choose what is tested.** A copy of your production installation, set up by
   the guide from the same release, gives the firm room to try what could break
   something. Testing production itself is closer to the truth: take a backup
   first (with Docker Compose, `docker compose exec backup backup-schedule.sh
   now`), agree a window, and ask the firm to leave out anything that deletes
   or floods (see the brief's rules).
2. **Tell whoever needs to know:** your hosting provider, if its terms ask for
   it, and your administrators. They receive e-mail alerts during the test:
   failed sign-ins, an address trying many accounts, new administrators and new
   API tokens (the [Security check](SECURITY_CHECK.md) lists them all).
3. **Prepare accounts.** Two workspaces, so the firm can try to reach one from
   the other, each with a person in every role: `tenant_admin`, `developer`,
   `business_admin` and `business_user`. Add a read-only and a read-write API
   token, and the Enterprise licence key if you use Enterprise features. Use
   made-up data: the firm will see all of it.
4. **Decide about the protections that slow a test down:**
   - each address may make thirty requests a minute to the sign-in pages
     (`SIGN_IN_ATTEMPTS_PER_MINUTE` in `.env`; on Kubernetes, the
     `sign-in-ratelimit` middleware). An IPv6 address counts with its /64
     block. Raise it for the test window, or keep it and let the firm say
     whether it held;
   - Keycloak locks an account after repeated wrong passwords;
   - Keycloak's admin console answers only the addresses in
     `KEYCLOAK_ADMIN_FROM`.

   Whatever you change, note it, and change it back afterwards.

## After the test

- **Fix what concerns your installation:** your network, firewall, passwords,
  backups and settings. The self-hosting guide's security checklist is the
  place to start.
- **Findings about the software itself** are welcome. Please send them to the
  project privately, as [SECURITY.md](../SECURITY.md) describes: a private
  security advisory on GitHub, or the contact in
  `https://maverickbuilds.app/.well-known/security.txt`. That is your choice,
  not a condition; if you do, we keep the report private until a release fixes
  it.
- **Record the test** on the Security check: **Penetration test by an outside
  firm**, **Confirm…**, with the day the report came and, in the note, the firm
  and where the report is kept. It counts for a year. Test again after a large
  change, or every year.

## The brief

Copy everything below this line into a document of your own, fill in the parts
in [brackets], and send it to the firms you ask for a quote.

---

### Penetration test of our maverickbuilds.app installation

#### 1. What it is

maverickbuilds.app is the platform on which [organisation] builds and runs its
planning and decision-making applications: grids of numbers with formulas,
dashboards, tables of records, approval workflows, file imports and an AI
assistant. We run it on our own servers, release [release, for example
2026.12.28], installed by its published guide with
[Docker Compose / Kubernetes].

- The source code is public:
  [github.com/Mavericka-SARL/maverick-builds-app](https://github.com/Mavericka-SARL/maverick-builds-app).
- The stack: a Go API gateway, a React/TypeScript console, PostgreSQL 16,
  Keycloak 26 for sign-in, and Caddy (Compose) or Traefik (Kubernetes) in
  front. [With the optional services: forecasting (Python), the
  sandbox that runs custom forecasting code, and the AI Advisor.] The
  container images of each release are signed.
- [One database for every workspace / A database per workspace.]

#### 2. What we want to learn

Whether an attacker could:

1. **cross workspaces:** read or change another workspace's data, by any route;
2. **gain access within a workspace:** a business user acting as an
   administrator or developer, or reading members, figures or records their
   access rules hide;
3. **take over an account:** through sign-in, invitations, password reset, API
   tokens or the connection ChatGPT and Claude use, or by getting around the
   two-step sign-in a workspace requires;
4. **reach our internal network** through the features that call out: the REST
   API connector, SFTP file sources, notification webhooks, links between
   models and installations, remote forecasting algorithms, and AI provider
   settings;
5. **run code or read files on the servers** through formulas, file imports
   (Excel, CSV), model packages, custom forecasting code [where the sandbox
   runs] or anything else that reads what people type or upload;
6. **use the AI features against their users:** instructions hidden in data,
   or making the AI Developer or the AI Advisor read or write beyond the
   person's own access, or the AI Advisor do more than its developer allowed;
7. **find weaknesses in how we installed it:** open ports, the Keycloak admin
   console, secrets, backups and their encryption keys.

#### 3. In scope

- The console at [https://console address] and sign-in at
  [https://sign-in address].
- [The server(s) at [addresses], from the internet / and from our internal
  network at [where].]
- Accounts: [two workspaces, each with a tenant_admin, a developer, a
  business_admin and a business_user]; a read-only and a read-write API token;
  [an Enterprise licence key].
- The source code of release [release], for a grey-box review if you recommend
  one.

#### 4. Out of scope

- The hosted Playground at maverickbuilds.app and anything else not named in
  section 3.
- Our hosting provider's own infrastructure, and [other systems of ours].
- Denial of service and load tests, [unless agreed for a window].
- Phishing or other approaches to our staff, and physical access.

#### 5. Rules

- Test between [start] and [end], from [the addresses you will give us
  beforehand].
- Use the accounts we give you, and made-up data only.
- Stop and call [contact person, telephone] at once if you reach data that is
  not test data, or a system out of scope.
- Delete what you created, and any data you copied, when the test ends.
- [We have changed these protections for the window: … / We left the sign-in
  limits and the account lock on: tell us whether they held.]

#### 6. Please look closely at

- **Workspace isolation:** the workspace header (`X-Tenant-Id`), application
  and model ids in every request, people who belong to several workspaces, and
  links between models.
- **Access rules:** per-member and per-metric access, and reads through
  dashboards, exports, the AI assistant and the chat connector, which should all
  apply the same rules.
- **The formula language and file imports:** everything a person can type or
  upload is read by the server.
- **The features that call out** (section 2, item 4), including redirects and
  host names that resolve to internal addresses.
- **API tokens and the chat connector's OAuth scopes:** read against write,
  revoking, and a workspace's switch that refuses changes from chat
  connections.
- **Sign-in:** invitations, password reset, two-step sign-in required by a
  workspace, and [Enterprise single sign-on / SCIM, if we use them].
- **Our installation:** what the network reaches, how secrets and backup keys
  are created and kept, and the upgrade path.

#### 7. What we expect back

- A report: each finding with its severity (CVSS 3.1 or 4.0), the component,
  steps to reproduce, the impact in plain words, and a recommended fix. Mark
  which findings concern our installation and which the software itself.
- A short summary for readers who are not engineers.
- Your method and coverage: what was tested, how (for example OWASP ASVS /
  WSTG), and what could not be.
- A retest of fixed findings within [eight] weeks, with a short letter of the
  result.
- Delivery by an encrypted channel.

#### 8. Your quote

- A fixed price and the number of tester-days for the installation, and for a
  grey-box code review if you recommend one.
- Your experience with multi-tenant applications, OAuth 2.0 / OpenID Connect
  and Keycloak, and applications with LLM features.
- The testers' qualifications (for example OSCP, CREST), your professional
  liability insurance, and your NDA.
- The earliest window you can offer.

Contact: [name, role, e-mail].
