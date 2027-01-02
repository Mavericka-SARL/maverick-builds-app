# Library, Forecast and Optimisation acceptance tests

These tests exercise a running browser console, gateway, database and forecasting
workers. They do not mock API replies. The code lives in `web/e2e-uat/` and is
separate from the usual mocked Playwright suite, and runs against a local
review kit: a console, gateway and forecasting workers built from this
repository, with the kit's people and models (its `state.json`).

[Execution on 30 December 2026](2026-12-30-results.md): 30 passed, 0 failed (the morning run's one failure, DES-04, fixed and verified).
[Execution on 31 December 2026](2026-12-31-results.md): 55 passed, 0 failed, with 25 new consistency, interface, experience
and connection cases; the four faults they found (UAT-002 to UAT-005) fixed and verified.
[Execution on 1 January 2027](2027-01-01-results.md): 55 passed, 0 failed, after the migration fold and the AI
cost work; the first run's two faults (UAT-006, UAT-007) fixed and verified.

Acceptance criteria come from that worktree's
`docs/ADVISOR_FORECASTING_PLAN.md`, especially Library requirements LIB-01 to
LIB-03, Forecast requirements MAN-01 to MAN-03, access checks SEC-01, and review
decisions D20 (existing metric destinations and accuracy), D22 (adjustments) and
D23 (a separate Optimisation widget). The current dashboard selector bar is
respected: dimensions placed on the bar are chosen there.

## Run

Start the **existing local review kit** using its `TRIAL.md`/`README.md`.
Required fixtures are Demand & Promotion, Demand forecast, Capacity plan, the
remote and custom demonstration methods, and the Wide test model. The kit's
`check/state.json` identifies them. The forecasting, pretrained, remote and
sandbox workers must be running. No AI provider or AI key is required.

From this checkout:

```bash
cd web
npm run uat:forecasting:check
UAT_KIT_STATE="$HOME/Downloads/advisor-forecasting/check/state.json" npm run uat:forecasting
```

Optional settings are `UAT_WEB_URL` (default `http://localhost:5191`) and
`UAT_GATEWAY_URL` (default `http://localhost:8151`). The suite uses development
personas and is intended for this disposable local demonstration environment.
It does not start, reset, deploy or stop services. Do not edit the fixture's
model or method settings concurrently with the tests.

Reports and evidence:

- HTML: `web/playwright-report/uat/index.html`
- Machine-readable results: `web/test-results/uat-results.json`
- Screenshots, original-cell recovery files, result JSON and failure traces:
  `web/test-results/uat/`
- Open HTML: `npx playwright show-report playwright-report/uat` from `web/`.

Each case has a stable ID. A failure is an acceptance failure only after ruling
out a stopped prerequisite, changed fixture or incorrect test expectation.
Tests run serially, with no automatic retries. Any uncaught browser exception
also fails the case. The API tests use the same named user's permissions as
the console, never service credentials or direct database writes.

## Cases and expected outcomes

| ID | Persona and actions | Acceptance outcome |
| --- | --- | --- |
| LIB-01 | Developer opens Library, checks all four tabs and method columns, searches with multiple words and no match, clears search. | Methods have names, kind, description, version, licence, capabilities and runtime; search narrows and restores the list. |
| LIB-02 | Developer switches AutoTheta off/on, pins its offered version, reads saved settings and change log. | Off methods disappear from the widget's offered methods; pin persists; audit identifies developer and live revision. Original settings restored. |
| LIB-03 | Developer opens remote registrations and inspects metadata. | Protocol, tested version and credential-presence flag are exposed; credential values are absent. |
| LIB-04 | Developer opens custom algorithms and examines accepted and rejected sandbox tests. | Passing code is identifiable; rejected tests retain failure evidence. |
| LIB-05 | Developer searches Recent runs by job kind and status, then by a nonexistent term. | Matching runs show execution/revision information; unrelated runs are excluded. |
| LIB-06 | Business user attempts method-setting changes and remote/custom registrations. | All changes are forbidden. |
| LIB-07 | Developer reruns the real remote method's protocol test and reads its call log. | Test passes and a call is recorded without returning a credential. |
| LIB-08 | Developer retests a passing custom method using the actual sandbox worker. | Test completes and authorises exactly the current version. |
| DES-01 | Developer opens Insert widget. | Forecast and Optimisation are separate options; Escape closes the picker and returns focus. |
| DES-02 | Developer opens Forecast settings and searches an existing destination metric. | Grid, learning cutoff, accuracy destinations and drag permission are configurable; destinations use existing metrics; Escape closes only the search list. |
| DES-03 | Developer opens Optimisation settings and searches decision inputs. | Objective, limits and allowed filters are shown; solver choices match the actual Library. |
| DES-04 | Developer opens the 100-metric, 30-dimension test model and searches revenue metrics. | Exactly the matching options are offered in a compact picker; Escape preserves the property panel. |
| FCT-01 | Germany planner reads widget setup and destinations. | Only authorised market members are offered; save destinations are existing input metrics; both configured accuracy figures are offered. |
| FCT-02 | Planner requests France, too many periods, a foreign source metric and an unoffered method. | Every invalid request is refused with a reason. |
| FCT-03 | Planner runs six periods for two products with seasonal naive and AutoETS. | Actual worker returns only the requested slice; seasonal baseline equals the matching prior-season history; selection minimises backtest WAPE; intervals enclose means; methods, times and revision are traceable. |
| FCT-04 | Planner previews a run, then tries an invalid period and an unauthorised series adjustment. | Preview writes nothing; counts forecasts and accuracy separately; invalid adjustments are refused. |
| FCT-05 | Planner adjusts one point, saves, and reads all forecast and accuracy cells. | Every saved number equals the selected forecast or adjustment; MAPE and WAPE equal the backtest scores at the cutoff; save history records the adjustment. Original cells restored. |
| FCT-06 | Another Germany planner attempts to read, preview and save the first planner's run. | Every attempt is refused. |
| FCT-07 | Planner saves settings and another user reads their settings list. | Saved settings are private to the owner and can be deleted. Test preset removed. |
| FCT-08 | Planner changes the horizon, runs the dashboard's permitted slice from the console, zooms, switches forecast values and drags a total point. | Numbered steps remain in sync; the run clears the changed-choice warning; current plan is shown; the total's adjustment affects its constituent series; preview follows it; Undo clears it. Nothing is saved. |
| FCT-09 | Planner changes one history cell after a run, previews, then saves. | Changed history is warned about; the original result saves without a second attempt; the change is recorded. Source and destination cells restored. |
| FCT-10 | Planner opens a forecast; one destination value is changed elsewhere. | Chart plan data and the save preview refresh within 15 seconds. Original cell restored. |
| OPT-01-highs | Planner runs HiGHS for the demonstration allocation problem. | Objective equals an independently calculated optimum; all 150 cells respect lower/upper bounds and monthly capacity. |
| OPT-01-cp_sat | Planner runs CP-SAT for the same problem with whole numbers. | Same independent optimum; all decisions are integers and obey all bounds. |
| OPT-02 | Planner lowers capacity for one run and attempts forbidden definition changes. | New objective matches the independent calculation; widget defaults stay unchanged; solver/time/unknown-limit changes and fixed-limit overrides are refused. |
| OPT-03 | Planner runs Impossible minimum and attempts Save. | Result is infeasible, identifies a limit that cannot be met, and cannot change the plan. |
| OPT-04 | France planner attempts Germany optimisation; other users and another widget try to access the run. | Scope, ownership and widget boundaries are enforced. |
| OPT-05 | Developer turns HiGHS off, then pins a version the engine does not offer. | New runs are refused in both cases. Original setting restored. |
| OPT-06 | Planner previews and saves a feasible plan; reads all 150 destination cells. | Preview writes nothing; saved cells exactly match solver decisions and are attributed to the planner. Original cells restored. |
| OPT-07 | Planner changes capacity in the console, runs, examines charts, opens and searches individual values. | Optimal status, objective/change figures, period chart and product map appear; detail search narrows values; Save becomes available. |

### Consistency, interface, experience and connections (2026-12-31)

Run with the rest of the suite, or alone: `npx playwright test --config=playwright.uat.config.ts consistency interface experience connections`.
`e2e-uat/scans.ts` holds the page scans they share. LNK-07 sends one chat message with the tenant's AI switched
off: no AI call is made if the switch works.

| ID | Scenario | Expected outcome |
|---|---|---|
| CON-01 | Germany's beverage units in 2026, read as leaf cells, as the chart's twelve months and as one total. | All three agree. |
| CON-02 | A France-only planner reads grid cells, the chart by market, the Forecast widget's setup, their findings and the dashboard. | Germany appears nowhere. |
| CON-03 | The promotion flag, whose blank means none, read by the chart, the grid, the Forecast widget and the metric list. | Chart months read 0, never blank; grid cells stay empty; the widget and the metric say "blank counts as 0". |
| CON-04 | Library, AI Advisor, Models and both dashboards' text. | No "Forecasting Engine"; algorithms, not methods; revisions, not versions, for a model's revisions. |
| CON-05 | Both dashboards' figures. | No figure of 1,000 or more with decimals; the plan's margin in euros. |
| CON-06 | Algorithms the Forecast widget offers against the Library. | Every one offered is switched on. |
| UI-01 | Every sidebar page for the developer, planner, business admin and tenant admin. | Each opens with no error, no server failure and no endless loading. |
| UI-02 | This work's pages at 1440 × 900, sidebar open and collapsed. | No text cut off; nothing wider than the window. |
| UI-03 | The same pages. | Every control has a name a screen reader reads. |
| UI-04 | Escape on the "Edit the live revision?" question. | It is announced as an alert dialog, closes, and nothing is saved. |
| UI-05 | A browser whose stored model is gone. | The console says which model it opened; nothing when nothing was replaced. |
| UX-01 | A planner forecasts from the dashboard. | Four labelled steps; the result says how it was tested; a named save; under two minutes. |
| UX-02 | A planner plans the capacity. | Optimal, the margin in euros, products by name, a named save. |
| UX-03 | A planner's dashboards, chat and models. | No ids, codes or empty placeholders. |
| UX-04 | Six requests that cannot be done (a capacity typed in words among them), and Ben's capacity below zero. | Each refusal 4xx in plain words, never with database or code internals; the capacity below zero is taken, and its plan says in words that no plan meets it. |
| UX-05 | The chat's "What it read" for a promotion planner's conversations. | Every step in words, none by its tool's code name. |
| LNK-01 | A Germany sign-off waiting for approval; the planner types a cell and saves a forecast and a plan in Germany. | Nothing in Germany changes and each answer says so. |
| LNK-02 | A rule's forecast finishes. | The workflow its "forecast finished" rule names starts. |
| LNK-03 | A rule's plan finishes. | The workflow its "optimisation finished" rule names starts. |
| LNK-04 | A product added under beverages, then removed. | Charts show it at once; its forecast says it has no history rather than failing; the model check is clean after. |
| LNK-05 | A copy of the live revision. | Its Forecast and Optimisation widgets and its rules name its own grids and metrics. |
| LNK-06 | A per-person limit of one; a forecast open, then a plan. | The plan is refused while the forecast is open, counting "1 forecast or optimisation … when it ends". |
| LNK-07 | The tenant's AI switched off; a chat message. | Refused in words before any AI call. |
| LNK-08 | Findings' links for three planners. | Each opens a dashboard its reader can open, at members they can see. |
| LNK-09 | The model's export. | Forecast and Optimisation widgets, forecast and optimise rules and the blank-means-none flag travel; the AI Advisor's switches and action policy (D32) do not. |

Every case puts back what it changes: cells through `protectCells`, rules, workflows, members, revisions, limits and
the AI switch in `finally` blocks, and the kit's own "finished" rules are switched off during LNK-02/03 and back on after.
A workflow that ran cannot be deleted, only archived, and keeps its name, so each run names its workflows with a suffix
of its own. UX-04's capacity below zero is Ben's run: a person's Optimisation widget opens their own latest run with its
limits, so Anna's would otherwise open at −5 in later cases.

The optimisation oracle reads the **live** margin and maximum-units input cells,
orders each month's products by margin and fills their capacities in that order.
It calls neither HiGHS nor CP-SAT. Forecast baseline checks likewise use the
returned historical data, rather than a second call to the forecast method.

## Data restoration and scope limits

Before a save test writes anything, it attaches the original values and blanks
for every destination cell it can change. A `finally` block restores them through
the gateway and verifies the readback. The stale-history test also restores its
source cell. Method settings and temporary saved settings have matching cleanup.
Run history, audit entries, remote call logs and sandbox test timestamps remain
as evidence; they are not erased.

This suite validates the named local model in Chromium with development
personas. It does not certify production OIDC, a fresh self-hosted installation,
worker crash recovery, GPU routing, commercial remote providers, AI Advisor,
all forecasting methods or every possible optimisation problem. Those need
separate execution evidence. A passing run is technical UAT evidence; business
sign-off remains the owner's decision.
