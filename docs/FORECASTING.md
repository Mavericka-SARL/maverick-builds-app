# Forecasting and optimisation: the Library, the widgets and the rules

> **Last verified:** 2027-01-01

A model forecasts its own metrics and optimises its own plans. Everything runs
on what the model's grids hold, read as the person the run is for, under their
access; results are saved into metrics the developer prepared, never into new
ones. The work itself is done by an optional service of the server, beside the
gateway ([self-hosting](SELF_HOSTING.md#forecasting-and-the-ai-advisor-optional));
without it, models work as before and the widgets say that forecasting is not
running.

## The Library

**Developer › Library** lists what the server can run, with four tabs:

- **Algorithms**: the built-in forecasting algorithms (naive, seasonal naive,
  moving average, AutoETS, AutoTheta, AutoARIMA, Croston and LightGBM), the
  reconciliations that make totals add up, the pretrained model (Chronos-Bolt,
  where the server runs its pretrained engine) and the two optimisation
  solvers, HiGHS and CP-SAT. Each shows its kind, what it can do, its licence
  and its package. A developer turns each on or off for a model, and the
  change is logged with the revision.
- **Remote algorithms**: an outside forecasting service a developer registers,
  with its address and credential, and tests. It is off in every model until a
  developer of that model turns it on, and it is marked as sending data off the
  server. Private network addresses are refused.
- **Custom algorithms**: a developer's own Python, on a self-hosted server whose
  operator turned custom code on. Each one is tested in a sandbox with no
  network before any model may use it. The public Playground never runs it.
- **Recent runs**: every forecast and optimisation, with who ran it, when it
  started and finished, the revision, the algorithms and the packages it used,
  and where it ran.

## The Forecast widget

A developer adds **Forecast** to a dashboard (**Developer › Dashboards**,
**Design**, **Insert widget**) and sets, from the model's grids and metrics:
which metric to forecast and along which time dimension, what to learn from
(other metrics, up to a period), how many periods ahead, how many backtest
windows score the algorithms on past data, the prediction intervals, whether
totals must add up, and the existing input metrics the forecasts and their
accuracy figures (MAPE, WAPE, MAE, RMSE, bias) are saved into. Long lists of
grids, metrics and members have a search. A developer creates the metrics a
forecast is saved into beforehand: business users cannot create metrics.

People choose the members and the period shown, press **Run forecast**, and
compare the algorithms by their accuracy on past data. Where the developer
allows it, they drag a forecast point on the chart: a changed total is spread
to the series under it in proportion to their forecasts, and **Undo the
changes** takes the dragged values back. **Save** writes the values, with those
changed by hand, into the chosen metric and scenario, as the person. Saving
checks whether the data the run read has changed since it ran, and says so.

## The Optimisation widget

A developer adds **Optimisation** and sets, on screens: the aim (the figure to
make largest or smallest), what may change and in whole numbers or not, each
value's bounds, and the limits (a capacity, a budget) for each member of a
dimension, with the solver and its time limit. Where the developer allows it,
people change a limit's number for one run. They press **Run optimisation**,
see the plan by member
and period, what changes from the plan, and which limits it reaches, and save
the plan into the chosen metric, as with a forecast.

## Rules and workflows

In **Developer › Triggers**, a rule's **What it does** can be **Run a
forecast** or **Run an optimisation**, on a schedule (a time, or **On a working
day of each month**, the fifth for example, Monday to Friday), on a change of
data, or by hand; a workflow can have a forecast or an optimisation step. Runs
that schedules, rules and workflows start count toward the tenant's job limit
only, not a person's.

## Runs and limits

A run reads its data when it starts. If the data changes while it runs, it is
not started again: its record says when it started and finished and which
revision it read, and a save made later warns if the data moved. One person may
have 5 runs waiting or running at once and a tenant 50, by default; a tenant
admin changes their own tenant's limits in **Tenant admin › Job limits**, within
the server's. One more than the limit is refused with a message, not queued.

## The pretrained model on a GPU

The pretrained engine has a GPU image for Linux servers with an NVIDIA GPU,
which a server builds for itself: releases do not publish it, as its NVIDIA
libraries come under NVIDIA's own licences. It is **not yet run on a GPU**: it
is built and checked on a machine without one, and its check tells a server's
operator whether it works on theirs
([self-hosting](SELF_HOSTING.md#on-an-nvidia-gpu)). The CPU image is the
default.

## With the AI Advisor

The [AI Advisor](AI_ADVISOR.md) runs the same forecasts and optimisations from
its chat and its investigations, as the person it works for and under the same
limits, and saves their values only by proposals the person approves or the
developer's policy allows.
