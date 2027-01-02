"""The optimisation job (PLN-01, PLN-02): one read, the decisions, objective and
limits as the definition sets them, solved by HiGHS (linear and integer) or
CP-SAT (whole numbers), with the solver's status told as it is.

A decision is one cell of an input metric in the slice the definition names.
The objective is the sum of each decision times its coefficient; a limit is,
per group of decisions, the sum of each times its coefficient against a bound.
A number or a metric's value stands for each coefficient and bound: a metric
at the decision's own cell, or (a limit's bound) the metric's total over the
group's cells, matched on the dimensions the metric has.

"Optimal" means proven optimal; a plan found when the time limit came is
"feasible", with the gap to the best bound the solver proved. Infeasible,
unbounded and "no plan found in time" are told apart, and a limit that the
bounds alone cannot meet is named.
"""

from __future__ import annotations

import math
import resource
import time
from dataclasses import dataclass, field
from datetime import datetime, timezone
from typing import Any

from . import __version__, library
from .jobs import JobError, Run

OPS = ("<=", ">=", "=")
SENSES = ("maximise", "minimise")
BLANKS = ("refuse", "zero")
MAX_DECISIONS = 20_000
MAX_LIMITS = 50
MAX_TIME_LIMIT = 600
# CP-SAT takes whole numbers only: coefficients and bounds are kept in
# hundredths, and the result says so.
CP_SAT_SCALE = 100

STATUS_TEXT = {
    "optimal": "The best plan there is: the solver proved no plan does better.",
    "feasible": "A plan that meets every limit, the best found when the time limit came; a better one may exist.",
    "infeasible": "No plan meets every limit and bound.",
    "unbounded": "The objective can grow without end: a bound or a limit is missing.",
    "infeasible_or_unbounded": "Either no plan meets every limit, or the objective can grow without end.",
    "no_solution_in_time": "No plan was found before the time limit; the problem may still have one.",
}


def _value(spec: Any, what: str) -> dict[str, Any] | None:
    """A coefficient or bound: {"value": n} or {"metric_id": id}."""
    if spec is None:
        return None
    if not isinstance(spec, dict) or set(spec) - {"value", "metric_id"} or len(spec) != 1:
        raise JobError("invalid_input", f"{what}: give either value or metric_id")
    if "value" in spec:
        v = spec["value"]
        if isinstance(v, bool) or not isinstance(v, (int, float)) or not math.isfinite(v):
            raise JobError("invalid_input", f"{what}: value is a number")
        return {"value": float(v)}
    if not isinstance(spec["metric_id"], str) or not spec["metric_id"]:
        raise JobError("invalid_input", f"{what}: metric_id is a metric's id")
    return {"metric_id": spec["metric_id"]}


@dataclass
class Limit:
    label: str
    group_by: list[str]
    coefficient: dict[str, Any]
    op: str
    bound: dict[str, Any]


@dataclass
class Settings:
    grid_id: str
    time_dimension_id: str
    filters: dict[str, list[str]]
    metric_id: str
    integer: bool
    lower: dict[str, Any] | None
    upper: dict[str, Any] | None
    sense: str
    objective: dict[str, Any]
    limits: list[Limit]
    solver: str
    time_limit: float
    blank: str
    metrics: list[str] = field(default_factory=list)

    @staticmethod
    def parse(inp: dict[str, Any]) -> "Settings":
        known = {"kind", "grid_id", "time_dimension_id", "filters", "decision", "objective", "limits", "solver",
                 "time_limit_seconds", "blank"}
        if unknown := sorted(set(inp) - known):
            raise JobError("invalid_input", f"unknown fields: {', '.join(unknown)}")
        dec = inp.get("decision") or {}
        if unknown := sorted(set(dec) - {"metric_id", "integer", "lower", "upper"}):
            raise JobError("invalid_input", f"decision: unknown fields {', '.join(unknown)}")
        obj = inp.get("objective") or {}
        if unknown := sorted(set(obj) - {"sense", "coefficient"}):
            raise JobError("invalid_input", f"objective: unknown fields {', '.join(unknown)}")
        if not inp.get("grid_id") or not dec.get("metric_id"):
            raise JobError("invalid_input", "grid_id and decision.metric_id are required")
        sense = obj.get("sense", "maximise")
        if sense not in SENSES:
            raise JobError("invalid_input", "objective.sense is maximise or minimise")
        solver = inp.get("solver", "highs")
        if solver not in library.SOLVERS:
            raise JobError("unknown_method", f"not in this engine's library: {solver}")
        t = inp.get("time_limit_seconds", 30)
        if isinstance(t, bool) or not isinstance(t, (int, float)) or not 0 < t <= MAX_TIME_LIMIT:
            raise JobError("invalid_input", f"time_limit_seconds is from 1 to {MAX_TIME_LIMIT}")
        blank = inp.get("blank", "refuse")
        if blank not in BLANKS:
            raise JobError("invalid_input", "blank is refuse or zero")
        limits = []
        raw_limits = inp.get("limits") or []
        if len(raw_limits) > MAX_LIMITS:
            raise JobError("invalid_input", f"at most {MAX_LIMITS} limits")
        for i, lim in enumerate(raw_limits):
            if unknown := sorted(set(lim) - {"label", "group_by", "coefficient", "op", "bound"}):
                raise JobError("invalid_input", f"limit {i + 1}: unknown fields {', '.join(unknown)}")
            if lim.get("op") not in OPS:
                raise JobError("invalid_input", f"limit {i + 1}: op is <=, >= or =")
            bound = _value(lim.get("bound"), f"limit {i + 1}'s bound")
            if bound is None:
                raise JobError("invalid_input", f"limit {i + 1}: a bound is required")
            limits.append(Limit(label=str(lim.get("label") or f"Limit {i + 1}"), group_by=list(lim.get("group_by") or []),
                                coefficient=_value(lim.get("coefficient"), f"limit {i + 1}'s coefficient") or {"value": 1.0},
                                op=lim["op"], bound=bound))
        s = Settings(grid_id=inp["grid_id"], time_dimension_id=inp.get("time_dimension_id") or "",
                     filters={k: list(v) for k, v in (inp.get("filters") or {}).items()},
                     metric_id=dec["metric_id"], integer=bool(dec.get("integer")),
                     lower=_value(dec.get("lower"), "the decisions' lower bound"),
                     upper=_value(dec.get("upper"), "the decisions' upper bound"),
                     sense=sense, objective=_value(obj.get("coefficient"), "the objective's coefficient") or {"value": 1.0},
                     limits=limits, solver=solver, time_limit=float(t), blank=blank)
        if s.lower is None:
            raise JobError("invalid_input", "the decisions need a lower bound (0, for quantities)")
        if library.SOLVERS[solver].get("needs_upper_bound") and s.upper is None:
            raise JobError("invalid_input", f"{library.SOLVERS[solver]['name']} needs an upper bound for the decisions")
        ids = [s.metric_id]
        for v in [s.lower, s.upper, s.objective] + [x for lim in limits for x in (lim.coefficient, lim.bound)]:
            if v and "metric_id" in v and v["metric_id"] not in ids:
                ids.append(v["metric_id"])
        s.metrics = ids
        return s

    def spec(self) -> dict[str, Any]:
        out: dict[str, Any] = {"grid_id": self.grid_id, "metric_ids": self.metrics, "empty_for": [self.metric_id]}
        if self.time_dimension_id:
            out["time_dimension_id"] = self.time_dimension_id
        if self.filters:
            out["filters"] = self.filters
        return out


class Values:
    """A read's values by metric: at a cell, and summed over a group."""

    def __init__(self, read: dict[str, Any]):
        self.periods = [p["code"] for p in read["time"]["periods"]]
        self.time_dim = read["time"]["dimension_id"]
        self.cells: dict[str, dict[tuple, float | None]] = {}
        self.key_dims: dict[str, list[str]] = {}
        self.hidden: dict[str, int] = {}
        for s in read.get("series", []):
            m = s["metric"]
            dims = sorted(s["key"])
            self.key_dims.setdefault(m, dims)
            states = s.get("states") or []
            store = self.cells.setdefault(m, {})
            for i, v in enumerate(s["values"]):
                st = states[i] if i < len(states) else "ok"
                if st == "hidden":
                    self.hidden[m] = self.hidden.get(m, 0) + 1
                store[(tuple(s["key"].get(d) for d in dims), self.periods[i])] = v

    def at(self, metric: str, key: dict[str, str], period: str) -> float | None:
        dims = self.key_dims.get(metric)
        if dims is None:
            return None
        return self.cells[metric].get((tuple(key.get(d) for d in dims), period))

    def total(self, metric: str, group: dict[str, str]) -> float | None:
        """The metric's total over its cells that agree with group on the
        dimensions it has (the time dimension included)."""
        dims = self.key_dims.get(metric)
        if dims is None:
            return None
        total, seen = 0.0, False
        for (codes, period), v in self.cells[metric].items():
            if self.time_dim in group and period != group[self.time_dim]:
                continue
            if any(d in group and c != group[d] for d, c in zip(dims, codes)):
                continue
            if v is not None:
                total += v
                seen = True
        return total if seen else None


@dataclass
class Decision:
    key: dict[str, str]
    period: str
    before: float | None
    lower: float
    upper: float | None
    cost: float


def optimise(run: Run) -> dict[str, Any]:
    started_at = datetime.now(timezone.utc).isoformat()
    t_all = time.monotonic()
    s = Settings.parse(run.input)
    run.progress({"stage": "read"})
    t = time.monotonic()
    read = run.read(s.spec())
    times = {"read": round((time.monotonic() - t) * 1000)}
    vals = Values(read)
    if vals.hidden.get(s.metric_id):
        raise JobError("hidden_cells", f"{vals.hidden[s.metric_id]} of the cells to decide are hidden from the person this runs for")
    metrics = {m["id"]: m for m in read.get("metrics", [])}
    if not metrics.get(s.metric_id, {}).get("is_input"):
        raise JobError("invalid_input", "the decisions' metric is calculated: decide the cells of an input metric")

    blanks: list[str] = []

    def number(v: dict[str, Any] | None, key: dict[str, str], period: str, what: str) -> float | None:
        if v is None:
            return None
        if "value" in v:
            return v["value"]
        x = vals.at(v["metric_id"], key, period)
        if x is None:
            if s.blank == "zero":
                return 0.0
            if len(blanks) < 5:
                blanks.append(f"{what} ({_label(metrics, v['metric_id'])}) at {_where(key, period)}")
            return 0.0
        return x

    decisions: list[Decision] = []
    for ser in read.get("series", []):
        if ser["metric"] != s.metric_id:
            continue
        for i, period in enumerate(vals.periods):
            before = ser["values"][i]
            decisions.append(Decision(key=dict(ser["key"]), period=period, before=before,
                                      lower=number(s.lower, ser["key"], period, "the lower bound") or 0.0,
                                      upper=number(s.upper, ser["key"], period, "the upper bound"),
                                      cost=number(s.objective, ser["key"], period, "the objective's coefficient") or 0.0))
    if not decisions:
        raise JobError("nothing_to_decide", "the slice holds no cell of the decisions' metric that the person may see")
    if len(decisions) > MAX_DECISIONS:
        raise JobError("too_many_decisions", f"{len(decisions)} cells to decide, at most {MAX_DECISIONS}: narrow the slice")

    rows: list[dict[str, Any]] = []
    for lim in s.limits:
        for d in lim.group_by:
            if d != vals.time_dim and d not in decisions[0].key:
                raise JobError("invalid_input", f"{lim.label}: it groups by a dimension the decisions do not have")
        groups: dict[tuple, dict[str, Any]] = {}
        for j, dec in enumerate(decisions):
            g = {d: (dec.period if d == vals.time_dim else dec.key[d]) for d in lim.group_by}
            gk = tuple(g[d] for d in lim.group_by)
            row = groups.setdefault(gk, {"limit": lim, "group": g, "cols": [], "coefs": []})
            row["cols"].append(j)
            row["coefs"].append(number(lim.coefficient, dec.key, dec.period, f"{lim.label}'s coefficient") or 0.0)
        for row in groups.values():
            if "value" in lim.bound:
                row["bound"] = lim.bound["value"]
            else:
                b = vals.total(lim.bound["metric_id"], row["group"])
                if b is None:
                    if s.blank == "zero":
                        b = 0.0
                    elif len(blanks) < 5:
                        blanks.append(f"{lim.label}'s bound ({_label(metrics, lim.bound['metric_id'])}) for {_where(row['group'], '')}")
                row["bound"] = b or 0.0
            rows.append(row)
    if blanks:
        raise JobError("blank_values", "values are blank where the definition reads them: " + "; ".join(blanks) +
                       " (fill them, or count blanks as 0 in the definition)")
    times["build"] = round((time.monotonic() - t) * 1000) - times["read"]
    run.progress({"stage": "solve", "decisions": len(decisions), "limits": len(rows)})

    t = time.monotonic()
    notes: list[str] = []
    if s.solver == "highs":
        status, x, objective, bound, gap = _highs(s, decisions, rows)
    else:
        status, x, objective, bound, gap = _cp_sat(s, decisions, rows, notes)
    times["solve"] = round((time.monotonic() - t) * 1000)

    def total(row: dict[str, Any], values: list[float | None]) -> float | None:
        acc = 0.0
        for j, c in zip(row["cols"], row["coefs"]):
            if values[j] is None:
                return None
            acc += c * values[j]
        return acc

    before = [d.before for d in decisions]
    have_plan = status in ("optimal", "feasible")
    limits_out = []
    for lim in s.limits:
        groups_out = []
        for row in (r for r in rows if r["limit"] is lim):
            lo, hi = _reach(row, decisions)
            after = total(row, x) if have_plan else None
            slack = None
            if after is not None:
                slack = row["bound"] - after if lim.op == "<=" else after - row["bound"] if lim.op == ">=" else abs(after - row["bound"])
            groups_out.append({
                "group": row["group"], "bound": row["bound"], "before": total(row, before), "after": after,
                "slack": slack, "binding": slack is not None and abs(slack) <= 1e-6 * max(1.0, abs(row["bound"])),
                "met_before": _met(total(row, before), lim.op, row["bound"]),
                # What the decisions' bounds alone allow: a limit outside it
                # cannot be met, whatever the others say.
                "reachable": {"lowest": lo, "highest": hi},
                "cannot_be_met": (lim.op in ("<=", "=") and lo > row["bound"] + 1e-9) or (lim.op in (">=", "=") and hi < row["bound"] - 1e-9),
            })
        limits_out.append({"label": lim.label, "group_by": lim.group_by, "op": lim.op, "bound": lim.bound,
                           "coefficient": lim.coefficient, "groups": groups_out})
    objective_before = None
    if all(b is not None for b in before):
        objective_before = sum(d.cost * d.before for d in decisions)  # type: ignore[operator]
    result = {
        "kind": "optimise",
        "status": status,
        "status_text": STATUS_TEXT[status],
        "proven_optimal": status == "optimal",
        "solver": {"id": s.solver, "version": library.SOLVERS[s.solver]["version"](), "time_limit_seconds": s.time_limit,
                   "best_bound": bound, "gap": gap},
        "objective": {"sense": s.sense, "coefficient": s.objective, "value": objective if have_plan else None,
                      "before": objective_before},
        "decisions": {
            "metric_id": s.metric_id, "integer": s.integer, "lower": s.lower, "upper": s.upper,
            "cells": [{"key": d.key, "period": d.period, "before": d.before, "after": x[j] if have_plan else None,
                       "lower": d.lower, "upper": d.upper, "coefficient": d.cost} for j, d in enumerate(decisions)],
        },
        "limits": limits_out,
        "time": {"dimension_id": vals.time_dim, "periods": vals.periods},
        "notes": notes,
    }
    times["total"] = round((time.monotonic() - t_all) * 1000)
    result["provenance"] = {
        "job_id": run.job.get("id"), "attempt": run.job.get("attempt_count"), "started_at": started_at,
        "revision_id": read.get("revision_id"), "read_etag": read.get("etag"),
        "engine_version": __version__, "adapter_version": library.ADAPTER_VERSION,
        "packages": library.catalogue()["engine"]["packages"], "runtime_ms": times,
        "peak_memory_mb": round(resource.getrusage(resource.RUSAGE_SELF).ru_maxrss / 1024),
    }
    return result


def _label(metrics: dict[str, Any], mid: str) -> str:
    m = metrics.get(mid) or {}
    return m.get("label") or m.get("name") or mid


def _where(key: dict[str, str], period: str) -> str:
    parts = [c for _, c in sorted(key.items())]
    if period:
        parts.append(period)
    return " · ".join(parts) or "the whole slice"


def _met(total: float | None, op: str, bound: float) -> bool | None:
    if total is None:
        return None
    tol = 1e-6 * max(1.0, abs(bound))
    return total <= bound + tol if op == "<=" else total >= bound - tol if op == ">=" else abs(total - bound) <= tol


def _reach(row: dict[str, Any], decisions: list[Decision]) -> tuple[float, float]:
    lo = hi = 0.0
    for j, c in zip(row["cols"], row["coefs"]):
        d = decisions[j]
        a = c * d.lower
        b = c * d.upper if d.upper is not None else (math.inf if c > 0 else -math.inf if c < 0 else 0.0)
        lo += min(a, b)
        hi += max(a, b)
    return lo, hi


def _highs(s: Settings, decisions: list[Decision], rows: list[dict[str, Any]]):
    import highspy
    import numpy as np

    h = highspy.Highs()
    h.setOptionValue("output_flag", False)
    h.setOptionValue("time_limit", s.time_limit)
    h.setOptionValue("threads", 1)
    inf = highspy.kHighsInf
    n = len(decisions)
    h.addCols(n, np.array([d.cost for d in decisions], dtype=float), np.array([d.lower for d in decisions], dtype=float),
              np.array([d.upper if d.upper is not None else inf for d in decisions], dtype=float), 0,
              np.array([], dtype=np.int32), np.array([], dtype=np.int32), np.array([], dtype=float))
    if s.integer:
        h.changeColsIntegrality(n, np.arange(n, dtype=np.int32), np.array([highspy.HighsVarType.kInteger] * n))
    for row in rows:
        op, b = row["limit"].op, row["bound"]
        lo, up = (-inf, b) if op == "<=" else (b, inf) if op == ">=" else (b, b)
        h.addRow(lo, up, len(row["cols"]), np.array(row["cols"], dtype=np.int32), np.array(row["coefs"], dtype=float))
    h.changeObjectiveSense(highspy.ObjSense.kMaximize if s.sense == "maximise" else highspy.ObjSense.kMinimize)
    h.run()
    ms = h.getModelStatus()
    info = h.getInfo()
    feasible = info.primal_solution_status == 2  # kSolutionStatusFeasible
    S = highspy.HighsModelStatus
    if ms == S.kOptimal:
        status = "optimal"
    elif ms == S.kInfeasible:
        status = "infeasible"
    elif ms == S.kUnbounded:
        status = "unbounded"
    elif ms == S.kUnboundedOrInfeasible:
        status = "infeasible_or_unbounded"
    elif ms in (S.kTimeLimit, S.kIterationLimit, S.kInterrupt, S.kSolutionLimit):
        status = "feasible" if feasible else "no_solution_in_time"
    else:
        raise JobError("solver_failed", f"HiGHS ended with {h.modelStatusToString(ms)}")
    if status not in ("optimal", "feasible"):
        return status, [None] * n, None, None, None
    x = [float(v) for v in h.getSolution().col_value]
    if s.integer:
        x = [float(round(v)) for v in x]
    objective = float(info.objective_function_value)
    bound = gap = None
    if s.integer:
        bound = float(info.mip_dual_bound) if math.isfinite(info.mip_dual_bound) else None
        gap = float(info.mip_gap) if math.isfinite(info.mip_gap) else None
    elif status == "optimal":
        bound, gap = objective, 0.0
    return status, x, objective, bound, gap


def _cp_sat(s: Settings, decisions: list[Decision], rows: list[dict[str, Any]], notes: list[str]):
    from ortools.sat.python import cp_model

    k = CP_SAT_SCALE
    notes.append("CP-SAT works in whole numbers: the decisions are whole, and coefficients and bounds are counted in hundredths.")
    m = cp_model.CpModel()
    xs = []
    for j, d in enumerate(decisions):
        lo, up = math.ceil(d.lower - 1e-9), math.floor((d.upper or 0) + 1e-9)
        if lo > up:
            return "infeasible", [None] * len(decisions), None, None, None
        xs.append(m.new_int_var(lo, up, f"x{j}"))
    for row in rows:
        expr = sum(int(round(c * k)) * xs[j] for j, c in zip(row["cols"], row["coefs"]))
        op, b = row["limit"].op, row["bound"] * k
        if op == "<=":
            m.add(expr <= math.floor(b + 1e-9))
        elif op == ">=":
            m.add(expr >= math.ceil(b - 1e-9))
        else:
            m.add(expr == int(round(b)))
    obj = sum(int(round(d.cost * k)) * xs[j] for j, d in enumerate(decisions))
    if s.sense == "maximise":
        m.maximize(obj)
    else:
        m.minimize(obj)
    solver = cp_model.CpSolver()
    solver.parameters.max_time_in_seconds = s.time_limit
    solver.parameters.num_workers = 1
    st = solver.solve(m)
    if st == cp_model.OPTIMAL:
        status = "optimal"
    elif st == cp_model.FEASIBLE:
        status = "feasible"
    elif st == cp_model.INFEASIBLE:
        status = "infeasible"
    elif st == cp_model.UNKNOWN:
        status = "no_solution_in_time"
    else:
        raise JobError("solver_failed", f"CP-SAT ended with {solver.status_name(st)}")
    if status not in ("optimal", "feasible"):
        return status, [None] * len(decisions), None, None, None
    x = [float(solver.value(v)) for v in xs]
    objective = solver.objective_value / k
    bound = solver.best_objective_bound / k
    gap = abs(objective - bound) / max(1e-9, abs(objective)) if status == "feasible" else 0.0
    return status, x, objective, bound, gap
