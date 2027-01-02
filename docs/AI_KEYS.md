# AI provider keys: per user, per tenant

> **Last verified:** 2026-10-11 (every path, variable, route and identifier it names checked against the code); [the AI Advisor's keys](#the-ai-advisors-keys) 2027-01-02

The AI assistant calls a third-party model provider, and somebody's account
pays for it. This describes whose.

## Two places a key can live

| Key | Stored in | Managed by | Editions |
|---|---|---|---|
| **Personal** | `ai_assistant.llm_settings`, one row per user | the developer, in **AI Assistant › Settings** | all |
| **Tenant** | `ai_assistant.tenant_llm_settings`, one row per tenant (migration 091); on `deployment_settings` also a deployment row that a tenant without a key of its own falls back to | the tenant admin, in **Tenant admin › AI keys**; a platform admin for any tenant, or the deployment | enterprise (`tenant_ai_keys`) |

For the AI Developer, a community or commercial deployment has personal keys
only: every developer pastes their own. Its routes behind **Tenant admin › AI
keys** answer 403 there, and its tab renders the feature gate naming the
edition that would unlock it. The AI Advisor's tab on the same page works in
every edition ([below](#the-ai-advisors-keys)).

## Which key a call uses

`buildProviderForRequest` picks one, highest first:

1. **An enforced tenant key.** The tenant admin has said this is the only
   account model data may leave through, so a personal key is ignored — not
   merged, not preferred.
2. **The caller's personal key.**
3. **A tenant key that is set but not enforced** — a convenience, so a
   developer who has not pasted a key still has a working assistant.
4. **The provider's environment variable** (`OPENAI_API_KEY`,
   `ANTHROPIC_API_KEY`, `MISTRAL_API_KEY`, `DEEPSEEK_API_KEY`, `GEMINI_API_KEY`), the
   single-tenant and self-hosted fallback.

A key always brings its own provider and model with it: the key belongs to one
provider's account, so using the tenant key means using the tenant's provider.

## Daily call limits

Who pays for the calls sets their limit (owner decision, 2026-11-16):

- **A developer** sets their own limit of model calls per day (UTC) in
  *AI Developer › AI settings › Daily call limit*.
- **A tenant admin** (enterprise, the same licence as the tenant key) sets one
  for every developer of the tenant in *AI keys › Daily call limit*, whichever
  key the developers use.
- **The server's default**, `AI_MAX_CALLS_PER_DAY` (1000 unless set), applies
  to a developer with neither.

The lower of the developer's own and the tenant admin's counts, and either may
go above the server's default. On the server's own key (an environment variable
above, or the deployment's key a tenant inherits) the server's number stays the
ceiling, since whoever runs the server pays for those calls. The refusal at the
limit names who set it and where it is changed; `GET /api/ai/settings` returns
the limit that applies (`daily_limit`, `daily_limit_by`).

## Enforcing

**Tenant admin › AI keys › Use the tenant key for every AI call** is the governance
switch. Until it is on, the tenant key only fills gaps. With it on, no model
data can reach an employee's private provider account.

Enforcing with no key stored is refused — it would take the assistant away
from every developer in the tenant at once. Test the key first: the **Test
connection** button runs the same live tool-calling probe the personal
settings screen uses, because a key that cannot call tools passes a naive
"say ok" check and then fails on the assistant's first real turn.

## The AI switch

A workspace's administrators decide whether its data may reach AI providers
at all, on the **AI keys** page, in every edition:

- **On**: every provider people set up. What a workspace has until somebody
  chooses.
- **Only these providers**: the providers ticked, and no other.
- **Off**: none.

Whose key it is does not matter: the switch has the last word. The assistant
asks it on every call, after choosing the key, and answers 403 with the
reason. A workspace AI key is refused at saving when the switch excludes its
provider. The chat connector's hosts are held to it on every read and write:
ChatGPT counts as OpenAI, Claude as Anthropic, and a host of a deployment's
own (`MCP_CLIENTS`) only while AI is on for all. ChatGPT or Claude then
tells the person why. A model link's reads are not AI and are not affected.
Each change is in the audit log (`tenant_ai_policy.updated`), and the
Security check's **Where the data goes** row shows the switch and every
provider that can receive the workspace's data.

## How keys are stored

Both tables hold the key AES-256-GCM encrypted under
`SECRETS_ENCRYPTION_KEY` (`internal/secretbox`; the older name
`AI_KEY_ENCRYPTION_SECRET` is still accepted). In Kubernetes it is one of the
two keys in the `mavericks-integration` Secret, sealed with
`scripts/seal-integration-secret.sh` (see
[SELF_HOSTING.md, Step 4 — Create the secrets](SELF_HOSTING.md#step-4--create-the-secrets)).
Outside `DEV_MODE` the gateway does not start without it, or with one shorter
than 32 characters. Keys stored before it was set are encrypted at the next
start. It cannot be changed afterwards without entering every key again: a
value encrypted under another key cannot be read back.

Neither key is ever returned by the API. `has_key` says whether one exists;
an empty `api_key` on update keeps the stored one, so a form that never
receives the key can still be saved.

## The AI Advisor's keys

The AI Advisor, the business users' assistant ([AI_ADVISOR.md](AI_ADVISOR.md)),
has keys of its own, in every edition:

| Key | Set by | Where |
|---|---|---|
| **Application** | its developer | **Developer › AI Advisor › AI key and limits** |
| **Tenant** | the tenant admin, enforced if they choose | **Tenant admin › AI keys › AI Advisor** |

A call uses, highest first: the tenant's key when enforced; the application's;
the tenant's when set but not enforced; then the server's environment key for
the provider (`OPENAI_API_KEY`, …). Each key names its provider: OpenAI,
Anthropic, Google, Mistral or DeepSeek. Its web research uses OpenAI's web
search, so with another provider's key investigations do not search.

Calls are counted per day and per month (UTC), one per request to the
provider; a web search is not counted as a call. The lower of the
application's and the tenant's limits applies, and on the server's key also
the server's own, `ADVISOR_MAX_CALLS_PER_DAY` and
`ADVISOR_MAX_CALLS_PER_MONTH` (1,000 and 20,000 by default), since whoever runs
the server pays for those. The tenant's AI switch ([above](#the-ai-switch))
applies to these keys too. They are sealed as the others are, and never sent
back to the console: the gateway hands the one a job uses to the AI Advisor
service for that job only.

## Where the code lives

- `ee/aikeys` — the tenant key store and resolver. Licensed under `ee/LICENSE`.
- `internal/gateway/tenant_ai_settings.go` — the four admin routes, behind
  `requireFeature(license.FeatureTenantAIKeys, …)`.
- `internal/gateway/ai_handler.go` — `buildProviderForRequest`, the order above.
- `web/src/ee/aikeys/TenantAIKeysTab.tsx` — **Tenant admin › AI keys**.
- `migrations/079_tenant_ai_keys.sql` — the tenant table.
- `internal/gateway/advisor_keys.go` — the AI Advisor's keys, their order and limits
  (`chooseAdvisorKey`, `takeAdvisorCall`); its tables in `migrations/227_advisor_forecasting.sql`.
