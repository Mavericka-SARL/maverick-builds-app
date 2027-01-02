"""The forecast job against a made-up read in the gateway's own shape
(internal/services/series.go): its numbers are the packages' own, and what it
cannot do it reports rather than fills in."""

from __future__ import annotations

import math
import zlib

import numpy as np
import pandas as pd
import pytest

from mvx_forecasting.forecast import forecast
from mvx_forecasting.jobs import JobError

MARKET, PRODUCT, MONTH = "dim-market", "dim-product", "dim-month"
UNITS, PROMO, PRICE, REVENUE = "m-units", "m-promo", "m-price", "m-revenue"
PERIODS = [{"code": f"{y}-{m:02d}", "label": f"{y}-{m:02d}", "start": f"{y}-{m:02d}-01"} for y in range(2023, 2028) for m in range(1, 13)]
HISTORY = 48  # 2023-01 .. 2026-12
MARKETS = ["DE", "FR"]
PRODUCTS = {"A": ["A1", "A2"], "B": ["B1"]}


def level(market: str, product: str, t: int) -> float:
    rng = np.random.default_rng(zlib.crc32(f"{market}|{product}|{t}".encode()))
    base = {"A1": 120, "A2": 60, "B1": 200}[product] * (1.3 if market == "DE" else 0.9)
    return float(round(base * (1 + 0.01 * t) * (1 + 0.25 * math.sin(2 * math.pi * t / 12)) * rng.lognormal(0, 0.08), 2))


def make_read(*, short: dict | None = None, gaps: dict | None = None, promo_future: bool = True,
              agg: str = "sum", revenue_from_units: bool = True) -> dict:
    """The read of units, promo, price and revenue by market × product × month."""
    series = []
    for mk in MARKETS:
        for leaves in PRODUCTS.values():
            for p in leaves:
                key = {MARKET: mk, PRODUCT: p}
                start = (short or {}).get((mk, p), 0)
                units = [None if t < start or t >= HISTORY else level(mk, p, t) for t in range(len(PERIODS))]
                for t in (gaps or {}).get((mk, p), []):
                    units[t] = None
                series.append({"metric": UNITS, "key": key, "values": units})
                promo = [1.0 if t % 7 == 0 else None for t in range(len(PERIODS))]
                if not promo_future:
                    promo = [v if t < HISTORY else None for t, v in enumerate(promo)]
                series.append({"metric": PROMO, "key": key, "values": promo})
                series.append({"metric": PRICE, "key": key, "values": [2.5] * len(PERIODS)})
                series.append({"metric": REVENUE, "key": key, "values": [None if u is None else u * 2.5 for u in units]})
    for x in series:
        x["states"] = ["ok" if v is not None else "missing" for v in x["values"]]
    return {
        "revision_id": "rev-1", "etag": '"e1"',
        "time": {"dimension_id": MONTH, "name": "month", "periods": PERIODS},
        "dimensions": [
            {"id": MARKET, "name": "market", "members": [{"code": "EUROPE", "label": "Europe", "leaf": False}]
             + [{"code": m, "label": m, "parent": "EUROPE", "leaf": True} for m in MARKETS]},
            {"id": PRODUCT, "name": "product", "members": [{"code": "ALL", "label": "All", "leaf": False}]
             + [{"code": c, "label": c, "parent": "ALL", "leaf": False} for c in PRODUCTS]
             + [{"code": p, "label": p, "parent": c, "leaf": True} for c, ps in PRODUCTS.items() for p in ps]},
        ],
        "metrics": [
            {"id": UNITS, "name": "units", "label": "Units", "is_input": True, "format": "number", "agg_rule": agg},
            {"id": PROMO, "name": "promo", "label": "Promo", "is_input": True, "format": "number", "agg_rule": "max"},
            {"id": PRICE, "name": "price", "label": "Price", "is_input": True, "format": "currency", "agg_rule": "average"},
            {"id": REVENUE, "name": "revenue", "label": "Revenue", "is_input": False, "format": "currency", "agg_rule": "sum",
             "depends_on": [PRICE, UNITS] if revenue_from_units else []},
        ],
        "series": series,
    }


class FakeRun:
    def __init__(self, inp: dict, read: dict):
        self.job = {"id": "job-1", "attempt_count": 1}
        self.input = inp
        self._read = read
        self.reads: list[dict] = []
        self.steps: list[dict] = []

    def read(self, spec: dict) -> dict:
        self.reads.append(spec)
        keep = set(spec["metric_ids"])
        out = dict(self._read)
        out["series"] = [x for x in self._read["series"] if x["metric"] in keep]
        out["metrics"] = [m for m in self._read["metrics"] if m["id"] in keep]
        return out

    def progress(self, p: dict) -> None:
        self.steps.append(p)


def base_input(**extra) -> dict:
    inp = {"target": {"grid_id": "g", "metric_id": UNITS}, "horizon": 6}
    inp.update(extra)
    return inp


def history_frame(read: dict) -> pd.DataFrame:
    """The target's history as a caller of the packages would build it."""
    rows = []
    for x in read["series"]:
        if x["metric"] != UNITS:
            continue
        uid = f"{x['key'][MARKET]}|{x['key'][PRODUCT]}"
        for t, v in enumerate(x["values"][:HISTORY]):
            if v is not None:
                rows.append((uid, t, v))
    return pd.DataFrame(rows, columns=["unique_id", "ds", "y"])


def by_key(result: dict) -> dict[str, dict]:
    return {f"{s['key'][MARKET]}|{s['key'][PRODUCT]}": s for s in result["series"]}


# Requirements: FCT-03
def test_statistical_methods_match_statsforecast_called_directly():
    from statsforecast import StatsForecast
    from statsforecast.models import AutoETS, AutoTheta, SeasonalNaive

    read = make_read()
    run = FakeRun(base_input(methods=["auto_ets", "auto_theta"], levels=[80, 95]), read)
    res = forecast(run)
    assert res["status"] == "ok", res["issues"]
    assert len(run.reads) == 1, "one read per job"
    assert res["time"]["cutoff"] == "2026-12" and [p["code"] for p in res["time"]["periods"]] == [f"2027-{m:02d}" for m in range(1, 7)]
    assert res["settings"]["methods"][0] == "seasonal_naive", "the baseline is always compared"

    df = history_frame(read)
    direct = StatsForecast(models=[SeasonalNaive(12, alias="seasonal_naive"), AutoETS(season_length=12, alias="auto_ets"),
                                   AutoTheta(season_length=12, alias="auto_theta")], freq=1).forecast(h=6, df=df, level=[80, 95])
    got = by_key(res)
    for uid, g in direct.groupby("unique_id"):
        for m in ("seasonal_naive", "auto_ets", "auto_theta"):
            f = got[uid]["forecasts"][m]
            assert np.allclose(f["mean"], g[m].to_numpy(), rtol=0, atol=1e-9), (uid, m)
            assert np.allclose(f["lo"]["80"], g[f"{m}-lo-80"].to_numpy(), rtol=0, atol=1e-9)
            assert np.allclose(f["hi"]["95"], g[f"{m}-hi-95"].to_numpy(), rtol=0, atol=1e-9)

    # The backtest's errors are those of the package's own cross-validation.
    cv = StatsForecast(models=[AutoETS(season_length=12, alias="auto_ets")], freq=1).cross_validation(h=6, df=df, n_windows=3, step_size=1)
    for uid, g in cv.groupby("unique_id"):
        e = g["auto_ets"].to_numpy() - g["y"].to_numpy()
        sc = got[uid]["scores"]["auto_ets"]
        assert math.isclose(sc["mae"], float(np.mean(np.abs(e))), rel_tol=1e-12)
        assert math.isclose(sc["wape"], float(np.abs(e).sum() / np.abs(g["y"]).sum()), rel_tol=1e-12)
        assert math.isclose(sc["bias"], float(np.mean(e)), rel_tol=1e-9, abs_tol=1e-9)
    # Each series' selected method is the one with the lowest WAPE.
    for s in res["series"]:
        best = min(s["scores"], key=lambda m: (s["scores"][m]["wape"], res["settings"]["methods"].index(m)))
        assert s["selected"] == best and s["selected_by"] == "backtest"
    prov = res["provenance"]
    assert prov["data_cutoff"] == "2026-12" and prov["packages"]["statsforecast"] and prov["read_etag"] == '"e1"'


# Requirements: FCT-03
def test_lightgbm_matches_mlforecast_called_directly():
    from mvx_forecasting import library

    read = make_read()
    feats = [{"metric_id": PROMO, "blank": "zero"}]
    res = forecast(FakeRun(base_input(methods=["lightgbm"], features=feats, validation={"windows": 0}), read))
    assert res["data"]["features_used"] == [PROMO]
    # The same frame, built by hand: lags and the season position, promo as a feature.
    rows, future = [], []
    for x in read["series"]:
        if x["metric"] != UNITS:
            continue
        uid = f"{x['key'][MARKET]}|{x['key'][PRODUCT]}"
        promo = next(p for p in read["series"] if p["metric"] == PROMO and p["key"] == x["key"])["values"]
        for t in range(HISTORY + 6):
            row = {"unique_id": uid, "ds": t, "season": t % 12, PROMO: promo[t] or 0.0}
            (rows if t < HISTORY else future).append({**row, **({"y": x["values"][t]} if t < HISTORY else {})})
    fc = library.lightgbm_forecaster(12)
    fc.fit(pd.DataFrame(rows)[["unique_id", "ds", "season", "y", PROMO]], static_features=[])
    direct = fc.predict(6, X_df=pd.DataFrame(future)[["unique_id", "ds", "season", PROMO]])
    got = by_key(res)
    for uid, g in direct.groupby("unique_id"):
        assert np.allclose(got[uid]["forecasts"]["lightgbm"]["mean"], g["lightgbm"].to_numpy(), rtol=0, atol=1e-9), uid


def test_too_little_history_is_reported_never_filled():
    read = make_read(short={("DE", "A1"): HISTORY - 10})
    res = forecast(FakeRun(base_input(), read))
    assert res["status"] == "partial"
    assert "DE|A1" not in by_key(res), "a short series gets no forecast"
    issue = next(i for i in res["issues"] if i["code"] == "insufficient_history")
    assert issue["severity"] == "excluded" and issue["count"] == 1 and issue["series"] == [{MARKET: "DE", PRODUCT: "A1"}]
    assert issue["needed"] == 24

    every = make_read(short={(m, p): HISTORY - 5 for m in MARKETS for ps in PRODUCTS.values() for p in ps})
    with pytest.raises(JobError) as e:
        forecast(FakeRun(base_input(), every))
    assert e.value.code == "insufficient_history"


def test_a_new_series_is_forecast_from_its_first_value():
    res = forecast(FakeRun(base_input(), make_read(short={("FR", "B1"): 12})))
    s = by_key(res)["FR|B1"]
    assert s["start"] == "2024-01" and s["values"] == HISTORY - 12
    assert len(s["history"]) == HISTORY - 12, "the history it learnt from, beside its forecast"


# Requirements: FCT-02
def test_gaps_are_refused_unless_counted_as_zero():
    read = make_read(gaps={("DE", "A2"): [20, 21]})
    res = forecast(FakeRun(base_input(), read))
    assert "DE|A2" not in by_key(res)
    assert any(i["code"] == "gaps" and i["count"] == 1 for i in res["issues"])
    res = forecast(FakeRun(base_input(data={"gaps": "zero"}), read))
    assert by_key(res)["DE|A2"]["filled"] == 2
    assert any(i["code"] == "gaps_filled" and i["severity"] == "filled" for i in res["issues"])


def test_outliers_are_reported_and_capped_only_when_asked():
    read = make_read()
    x = next(s for s in read["series"] if s["metric"] == UNITS and s["key"] == {MARKET: "DE", PRODUCT: "B1"})
    x["values"][30] *= 8
    res = forecast(FakeRun(base_input(), read))
    s = by_key(res)["DE|B1"]
    assert s["outliers"] == ["2025-07"] and s["outliers_capped"] is False
    res = forecast(FakeRun(base_input(data={"outliers": "cap"}), read))
    assert by_key(res)["DE|B1"]["outliers_capped"] is True


# Requirements: FCT-02, FCT-03
def test_a_feature_calculated_from_the_target_is_refused():
    res = forecast(FakeRun(base_input(methods=["lightgbm"], features=[{"metric_id": REVENUE}], validation={"windows": 0}), make_read()))
    assert any(i["code"] == "feature_leakage" for i in res["issues"])
    assert res["data"]["features_used"] == []


def test_a_feature_without_future_values_is_refused():
    feats = [{"metric_id": PROMO}]
    res = forecast(FakeRun(base_input(methods=["lightgbm"], features=feats, validation={"windows": 0}), make_read(promo_future=False)))
    issue = next(i for i in res["issues"] if i["code"] in ("feature_future_missing", "feature_refused"))
    assert issue["severity"] == "refused"
    assert res["data"]["features_used"] == []


# Requirements: FCT-04
def test_reconciled_forecasts_add_up():
    res = forecast(FakeRun(base_input(levels=[80], reconcile={"method": "min_trace_wls_struct"}), make_read()))
    rec = res["reconciliation"]
    assert rec["done"] and rec["coherent"], rec
    leaves = res["series"]
    # One root per dimension: the grand total is the member pair at the roots.
    total = next(a for a in res["aggregates"] if a["key"] == {MARKET: "EUROPE", PRODUCT: "ALL"})
    summed = np.sum([s["reconciled"]["mean"] for s in leaves], axis=0)
    assert np.allclose(total["reconciled"]["mean"], summed, rtol=1e-9)
    de_a = next(a for a in res["aggregates"] if a["key"] == {MARKET: "DE", PRODUCT: "A"})
    parts = [s["reconciled"]["mean"] for s in leaves if s["key"][MARKET] == "DE" and s["key"][PRODUCT] in ("A1", "A2")]
    assert np.allclose(de_a["reconciled"]["mean"], np.sum(parts, axis=0), rtol=1e-9)
    assert "80" in leaves[0]["reconciled"]["lo"]


# Requirements: FCT-04
def test_an_average_is_not_reconciled():
    res = forecast(FakeRun(base_input(reconcile={"method": "bottom_up"}), make_read(agg="average")))
    assert any(i["code"] == "aggregation" for i in res["issues"])
    assert "reconciliation" not in res


def test_a_horizon_beyond_the_time_dimension_is_refused():
    with pytest.raises(JobError) as e:
        forecast(FakeRun(base_input(horizon=13), make_read()))
    assert e.value.code == "horizon_beyond_time"


# Requirements: FCT-01
def test_validate_only_forecasts_nothing():
    res = forecast(FakeRun(base_input(validate_only=True), make_read(short={("DE", "A1"): 40})))
    assert res["status"] == "validated" and "series" not in res
    assert any(i["code"] == "insufficient_history" for i in res["issues"])
