# Self-hosting maverickbuilds.app

This guide takes you from an empty server to a running deployment that your
own people sign in to, with backups you have restored at least once. It is
written for whoever runs servers at your organisation: it assumes you know
your way around a Linux shell and DNS, and for the Kubernetes path, around
`kubectl`.

Everything runs on your infrastructure. Nothing calls home, and no license
key is needed: without one the platform runs the **Community Edition**, which
is the whole product except the features listed in
[LICENSING.md](LICENSING.md#gated-features) (single sign-on, SCIM, per-cell
history, audit export, usage analytics, tenant-level AI keys, white-labelling).
Read the [Sustainable Use License](../LICENSE) before you start: it permits
internal use only. Your own employees and contractors may use the platform;
nobody outside your company may sign in to it, and hosting it for others,
building on it for clients or reselling it needs a Commercial License.
The gated features' code is in every image and stays switched off without a
key, as its [Enterprise Features License](../ee/LICENSE) permits.

## Choose how to install

| | [Simple setup](#simple-setup) | [Full installation](#full-installation-with-docker-compose) | [Kubernetes](#install-on-kubernetes) |
|---|---|---|---|
| For | Trying it, or a small team on one server | A company that relies on it: a team to a few hundred users, one server | Several nodes, rolling upgrades, point-in-time recovery |
| How | One command and a few questions | Nine steps, each with a check | Your own overlay on our manifests |
| People get in with | A first password you hand them | An invitation by e-mail | An invitation by e-mail |
| Backups | Every day, encrypted, on the same machine | Every day, encrypted, kept elsewhere | Continuous, encrypted, kept elsewhere |
| Time | Minutes | Under an hour, most of it DNS and e-mail | Half a day |

**Start with the simple setup if you are not sure.** It is the same platform,
and [what it leaves out](#from-simple-to-full) can be added later, in the same
folder, without installing again.

What is never left out: HTTPS, random secrets made for your installation, the
password rules, a lock after ten wrong passwords, the record of sign-ins, and the
console's [Security check](SECURITY_CHECK.md), which says what is still open.

Both run 9 containers on one machine: the gateway, the web console, the
integration worker, PostgreSQL, Keycloak, the object storage, a daily backup job, a disk-space
watchdog, and Caddy for HTTPS.

Every release publishes its images for x86-64 (amd64) and ARM (arm64), so
no machine has to build anything. With changes of your own, the same containers are
built from this repository's source. Docker Compose and Kubernetes run the same
code, the same database schema and the same sign-in service, so moving from one to
the other later is a backup and a restore.

---

## Simple setup

### 1. What you need

- A computer or a server with 4 GB of memory for Docker and 30 GB of free disk.
  - **Linux:** [Docker Engine](https://docs.docker.com/engine/install/) with the
    Compose plugin, 2.24 or later. Your user must be allowed to use it:
    `sudo usermod -aG docker $USER`, then log out and in again.
  - **Mac:** Docker Desktop: do the steps under [On macOS](#on-macos) first.
  - **Windows:** WSL 2 and Docker Desktop: do the steps under
    [On Windows](#on-windows) first, and run everything below in the **Ubuntu**
    terminal.
- `git`, `curl`, `openssl` and `python3`.
- Ports 80 and 443 free on that machine: no other web server on it.
- Only if people will open it from **other** computers: two DNS names that point
  at the machine, for example `planning.yourcompany.com` and
  `auth.planning.yourcompany.com`, and ports 80 and 443 open in its firewall.

### 2. Install

In a terminal on that machine:

```bash
git clone https://github.com/Mavericka-SARL/maverick-builds-app.git maverickbuilds
cd maverickbuilds
git checkout 2027.01.02          # a release: the newest is on the Releases page
cd deploy/compose
./setup.sh install
```

It asks:

| Question | Answer |
|---|---|
| Simple or full | `1` |
| Where will people open it | `1` for this computer only, or `2` for other computers too |
| Names, and whether the internet reaches this server (only after `2`) | Your two DNS names. `y` gives you certificates every browser trusts. `n`, for a private network, makes certificates that browsers warn about |
| Your e-mail address, name and a password | You sign in with these. The password needs 12 characters or more |

Then it downloads the platform (about 1 GB), starts it, makes your account and
checks that everything answers. It ends with `Ready:` and the address.

If it stops, it says why. Put that right and run `./setup.sh simple`: it goes on
from where it was.

### 3. First steps

1. Open the address it printed. If the machine made its own certificate, the browser
   warns the first time. In Chrome and Edge choose **Advanced**, then **Proceed**; in
   Firefox **Advanced**, then **Accept the Risk and Continue**; in Safari **Show
   Details**, then **visit this website**. Your browser asks twice, because the
   sign-in page has a name of its own. The last lines of the setup show the command
   that ends the warnings. On a Mac before macOS 26, Safari does not find
   `mavericks.localhost`: open it in Chrome, Edge or Firefox.
2. Sign in with your e-mail address and password.
3. **Applications › New tenant**: enter your organisation's name and press
   **Create tenant**. The console opens on the tour.
4. **Users › Invite user**: enter the person's e-mail address, name and role, and
   press **Create user**. The console shows their first password once. Hand it
   over; they choose their own when they sign in.
5. Put a copy of the file `.env`, and the backups' private key the setup showed at
   the end, in your password manager. Without both, a backup cannot be used: the
   server does not keep the private key.

[Step 8](#step-8--first-steps-in-the-console) says more about tenants and roles,
[Operating a Compose deployment](#operating-a-compose-deployment) about backups,
restoring and upgrades.

### From simple to full

| The simple setup leaves out | So until you add it |
|---|---|
| E-mail | Nobody is invited or reminded by e-mail, and a forgotten password is reset in [Keycloak's admin console](#keycloaks-admin-console) |
| Backups kept elsewhere | A backup undoes a mistake. It does not survive the loss of the machine |
| Two-step sign-in | A password alone opens an administrator's account |

Before other people rely on the platform, add them in this order, in
`deploy/compose`:

1. **Names of your own**, if it ran on `mavericks.localhost`: do
   [Step 1](#step-1--prepare-the-server), then in `.env` set `CONSOLE_HOST` and
   `AUTH_HOST` to the two names. If the internet reaches the server under them, also
   empty the line `CADDY_CERTS=`, for certificates every browser trusts. Then run:

   ```bash
   docker compose up -d
   ./setup.sh keycloak
   ```

2. **E-mail:** in `.env` set the `SMTP_*` lines ([Step 3](#step-3--configure)) and
   `TEMPORARY_PASSWORDS=false`, and run the same two commands, the second with an
   address that receives a test message:

   ```bash
   docker compose up -d
   SMTP_TEST_TO=you@example.com ./setup.sh keycloak
   ```

3. **The rest** is [Step 9](#step-9--before-other-people-rely-on-it) of the full
   installation: backups, two-step sign-in and a look at the admin console.
4. `./setup.sh check`

---

## Requirements

### For either path

- **Two DNS names** pointing at the deployment: one for the console and its
  API (say `mavericks.example.com`) and one for the sign-in service
  (`auth.mavericks.example.com`). Sign-in is Keycloak, and it runs on its own
  host name.
- **An SMTP relay**, recommended. An administrator adds a user by having the
  platform e-mail them a link to set their own password, and when the e-mail
  cannot be sent the user is not created. The same relay carries
  notifications and task reminders. Any relay works — your organisation's own,
  or a sending service such as Amazon SES, Postmark or Resend — with or without
  authentication, on port 587 (STARTTLS) or 465 (TLS). An internal relay on
  port 25 works with Docker Compose; on Kubernetes the network policies only
  let 587 and 465 out. Without a relay, administrators hand new users a
  temporary password instead ([Adding users without an SMTP
  relay](#adding-users-without-an-smtp-relay)).
- **Somewhere else to keep backups**: an S3-compatible bucket that does not
  live on the same machine or cluster as the database. The platform backs up
  on its own by default, but to storage next to the data, which survives a
  mistake and not the loss of the server.
- **Internet access while building**, to fetch base images, Go modules, npm
  packages and the object storage's source. Once built, the platform itself only calls out
  for the features that need it (AI providers, Google Sheets, REST connectors
  your users configure, and your SMTP relay).
- On the machine you install from: `git`, `bash`, `curl`, `openssl` and
  `python3` (the setup scripts use it to read JSON).

### For Docker Compose

| | Minimum | Recommended |
|---|---|---|
| CPU | 2 cores | 4 cores |
| Memory | 4 GB | 8 GB |
| Disk | 30 GB | 60 GB or more, depending on your data |
| OS | 64-bit Linux, x86-64 or arm64; or Windows 10 (22H2) or 11 through WSL 2, see [On Windows](#on-windows) | a current Ubuntu or Debian LTS release |
| Software | Docker Engine with the Compose v2 plugin, 2.24 or later (`docker compose version`) | |

The running platform idles at about 1 GB of memory, three quarters of it
Keycloak, and grows with large models and recalculations. Building the
images from source instead of pulling them needs more: the Go and Node.js
compilers want 3–4 GB free while they run.

Ports **80 and 443** must be free on the server and, for certificates from
Let's Encrypt, reachable from the internet. Nothing else is published.

### For Kubernetes

- A supported Kubernetes release. This guide was verified on 1.37.
- **Traefik**, installed in a namespace named `traefik` with
  [`deploy/k8s/bootstrap/traefik-values.yaml`](../deploy/k8s/bootstrap/traefik-values.yaml)
  (step 1): the Ingress uses its `traefik` class, and the network policies
  admit sign-in traffic to Keycloak from that namespace. To use another
  controller instead, change `ingressClassName` in your overlay and the
  `keycloak` policy's namespace in
  [`deploy/k8s/base/networkpolicy.yaml`](../deploy/k8s/base/networkpolicy.yaml),
  and give it an HTTP-to-HTTPS redirect that leaves cert-manager's challenge
  path alone. (Until 2026-09 these manifests used ingress-nginx, whose
  upstream project was retired in March 2026.)
- **cert-manager**, for certificates (or your own TLS secrets).
- A **StorageClass** with `ReadWriteOnce` volumes: 20 GiB for PostgreSQL
  and, if the object storage runs in the cluster, 20 GiB for it.
- A network plugin that **enforces NetworkPolicy** (Calico, Cilium, k3s's
  built-in controller, kind's kindnet). Without enforcement the policies are
  ignored rather than harmful, and you lose their isolation.
- A **container registry** the cluster can pull from, and Docker with buildx
  on a machine of the cluster's CPU architecture, to build the 19 images.
- Capacity: the 23 pods request 1.6 CPU and 2.5 GiB of memory and may grow to
  their limits, about 8 CPU and 9 GiB, under load. A single node of 4 CPU /
  8 GB runs the whole platform for evaluation (idle, it used 2.7 GB including
  Kubernetes itself); three such nodes are a sensible floor for production.

---

## Full installation with Docker Compose

The stack lives in [`deploy/compose/`](../deploy/compose/):

| Container | Role |
|---|---|
| `proxy` | Caddy: the only published ports, HTTPS with automatic certificates, routing by host name |
| `web` | The console (static files) |
| `gateway` | The API and every background job: calculations, workflows, notifications, schedules |
| `integration` | Runs REST API connector syncs and SFTP file imports |
| `keycloak` | Sign-in, passwords, invitations |
| `postgres` | PostgreSQL 16: the platform's database, Keycloak's database, and one database per tenant if you choose that |
| `storage` | Object storage for the backups, by default: Versity S3 Gateway, keeping each backup as a plain file in its volume |
| `backup` | Dumps every database once a day |
| `disk-watchdog` | Warns by e-mail before the database's disk fills up (with `ALERT_EMAIL` set) |

### On Windows

The stack runs on Windows 10 (22H2) or 11 inside **WSL 2**, the Linux that
ships with Windows. Do this first, then follow the [simple setup](#simple-setup)
or steps 2 to 9 **in the Ubuntu terminal**, never in PowerShell or Git Bash: `setup.sh` is a bash script that
needs `python3`, and the containers are Linux containers either way.

1. In PowerShell, as administrator, install WSL 2 with Ubuntu, and restart
   when it asks:

   ```powershell
   wsl --install -d Ubuntu
   ```

   Open **Ubuntu** from the Start menu once and choose a Linux user name and
   password.
2. Install [Docker Desktop](https://docs.docker.com/desktop/setup/install/windows-install/)
   with its default WSL 2 back end. In **Settings › Resources › WSL
   integration**, turn on **Ubuntu**; in **Settings › General**, turn on
   **Start Docker Desktop when you sign in**, because the platform, and its
   nightly backup, run only while Docker Desktop does. Docker Desktop needs a
   paid Docker subscription in larger companies.

   Docker Engine installed inside Ubuntu,
   [as on Linux](https://docs.docker.com/engine/install/ubuntu/), runs the
   platform too, but only while an Ubuntu window is open: half a minute after you
   close the last one, Windows stops Ubuntu, and the platform with it.
3. In the Ubuntu terminal, check that `docker compose version` and
   `python3 --version` both answer.
4. Run `cd ~` before Step 2, so that the clone lives in Ubuntu's own file
   system. A clone under `/mnt/c` builds many times slower and ignores the
   file permissions `setup.sh` puts on `.env`.

Docker Desktop gives Linux half of the computer's memory: 8 GB of memory
runs the platform from the published images, but is too little to build it
from source.

To serve other people, the computer needs the DNS records and open ports of
Step 1. To try it on the computer itself, see [Trying it on your own
computer](#trying-it-on-your-own-computer).

### On macOS

A Mac runs the stack in Docker Desktop: right for trying the platform out
and for building models on your own, not for serving a team (the platform
stops whenever the Mac sleeps). Do this first, then follow the
[simple setup](#simple-setup) or steps 2 to 9 in **Terminal**:

1. Install [Docker Desktop](https://docs.docker.com/desktop/setup/install/mac-install/).
   In **Settings › Resources**, give it at least 4 GB of memory. Docker
   Desktop needs a paid Docker subscription in
   larger companies.
2. Check that `docker compose version` and `python3 --version` both answer.
   If macOS offers to install the **command line developer tools** instead,
   accept: they bring `git` and `python3`.

The published images run natively on Apple silicon and on Intel Macs.

Then see [Trying it on your own computer](#trying-it-on-your-own-computer)
for the host names.

### Trying it on your own computer

Without DNS names or open ports, the platform runs on the computer you
install it on, for you alone. The [simple setup](#simple-setup) does that when you
answer `1` to *Where will people open it*. By hand, skip Step 1, and in Step 3 set
these, the last one unless you have an SMTP relay:

```bash
CONSOLE_HOST=mavericks.localhost
AUTH_HOST=auth.mavericks.localhost
CADDY_CERTS=local_certs
TEMPORARY_PASSWORDS=true
```

Chrome, Edge and Firefox send every name ending in `.localhost` to the
computer itself, so these names need nothing more; Safari does from macOS 26 on
(on an older Mac, use one of the others). Other names, such as `mavericks.test`, need a line in the hosts file (`/etc/hosts`,
or on Windows `C:\Windows\System32\drivers\etc\hosts` edited as
administrator): `127.0.0.1  mavericks.test auth.mavericks.test`.

Browsers warn about the certificates until Caddy's root certificate is
trusted. After Step 4, from `deploy/compose`:

```bash
docker compose cp proxy:/data/caddy/pki/authorities/local/root.crt .
```

- **Windows:** run `explorer.exe .` in the Ubuntu terminal. In the folder that
  opens, double-click `root.crt`, choose **Install Certificate › Local
  Machine**, and place it in **Trusted Root Certification Authorities**. Edge
  and Chrome use it at once.
- **macOS:** `sudo security add-trusted-cert -d -r trustRoot -k
  /Library/Keychains/System.keychain root.crt`. Safari and Chrome use it at
  once.
- **Linux:** add it the way your distribution trusts a certificate authority
  (on Ubuntu and Debian, copy it into `/usr/local/share/ca-certificates/` as
  `caddy-local.crt` and run `sudo update-ca-certificates`). Chrome and Firefox
  on Linux keep their own list: import it under their certificate settings
  too.

### Step 1 — Prepare the server

1. Install Docker Engine and the Compose plugin from
   [Docker's instructions for your distribution](https://docs.docker.com/engine/install/),
   and check that `docker compose version` answers.
2. Create DNS records for both names — `A` (and `AAAA`, if the server has
   IPv6) — pointing at the server.
3. Open ports 80 and 443 in the server's firewall and in any cloud firewall in
   front of it. Keep SSH restricted to your own addresses.

**Check:** `dig +short mavericks.example.com` and
`dig +short auth.mavericks.example.com` both return the server's address.
Certificates cannot be issued until they do.

### Step 2 — Get the code

```bash
git clone https://github.com/Mavericka-SARL/maverick-builds-app.git maverickbuilds
cd maverickbuilds
git checkout 2027.01.02          # a release: the newest is on the Releases page
cd deploy/compose
```

Keep the clone: it holds the Compose files and `setup.sh`, and upgrading is
checking out a newer release in it (see [Upgrading](#upgrading)).

### Step 3 — Configure

```bash
./setup.sh env
```

This creates `.env` from [`.env.example`](../deploy/compose/.env.example),
readable only by you, and fills in every secret with a random value. Then edit
`.env` and set at least:

| Setting | Value |
|---|---|
| `CONSOLE_HOST` | The console's host name, e.g. `mavericks.example.com` — no `https://` |
| `AUTH_HOST` | The sign-in host name, e.g. `auth.mavericks.example.com` |
| `SMTP_HOST`, `SMTP_PORT` | Your relay; 587 for STARTTLS, 465 for TLS, 25 for an internal relay |
| `SMTP_USERNAME`, `SMTP_PASSWORD` | The relay's credentials; leave both empty for a relay without authentication |
| `SMTP_FROM` | The sender, on a domain the relay is allowed to send for, e.g. `no-reply@example.com` |
| `GOOGLE_CLIENT_ID`, `GOOGLE_CLIENT_SECRET` | Optional: a Google OAuth client, for **Sign in with Google** (see `.env.example`) |

Two choices are easier to make now than later:

- **`TENANT_DB_MODE`** — `shared` (the default) keeps every tenant in one
  database; `dedicated` gives each tenant a database of its own on the same
  server ([TENANT_DATABASES.md](TENANT_DATABASES.md)) and is the layout in
  which storage limits hold at every write. Switching later only
  affects tenants created afterwards. With `dedicated`, a platform
  administrator works in every tenant as platform administrator only, so
  the first administrator cannot take a tenant as their own (step 8):
  give the tenant its first administrator in the same dialog (**First
  administrator**: an e-mail and a name), who is invited into it as its
  tenant administrator — or, without mail, gets a temporary password shown
  once.
- **`CADDY_CERTS`** — empty for Let's Encrypt certificates, which needs both
  names publicly resolvable and ports 80/443 reachable from the internet. On a
  private network, set it to `local_certs`: Caddy then issues certificates from
  its own authority, which browsers warn about until its root certificate is
  installed on them ([how](#trying-it-on-your-own-computer)).

`docker compose up` refuses to start until both host names are set, and
`setup.sh` refuses the documentation's examples (`*.example.com`).
Changing a name later is an edit and two commands ([Changing a host
name](#changing-settings)).

A value with a `$`, a `#` or a space in it, as relay passwords often have, goes in
single quotes: `SMTP_PASSWORD='a$b'`. Without them Compose drops what follows the
`$`, and the mail fails.

No SMTP relay? Leave the `SMTP_*` lines empty and set
`TEMPORARY_PASSWORDS=true` ([Adding users without an SMTP
relay](#adding-users-without-an-smtp-relay)).

Every other setting is optional and explained in `.env.example`.

#### Adding users without an SMTP relay

With `TEMPORARY_PASSWORDS=true` the platform sends no invitation. When an
administrator adds someone, the console shows a temporary password once,
with a button to copy it. The administrator hands it over, and the person
signs in with their e-mail address and that password. The sign-in page then
has them choose their own password. A password lost before it was used is
replaced from the user's row (**New temporary password**). A password the
person forgets after they have chosen their own is reset in [Keycloak's admin
console](#keycloaks-admin-console), never from the platform's console:
otherwise whoever reset it could sign in as them.

A platform administrator can give a password instead of the invitation on a
deployment that does send invitations, one account at a time: tick **Password
instead of an invitation e-mail** under Users › Invite user, or under
Applications › New tenant for its first administrator. It is meant for someone
who cannot receive e-mail, such as a demo or training account: no e-mail is
sent and the address is never confirmed. Unlike the temporary passwords above,
this one is kept: the person signs in with it as often as they need. Since they
have no e-mail to reset it with, the key on their row under Users sets a new
one, shown once, for as long as the account still has the password a platform
administrator set; once its owner chooses their own, the key is no longer
offered. Tenant administrators do not get this choice; they always invite by
e-mail.

This gives up two things the invitation e-mail provides. Whoever hands over
the password could sign in first. And nobody proves that the e-mail address
belongs to the person. Turn it on only where your administrators are trusted
with that. The setting is ignored when public sign-up is on
(`SIGNUP_ENABLED=true`), where the tenants are strangers to one another.
Notifications and task reminders still need a relay, and without one they
appear only in the console.

On Kubernetes, set `TEMPORARY_PASSWORDS: "true"` in `site.yaml`'s
`mavericks-config`.

**Save a copy of `.env` in a password manager now.** It holds the database
password and the two keys (`INTEGRATION_CRED_KEY`, `SECRETS_ENCRYPTION_KEY`)
that tenants' stored credentials are encrypted under. A backup restored
without them opens, but every stored connector password and API key in it is
unreadable. Without its `TOKEN_HASH_KEY`, every API and SCIM token has to be
made again.

### Step 4 — Start

```bash
./setup.sh pull
docker compose up -d
```

`./setup.sh pull` downloads the release's images and checks that each one is
signed by our release workflow ([Checking the images are
ours](#checking-the-images-are-ours)) before anything starts. If the download
stops with an error (`failed to resolve reference`, `EOF`), the connection broke
off: run the two commands again. What is there already is kept.

`.env` runs the release's published images, for x86-64 and ARM alike: it
names them with two lines that `.env.example` sets for the release you
checked out:

```bash
COMPOSE_FILE=docker-compose.yml:docker-compose.release.yml
MAVERICKS_RELEASE=2027.01.02
```

To run changes of your own instead, remove both lines and build from
source with `docker compose up -d --build`. The first build takes 5–15
minutes, depending on the machine, and 3–4 GB of free memory. Later builds
reuse most of the work.

**Check:** `docker compose ps` lists nine containers, all `running`, and
`keycloak`, `postgres`, `web` and `storage` report `(healthy)`. The gateway
waits for Keycloak and may take a minute longer.

Then encrypt the backups, from the first one on:

```bash
./setup.sh backup-key
```

It shows the backups' private key **once**: put it in your password manager now,
beside the copy of `.env`. The server keeps only the public key, so neither it nor
the bucket can read a backup, and without the private key nobody can restore one
([Backups](#backups)).

### Step 5 — Finish setting up sign-in

```bash
./setup.sh keycloak
```

This, in order:

1. makes the console's address, `CONSOLE_HOST`, the one Keycloak sends
   people back to after sign-in;
2. gives the gateway the Keycloak service account it creates users with, and
   stores that account's secret in `.env`;
3. turns on brute-force protection for Keycloak's administrator realm (the
   platform's own realm has it from the start), tells it where [its admin
   console](#keycloaks-admin-console) opens, and gives a platform realm from
   an earlier release the [sign-in defaults](#sign-in-policy) of a new one;
4. configures Keycloak's e-mail from your `SMTP_*` settings, for invitations
   and password resets;
5. restarts the gateway with the new secret.

When the proxy has no certificate for `AUTH_HOST` after two minutes, it stops
and says so: with Let's Encrypt, a DNS record or an open port is missing
(`docker compose logs proxy` says which); on a private network, set
`CADDY_CERTS=local_certs`.

Add `SMTP_TEST_TO=you@example.com` in front of the command to have Keycloak
send a real test message. Do: a wrong relay password or a sender the relay
refuses shows up only when something tries to send.

The script talks to the stack through the proxy on the server itself, using
your real host names, so it works before public DNS has propagated.

### Step 6 — Create the first administrator

A fresh deployment has nobody who can sign in, and only a signed-in
administrator can add people. Create the first one:

```bash
./setup.sh admin you@example.com "Your Name"
```

It asks for a password (12 characters or more). This person is a **platform
administrator**: they manage tenants, applications and users across the
whole deployment. Their first sign-in sets up their own organisation, with
every other role in it ([step 8](#step-8--first-steps-in-the-console)).

### Step 7 — Check

```bash
./setup.sh check
```

```text
Through the proxy:
  ok    console
  ok    gateway (refuses an anonymous call)
  ok    sign-in service
  ok    console: HSTS header present (max-age=31536000)
  ok    sign-in service: HSTS header present (max-age=31536000)
Configuration:
  ok    user provisioning configured
  ok    e-mail relay set (smtp.example.com)
  ok    Keycloak's admin console is closed to the network
  ok    and opens on this server, at https://localhost:18443/admin
Versions:
  ok    gateway: ghcr.io/mavericka-sarl/mavericks/gateway:<release>
  ok    keycloak: quay.io/keycloak/keycloak:26.8.3
  ok    database: postgres (PostgreSQL) 16.11
Security check (the console shows the same, and asks there what only a person can confirm):
  warn  Backups: No backup has reported to this installation yet: backup jobs report here from this release on.
        Wait for the night's run, or take a backup now (docker compose exec backup backup-schedule.sh now; …), and look at its log.
  ask   Encryption keys kept apart from backups: Nobody has confirmed where the copy of the encryption keys is. …
  ok    HTTPS and certificates: Every address has a valid certificate, and browsers are told to stay on HTTPS.
  …
Backups:
  warn  not encrypted: whoever can read the bucket can read them — run ./setup.sh backup-key
  none yet — the first runs at 3:00 UTC; take one now with:
        docker compose exec backup backup-schedule.sh now
```

`warn` needs a look, `FAIL` is broken, and `ask` is something only a person
can confirm: the console's **Security check** page, for a platform
administrator, records it ([SECURITY_CHECK.md](SECURITY_CHECK.md)). On
Kubernetes the same check runs in the gateway:
`kubectl -n mavericks exec deploy/gateway -- /app security-check`, and
`kubectl -n mavericks get deploy keycloak -o jsonpath='{..image}'` names
Keycloak's version.

Then open `https://mavericks.example.com` in a browser. It sends you to the
sign-in page; sign in as the administrator from step 6.

### Step 8 — First steps in the console

The platform is organised as **tenants** (the organisations using it — often
just your own), each holding **applications**, each holding **models** that
developers build and users work in. People are given **roles** of two
kinds. The **platform role**, `platform_admin`, is held above every tenant
and runs the deployment; only a platform administrator gives it. Every other
role is a **tenant role**, held inside one tenant: `tenant_admin` and
`developer` across the whole tenant, the two business roles in one of its
workspaces.

| Role | Kind | Does |
|---|---|---|
| `platform_admin` | platform | Everything, across all tenants: tenants, applications, users, platform settings |
| `tenant_admin` | tenant | Manages one tenant's workspaces, applications and users, and makes other tenant admins there |
| `developer` | tenant | Builds models: dimensions, metrics, grids, tables of records, dashboards, workflows, integrations |
| `business_admin` | tenant, in a workspace | Administers business consoles within a workspace |
| `business_user` | tenant, in a workspace | Enters and reviews data; shown as *user* |

Each role adds its own group to the sidebar. The platform administrator's
**Platform** group already holds the tenant administrator's screens —
Applications, Users, Audit Log and the rest — for every tenant, so there is
no separate **Tenant admin** group beside it.

A self-hosted deployment starts where a sign-up on the hosted Playground
does, without the Playground's 100 MB limit. As the platform administrator:

1. **Applications › New tenant** — name your organisation. Without a
   licence key there is no edition to choose: the deployment runs the
   Community Edition, and so does every tenant in it. With a key, the tenant
   starts on the key's edition, and the list beside the name offers the
   editions below it too. Leave both boxes ticked:
   - **Getting started application** — the *Learn the platform* tour and a
     guide for each role (developer, business administrator, tenant
     administrator), the same as every Playground workspace gets. New
     releases bring them up to date.
   - **Make it my own, with every role** — you become the tenant's
     administrator, developer, business administrator and user, beside
     platform administrator. It is offered while your account has no tenant
     of its own, with the default single database.

   The console starts again and opens on the tour. Every tenant you create
   later gets the Getting started application too, unless you untick it.
   No edition carries a limit here — the Community Edition's 100 MB is the
   Playground's alone, and the gateway takes it off at start-up anywhere
   else. To set limits of your own, edit an edition under **Platform ›
   Editions**. A storage limit holds at every write only with a database per
   tenant (`TENANT_DB_MODE=dedicated`); in the default shared database it is
   checked before imports and by the periodic measurement only, so a tenant
   can pass it in between, and deleted data's disk is not given back
   ([EDITIONS_AND_SIGNUP.md](EDITIONS_AND_SIGNUP.md#the-catalog)). A tenant created on an earlier release, when any edition
   could be picked, is moved to your deployment's edition when the gateway
   starts.
2. **Users › Invite user** — e-mail, name and a role, e.g. `developer`. The
   person receives an e-mail with a link to set their password; the link is
   valid for three days. Business roles are also given a workspace. To
   give someone more roles later, press the pencil on their row: **Platform
   role** offers `platform_admin`, and **Tenant roles** offers the rest —
   choose *user* or *business admin* and then the workspace.
3. To build your own application: **New application** in the tenant, then
   **Add model** inside it. The developer finds the model under **Models**,
   creates its first revision and starts building.

Without a licence key your deployment runs the Community Edition, as the
Playground does. Single sign-on, SCIM, cell history, audit export, usage
analytics, white-labelling, tenant AI keys and deployment settings need a
Commercial or Enterprise licence key (**Platform › License**), here and in
the Playground alike. Everything else works as it does there. The console's screens are described in the
[developer manual](developer-manual/), and the formula language in the
[formulas manual](formulas-manual/). Your deployment serves both itself, at
`https://<console host>/docs/developer-manual/manual.html` and
`/docs/formulas-manual/manual.html`: the web image carries them. A web image
built by hand needs `--build-context docs=docs --build-context legal=.` (see
`web/Dockerfile`; the second carries the licence files it serves at
`/licenses/`); `scripts/build-images.sh` and Compose pass both for you.

Create people through the console, not in Keycloak's own admin console: the
platform keeps its own record of every user and their roles, and only the
console creates both.

### Step 9 — Before other people rely on it

1. **Keep the backups elsewhere:** set the `BACKUP_*` lines and `ALERT_EMAIL`, and
   take a backup ([Backups](#backups)). They are encrypted since Step 4; if
   `./setup.sh check` says `not encrypted`, run `./setup.sh backup-key`.
2. **Restore once**, while there is little to lose ([Restoring](#restoring)).
3. **Two-step sign-in** for everyone with an administrator role: each person opens
   the account menu at the top right, then **Password and two-step sign-in**.
4. **Open Keycloak's admin console** once ([how](#keycloaks-admin-console)), so
   that you know the way when somebody loses their phone. It is closed to the
   network: only the server itself opens it.
5. Open **Security check** in the console and work through what it lists.
6. Go through the [Security checklist](#security-checklist) at the end of this
   guide.

---

## Operating a Compose deployment

All commands run in `deploy/compose/`.

### HTTPS only

The console and the sign-in host tell browsers to use HTTPS for the next year
(`Strict-Transport-Security`), so a typed `http://` address never goes out
unencrypted again. Once a browser has seen it, that host must keep a valid
certificate. A `*.localhost` trial does not send it.

It covers these two hosts only. When every host under your domain is on HTTPS,
you can extend it: `"max-age=31536000; includeSubDomains"` in the `Caddyfile`, or
`stsIncludeSubdomains: true` on the `hsts` Middleware in your Kubernetes overlay.
Add `preload` only if you mean to submit the domain to browsers' built-in list,
which takes months to leave.

### Backups

Every day at `BACKUP_HOUR` (UTC, 3:00 by default) the `backup` container
dumps the platform's database, every tenant database and Keycloak's database
— all three are needed to restore a working deployment — and keeps them for
`BACKUP_RETENTION_DAYS` (14). All dumps of one pass share a timestamp, called
a *run* below.

Each run tells the platform what it did, and the console's **Security check**
shows it to platform administrators: when the last backup worked, whether one
failed, whether the dumps are encrypted and leave this server, and whether
`ALERT_EMAIL` is set ([SECURITY_CHECK.md](SECURITY_CHECK.md)). It also asks
someone to confirm, every 180 days, that a backup was restored and checked
([Restoring](#restoring)).

Deleted data leaves free space in its table's files, which PostgreSQL
reuses for the table's next rows; storage limits count the data, not the
files. A deleted revision's calculated results give their disk back at
once: they are kept one table part per revision. After each dump the same
container names, in its log, any table whose files exceed its data by
`REPACK_MIN_MB` (64) and by `REPACK_MIN_SHARE` (0.2) of their size. To give
that space back to the server, rewrite those tables by hand:

```bash
docker compose exec backup pg-repack.sh
```

It uses pg_repack, which the `postgres` container's image carries: the
table stays readable and writable while it is copied, and is locked only
for the moment the copy is swapped in; its log lines start `pg-repack:`.
Nothing rewrites on a schedule.

```bash
docker compose exec backup backup-schedule.sh now   # take one now
./setup.sh check                                     # lists the newest dumps
```

By default the dumps go to the stack's own object storage, on the same server. To keep
them somewhere a lost server does not take with it, point the backup settings
in `.env` at another S3-compatible bucket and apply them:

```bash
# in .env
BACKUP_S3_URL=https://s3.eu-central-1.amazonaws.com
BACKUP_S3_ACCESS_KEY=...
BACKUP_S3_SECRET_KEY=...
BACKUP_BUCKET=example-maverickbuilds-backups
BACKUP_REGION=eu-central-1      # the bucket's region; AWS also names it when asked

docker compose up -d backup
docker compose exec backup backup-schedule.sh now   # prove it
```

Set `ALERT_EMAIL` in `.env` (and `docker compose up -d backup`) to be told
when a run fails or leaves a dump smaller than `BACKUP_MIN_SIZE` (100 KB):
after every run the container checks what actually arrived in the bucket and
mails that address through your relay, which for this has to offer TLS.
The `disk-watchdog` service mails the same address when the database
volume passes 80% (90% critical), so it is grown before Postgres stops:
`docker compose up -d disk-watchdog`.

**Encrypt them.** A new installation does this at the start: the simple setup by
itself, the full installation in [Step 4](#step-4--start). Without it, whoever can
read the bucket can read the data. An installation from before 2026.12.23, or one
that `./setup.sh check` says is `not encrypted`:

```bash
./setup.sh backup-key
```

It makes a key pair, puts the public key in `.env` and shows the private key
**once**. Put that in your password manager: the server does not keep it, so
neither the server nor the bucket can read a backup, and without it nobody can
restore one. Each dump is read through before it is encrypted, and the check
after every run compares the stored file with the one that was uploaded. Dumps
from before stay as they are until `BACKUP_RETENTION_DAYS` removes them; delete
them from the bucket if they should not.

Keep these outside the dumps as well:

- **`.env`** — see step 3.
- **The backups' private key.**
- Nothing more is needed. Certificates are issued again by themselves.

### Testing a backup

Nothing on the server holds the backups' private key, so nothing on it can
tell whether the key you kept still opens them. Test it now and then with the
key from your password manager:

```bash
./setup.sh backup-test                  # the newest run; or: ./setup.sh backup-test 20260925T030000Z
```

It asks for the private key, opens every dump of the run with it and reads each
through to its end, as a restore would, and changes nothing. The console's
Security check shows the result in its **Backups** row: it asks for a test when
none was made in 90 days, and fails when the last one did not open the backups.
To read the key from a file instead, put `BACKUP_KEY_FILE=/path/to/key` in front
of the command. A test is no restore: try that too, once (below).

### Restoring

```bash
./setup.sh restore                      # lists the runs
./setup.sh restore 20260925T030000Z     # or: ./setup.sh restore latest
```

It asks you to type `RESTORE`, stops everything that writes to the
databases, replaces **every** database in the run with its dump — so the
platform, its tenants and the sign-in accounts come back from the same moment
— and starts the stack again. Everything written after the run is gone,
including users invited since.

For an encrypted run it first asks for the private key and tries it on one dump,
before anything stops. To read the key from a file instead, put
`BACKUP_KEY_FILE=/path/to/key` in front of the command.

Restore once before you need to: take a backup, add something (a tenant, a
user), restore, and check that the addition is gone and that everyone from
before can still sign in. A backup that has never been restored is a hope.

To move to a new server: install it (steps 1–4) with the **same `.env`**,
copy the backups into its bucket or point it at the external one, and
restore.

### Upgrading

Take the newest release's name from the
[Releases page](https://github.com/Mavericka-SARL/maverick-builds-app/releases),
read its notes, and put it in the second command:

```bash
git fetch --tags
git checkout 2027.01.02
./setup.sh upgrade
```

It takes a backup, adds the settings the release brought, downloads and starts it,
brings the sign-in service up to date and checks that everything answers. People
are interrupted for a minute or two. If it stops, it says why: put that right and
run `./setup.sh upgrade` again. Once the new release answers, it removes the
images of the releases before the one it replaced: Docker deletes none by
itself, and each release's are a few GB. The one replaced stays, to go back to.

Before 2026.12.19.1 there was no `upgrade` command: it comes with the release you
check out, so it works from any earlier one too.

The same by hand, if you want to see each step: `docker compose exec backup
backup-schedule.sh now`, `git checkout`, `./setup.sh env`, the release's name in
`MAVERICKS_RELEASE` in `.env`, `./setup.sh pull`, `docker compose up -d`,
`./setup.sh keycloak`, `./setup.sh check`. An installation built from source has no
`MAVERICKS_RELEASE`, and is built again with `docker compose up -d --build`.

**Backups tested, sign-in alerts, old images removed (after 2027.01.02).**
`./setup.sh backup-test` opens the newest backup with its private key and changes
nothing ([Testing a backup](#testing-a-backup)); the Security check's **Backups**
row asks for it every 90 days, so it says "attention" until you run it once.
Administrators are now told when an administrator's password changes or a second
step is added to their account, and of failed sign-ins spread over many
addresses. The sign-in limit counts every request to the sign-in pages, links
such as "send the e-mail again" too. The first upgrade to it removes the images
of every release before the one it replaces, which frees a few GB for each.

**Every sign-in page limited, and passkeys recorded (after 2026.12.27.2).** The
limit of 30 a minute per address now covers every sign-in page, not the
password form alone: a two-step code or a passkey, setting up a second step, a
new password, the e-mail check, another identity provider. An IPv6 address
counts with its /64 block. Keycloak now records a passkey removed
(`REMOVE_CREDENTIAL`): `./setup.sh upgrade` adds the kinds of event your realm
lacks and keeps the ones you added (by hand: `./setup.sh keycloak`; on
Kubernetes, `scripts/keycloak-realm-hardening.sh`). Until then the Security
check's **Sign-in records** row says which are missing. On Kubernetes, an
overlay of your own that names the sign-in route's path
(`/realms/mavericks/login-actions/authenticate`) takes the base's shorter one,
`/realms/mavericks/login-actions`. A two-step reset now signs the person out
everywhere, and one made on the server (`./setup.sh reset-two-step`) is in the
audit log and told to the administrators. The built-in terms point whoever
wants the software tested to an installation of their own and
[PENETRATION_TESTING.md](PENETRATION_TESTING.md) (section 4): it takes nothing
from anyone, so no notice is due; move `LEGAL_UPDATED` if you want the date to
show it.

**The privacy notice names workspace administrators as readers of sign-in records
(after 2026.12.27).** Since 2026.12.27 they see their people's sign-ins and get the
alert of repeated failed sign-ins; the built-in notice now says so, in sections 3
and 5. That is a change in substance: set `LEGAL_UPDATED` to the day you deploy it,
and tell your workspaces' administrators beforehand, as section 10 of the notice
promises. With your own notice (`LEGAL_PRIVACY_URL`), change that one.

**Sign-in attempts limited per address (after 2026.12.27).** Caddy now asks the
gateway before passing on a sign-in, as it does for password resets: 30 attempts
a minute per address, `SIGN_IN_ATTEMPTS_PER_MINUTE` in `.env` to change it.

**Sign-in records and alerts (2026.12.27).** Administrators see their people's
sign-ins under **Tenant admin › Sign-ins**, and five failed sign-ins to one
account within 15 minutes tell them, and the person, by e-mail. The gateway
reads Keycloak's sign-in events for it: `./setup.sh upgrade` gives its Keycloak
account the read-only `view-events` right (by hand: `./setup.sh keycloak`).
Security alerts (a new administrator, a new API token, failed sign-ins) now go by
e-mail whatever the workspace chose for e-mail, when the installation can send it.

**The object storage is Versity S3 Gateway (2026.12.24).** MinIO, which this
stack ran until 2026.12.23, is archived; the `storage` container takes its
place, and keeps each backup as a plain file in its volume. `./setup.sh upgrade`
copies every bucket from MinIO into it, compares each copy with its original
byte for byte, and only then stops MinIO; it shows `moved and compared` when
done. The copy needs free disk about the size of MinIO's data. MinIO's volume
stays, with a note in it saying it was moved: remove it once you are content,
with `docker volume rm mavericks_minio`. If the copy fails, MinIO and its
volume are left as they were, and `./setup.sh upgrade` can run again.
`BACKUP_S3_URL=http://minio:9000` in `.env` becomes `http://storage:9000`; a
setting that names another bucket is left alone. The copied backups count
their days from the move, so the oldest stay up to `BACKUP_RETENTION_DAYS`
longer than they would have. By hand, after `docker compose up -d`:
`MOVE_KEY="$(grep '^MINIO_ROOT_PASSWORD=' .env | cut -d= -f2-)" docker compose exec -e MOVE_KEY backup storage-move.sh`,
then `docker rm -f mavericks-minio-1` once it ends with `each identical to its original`.

**Backups reach their storage with rclone (2026.12.24).** The backup and
database images no longer carry MinIO's client, `mc`, which is archived:
`rclone` does its work, and the backups made before are listed, checked and
restored as before. In the backup container the storage is `rclone`'s remote
`backup:`, for example `docker compose exec backup rclone lsf backup:mavericks-backups/pg/`.
If your backups go to another provider's bucket outside us-east-1 and
`BACKUP_REGION` in `.env` is empty, set it to the bucket's region: `mc` asked
the storage, and only some providers (AWS among them) answer that question.

**Only API tokens stored under the key work (2026.12.23).** A token made
before your installation had `TOKEN_HASH_KEY` (2026.12.18) and not used since
was still stored the old way. It no longer works: the gateway revokes it when it
starts, it leaves its owner's list, and whoever calls with it is told to make a
new one in the console, under their name's menu, **API tokens** (a SCIM token: **Tenant
admin › Provisioning (SCIM)**). A token used since then works as before.
The `LEGACY_TOKEN_HASHES` line in `.env` does nothing any more; you can delete it.

**Backups are encrypted from the start (2026.12.23).** A new installation makes
the backups' key pair as it is set up. Yours stays as it was: if `./setup.sh check`
says `not encrypted`, run `./setup.sh backup-key` once ([Backups](#backups)).

**Sign-in tokens carry only their client's roles (2026.12.23).** Keycloak's
"Full scope allowed" is off for the console and the gateway's account: a token
no longer lists every role its holder has, and Keycloak stops writing a warning
at every sign-in. `./setup.sh upgrade` sets it (by hand: `./setup.sh keycloak`).
Nobody is signed out.

**Keycloak's admin console can be closed to the network (2026.12.19.2).** A new
installation starts that way; yours stays as it was, and `./setup.sh check` warns
while everybody can open it. To close it, set this line in `.env` (add it if it is
not there):

```text
KEYCLOAK_ADMIN_FROM=127.0.0.1
```

then run `./setup.sh keycloak`. From then on [it opens on the server
itself](#keycloaks-admin-console).

**The sign-in service is Keycloak 26 (2026.12.19.1).** The version before it,
24, no longer gets security fixes. `./setup.sh upgrade` does everything it needs.
(By hand, `./setup.sh keycloak` after the start is not optional this time: until then
people sign in, but nobody can be added.)

- People sign in once more after the upgrade. From then on a restart of the
  sign-in service signs nobody out.
- Passwords, two-step sign-in, sign-in providers and records are kept.
- A relay on port 587 must offer STARTTLS. Keycloak used to fall back to sending
  without encryption, and no longer does.
- A sign-in theme of your own: look at its pages before you upgrade the real
  installation. Keycloak's own pages changed.
- To go back you need the backup the upgrade began with: Keycloak changes its
  database, and version 24 cannot read it afterwards.

**The account page (2026.12.19).** Run `./setup.sh keycloak` once
after the upgrade to give the page where people change their password and set up
two-step sign-in the look of the sign-in page. Nobody is signed out. A sign-in or
account theme of your own is left as it is.

**Sign-in defaults (2026.12.18).** Run `./setup.sh keycloak`
once after the upgrade: it gives your realm the [password policy and sign-in
records](#sign-in-policy) a new install has. Nobody is signed out, and a shorter
password works until its owner changes it.

From a release before 2026.10.26.1, the same command gives an existing realm the
platform's own invitation mail in place of Keycloak's.

**API tokens are hashed under a key (2026.12.18).** The
gateway needs `TOKEN_HASH_KEY`, so that writing to the database is not enough
to make a working API or SCIM token. `./setup.sh env` generates it; until then
`docker compose` says it is missing. Add it to the copy of `.env` in your
password manager. Existing tokens kept working, and each was stored under the
key the first time it was used; since 2026.12.23 a token not used in between
has to be made again.

- Going back to an earlier release, tokens used or made since the upgrade do
  not work there and have to be made again.

**The encryption key is required (2026.12.18).** The
gateway no longer starts without `SECRETS_ENCRYPTION_KEY`, or with one shorter
than 32 characters. `./setup.sh` has always generated a longer one, so there is
nothing to do unless you wrote your own. To replace a short key, set a new one
(`openssl rand -hex 32`), restart, and enter the AI provider keys and the
license key in the console again: they cannot be read under the new key.

**The database's image (2026.11.10.2).** The `postgres` service runs the
release's `postgres-walg` image — PostgreSQL 16 as before, with pg_repack
and wal-g — instead of `postgres:16-alpine`, for the weekly rewrite
described under Backups. The data directory is the same; the upgrade
recreates the container, so the database restarts once.

**No scheduled rewrite (2026.11.11.1).** The backup service no longer
rewrites tables on Sundays: free space is reused, and after each dump its
log names the tables worth a rewrite, which `docker compose exec backup
pg-repack.sh` does by hand (see Backups).

**Encrypted backups (2026.12.18).** Optional:
`./setup.sh backup-key`, see [Backups](#backups). Until you run it, dumps are made
as before, and `./setup.sh check` says they are not encrypted.

**Calculated results by revision (2026.11.11).** The gateway's first
start copies every calculated result into one table part per revision
(migrations 176 and 177), and serves nothing until it has: about a minute per five
million results on a fast server, several on a small one. During the copy
the database needs free disk about the size of `runtime.calc_result` with
its indexes. Take the dump first, as for any upgrade.

**Stored deployment packages.** A model exported as a deployment package
(an export removed in 2026.10.12) left a copy of its definitions and, by
default, its entered values in the object storage, which nothing reads and deleting the
model or the tenant never removed. The upgrade's migration removes their
records; this removes the files (if it answers "directory not found",
there were none):

```bash
docker compose run --rm --no-deps --entrypoint sh \
  -e MINIO_URL=http://storage:9000 -e MINIO_ROOT_USER=mavericks \
  -e MINIO_ROOT_PASSWORD="$(grep '^MINIO_ROOT_PASSWORD=' .env | cut -d= -f2-)" backup -c \
  'rclone delete backup:mavericks/packages/'
```

The gateway applies database migrations when it starts. They only go
forward: to go back, check out the previous release (and set it back in
`.env`) **and** restore the backup taken before the upgrade. Old images and
build cache accumulate; `docker image prune` and `docker builder prune`
reclaim the space.

### Changing settings

Edit `.env`, then `docker compose up -d`: Compose recreates exactly the
containers whose settings changed.

- **A license key** for the Commercial or Enterprise Edition is pasted
  under **Platform › License** in the console (in force at once), or set in
  `MAVERICKS_LICENSE_KEY` here, which wins over the console. **Platform ›
  License** shows the edition it unlocked. How to get a key, check it took, and what changes
  afterwards (tenant editions, your own logo under **Tenant admin ›
  Branding**, renewal) is in
  [Getting a Commercial or Enterprise key](LICENSING.md#getting-a-commercial-or-enterprise-key)
  and [Applying a key to a deployment](LICENSING.md#applying-a-key-to-a-deployment).
- **The AI assistant** uses each user's own provider key, stored in the
  console. A deployment-wide key (`OPENAI_API_KEY`, `ANTHROPIC_API_KEY`, …)
  is used by everyone who has not stored one ([AI_KEYS.md](AI_KEYS.md)).
- **Public sign-up** is off; administrators create tenants and users. To let
  visitors create their own workspace, see
  [EDITIONS_AND_SIGNUP.md](EDITIONS_AND_SIGNUP.md), and publish your terms and
  privacy notice first ([LEGAL_AND_PRIVACY.md](LEGAL_AND_PRIVACY.md)).
- **Workbook reconciliation** (Integrations › Workbook reconciliation) compares the values a
  workbook was saved with out of the box. To compare its other cases (a
  scenario the workbook calculates after an input changes), the gateway
  recalculates the workbook with LibreOffice: set `RECONCILE_SOFFICE` to its
  `soffice` program. The images do not include LibreOffice; install it where
  the gateway runs (a derived image, or the host for a gateway run outside
  Docker). Each recalculation runs headless, in a profile of its own, for at
  most three minutes.

**Changing a host name** takes one more step. Keycloak reads its realm file
only on first start, so it keeps the old console address as the only place it
may send people back to, and until it is told the new one the console says
*Sign-in is not available*. After changing `CONSOLE_HOST`:

```bash
docker compose up -d
./setup.sh keycloak    # the console's new address replaces the old one
```

A changed `AUTH_HOST` needs nothing more than `docker compose up -d`.

### Changing a key

After a suspected leak, or when someone who knew a key leaves, change it. The
two keys stored values are sealed under change without anybody entering
anything again: `SECRETS_ENCRYPTION_KEY` (AI provider keys and the license
key) and `INTEGRATION_CRED_KEY` (the passwords and tokens of integrations).

```bash
./setup.sh new-key SECRETS_ENCRYPTION_KEY
```

It keeps the current value as `SECRETS_ENCRYPTION_KEY_PREVIOUS`, gives the key a
new one, and restarts the gateway and the integration worker. Put the new value
in your password manager at once (`grep ^SECRETS_ENCRYPTION_KEY= .env`). As it
starts, the gateway seals everything again under the new key, in every tenant's
database. The console's **Security check** then says, under **Encryption keys**,
"Everything is sealed under the new key, and the previous one is still set".
Then, and not before:

```bash
./setup.sh new-key SECRETS_ENCRYPTION_KEY --done
```

The same for `INTEGRATION_CRED_KEY`. If the check says some values open under no
key, the key was changed without keeping the one before: put that one in the
`_PREVIOUS` line, `docker compose up -d`, and look again.

`TOKEN_HASH_KEY` works differently: a new one ends every API and SCIM token,
and their owners make new ones. That is what you want after it leaked.
`./setup.sh env` gives it a new value if you empty its line in `.env`; then
`docker compose up -d`.

On Kubernetes, put the current value in the `mavericks-integration` Secret as
`SECRETS_ENCRYPTION_KEY_PREVIOUS` (or `INTEGRATION_CRED_KEY_PREVIOUS`), a new one
as the key, and restart the gateway and the integration worker:

```bash
NAME=SECRETS_ENCRYPTION_KEY
OLD="$(kubectl -n mavericks get secret mavericks-integration -o jsonpath="{.data.$NAME}" | base64 -d)"
kubectl -n mavericks patch secret mavericks-integration \
  -p "{\"stringData\":{\"${NAME}_PREVIOUS\":\"$OLD\",\"$NAME\":\"$(openssl rand -hex 32)\"}}"
kubectl -n mavericks rollout restart deployment/gateway deployment/integration
```

Once the Security check shows nothing under the previous key, remove it
(`kubectl -n mavericks patch secret mavericks-integration --type=json -p
"[{\"op\":\"remove\",\"path\":\"/data/${NAME}_PREVIOUS\"}]"`) and restart
both again. With sealed secrets, seal the Secret again instead.

### Claude and ChatGPT (optional)

People can read their grids and records from Claude or ChatGPT, and change
values there, as themselves and under the same access as in the console
([CHAT_CONNECTOR.md](CHAT_CONNECTOR.md)). It is off until you turn it on:

```bash
./setup.sh connector
```

It registers one client per chat app in Keycloak, writes their secrets to
`.env` as `MCP_CLIENT_SECRETS`, sets `MCP_ENABLED=true` and restarts the
gateway, then checks that `https://mavericks.example.com/mcp` answers. Save
the new `.env` lines with the rest of it. The step runs inside the gateway
image, so it needs no Go on the server, and it is safe to repeat: run it
again after changing `CONSOLE_HOST`.

Each person then adds the connector in their chat app once and signs in
there with their own account. The console shows them the address and the
client id and secret to enter, under the account menu's **Connect ChatGPT or
Claude**, which also lists their connections and ends one. Claude and ChatGPT
call your server from the internet, so the connector works only when both
host names are reachable from it: not on a `*.localhost` trial or a private
network.

`./setup.sh check` then also checks that the connector refuses an anonymous
call. To turn it off again, set `MCP_ENABLED=false` in `.env` and run
`docker compose up -d gateway`.

### Forecasting and the AI Advisor (optional)

Optional services add forecasting and optimisation, and the AI Advisor. Each
runs in its own container and can be left out: models, data, calculation,
access and workflows work the same without them. Turn on those you want:

```bash
./setup.sh services forecasting advisor
```

| Name | What it runs |
|---|---|
| `forecasting` | Forecasting and optimisation: statistical and machine-learning algorithms, and two solvers. Image about 1.4 GB. |
| `pretrained` | Beside it, an engine with a pretrained forecasting model (Chronos-Bolt, small). Image about 3.1 GB. |
| `gpu` | That engine on the server's NVIDIA GPU, from its GPU image, which the server builds (x86-64 Linux only, [below](#on-an-nvidia-gpu)). Image about 9.5 GB. **Not yet run on a GPU**: run its check before you rely on it. |
| `custom-code` | Tenants' own forecasting algorithms, in a sandbox container with no network. Refused with public sign-up. |
| `advisor` | The AI Advisor. It calls the AI provider with a key entered in the console. |

It writes `COMPOSE_PROFILES` and a token for each service to `.env`, and
starts them; `gpu` brings `pretrained`, and `pretrained` and `custom-code`
bring `forecasting` with them.
`./setup.sh services none` stops them all and removes their tokens. Save the
new `.env` lines with the rest of it.

None of them has a database or a key to your data. Each asks the gateway for
work on a port inside the Compose network (8092, never published), reads what
a job needs as the person the job runs for, under that person's access, and
gives the result back. The gateway keeps every job and result in the tenant's
database. Signed in, `https://mavericks.example.com/api/services/status` says
whether each is installed, running or stopped.

**Memory.** The forecasting container may use 2 GB and two CPUs, and each job
runs in a process of its own that may use 1.5 GB; the pretrained engine 3 GB,
two CPUs and 2 GB a job. Change them with `FORECASTING_MEMORY`,
`FORECASTING_CPUS`, `FORECASTING_JOB_MEMORY_MB` and the `PRETRAINED_` ones in
`.env`, then run `docker compose up -d`. Give a job at least 600 MB: the
forecasting packages alone take about 400 MB of it. A job that needs more than
it has fails and says so (`out_of_memory`); the engine goes on with the next.

**Limits.** One person may have 5 jobs of a service waiting or running at once,
and a tenant 50; more are refused with that said, not queued. Change them with
`SERVICE_MAX_OPEN_JOBS_PER_USER` and `SERVICE_MAX_OPEN_JOBS_PER_TENANT`, then run
`docker compose up -d gateway`. A tenant admin can set their own tenant's limits
under Tenant admin › Job limits: the tenant's up to
`SERVICE_MAX_OPEN_JOBS_PER_TENANT`, one person's up to the tenant's. Forecasts
that schedules, rules and workflows start count only toward the tenant's limit.
Tenants take turns: the next job goes to the tenant served longest ago.

**Custom code.** `./setup.sh services custom-code` sets `CUSTOM_CODE=on`. A
developer's algorithm is tested in the sandbox before any model may use it, and
each call runs in a fresh process with no network, no files it may write, and
limits on time and memory. Whoever may run code there is trusted by everyone
on this server, so it is refused with `SIGNUP_ENABLED=true`. With
`PROVIDER_CODE=on` in `.env` (then `docker compose up -d gateway`), a developer
may choose to run an algorithm in the AI provider's sandbox instead (OpenAI's
code interpreter): the series it forecasts go to OpenAI
(`PROVIDER_CODE_BASE_URL` points it at a proxy of your own instead).

**The AI Advisor's key.** A developer enters it per application (Developer ›
AI Advisor), or a tenant admin for the whole tenant, enforced if they choose
(Tenant admin › AI keys › AI Advisor). The tenant's AI switch (off, or chosen
providers only, [AI keys](AI_KEYS.md)) applies to it. Its research uses
OpenAI's web search: with another provider's key, investigations do not
search. With no key of the application's or the tenant's, it uses the server's
key for the provider (`OPENAI_API_KEY`, …), at most `ADVISOR_MAX_CALLS_PER_DAY`
calls a day and `ADVISOR_MAX_CALLS_PER_MONTH` a month (1,000 and 20,000 by
default), since whoever runs the server pays for those; on Kubernetes they go
in the gateway's ConfigMap.

**An engine on another machine.** An engine can run on another server, for
example one with more memory. Open the services' listener to it over HTTPS:

```bash
./setup.sh remote-engines services.example.com 203.0.113.7
```

The name must point at this server, as the console's does, and be a name of
its own; Caddy gets its certificate. Only the addresses named reach it, and
each engine still signs in with its token. On Docker Desktop every visitor
seems to come from Docker itself, so the addresses cannot be told apart there:
use a Linux server. On the other server, run the forecasting image with
`GATEWAY_SERVICE_URL=https://services.example.com` and `FORECASTING_TOKEN`
from this `.env`. `./setup.sh remote-engines off` closes it again.

#### On an NVIDIA GPU

> **Not yet run on a GPU.** We have not yet run the GPU image on a GPU
> ourselves. It is built from the same code as the CPU image and checked on a
> machine without a GPU, where it runs on the CPU and gives the CPU image's
> forecasts. Run the check below on your server before you rely on it; the CPU
> image stays the default.

The pretrained engine has a GPU image, for Linux servers on x86-64 with an
NVIDIA GPU of compute capability 7.5 or newer (from the T4 and the RTX 20
series on). The server needs the NVIDIA driver for CUDA 13 (`nvidia-smi` shows
`CUDA Version: 13.0` or higher) and the
[NVIDIA Container Toolkit](https://docs.nvidia.com/datacenter/cloud-native/container-toolkit/latest/install-guide.html),
set up for Docker: `sudo nvidia-ctk runtime configure --runtime=docker`, then
restart Docker. Then add `gpu` to the services, which builds the GPU image on
this server from the release you checked out (several minutes, and a 3.5 GB
download): releases do not publish it, because the NVIDIA libraries it holds
come under NVIDIA's own licences ([licensing](LICENSING.md)). `./setup.sh
upgrade` builds it again for the new release. Then check:

```bash
./setup.sh services forecasting pretrained gpu advisor
docker compose exec pretrained python -m mvx_forecasting.gpucheck
```

The check names the GPU the engine sees, forecasts the same series on the CPU
and on the GPU, in a process with a job's memory limit, and compares them. It
ends with `Result: the GPU works for this engine`, or says what is missing:
until we have run it ourselves, this check is how to know it works on yours.

When it starts, the engine logs where the pretrained model runs
(`docker compose logs pretrained`), and each forecast's record says where it
ran. The pretrained model's jobs go to an engine on a GPU while one runs; with
none, the engines on the CPU take them. `MVX_DEVICE=gpu` in an engine's
environment sends them to it without a GPU, and `MVX_DEVICE=cpu` keeps a GPU
engine on the CPU. If the check says a job's memory limit is too small for the
GPU, raise `PRETRAINED_JOB_MEMORY_MB` and `PRETRAINED_MEMORY`. `./setup.sh
services` without `gpu` goes back to the CPU image.

### Sign-in policy

A new install starts with these, in Keycloak's `mavericks` realm:

- **Passwords** have at least 12 characters, are not the user name or the e-mail
  address, and are not one of the last three. Ten wrong ones lock the account
  for up to 15 minutes.
- **Two-step sign-in** with an authenticator app is available to everyone and
  required of nobody until an administrator requires it: of a tenant's people
  under **Tenant admin › Sign-ins**, or, as a platform administrator with no tenant
  chosen, of everyone. Each person sets it up for themselves: the account menu at
  the top right of the console, then **Password and two-step sign-in**. That opens
  their account page in Keycloak, where they also change their password. Recommend
  it to everyone with an administrator role. It is asked for with a password: for
  people who sign in with Google or a company account, the second step is set up
  there. Nobody can set it up for someone else. When a phone is lost, an
  administrator resets it under **People** (**Reset two-step sign-in**): the person
  is signed out everywhere, sets up a new one at their next sign-in, and they and
  the other administrators are told. When the only administrator lost theirs, on
  the server: `./setup.sh reset-two-step their@address` (on Kubernetes:
  `kubectl -n mavericks exec deploy/gateway -- /app reset-two-step their@address`), which also
  signs them out everywhere and lifts the wait after too many wrong passwords. It
  is in the audit log, and the person and the administrators are told.
- **Sign-in attempts** are limited per address as well: 30 requests to the
  sign-in pages a minute, their links such as "send the e-mail again" included
  (an IPv6 address counts with its /64 block), then "Too many sign-in
  attempts" for a minute. Many
  people behind one address (an office) may need more:
  `SIGN_IN_ATTEMPTS_PER_MINUTE` in `.env`; on Kubernetes, the
  `sign-in-ratelimit` middleware in your overlay.
- **Sign-ins**, failed ones, password and two-step changes, and what
  administrators change in Keycloak are recorded for 90 days: **Events** in
  Keycloak's admin console, and each tenant's people's under **Tenant admin ›
  Sign-ins** in the console. Sign-in records hold the IP address: the built-in
  privacy notice names them, and one of your own should too.

To change any of it, use Keycloak's admin console; `./setup.sh keycloak` keeps a
password policy and event settings you have made yourself.

### Keycloak's admin console

You need it to reset a password, to help someone who lost their phone, to unlock an
account that too many wrong passwords locked, or to change the sign-in policy.
Whoever gets in can change every account, so a new installation opens it on the
server itself only, and to nobody over the network:

1. If the platform runs on the computer in front of you, go on with 2. If it runs
   on a server, connect to that from your own computer, with the user and the name
   or address you always use, and leave the window open:

   ```bash
   ssh -L 18443:127.0.0.1:18443 you@mavericks.example.com
   ```

2. Open `https://localhost:18443/admin` in a browser on the same computer. It warns
   about the certificate, because the server made it itself: choose **Advanced**, then
   go on to the page.
3. Sign in as `admin`, with the password `KEYCLOAK_ADMIN_PASSWORD` from `.env` on the
   server.

**A forgotten password**, when the platform sends no e-mail:

1. Sign in as above, press **Manage realms**, then **mavericks**.
2. Press **Users**, then the person's e-mail address, then the **Credentials** tab.
3. Press **Reset password**, type a new one twice (12 characters or more), leave
   **Temporary** on, press **Save**, then **Reset password**.
4. Hand it over. The person has to choose their own when they sign in.

**A lost phone:** in the same place, delete the line **Otp**. The person signs in
with the password alone and can set up a new phone.

**Opening it to fixed addresses instead.** On a Linux server, if your
administrators work from fixed IPv4 addresses, name those in `.env`, separated by
spaces:

```text
KEYCLOAK_ADMIN_FROM=203.0.113.7 198.51.100.0/24
```

and apply it:

```bash
./setup.sh keycloak
```

They then open it at `https://auth.mavericks.example.com/admin` (your sign-in host,
then `/admin`), and no longer at `localhost`. Everybody else gets 403 there, and at
the realm its administrators sign in to. Sign-in to the platform is open either way,
and `setup.sh` works either way. To close it again, put `127.0.0.1` back and run the
same command.

This does not work with Docker Desktop (macOS, Windows), nor for visitors over IPv6:
there every visitor seems to come from Docker itself, so no address can be told from
another. Leave `127.0.0.1` there.

An empty line opens it to everybody, behind its password. Installations from before
release 2026.12.19.2 have that until you change it ([Upgrading](#upgrading)).

### Logs

```bash
docker compose logs -f gateway          # or keycloak, proxy, backup, ...
docker compose logs --since 1h
```

Each container keeps five log files of 20 MB.

### Troubleshooting

| Symptom | Cause and fix |
|---|---|
| The browser says the certificate is invalid; `docker compose logs proxy` shows ACME errors | Let's Encrypt cannot reach the server: a DNS record is missing or wrong, or port 80 is closed. Fix it and restart the proxy: `docker compose restart proxy`. |
| `docker compose up` says port 80 or 443 is already in use (`address already in use`, `ports are not available`) | Another web server on the computer holds it. Find it with `sudo lsof -i :80` (Linux, macOS); on Windows it is often IIS: stop the **World Wide Web Publishing Service**. |
| The console says **Sign-in is not available** and that the sign-in service does not accept its address, or sign-in says **Invalid parameter: redirect_uri** | The console's address is not one Keycloak allows: `CONSOLE_HOST` changed after the first start. Run `./setup.sh keycloak` (*Changing a host name*). |
| The console says **Sign-in is not available** and that the sign-in service does not answer | Keycloak is not running or still starting: `docker compose ps keycloak`, `docker compose logs keycloak`. |
| The sign-in host's `/admin` answers **Keycloak's admin console is not open to this address** | It is closed to the network. It opens on the server itself, at `https://localhost:18443/admin` ([how](#keycloaks-admin-console)). If that address sends you back to this message, `.env` was changed or a backup restored since: run `./setup.sh keycloak`. |
| The gateway restarts over and over; its log says `failed to initialize JWKS validator` | It cannot reach Keycloak's realm. Check `docker compose logs keycloak`; it may still be starting. |
| Every API call answers 401 after signing in | The token's issuer is not `https://AUTH_HOST`: `AUTH_HOST` was edited without `docker compose up -d`, or Keycloak is reached through another name. |
| **Invite user** answers 503 | The provisioning account is not configured: run `./setup.sh keycloak`. |
| **Invite user** answers 502 and names the e-mail step | Keycloak could not send the invitation. Rerun `SMTP_TEST_TO=you@example.com ./setup.sh keycloak` and read what the relay says. With no relay at all, set `TEMPORARY_PASSWORDS=true` and run `docker compose up -d` ([Adding users without an SMTP relay](#adding-users-without-an-smtp-relay)). |
| **New temporary password** answers that the person already signs in with a password of their own | They have chosen their own at their first sign-in. If they forgot it, reset it in [Keycloak's admin console](#keycloaks-admin-console). |
| Keycloak stops with `database "keycloak" does not exist` | The database volume was created before the stack's init script ran. Create it: `docker compose exec postgres psql -U mavericks -c 'CREATE DATABASE keycloak OWNER mavericks'`, then `docker compose up -d`. |
| The `web` container restarts over and over; its log says `99-runtime-config.sh: not found` | The clone has Windows (CRLF) line endings: Git for Windows made it, from a release before 2026.10.12.1. Repair it in place from `deploy/compose`, in the Ubuntu terminal: `git config core.autocrlf false`, then `(cd ../.. && git rm -rq --cached . && git reset -q --hard)` and `sed -i 's/\r$//' .env`, then `docker compose up -d --build`. |
| The gateway restarts, `docker inspect` says `OOMKilled`, or its CPU stays high with nothing in its log | A recalculation or a grid read of a large model held more than its memory allows. The gateway takes 90% of its container's memory limit as Go's own (`GOMEMLIMIT` overrides it), and runs `HEAVY_WORK_CONCURRENCY` heavy reads and recalculation steps at once (default twice its processors, at least 4), at most `TENANT_WORK_SHARE` of them for one tenant (default half), so one tenant's work never holds back another's. To see what it is doing, read its Go profiles on `127.0.0.1:6060` inside its container (`PPROF_ADDR`, `off` to turn them off) — on Kubernetes `kubectl port-forward pod/<gateway> 6060`, then `go tool pprof http://localhost:6060/debug/pprof/heap`. |
| `./setup.sh check` shows no backups the day after installing | `docker compose logs backup` names the failing step; for an external bucket it is usually the credentials or `BACKUP_REGION`. |

---

## Install on Kubernetes

The manifests are in [`deploy/k8s/base/`](../deploy/k8s/base/); your
deployment is an **overlay** on top of them, which you start from
[`deploy/k8s/overlays/prod.example/`](../deploy/k8s/overlays/prod.example/).
The steps below name the namespace `mavericks`, the base default.

### Step 1 — Prepare the cluster

Install Traefik and cert-manager:

```bash
helm install traefik oci://ghcr.io/traefik/helm/traefik --version 41.6.0 \
  -n traefik --create-namespace -f deploy/k8s/bootstrap/traefik-values.yaml
helm repo add jetstack https://charts.jetstack.io && helm repo update
helm install cert-manager jetstack/cert-manager -n cert-manager --create-namespace --set crds.enabled=true
```

The values file sets what the platform needs from its entry point: a
`traefik` IngressClass, HTTP redirected to HTTPS except cert-manager's
challenge path, a 300-second limit for reading a request (large imports over a
slow link), and two replicas with a disruption budget. Your cloud's
load-balancer settings go in a second values file; the comment in
`service.annotations` shows its shape. Keep its PROXY-protocol part if your
load balancer forwards plain TCP, as most do: the gateway throttles sign-ups
and SSO discovery per client address, and without the PROXY protocol every
visitor arrives from the same internal one.

Point both DNS names at Traefik's external address
(`kubectl -n traefik get svc traefik`). Then create the Let's Encrypt issuers,
after replacing `ops@example.com` in the file with your address:

```bash
kubectl apply -f deploy/k8s/bootstrap/cert-manager-issuer.yaml
```

On a private network, where Let's Encrypt cannot reach the ingress, create
a cert-manager
[CA issuer](https://cert-manager.io/docs/configuration/ca/) from your
organisation's certificate authority instead and name it in the overlay (step
3), or create the TLS secrets `mavericks-tls` and `mavericks-auth-tls`
yourself and remove the issuer annotation.

**Check:** `kubectl get storageclass` shows the class you will use, and
`kubectl get clusterissuer` shows `letsencrypt-staging` and `letsencrypt-prod`
as `READY`.

### Step 2 — Choose the images

Every release publishes its images, for x86-64 (amd64) and ARM (arm64)
nodes alike, at `ghcr.io/mavericka-sarl/mavericks/<name>:<release>`, and the
example overlay already points at them: skip to step 3.

To run images you build yourself — your own changes, or a registry you
control — use a machine with Docker, of the same CPU
architecture as the cluster's nodes, logged in to your registry
(`docker login registry.example.com`):

```bash
scripts/build-images.sh registry.example.com/mavericks 2026-09-25 --push
```

The first argument is where the images go, the second their tag; use the
date or the revision you built. The script builds all 19 images and ends by
printing an `images:` block — keep it for the next step.

If the registry is private, give the cluster its credentials:

```bash
kubectl create namespace mavericks
kubectl -n mavericks create secret docker-registry registry-pull \
  --docker-server=registry.example.com --docker-username=... --docker-password=...
kubectl -n mavericks patch serviceaccount default -p '{"imagePullSecrets":[{"name":"registry-pull"}]}'
```

### Step 3 — Create your overlay

```bash
cp -r deploy/k8s/overlays/prod.example deploy/k8s/overlays/prod
```

`deploy/k8s/overlays/prod/` is ignored by git in this repository, so nothing
in it can be committed here by accident; keep a copy in a private repository
of your own. Then edit it:

1. **`site.yaml`** — every line marked `CHANGE`: the two host names (they
   appear several times and must agree everywhere), the storage class, the
   SMTP relay and sender, and the address the backup watchdog alerts.
2. **`kustomization.yaml`** — its `images:` block pins every image to the
   release `2027.01.02`; set the release you deploy, or, if you built your
   own images, replace the block with the one `build-images.sh` printed.
3. **Object storage.** By default Versity S3 Gateway runs in the cluster (`storage`) and holds the
   backups and WAL archive. To keep them outside the cluster, as you should in
   production: set `MINIO_URL` (the endpoint, `https://`) and `MINIO_ROOT_USER`
   (the access key) in `site.yaml`'s `mavericks-config`; set the bucket's region as `AWS_REGION` on both
   containers of the `postgres` StatefulSet if it is not `us-east-1`; and
   uncomment `storage-remove.yaml` and `networkpolicy-external-objectstore.yaml`
   in `kustomization.yaml`, deleting the `storage-data` patch from `site.yaml`.
4. **`keycloak-admin.yaml`** — the sign-in host name, where it is marked `CHANGE`.
   The file closes Keycloak's admin console to the network; step 6 shows your way in.
5. **Encrypted backups** from the first one on: make the dumps' key pair and put
   its public key in `site.yaml` as `BACKUP_AGE_RECIPIENT`:

   ```bash
   docker run --rm --entrypoint age-keygen \
     ghcr.io/mavericka-sarl/mavericks/postgres-backup:<your release> > backup-key.txt
   grep 'public key' backup-key.txt      # age1...: the value of BACKUP_AGE_RECIPIENT
   ```

   Put the whole file in your password manager and delete it: the cluster keeps
   only the public key, and without the private one nobody can restore a dump. For
   WAL-G's own encryption see [Backups](#backups-1).

**Check:** `kubectl kustomize deploy/k8s/overlays/prod > /dev/null` builds
without errors, and `kubectl kustomize deploy/k8s/overlays/prod | grep image:`
names only your registry, `quay.io/keycloak/keycloak` and
`edoburu/pgbouncer`.

### Step 4 — Create the secrets

```bash
kubectl create namespace mavericks        # if step 2 did not

# MINIO_ROOT_PASSWORD: a new random value for the in-cluster storage, as here; with
# external object storage, that storage's secret key instead.
kubectl -n mavericks create secret generic mavericks-secrets \
  --from-literal=POSTGRES_PASSWORD="$(openssl rand -hex 32)" \
  --from-literal=KEYCLOAK_ADMIN_PASSWORD="$(openssl rand -hex 32)" \
  --from-literal=MINIO_ROOT_PASSWORD="$(openssl rand -hex 32)" \
  --from-literal=KEYCLOAK_ADMIN_CLIENT_SECRET=pending

kubectl -n mavericks create secret generic mavericks-integration \
  --from-literal=INTEGRATION_CRED_KEY="$(openssl rand -hex 32)" \
  --from-literal=SECRETS_ENCRYPTION_KEY="$(openssl rand -hex 32)" \
  --from-literal=TOKEN_HASH_KEY="$(openssl rand -hex 32)"

# Only for a relay that needs a user name and password:
kubectl -n mavericks create secret generic mavericks-smtp \
  --from-literal=SMTP_USERNAME=... --from-literal=SMTP_PASSWORD=...
```

Then read them back and **store every value in a password manager**
(`kubectl -n mavericks get secret mavericks-secrets -o yaml`, values are
base64). The same warning as for Compose applies: backups are only readable
with `POSTGRES_PASSWORD`, and tenants' stored credentials only with the first
two keys in `mavericks-integration`; a new `TOKEN_HASH_KEY` ends every API and
SCIM token. Never just regenerate the three on a running deployment: to change
one, see [Changing a key](#changing-a-key).

If you keep your overlay in git and want the secrets there too, seal them
with [sealed-secrets](https://github.com/bitnami-labs/sealed-secrets) instead:
`scripts/seal-secrets.sh`, `scripts/seal-integration-secret.sh` and
`scripts/seal-smtp-secret.sh` produce files to list in the overlay's
`resources:`.

A license key, if you have one, goes in a secret too:
`kubectl -n mavericks create secret generic mavericks-license --from-literal=key=MVX1...`.

### Step 5 — Deploy

```bash
kubectl apply -k deploy/k8s/overlays/prod
```

Keycloak keeps its data in a database of its own, which PostgreSQL does not
create by itself. Once `postgres-0` is running:

```bash
kubectl -n mavericks wait --for=condition=ready pod/postgres-0 --timeout=5m
kubectl -n mavericks exec postgres-0 -c postgres -- \
  psql -U mavericks -d mavericks -c 'CREATE DATABASE keycloak OWNER mavericks'
kubectl -n mavericks rollout restart deployment/keycloak
```

The gateway applies database migrations itself when it starts.

**Check:** `kubectl -n mavericks get pods` — everything `Running` and ready
within a few minutes, and nothing in `CrashLoopBackOff`. A pod in
`CreateContainerConfigError` is missing a secret from step 4.
`kubectl -n mavericks get certificate` shows both certificates `READY`.

### Step 6 — Finish setting up sign-in

Keycloak's admin console and admin API are closed to the network
(`keycloak-admin.yaml`). You reach them through the cluster: run this in a second
terminal, and leave it running until step 7 is done:

```bash
kubectl -n mavericks port-forward service/keycloak 18080:8080
```

Then the scripts `./setup.sh keycloak` runs for Compose, run by hand
from the repository's root:

```bash
export KEYCLOAK_URL=http://localhost:18080
export KEYCLOAK_ADMIN_PASSWORD="$(kubectl -n mavericks get secret mavericks-secrets -o jsonpath='{.data.KEYCLOAK_ADMIN_PASSWORD}' | base64 -d)"

# 1. The provisioning account; store its secret and restart the gateway.
SECRET="$(bash scripts/keycloak-provisioning-setup.sh)"
kubectl -n mavericks patch secret mavericks-secrets \
  -p "{\"stringData\":{\"KEYCLOAK_ADMIN_CLIENT_SECRET\":\"$SECRET\"}}"
kubectl -n mavericks rollout restart deployment/gateway

# 2. Keycloak's e-mail, with a real test message. With mail working, the
#    sign-in page also offers "Forgot password?" (RESET_PASSWORD=false keeps
#    it off). The reset form is rate-limited per visitor: by Traefik here
#    (base/ingress.yaml), and on the Compose stack by the gateway, which
#    Caddy asks first (forward_auth in deploy/compose/Caddyfile).
SMTP_HOST=smtp.example.com SMTP_PORT=587 SMTP_USER=... SMTP_PASSWORD=... \
SMTP_FROM=no-reply@example.com SMTP_TEST_TO=you@example.com \
  bash scripts/keycloak-smtp-setup.sh

# 3. Brute-force protection for the administrator realm, and the address its
#    administrators use; and for a platform realm from an earlier release the
#    sign-in defaults of a new one.
ADMIN_CONSOLE_URL=http://localhost:18080 bash scripts/keycloak-master-hardening.sh
bash scripts/keycloak-realm-hardening.sh

# 4. The invitation mail's words: the email theme and the account
#    attributes it reads. A realm from before 2026.10.26.1 needs this once on
#    upgrade too, after `kubectl -n mavericks rollout restart
#    deployment/keycloak` has loaded the new theme files.
bash scripts/keycloak-invitation-mail.sh

# 5. Optional: Sign in with Google. First create an OAuth client at Google
#    Cloud Console › APIs & Services › Credentials (type "Web application")
#    with the authorised redirect URI
#    https://auth.<domain>/realms/mavericks/broker/google/endpoint.
#    Accounts with the same address sign in with Google; with
#    SIGNUP_ENABLED=true a new Google account signs up.
GOOGLE_CLIENT_ID=... GOOGLE_CLIENT_SECRET=... bash scripts/keycloak-google-setup.sh

# 6. Only after changing the console's host name later: make the new one
#    the address Keycloak sends people back to (the realm file is read only
#    on first start). It replaces the old address.
CONSOLE_HOST=mavericks.example.com bash scripts/keycloak-console-client.sh
```

For a relay without authentication, set `SMTP_USER=` (empty) and no password.

**The admin console** is at `http://localhost:18080/admin/master/console/` whenever
that port-forward runs: user `admin`, password `KEYCLOAK_ADMIN_PASSWORD`. What you need it for is
under [Keycloak's admin console](#keycloaks-admin-console). To open it to fixed
addresses instead, name those in `keycloak-admin.yaml`, apply the overlay, and run
the script of number 3 once more with `ADMIN_CONSOLE_URL=` (empty): it is then at
`https://auth.mavericks.example.com/admin`.

### Step 7 — Create the first administrator

```bash
ADMIN_EMAIL=you@example.com ADMIN_PASSWORD='...' ADMIN_NAME="Your Name" \
PSQL="kubectl -n mavericks exec -i postgres-0 -c postgres -- psql -U mavericks -d mavericks" \
  bash scripts/bootstrap-platform-admin.sh
```

(`KEYCLOAK_URL` and `KEYCLOAK_ADMIN_PASSWORD` from step 6 still set, and the
port-forward still running.)

### Step 8 — Switch to real certificates, and sign in

The overlay starts on Let's Encrypt's staging service, whose certificates
browsers do not trust but whose rate limits a misconfiguration cannot exhaust.
Once `kubectl -n mavericks get certificate` shows both `READY`, change the
`cert-manager.io/cluster-issuer` annotation in `site.yaml` to
`letsencrypt-prod`, and let cert-manager issue them again:

```bash
kubectl apply -k deploy/k8s/overlays/prod
kubectl -n mavericks delete secret mavericks-tls mavericks-auth-tls
```

Then sign in at `https://mavericks.example.com` and continue with
[first steps in the console](#step-8--first-steps-in-the-console).

---

## Operating a Kubernetes deployment

### Forecasting and the AI Advisor (optional)

The optional services are Kustomize components: list them in your overlay's
`kustomization.yaml`, `services` first, then those you want:

```yaml
components:
  - ../../components/services
  - ../../components/forecasting
  - ../../components/pretrained   # the pretrained model's engine, about 3.1 GB
  - ../../components/advisor
```

Give each its token, the same random value the gateway and the service share:

```bash
kubectl -n mavericks create secret generic mavericks-services \
  --from-literal=FORECASTING_TOKEN="$(openssl rand -hex 32)" \
  --from-literal=ADVISOR_TOKEN="$(openssl rand -hex 32)"
```

Leave out the token of a service you do not run. Each release publishes their
images, which the example overlay's `images:` block already names (all but
the GPU image, below); `scripts/build-images.sh` builds them with the others
for a registry of your own. The engines reach nothing but the
gateway's listener (port 8092, open to their pods only); the AI Advisor also
reaches the AI provider on port 443. Memory, limits and the AI Advisor's key
work as on Compose ([above](#forecasting-and-the-ai-advisor-optional)).

For the pretrained engine on an NVIDIA GPU, list
`../../components/pretrained-gpu` after `pretrained`, and build its image with
`scripts/build-images.sh … --gpu` (x86-64 only; releases do not publish it). The cluster must offer its
GPUs as `nvidia.com/gpu`, with NVIDIA's device plugin or GPU Operator; the
engine asks for one, on an x86-64 node. Check it as on Compose
([above](#on-an-nvidia-gpu)):
`kubectl -n mavericks exec deploy/pretrained -- python -m mvx_forecasting.gpucheck`.
Custom code is not offered on Kubernetes: its sandbox needs a container with no
network at all, and a pod's containers share one.

### Backups

Two mechanisms, both writing to the object storage configured in step 3:

- **Continuous WAL archiving** (WAL-G, inside the `postgres` pod) plus a daily
  base backup, for point-in-time recovery of the whole server. List them with
  `kubectl -n mavericks exec postgres-0 -c postgres -- wal-g backup-list`.
- **Daily dumps** (the `postgres-backup` CronJob, 03:00): the platform's
  database, every tenant database and — with the example overlay's setting
  `BACKUP_DATABASES: all,keycloak` — Keycloak's, one object each under `pg/`
  in the `mavericks-backups` bucket. Take one now and read how it went:

  ```bash
  kubectl -n mavericks create job --from=cronjob/postgres-backup backup-now
  kubectl -n mavericks logs -f job/backup-now      # ends with "backup complete"
  ```

**Encrypt both.** Without this, whoever can read the bucket can read the data.

For the dumps, [Step 3](#step-3--create-your-overlay) made the key pair. A cluster
set up before 2026.12.23: make one with the backup image, put the public key in
`mavericks-config` as `BACKUP_AGE_RECIPIENT`, and apply the overlay:

```bash
docker run --rm --entrypoint age-keygen \
  ghcr.io/mavericka-sarl/mavericks/postgres-backup:<your release> > backup-key.txt
grep 'public key' backup-key.txt      # age1...: the value of BACKUP_AGE_RECIPIENT
```

For WAL-G, follow `overlays/prod.example/walg-encryption.yaml`, which uses a PGP
key. Store both private keys in your password manager and delete the files: the
cluster has only the public ones, and without the private keys nobody can restore
a backup. Backups from before stay as they are until retention removes them.

The `postgres-backup-watchdog` CronJob checks every morning that a dump of the
control database newer than 26 hours exists and that `pg_restore` reads it
through to the end, and e-mails `ALERT_EMAIL` when either is not so. An encrypted
dump it cannot read: it compares the checksum taken at upload. Prove it once:
`kubectl -n mavericks create job --from=cronjob/postgres-backup-watchdog watchdog-now`,
then `kubectl -n mavericks logs job/watchdog-now` ends with `ok:`.

The `disk-watchdog` container in the `postgres-0` pod mails the same address
before the database volume fills: at 80% (warning) and 90% (critical), and
when more than 20 WAL segments, or any older than an hour, are waiting to be
archived. It repeats daily while a problem lasts and mails once when it is
over. `DISK_WARN_PERCENT`, `DISK_CRITICAL_PERCENT`, `WAL_MAX_READY` and
`WAL_MAX_READY_MINUTES` in `mavericks-config` move the lines. Prove it with a
line it is always past, which sends a real mail:
`kubectl -n mavericks exec postgres-0 -c disk-watchdog -- env ONCE=1 DISK_WARN_PERCENT=0 /usr/local/bin/disk-watchdog.sh`.
To grow the volume, patch the claim, not the StatefulSet, whose
`volumeClaimTemplates` cannot change in place:
`kubectl -n mavericks patch pvc postgres-data-postgres-0 -p '{"spec":{"resources":{"requests":{"storage":"50Gi"}}}}'`
(the storage class must allow expansion; volumes cannot shrink).

To test that the backups open with their private keys, as the Security
check's **Backups** row asks every 90 days: the dumps are read through as a
restore would, and the continuous archive's newest base backup has its first WAL
segment fetched and decrypted. Nothing is changed. Each private key goes in on
standard input, so it is kept in no file on the cluster and in no Secret: from a
file as below, or on a Mac straight from the clipboard (`pbpaste |` in front of
the command instead of `< file` after it):

```bash
IMG=ghcr.io/mavericka-sarl/mavericks/postgres-backup:2027.01.02     # the one your overlay runs
kubectl -n mavericks run backup-test --rm -i --quiet --restart=Never --image=$IMG \
  --labels=app=postgres-backup,app.kubernetes.io/part-of=mavericks-engine,app.kubernetes.io/managed-by=kustomize \
  --overrides='{"spec":{"containers":[{"name":"backup-test","image":"'$IMG'","command":["backup-test.sh","latest"],"stdin":true,"stdinOnce":true,"envFrom":[{"configMapRef":{"name":"mavericks-config"}},{"secretRef":{"name":"mavericks-secrets"}}],"env":[{"name":"DATABASE_URL","value":"postgres://mavericks:$(POSTGRES_PASSWORD)@postgres:5432/mavericks?sslmode=disable"},{"name":"BACKUP_TEST_KEY_PIPED","value":"1"}]}]}}' \
  < backup-key.txt
# The continuous archive: WAL-G's private key on standard input (< /dev/null if it is not encrypted)
kubectl -n mavericks exec -i postgres-0 -c postgres -- walg-test.sh < walg-private.asc
```

`DATABASE_URL` is the backup job's own, through which the test reports to the
installation so that the Security check sees it: if your overlay gives the job
another, give the test the same. Each ends with what it opened, and the console
shows it. Delete any key file afterwards: the keys belong in your password
manager only.

To restore dumps: stop everything that writes, restore each database, and
start again. `pg-restore.sh` drops the database and loads the dump into an
empty one; `latest` is the newest dump of the database the URL names. If the
dumps are encrypted, give the pod their private key for the time of the restore:
`kubectl -n mavericks create secret generic backup-restore-key --from-file=key=backup-key.txt`
before, and `kubectl -n mavericks delete secret backup-restore-key` after.

```bash
IMG=ghcr.io/mavericka-sarl/mavericks/postgres-backup:2027.01.02     # the one your overlay runs
kubectl -n mavericks scale deployment --replicas=0 \
  -l 'app.kubernetes.io/component in (api-gateway,service,identity)'
for db in mavericks keycloak; do          # and each tenant_… database, if dedicated
  kubectl -n mavericks run pg-restore --rm -i --restart=Never --image=$IMG \
    --labels=app=postgres-backup,app.kubernetes.io/part-of=mavericks-engine,app.kubernetes.io/managed-by=kustomize \
    --overrides='{"spec":{"containers":[{"name":"pg-restore","image":"'$IMG'","command":["pg-restore.sh","latest"],"volumeMounts":[{"name":"key","mountPath":"/run/backup-key","readOnly":true}],"env":[{"name":"BACKUP_AGE_IDENTITY_FILE","value":"/run/backup-key/key"},{"name":"RESTORE_DATABASE_URL","value":"postgres://mavericks:$(POSTGRES_PASSWORD)@postgres:5432/'$db'?sslmode=disable"},{"name":"CONFIRM_RESTORE","value":"yes"}],"envFrom":[{"configMapRef":{"name":"mavericks-config"}},{"secretRef":{"name":"mavericks-secrets"}}]}],"volumes":[{"name":"key","secret":{"secretName":"backup-restore-key","optional":true}}]}}'
done
kubectl apply -k deploy/k8s/overlays/prod      # restores the replica counts
```

The three labels are what let the pod through the network policies to
PostgreSQL and the object storage — with fewer, it times out before it touches anything.
`$(POSTGRES_PASSWORD)` is expanded by Kubernetes from the secret, so the
password never appears on a command line. To restore to an earlier moment
than the last dump, use WAL-G's point-in-time recovery; the header of
[`deploy/k8s/base/infra/postgres.yaml`](../deploy/k8s/base/infra/postgres.yaml)
has the procedure.

### Upgrading and rolling back

Check out the new release, put its tag in the overlay's `images:` block (or
build it under a new tag with `scripts/build-images.sh … --push`), compare
the example overlay with yours for new settings, and apply. Take a dump first:
the gateway migrates the database when it starts, and migrations only go
forward. Rolling back the code is the previous tag; rolling back the data is
a restore.

Never deploy `latest`: a pod that restarts for any reason pulls whatever was
pushed last.

**Old images.** Every upgrade pulls the release's images onto the nodes that
run them, and the kubelet deletes unused ones only once a disk is 85% full, by
which time the disk alert has come. Have it delete images no container has used
for 14 days, with a kubelet settings file. On k3s it goes in the folder k3s
loads, on every node, followed by a restart (`k3s` on a server, `k3s-agent` on
an agent; running containers keep running):

```bash
cat > /var/lib/rancher/k3s/agent/etc/kubelet.conf.d/50-image-gc.conf <<'EOF'
apiVersion: kubelet.config.k8s.io/v1beta1
kind: KubeletConfiguration
imageMaximumGCAge: 336h
EOF
systemctl restart k3s-agent
```

It is a settings-file field only: as `--kubelet-arg image-maximum-gc-age=…` the
kubelet does not start. Elsewhere, put `imageMaximumGCAge` in your distribution's
kubelet configuration. The kubelet counts from its own start, so the first
images go 14 days after it; `crictl rmi --prune` on a node removes today's
unused ones at once. A version you go back to is pulled again.

**Every sign-in page limited, and passkeys recorded (after 2026.12.27.2).** The
limit of 30 a minute per address now covers every sign-in page, not the
password form alone: a two-step code or a passkey, setting up a second step, a
new password, the e-mail check, another identity provider. An IPv6 address
counts with its /64 block. Keycloak now records a passkey removed
(`REMOVE_CREDENTIAL`): `./setup.sh upgrade` adds the kinds of event your realm
lacks and keeps the ones you added (by hand: `./setup.sh keycloak`; on
Kubernetes, `scripts/keycloak-realm-hardening.sh`). Until then the Security
check's **Sign-in records** row says which are missing. On Kubernetes, an
overlay of your own that names the sign-in route's path
(`/realms/mavericks/login-actions/authenticate`) takes the base's shorter one,
`/realms/mavericks/login-actions`. A two-step reset now signs the person out
everywhere, and one made on the server (`./setup.sh reset-two-step`) is in the
audit log and told to the administrators. The built-in terms point whoever
wants the software tested to an installation of their own and
[PENETRATION_TESTING.md](PENETRATION_TESTING.md) (section 4): it takes nothing
from anyone, so no notice is due; move `LEGAL_UPDATED` if you want the date to
show it.

**The privacy notice names workspace administrators as readers of sign-in records
(after 2026.12.27).** Since 2026.12.27 they see their people's sign-ins and get the
alert of repeated failed sign-ins; the built-in notice now says so, in sections 3
and 5. That is a change in substance: set `LEGAL_UPDATED` to the day you deploy it,
and tell your workspaces' administrators beforehand, as section 10 of the notice
promises. With your own notice (`LEGAL_PRIVACY_URL`), change that one.

**Sign-in attempts limited per address (after 2026.12.27).** A new Ingress,
`mavericks-auth-sign-in`, sends the sign-in form's submissions through Traefik's
`sign-in-ratelimit` (30 a minute per address). Like `mavericks-auth-reset`, it
needs your auth host and secret: copy that patch in your overlay under the new
name, with the path `/realms/mavericks/login-actions/authenticate`, as
`overlays/prod.example/site.yaml` shows. Without it the limit is not applied.

**Sign-in records and alerts (2026.12.27).** The gateway reads Keycloak's
sign-in events for the Sign-ins page and the alert of repeated failed
sign-ins. Run `scripts/keycloak-provisioning-setup.sh` once, as when you set the
realm up: it gives the gateway's Keycloak account the read-only `view-events`
right. Until then the page says the events are not read.

**The object storage is Versity S3 Gateway (2026.12.24).** In the cluster,
`storage` ([`infra/storage.yaml`](../deploy/k8s/base/infra/storage.yaml))
replaces MinIO. If yours ran MinIO in the cluster (no `minio-remove.yaml` in
your overlay), move its data when you apply the release. `kubectl apply`
removes nothing, so MinIO keeps running beside the new storage until you
delete it. PostgreSQL is restarted first, so that WAL-G writes nothing more to
MinIO once the copy has begun (a minute or two in which the platform does not
answer):

```bash
IMG=ghcr.io/mavericka-sarl/mavericks/postgres-backup:2027.01.02     # the one your overlay runs
kubectl apply -k deploy/k8s/overlays/prod      # storage starts beside MinIO
kubectl -n mavericks rollout status deployment/storage
kubectl -n mavericks rollout restart statefulset/postgres && kubectl -n mavericks rollout status statefulset/postgres
kubectl apply -f deploy/k8s/storage-move.yaml  # lets the copy alone reach MinIO
kubectl -n mavericks run storage-move --rm -i --restart=Never --image=$IMG \
  --labels=app=postgres-backup,app.kubernetes.io/component=storage-move,app.kubernetes.io/part-of=mavericks-engine,app.kubernetes.io/managed-by=kustomize \
  --overrides='{"spec":{"containers":[{"name":"storage-move","image":"'$IMG'","command":["storage-move.sh"],"envFrom":[{"configMapRef":{"name":"mavericks-config"}},{"secretRef":{"name":"mavericks-secrets"}}]}]}}'
```

`storage-move.sh` copies every bucket with its objects' metadata and compares
each copy with its original byte for byte; it only adds, so it can run again.
When it ends with `each identical to its original`, delete MinIO and the
copy's policy: `kubectl -n mavericks delete deployment,service,networkpolicy minio`
and `kubectl -n mavericks delete networkpolicy storage-move`, and MinIO's
volume once you no longer need it: `kubectl -n mavericks delete pvc minio-data`.
With object storage outside the cluster there is nothing to move and no MinIO
to delete, but your overlay's `minio-remove.yaml` names what the base no
longer has, and `kubectl apply -k` stops on it: put the example overlay's
`storage-remove.yaml` in its place, and list that one in `kustomization.yaml`.

**Backups reach their storage with rclone (2026.12.24).** The backup and
database images no longer carry MinIO's client, `mc`: `rclone` does its work,
and the backups made before are read as before. In a pod of the backup image
the storage is `rclone`'s remote `backup:`. If your backup bucket is another
provider's, outside us-east-1, and `mavericks-config` has no `BACKUP_REGION`,
add it with the bucket's region (WAL-G's `AWS_REGION` is set already).

**Sign-in tokens carry only their client's roles (2026.12.23).** Keycloak's
"Full scope allowed" goes off for the console and the gateway's account. After
applying the release, run both, with the variables of
[Step 6](#step-6--finish-setting-up-sign-in):

```bash
bash scripts/keycloak-provisioning-setup.sh
bash scripts/keycloak-realm-hardening.sh
```

Until then everything works as before, and Keycloak writes a warning at every
sign-in. Nobody is signed out.

**API tokens are hashed under a key (2026.12.18).** The
gateway needs `TOKEN_HASH_KEY`, so that writing to the database is not enough
to make a working API or SCIM token. Add it before you upgrade, and store it in
your password manager:

```bash
kubectl -n mavericks patch secret mavericks-integration \
  -p "{\"stringData\":{\"TOKEN_HASH_KEY\":\"$(openssl rand -hex 32)\"}}"
```

(With sealed secrets, seal the Secret again instead:
`scripts/seal-integration-secret.sh`.) Existing tokens kept working, and each was
stored under the key the first time it was used. Since 2026.12.23 only such
tokens work: the gateway revokes the others when it starts, and their owners
make new ones. A `LEGACY_TOKEN_HASHES` line in `mavericks-config` does nothing
any more. Going
back to an earlier release, tokens used or made since the upgrade do not work
there.

**The encryption key is required (2026.12.18).** The
gateway no longer starts without `SECRETS_ENCRYPTION_KEY` in the
`mavericks-integration` Secret, or with one shorter than 32 characters
([Step 4](#step-4--create-the-secrets)). Check before you upgrade; this prints
the length only:

```bash
kubectl -n mavericks get secret mavericks-integration \
  -o jsonpath='{.data.SECRETS_ENCRYPTION_KEY}' | base64 -d | wc -c
```

If there was none, add it: the first start encrypts the AI provider keys and
the license key already stored and logs how many. Backups taken before that
still hold them unencrypted, so replace those keys at their provider. To
replace a short key, set a new one and enter those values in the console
again: they cannot be read under the new key.

**Weekly rewrite (2026.11.10.2).** The `postgres-repack` CronJob (Sundays at
04:00, after the dump) rewrites the tables deletes left mostly empty with
pg_repack, online; the `postgres` StatefulSet's `postgres-walg` image
carries the extension, so the release's image must reach the database pod:
`kubectl rollout restart statefulset/postgres` once, a short restart.
Until it has, each run logs that the server has no pg_repack and skips.

**HTTPS only (2026.12.18).** The console's and the sign-in
host's routes now use a Traefik Middleware, `hsts`. An overlay with a namespace
other than `mavericks` has to name it on both Ingresses, as
`overlays/staging.example/staging.yaml` does, **before** you apply the release:
Traefik serves no route whose middleware it cannot find.

**No scheduled rewrite (2026.11.11.1).** The `postgres-repack` CronJob is
suspended: free space is reused, and `pg-repack.sh --report` names the
tables worth a rewrite — each morning in the mail of the `daily-check`
CronJob (`infra/node-stats.yaml`, applied on its own). Rewrite them by hand
with
`kubectl create job --from=cronjob/postgres-repack repack-$(date +%Y%m%d%H%M)`.

**Calculated results by revision (2026.11.11).** The gateway's first
start copies every calculated result into one table part per revision
(migrations 176 and 177), and answers its probes only once it has: about a minute
per five million results on a fast server, several on a small one. The
release's gateway Deployment adds a `startupProbe` that allows 20 minutes;
apply the manifests with the image, or a long copy outlasts the liveness
probe and is killed and started again. During the copy the database needs
free disk about the size of `runtime.calc_result` with its indexes.

**Keycloak's admin console can be closed to the network (2026.12.19.2).** A new
overlay starts that way; yours stays as it was. To close it, copy
`keycloak-admin.yaml` from the example overlay into yours, set its `CHANGE` lines, list
it under `resources:` in `kustomization.yaml` and apply. Then, with the port-forward of
[Step 6](#step-6--finish-setting-up-sign-in), run its number 3. The scripts of that step,
which later upgrades ask for too, need the port-forward from then on.

**The sign-in service is Keycloak 26 (2026.12.19.1).** The version before it,
24, no longer gets security fixes. Take a backup first: Keycloak changes its
database, and version 24 cannot read it afterwards. Then:

1. In your overlay's `keycloak` Deployment, give `KC_HOSTNAME` the whole address
   (`https://auth.<domain>`), and remove `KC_HOSTNAME_STRICT_HTTPS`, `KC_PROXY` and
   `strategy: RollingUpdate` if they are there: two versions must not share one
   database.
2. Apply the release. Sign-in is away while Keycloak upgrades its database, about a
   minute, and people sign in once more. From then on a restart signs nobody out.
3. Run, with the variables of [Step 6](#step-6--finish-setting-up-sign-in):

   ```bash
   bash scripts/keycloak-provisioning-setup.sh
   CONSOLE_HOST=mavericks.example.com bash scripts/keycloak-console-client.sh
   ```

   Until then nobody can be added: Keycloak now asks the gateway's account for a
   permission that only the first script gives it. The secret it prints is the one
   you have.

A relay on port 587 must offer STARTTLS: Keycloak used to fall back to sending
without encryption, and no longer does.

**The account page (2026.12.19).** The release adds theme files to
the `keycloak` Deployment, so applying it restarts Keycloak: sign-in is away for
about a minute, and people sign in again. Then run
`scripts/keycloak-realm-hardening.sh`, with the variables of
[Step 6](#step-6--finish-setting-up-sign-in): it gives the page where people change
their password and set up two-step sign-in the look of the sign-in page.

**Sign-in defaults (2026.12.18).** Run
`scripts/keycloak-realm-hardening.sh` once, with the variables of
[Step 6](#step-6--finish-setting-up-sign-in): it gives your realm the [password
policy and sign-in records](#sign-in-policy) a new install has. Nobody is signed
out, and a shorter password works until its owner changes it.

**Stored deployment packages.** A model exported as a deployment package
(an export removed in 2026.10.12) left a copy of its definitions and, by
default, its entered values under `packages/` in the bucket that was
`OBJECT_STORE_BUCKET` (`mavericks` by default). The upgrade's migration
removes their records; remove the files with
`rclone delete backup:<bucket>/packages/`, run in a pod of the backup image
labelled `app=postgres-backup` (the in-cluster storage admits only the backup
and Postgres pods) and given `mavericks-config` and `mavericks-secrets`: its
`rclone` reaches the storage as `backup:`.

**Upgrading from 2026.10.07 or earlier.** Those releases also deployed twelve
gRPC services, NATS and Redis, which nothing used; the manifests no longer
have them, and `kubectl apply` does not delete what a manifest stopped
listing. Apply the new release first (it also moves the integration worker to
an HTTP health probe, which its new image needs), then delete them:

```bash
apps='ai-assistant,audit,calculation,identity,import,model,notification,policy,query,schema-migration,tenant,workflow,redis'
kubectl -n mavericks delete deployment,service,networkpolicy -l "app in ($apps)"
kubectl -n mavericks delete statefulset,service,networkpolicy -l app=nats
kubectl -n mavericks delete pvc nats-data-nats-0   # NATS held only transient events
kubectl -n mavericks get deploy,statefulset        # gateway, integration, web, keycloak, pgbouncer, postgres (and storage)
```

---

## Checking the images are ours

Every image of a release is signed when it is published, without a key of
ours to lose: the signature names the release workflow of the public
repository at that release's tag, and Sigstore's public log records it.
Before installing or upgrading, check any image of the release you run:

```bash
docker run --rm ghcr.io/sigstore/cosign/cosign:v2.4.1 verify \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity 'https://github.com/Mavericka-SARL/maverick-builds-app/.github/workflows/ci.yml@refs/tags/<release>' \
  ghcr.io/mavericka-sarl/mavericks/gateway:<release>
```

Put the same release in both places. It prints the signature's details, or
refuses an image that is not ours, one signed for another release (an older
image under a new name), and the releases before the first signed one.

With Docker Compose this happens by itself: `./setup.sh simple`, `./setup.sh
pull` and `./setup.sh upgrade` check every image of ours they download, by the
digest they downloaded, before anything new starts, and stop when one is not
signed: an upgrade then leaves the running release as it was. Releases before
2026.12.26 are not signed, and a server that cannot reach Sigstore
(`rekor.sigstore.dev`) cannot check; `SKIP_SIGNATURE_CHECK=1` in front of the
command goes on without it. On Kubernetes, run the command above for each image
before applying a new release, or let an admission policy (Sigstore's
policy-controller, Kyverno) require the signature. Each image
also carries its SBOM, the list of everything in it:
`docker buildx imagetools inspect ghcr.io/mavericka-sarl/mavericks/gateway:<release> --format '{{json .SBOM}}'`.

## Security checklist

The console's **Security check** page watches much of this for you: encryption keys,
certificates, sign-up, API tokens and unused accounts
([SECURITY_CHECK.md](SECURITY_CHECK.md)). The rest is yours to go through:

- [ ] Only ports 80 and 443 are reachable from outside; SSH only from your own
      addresses. The Security check tries the database's and the storage's ports
      from the server, and asks you to confirm from another network.
- [ ] `.env` (Compose) or the secrets' values (Kubernetes) are in a password
      manager, and nowhere in git unless sealed.
- [ ] Backups go to storage outside the server or cluster, and a restore has
      been tested.
- [ ] Backups are encrypted ([Backups](#backups)), and their private key is in a
      password manager and not on the server.
- [ ] Keycloak's admin console is closed to the network, or open to your
      administrators' addresses only: `https://<sign-in host>/admin` answers 403
      from anywhere else ([how](#keycloaks-admin-console)).
- [ ] The first administrator's password was changed from anything shared
      during setup: the account menu, then **Password and two-step sign-in**.
- [ ] Everyone with an administrator role has set up two-step sign-in in the
      same place ([Sign-in policy](#sign-in-policy)).
- [ ] The images you run are ours: `cosign verify` accepts them
      ([Checking the images are ours](#checking-the-images-are-ours)).
- [ ] You know which release you run, and you upgrade deliberately. The Security
      check says when a newer one is out if you set `UPDATE_CHECK=true` (and a
      red banner tells platform administrators when it has security fixes), and
      otherwise asks a platform administrator to compare every 30 days. The
      simple setup and the full installation ask whether to turn it on; without
      a terminal, `UPDATE_CHECK=true` in front of the command does. To hear
      of security fixes by e-mail, watch the public repository on GitHub for
      security alerts ([SECURITY.md](../SECURITY.md)).
- [ ] Public sign-up stays off unless you mean to offer the platform to
      strangers — and then your terms and privacy notice are published.
- [ ] An outside firm has tested the installation, and the Security check
      records it ([PENETRATION_TESTING.md](PENETRATION_TESTING.md) has a brief
      ready to send). Not required; once a year, or after a large change.
- [ ] `TEMPORARY_PASSWORDS` is on only if you have no SMTP relay, and your
      administrators are trusted to hand over first passwords.
