# Security policy

maverickbuilds.app is developed and published by Mavericka SARL-S,
2 Rue Pierre-Joseph Redouté, L-2435 Luxembourg (RCS Luxembourg B289552).

## Reporting a vulnerability

Please report it privately, never in a public issue, pull request or
discussion:

1. **Preferred:** open a private report from the repository's **Security** tab
   (*Report a vulnerability*). Only the maintainers see it, and we can work on
   the fix with you in a private advisory.
2. **Or e-mail** team@maverickans.com with "Security" in the subject.

Include what you can of:

- the component (gateway, a service, the console, a deployment manifest) and
  the commit or snapshot you tested;
- the steps to reproduce it, or a proof of concept;
- the impact as you see it — whose data, which role, which tenant boundary;
- whether it is already public or known to anyone else.

## What happens next

- We acknowledge a report within five working days.
- We confirm or rule out the issue, tell you which, and agree a disclosure date
  with you once a fix exists. Please give us that time before publishing.
- We credit you in the advisory unless you ask us not to.

## Knowing when to upgrade

A release that fixes security problems says so in its notes. Every release's
notes also carry, unseen on the page, the newest release with security fixes:

    <!-- security-fixes: 2026.12.22 -->

so an installation older than that one lacks fixes, even when the release in
between had none. The console's **Security check** reads it when the operator
sets `UPDATE_CHECK=true` ([SECURITY_CHECK.md](docs/SECURITY_CHECK.md)), and
fails until the installation is upgraded; platform administrators also see a
red banner at the top of every page of the console until then.

Each release with security fixes also gets a GitHub security advisory in this
repository: what was wrong, which releases are affected and what to do. To hear
of one by e-mail, watch the repository on GitHub: **Watch › Custom › Security
alerts**. Advisories are listed under the repository's **Security** tab.

Every image of a release is signed (keyless, through GitHub's identity, in
Sigstore's public log) and carries its SBOM; see "Checking the images are
ours" in [the self-hosting guide](docs/SELF_HOSTING.md#checking-the-images-are-ours).

## Scope

Everything in this repository: the Community Edition and the Enterprise
Features code under `ee/`, the deployment manifests and the self-hosting setup. Fixes
come in the next release; only the newest release is maintained, and older ones
are withdrawn when it is published.

Problems in a dependency (Go modules, npm packages, Python packages, Keycloak, PostgreSQL,
Versity S3 Gateway) belong with that project, unless the way maverickbuilds.app uses it is
what makes it exploitable.

For hardening a deployment of your own, see
[the self-hosting guide](docs/SELF_HOSTING.md).
