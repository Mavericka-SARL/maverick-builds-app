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
| Two-step sign-in of administrators | Administrators and developers who sign in with a password alone. It is a recommendation: nobody is made to set it up. Each person turns it on for themselves, in the account menu under **Password and two-step sign-in**; **Your two-step sign-in** on this row leads there too. With single sign-on the second step is your identity provider's, and somebody confirms it is there (180 days) |
| API tokens | Tokens not used for 90 days, and tokens valid for more than 90 days |
| Who can join without an invitation | Single sign-on that makes accounts for a public e-mail domain such as gmail.com (failed), or with more than a business user's access |
| Inactive accounts | Accounts not used for 90 days, and invitations not accepted for 30 |
| Integrations and AI providers | What is connected: connections to other systems, AI keys, and who connected ChatGPT or Claude; connections not used for 90 days |
| Access reviewed by a person | A person confirms that the list of people and roles is right (90 days) |

## The checks of the installation

| Check | Points out |
|---|---|
| Encryption keys | `SECRETS_ENCRYPTION_KEY`, `INTEGRATION_CRED_KEY` or `TOKEN_HASH_KEY` missing or too short; secrets stored without encryption; API tokens still accepted the old way (`LEGACY_TOKEN_HASHES`) |
| HTTPS and certificates | A certificate that browsers refuse (failed), or with less than 21 days to run (failed below 7), no redirect from `http://`, no HSTS. The gateway opens its own public addresses; one it cannot reach itself needs a look from another network, and is no failure |
| Public sign-up | `SIGNUP_ENABLED` on an installation that is not the Playground |
| Encryption keys kept apart from backups | A person confirms it (180 days) |

On the hosted Playground a tenant cannot see or mend the servers: the page says who
looks after them and when their checks last ran.

## Confirming

**Confirm…** asks for the day it was done and an optional note. The person's name,
the day and the note are kept, and the audit log has the confirmation
(`security_check.confirmed`). When it expires the check asks again. It needs a
person signed in to the console: an API token cannot confirm.

## What administrators are told by themselves

Within a minute or so, in the notification centre (and by e-mail when the tenant
sends notifications by e-mail, see [NOTIFICATIONS.md](NOTIFICATIONS.md)):

- **a new administrator or developer**: every other administrator is told;
- **a new API token**: every administrator and the person it acts as are told.

The gateway compares who holds access now with what it saw before, instead of
relying on the pages that give it. So a role or a token written straight into the
database is noticed too. What is there when it first looks is not reported.

The checks also run every day by themselves, and administrators are told when one
**starts** to fail — once, not every day. A tenant nobody uses is not woken for it:
its checks run when somebody comes.

## For developers

`internal/securitycheck` holds the rules and reads nothing itself;
`internal/gateway/security_check.go` gathers the facts and serves the page;
`internal/gateway/security_watch.go` is the watch. The tables are
`platform.security_confirmation`, `platform.security_result` and
`platform.security_seen` (migration 218), a tenant's rows in its own database.
