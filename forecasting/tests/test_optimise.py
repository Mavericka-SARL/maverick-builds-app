"""The optimisation job against a made-up read in the gateway's own shape
(internal/services/series.go): the solvers' own answers, the statuses told
apart (optimal, feasible at the time limit, infeasible, unbounded, nothing in
time), and what it cannot read refused rather than filled in."""

from __future__ import annotations

import random

import pytest
from scipy.optimize import linprog

from mvx_forecasting.jobs import JobError
from mvx_forecasting.optimise import optimise

PRODUCTS = ["A", "B", "C"]
MONTHS = ["M1", "M2"]
MARGIN = {"A": [4.0, 5.0], "B": [3.0, 3.5], "C": [6.0, 2.0]}
CAP = {"A": [10.0, 10.0], "B": [20.0, 20.0], "C": [5.0, 8.0]}
COST = {"A": [2.0, 2.0], "B": [1.0, 1.0], "C": [3.0, 3.0]}
BUDGET = [40.0, 30.0]


def make_read(*, margin_blank: tuple[str, int] | None = None, hidden: bool = False) -> dict:
    series = []
    for p in PRODUCTS:
        series.append({"metric": "units", "key": {"prod": p}, "values": [None, None],
                       "states": ["hidden", "missing"] if hidden and p == "A" else ["missing", "missing"]})
        margin = list(MARGIN[p])
        if margin_blank and margin_blank[0] == p:
            margin[margin_blank[1]] = None
        series.append({"metric": "margin", "key": {"prod": p}, "values": margin})
        series.append({"metric": "cap", "key": {"prod": p}, "values": CAP[p]})
        series.append({"metric": "cost", "key": {"prod": p}, "values": COST[p]})
    series.append({"metric": "budget", "key": {}, "values": BUDGET})
    return {
        "revision_id": "r1", "etag": '"t1"',
        "time": {"dimension_id": "t", "periods": [{"code": m} for m in MONTHS]},
        "dimensions": [{"id": "prod", "members": [{"code": p, "leaf": True} for p in PRODUCTS]}],
        "metrics": [{"id": "units", "is_input": True, "label": "Units"}, {"id": "margin", "label": "Margin"},
                    {"id": "cap", "label": "Capacity"}, {"id": "cost", "label": "Cost"},
                    {"id": "budget", "label": "Budget"}, {"id": "revenue", "label": "Revenue", "is_input": False}],
        "series": series,
    }


class FakeRun:
    def __init__(self, inp: dict, read: dict):
        self.job = {"id": "job-1", "attempt_count": 1}
        self.input = inp
        self._read = read
        self.reads: list[dict] = []

    def read(self, spec: dict) -> dict:
        self.reads.append(spec)
        keep = set(spec["metric_ids"])
        out = dict(self._read)
        out["series"] = [x for x in self._read["series"] if x["metric"] in keep]
        out["metrics"] = [m for m in self._read["metrics"] if m["id"] in keep]
        return out

    def progress(self, p: dict) -> None:
        pass


def plan(**extra) -> dict:
    inp = {
        "kind": "optimise", "grid_id": "g",
        "decision": {"metric_id": "units", "lower": {"value": 0}, "upper": {"metric_id": "cap"}},
        "objective": {"sense": "maximise", "coefficient": {"metric_id": "margin"}},
        "limits": [{"label": "Monthly budget", "group_by": ["t"], "coefficient": {"metric_id": "cost"}, "op": "<=",
                    "bound": {"metric_id": "budget"}}],
        "solver": "highs", "time_limit_seconds": 10,
    }
    inp.update(extra)
    return inp


def scipy_objective(integer: bool = False) -> float:
    """The same problem, solved by SciPy's own HiGHS interface: the reference."""
    c, bounds = [], []
    for p in PRODUCTS:
        for i in range(2):
            c.append(-MARGIN[p][i])
            bounds.append((0, CAP[p][i]))
    a = [[COST[p][i] if i == m else 0.0 for p in PRODUCTS for i in range(2)] for m in range(2)]
    res = linprog(c, A_ub=a, b_ub=BUDGET, bounds=bounds, method="highs", integrality=[1] * 6 if integer else None)
    assert res.status == 0
    return -res.fun


# Requirements: PLN-02
def test_highs_linear_is_optimal_and_matches_the_reference():
    run = FakeRun(plan(), make_read())
    res = optimise(run)
    assert res["status"] == "optimal" and res["proven_optimal"] is True
    assert res["objective"]["value"] == pytest.approx(scipy_objective(), rel=1e-9)
    assert run.reads == [{"grid_id": "g", "metric_ids": ["units", "cap", "margin", "cost", "budget"], "empty_for": ["units"]}]
    cells = {(c["key"]["prod"], c["period"]): c for c in res["decisions"]["cells"]}
    assert len(cells) == 6 and all(c["before"] is None for c in cells.values())
    for c in cells.values():
        assert c["lower"] - 1e-9 <= c["after"] <= c["upper"] + 1e-9
    groups = res["limits"][0]["groups"]
    assert {g["group"]["t"] for g in groups} == {"M1", "M2"}
    for g in groups:
        assert g["after"] <= g["bound"] + 1e-6 and g["slack"] >= -1e-6
    assert res["objective"]["before"] is None  # the decisions are blank before


# Requirements: PLN-02
def test_whole_numbers_with_highs_and_cp_sat_agree():
    want = scipy_objective(integer=True)
    for solver in ("highs", "cp_sat"):
        res = optimise(FakeRun(plan(solver=solver, decision={"metric_id": "units", "integer": True, "lower": {"value": 0},
                                                             "upper": {"metric_id": "cap"}}), make_read()))
        assert res["status"] == "optimal", solver
        assert res["objective"]["value"] == pytest.approx(want, rel=1e-9), solver
        assert all(float(c["after"]).is_integer() for c in res["decisions"]["cells"]), solver
    assert res["notes"] and "hundredths" in res["notes"][0]


# Requirements: PLN-01, PLN-02
def test_infeasible_names_the_limit_that_cannot_be_met():
    lim = {"label": "At least 100 units a month", "group_by": ["t"], "op": ">=", "bound": {"value": 100}}
    res = optimise(FakeRun(plan(limits=plan()["limits"] + [lim]), make_read()))
    assert res["status"] == "infeasible" and res["proven_optimal"] is False
    assert res["objective"]["value"] is None and all(c["after"] is None for c in res["decisions"]["cells"])
    impossible = [g for g in res["limits"][1]["groups"] if g["cannot_be_met"]]
    # Capacity allows 35 in M1 and 38 in M2: 100 cannot be met in either.
    assert len(impossible) == 2 and impossible[0]["reachable"]["highest"] == 35


def test_unbounded_is_told():
    res = optimise(FakeRun(plan(limits=[], decision={"metric_id": "units", "lower": {"value": 0}}), make_read()))
    assert res["status"] in ("unbounded", "infeasible_or_unbounded")
    assert "without end" in res["status_text"]


def big_knapsack(n: int, m: int, seed: int = 7) -> tuple[dict, dict]:
    """A multi-dimensional knapsack, hard to prove optimal quickly."""
    rnd = random.Random(seed)
    products = [f"P{i}" for i in range(n)]
    series = [{"metric": "units", "key": {"prod": p}, "values": [None]} for p in products]
    series += [{"metric": "margin", "key": {"prod": p}, "values": [float(rnd.randint(10, 99))]} for p in products]
    limits = []
    for k in range(m):
        series += [{"metric": f"w{k}", "key": {"prod": p}, "values": [float(rnd.randint(5, 60))]} for p in products]
        limits.append({"label": f"Resource {k}", "group_by": [], "coefficient": {"metric_id": f"w{k}"}, "op": "<=",
                       "bound": {"value": float(n * 15)}})
    read = {"revision_id": "r1", "time": {"dimension_id": "t", "periods": [{"code": "M1"}]},
            "metrics": [{"id": "units", "is_input": True}, {"id": "margin"}] + [{"id": f"w{k}"} for k in range(m)],
            "series": series}
    inp = plan(decision={"metric_id": "units", "integer": True, "lower": {"value": 0}, "upper": {"value": 1}},
               limits=limits, time_limit_seconds=0.5)
    return inp, read


def test_a_time_limited_plan_is_feasible_not_optimal():
    inp, read = big_knapsack(400, 25)
    res = optimise(FakeRun(inp, read))
    assert res["status"] == "feasible", res["status"]
    assert res["proven_optimal"] is False and res["solver"]["gap"] > 0
    assert res["objective"]["value"] <= res["solver"]["best_bound"] + 1e-6


def test_nothing_found_in_time_is_not_infeasible():
    # Equal sums of large odd weights (a market split): hard to find any plan.
    rnd = random.Random(3)
    n = 60
    products = [f"P{i}" for i in range(n)]
    series = [{"metric": "units", "key": {"prod": p}, "values": [None]} for p in products]
    limits = []
    for k in range(6):
        w = [rnd.randint(0, 99) for _ in products]
        series += [{"metric": f"w{k}", "key": {"prod": p}, "values": [float(w[i])]} for i, p in enumerate(products)]
        limits.append({"label": f"Split {k}", "group_by": [], "coefficient": {"metric_id": f"w{k}"}, "op": "=",
                       "bound": {"value": float(sum(w) // 2)}})
    read = {"revision_id": "r1", "time": {"dimension_id": "t", "periods": [{"code": "M1"}]},
            "metrics": [{"id": "units", "is_input": True}] + [{"id": f"w{k}"} for k in range(6)], "series": series}
    inp = plan(decision={"metric_id": "units", "integer": True, "lower": {"value": 0}, "upper": {"value": 1}},
               objective={"sense": "minimise", "coefficient": {"value": 0}}, limits=limits, time_limit_seconds=0.3)
    res = optimise(FakeRun(inp, read))
    assert res["status"] in ("no_solution_in_time", "infeasible"), res["status"]
    if res["status"] == "no_solution_in_time":
        assert "may still have one" in res["status_text"]


def test_blank_values_are_refused_unless_counted_as_zero():
    with pytest.raises(JobError) as e:
        optimise(FakeRun(plan(), make_read(margin_blank=("B", 1))))
    assert e.value.code == "blank_values" and "Margin" in e.value.message and "B · M2" in e.value.message
    res = optimise(FakeRun(plan(blank="zero"), make_read(margin_blank=("B", 1))))
    assert res["status"] == "optimal"


def test_hidden_or_calculated_decisions_are_refused():
    with pytest.raises(JobError) as e:
        optimise(FakeRun(plan(), make_read(hidden=True)))
    assert e.value.code == "hidden_cells"
    with pytest.raises(JobError) as e:
        optimise(FakeRun(plan(decision={"metric_id": "revenue", "lower": {"value": 0}}), make_read()))
    assert e.value.code in ("invalid_input", "nothing_to_decide")


def test_cp_sat_needs_bounds_and_unknown_fields_are_refused():
    with pytest.raises(JobError):
        optimise(FakeRun(plan(solver="cp_sat", decision={"metric_id": "units", "lower": {"value": 0}}), make_read()))
    with pytest.raises(JobError):
        optimise(FakeRun(plan(gap=0.1), make_read()))
    with pytest.raises(JobError):
        optimise(FakeRun(plan(solver="gurobi"), make_read()))


# Requirements: LIB-02, QAL-01
def test_catalogue_says_what_solvers_need_and_which_figures_it_scores():
    """The gateway and the console take a solver's needs and the accuracy figures from the catalogue (owner,
    2026-12-29: no hardcode), so the catalogue must say them, and every figure must be one the backtest scores."""
    from mvx_forecasting import library
    from mvx_forecasting.forecast import _scores
    import pandas as pd

    cat = library.catalogue()
    solvers = {s["id"]: s for s in cat["optimisation"]}
    assert solvers["cp_sat"]["needs_upper_bound"] and not solvers["highs"]["needs_upper_bound"]
    assert all(s["name"] for s in solvers.values())
    cv = pd.DataFrame({"unique_id": ["a", "a", "b", "b"], "y": [10.0, 20.0, 5.0, 0.0], "m": [11.0, 18.0, 6.0, 1.0]})
    scored = set(next(iter(_scores(cv, "m").values())))
    ids = {a["id"] for a in cat["accuracy"]}
    assert ids and ids <= scored, (ids, scored)


# Requirements: DEP-04
def test_worker_says_its_device_for_routing(monkeypatch):
    """DEP-04: a worker names its device in its catalogue; MVX_DEVICE says it
    outright (a CPU worker labelled gpu, as the routing test runs it), auto
    looks for a CUDA GPU (none without torch)."""
    from mvx_forecasting import library

    for want in ("gpu", "cpu"):
        monkeypatch.setenv("MVX_DEVICE", want)
        library.device.cache_clear()
        assert library.device() == want
        assert library.catalogue()["device"] == want
    monkeypatch.setenv("MVX_DEVICE", "auto")
    library.device.cache_clear()
    assert library.device() == ("gpu" if library.cuda_available() else "cpu")
    library.device.cache_clear()
