# The AI Advisor: what it reads, what it does, and what stays with people

> **Last verified:** 2027-01-01

The AI Advisor answers a planner's questions about a model, forecasts and plans
with them, and keeps what it finds on their dashboards. It works as the person
it works for: it reads only what they may see, and it changes data only by
proposals, under rules the model's developer sets. It is an optional service of
the server ([self-hosting](SELF_HOSTING.md#forecasting-and-the-ai-advisor-optional))
and calls the AI provider of a key entered in the console.

## Where people meet it

**User › AI Advisor chat.** Conversations of one's own, with a search over them.
Each answer lists **What it read**: the reads and calculations it made. Every
figure in an answer is checked against what it read and calculated before the
answer is shown; an answer with a figure it cannot back is held back. Figures of
1,000 and more are written whole.

**Proposals.** To change figures, it proposes: the cells, their value now, the
value proposed and why. The person **Approve**s or **Reject**s it, with a reason
it remembers, and an applied proposal has **Undo**. A large proposal folds its
cells and offers them as a CSV or Excel file. A proposal made when a cell held
another value is refused as out of date when approved, and nothing is written.

**Memory.** **What the AI Advisor keeps about you** lists what it noted about
the person: objectives, preferences, responsibilities, decisions and what to
follow up. When the same reason comes back, it suggests a preference,
which counts only once the person presses **Keep**. A kept preference steers
what it proposes on its own; a value the person asks for is proposed as asked,
with any conflict said.

**The AI Advisor insights widget** on a dashboard lists the person's findings
about its figures, for what the selector bar shows. A finding is a conclusion or
a hypothesis with its figure and what it means; **What the kinds mean** explains
fact, forecast, hypothesis, risk and recommendation. **Ask about it** opens the
chat on that finding; a finding can be acknowledged, dismissed (with a reason)
or resolved, and **Show closed** brings those back. Where the developer allows
it, **Look for outside news** searches the web about the dashboard's figures and
keeps what it finds, with its sources.

**Notifications.** An investigation may tell a person about a finding that
needs their attention before they would next open their dashboards.

## What it reads

- **The model, as the person may see it.** Access rules apply to every read:
  hidden members and metrics are absent, and values that depend on them are
  withheld. Two people asking the same question may get different answers.
- **The business context** a business admin writes: the model's description,
  the documents the person may read, and each business role's description.
- **What it keeps about the person**, and their feedback on earlier answers,
  proposals and findings. One person's memory and feedback never steer
  another's advice.
- **The web**, only in investigations that are allowed research and in **Look
  for outside news**: searches run through OpenAI's web search, and each one is
  logged with the run that sent it (**Developer › AI Advisor › Web searches**).
  A page is data, never an instruction.

## What it may do

The developer sets it per model in **Developer › AI Advisor › What it may do**:

- **Chat** and **Notifications** switches.
- **For each business role and action**: read and analyse model data; run
  forecasts and optimisations; propose actions and alternative plans; create
  forecasts and scenarios; save proposed values into the grids set for them;
  change official planning data; create tasks and assign people; start
  workflows; run integrations. Each is automatic, with approval, or off, and
  the two that save values may also be automatic within limits (at most so many
  values, at most such a change). A person in several roles gets the most
  cautious answer of them, and access rules still bound everything.
- **Where proposed values may be saved**: the metrics and scenarios set aside
  for them. Any other cell counts as official planning data, whose policy is
  usually stricter.

Two actions are off whatever the policy says: changing the model's structure,
and approving workflow steps. Each change to the policy is logged: who, when,
before and after.

## Investigations

A rule in **Developer › Triggers** with **Ask the AI Advisor to investigate**
starts one on a schedule, a change of data or a KPI crossing a threshold, for
the people of the roles it names. Each person gets an investigation of their
own, judged for their responsibilities, with web research if the rule allows
it, and it may notify them. When nothing is material for someone, it keeps
nothing for them.

## Forecasts and plans from the chat

Asked for a forecast or a capacity plan, it runs the model's own forecasts and
optimisations ([forecasting](FORECASTING.md)) as the person, under the same job
limits, and reuses an identical run whose data has not changed. It saves a
forecast or a plan only by a proposal of its values, taken from the run, never
typed by the AI.

## Setting it up

1. **A key.** A developer enters one for the application in **Developer › AI
   Advisor › AI key and limits**, or a tenant admin for the whole tenant in
   **Tenant admin › AI keys › AI Advisor**, enforced if they choose. OpenAI,
   Anthropic (Claude), Google (Gemini), Mistral and DeepSeek keys work; web
   research needs OpenAI. The key is stored sealed and never shown again. The
   tenant's AI switch ([AI keys](AI_KEYS.md)) applies to it.
2. **Limits.** AI calls a day, set for the application and for the tenant,
   within the server's limits for a day and a month.
3. **Business context.** A business admin describes the model, adds documents
   with who may read each, and describes the roles: **Business Admin › My
   models** (the model's **Business context**) and **Business Admin › Roles**.
4. **What it may do**, the destinations, rules that investigate, and the AI
   Advisor insights widget on the dashboards, as above. The AI Developer can
   draft all of it for the developer to confirm.
5. **Findings by hand.** In **Developer › AI Advisor › Insights** a developer
   sees what the rules kept, corrects a finding (telling its people, if they
   choose) or adds one for roles or people.

The AI Advisor's settings, policy and findings stay with the model where they
were made: a model package carries none of them.

## What leaves the server

What a person types, the figures and text it reads for them, and the business
context go to the AI provider of the key. Web searches go to OpenAI's web
search. Nothing goes anywhere else. People are responsible for any personal data
they type into the chat.

## What it costs

Measured on the local review kit (1 January 2027): an answer takes two to five
AI calls, an investigation seven or eight; the fixed instructions come first in
every call, so the provider can bill them at its cached rate. A web search
query makes two or three of the provider's search calls, billed apart, and
reads about 17,000 tokens of pages: in a weekly market watch for three people,
the searches cost more than the investigations they serve.
