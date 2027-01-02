"""The data checks of a forecast (FCT-02): what the read holds, whether it can
be learnt from, and what was done about what was found.

Nothing is filled in unless the request says so (data.gaps "zero", a
feature's blank "zero"), and then the result says what was filled. A series
that cannot be used is left out and named in the issues, never guessed.
"""

from __future__ import annotations

import math
from dataclasses import dataclass, field
from datetime import date
from typing import Any

import numpy as np

from .jobs import JobError

# A value's state in the read: anything but "ok" is not a number.
OK = "ok"

# How many series keys an issue lists; its count is always whole.
LISTED = 50


@dataclass
class Settings:
    """A forecast's input with its defaults filled in (ForecastInput in
    internal/services/forecast.go)."""

    grid_id: str
    metric_id: str
    time_dimension_id: str
    filters: dict[str, list[str]]
    history_from: str
    history_to: str
    horizon: int
    season_length: int  # 0: from the time grain
    methods: list[str]
    selection: str
    selection_metric: str
    windows: int
    step: int
    levels: list[int]
    features: list[dict[str, str]]
    gaps: str
    outliers: str
    min_history: int  # 0: two seasons
    reconcile_method: str
    reconcile_dims: list[str]
    validate_only: bool

    @classmethod
    def parse(cls, raw: dict[str, Any]) -> "Settings":
        if not isinstance(raw, dict):
            raise JobError("invalid_input", "a forecast's input is an object")
        known = {"target", "history", "horizon", "season_length", "methods", "selection", "selection_metric",
                 "validation", "levels", "features", "data", "reconcile", "validate_only", "remote_methods", "custom_methods"}
        unknown = sorted(set(raw) - known)
        if unknown:
            raise JobError("invalid_input", f"unknown input fields: {', '.join(unknown)}")
        t = raw.get("target") or {}
        if not t.get("grid_id") or not t.get("metric_id"):
            raise JobError("invalid_input", "target names grid_id and metric_id")
        h = raw.get("history") or {}
        v = raw.get("validation") or {}
        d = raw.get("data") or {}
        r = raw.get("reconcile") or {}
        horizon = int(raw.get("horizon") or 0)
        if horizon < 1:
            raise JobError("invalid_input", "horizon is at least 1 period")
        windows = v.get("windows")
        s = cls(
            grid_id=t["grid_id"],
            metric_id=t["metric_id"],
            time_dimension_id=t.get("time_dimension_id") or "",
            filters=t.get("filters") or {},
            history_from=h.get("from") or "",
            history_to=h.get("to") or "",
            horizon=horizon,
            season_length=int(raw.get("season_length") or 0),
            methods=list(raw.get("methods") or []),
            selection=raw.get("selection") or "per_series",
            selection_metric=raw.get("selection_metric") or "wape",
            windows=3 if windows is None else int(windows),
            step=int(v.get("step") or 1),
            levels=sorted(int(x) for x in (raw.get("levels") or [])),
            features=[{"metric_id": f["metric_id"], "blank": f.get("blank") or "refuse"} for f in (raw.get("features") or [])],
            gaps=d.get("gaps") or "refuse",
            outliers=d.get("outliers") or "report",
            min_history=int(d.get("min_history") or 0),
            reconcile_method=r.get("method") or "",
            reconcile_dims=list(r.get("dimension_ids") or []),
            validate_only=bool(raw.get("validate_only")),
        )
        if s.selection not in ("per_series", "best_overall", "fixed"):
            raise JobError("invalid_input", "selection is per_series, best_overall or fixed")
        if s.selection == "fixed" and len(s.methods) != 1:
            raise JobError("invalid_input", 'selection "fixed" names exactly one method')
        if s.selection_metric not in ("wape", "mae", "rmse"):
            raise JobError("invalid_input", "selection_metric is wape, mae or rmse")
        return s

    def spec(self) -> dict[str, Any]:
        """The one read the forecast makes: the target and its features."""
        spec: dict[str, Any] = {"grid_id": self.grid_id, "metric_ids": [self.metric_id] + [f["metric_id"] for f in self.features]}
        if self.time_dimension_id:
            spec["time_dimension_id"] = self.time_dimension_id
        if self.filters:
            spec["filters"] = self.filters
        return spec


class Issues:
    """What the checks and the methods found, grouped by code."""

    def __init__(self) -> None:
        self._by: dict[tuple[str, str], dict[str, Any]] = {}

    def add(self, code: str, severity: str, message: str, key: dict[str, str] | None = None, **extra: Any) -> None:
        """severity: excluded (a series left out), refused (a feature, a method
        or a step not done), filled (a value the request said to fill), warning,
        info."""
        k = (code, message)
        item = self._by.get(k)
        if item is None:
            item = {"code": code, "severity": severity, "message": message, "count": 0, **extra}
            self._by[k] = item
        if key is not None:
            item["count"] += 1
            if len(item.setdefault("series", [])) < LISTED:
                item["series"].append(key)

    def codes(self) -> set[str]:
        return {c for c, _ in self._by}

    def list(self) -> list[dict[str, Any]]:
        order = {"refused": 0, "excluded": 1, "filled": 2, "warning": 3, "info": 4}
        return sorted(self._by.values(), key=lambda i: (order.get(i["severity"], 9), i["code"], i["message"]))


@dataclass
class Series:
    """One usable series of the target."""

    uid: str
    key: dict[str, str]
    # Index into the read's periods of the first value learnt from.
    start: int
    y: np.ndarray
    filled: int = 0
    capped: list[int] = field(default_factory=list)
    outliers: list[int] = field(default_factory=list)


@dataclass
class Prepared:
    periods: list[dict[str, Any]]  # the read's, in order
    first: int  # index of the first period learnt from
    cutoff: int  # index of the last
    future: list[dict[str, Any]]  # the horizon's periods
    grain: str
    season_length: int
    min_history: int
    metric: dict[str, Any]
    dimensions: list[dict[str, Any]]
    series: list[Series]
    # feature metric id → uid → values over [first, cutoff + horizon]
    features: dict[str, dict[str, np.ndarray]]
    issues: Issues
    assumptions: list[str]
    can_reconcile: bool


def _grain(periods: list[dict[str, Any]]) -> tuple[str, int]:
    """The time grain from the periods' start dates, and its season."""
    starts = []
    for p in periods:
        s = p.get("start")
        if s:
            try:
                starts.append(date.fromisoformat(s[:10]))
            except ValueError:
                pass
    if len(starts) < 2:
        return "unknown", 1
    gaps = sorted((b - a).days for a, b in zip(starts, starts[1:], strict=False))
    days = gaps[len(gaps) // 2]
    if days <= 1:
        return "day", 7
    if 6 <= days <= 8:
        return "week", 52
    if 28 <= days <= 31:
        return "month", 12
    if 89 <= days <= 92:
        return "quarter", 4
    if 364 <= days <= 366:
        return "year", 1
    return "unknown", 1


# A value is an outlier when its modified z-score from the series' own trend
# and season is above this. Measured 2026-12-22 on 200 simulated monthly
# series (seasonal, trending, 12% noise): 0.18 values per series flagged that
# were not outliers, and every value multiplied by 4 found.
OUTLIER_Z = 5.0


def _robust_outliers(y: np.ndarray, season_length: int) -> tuple[list[int], np.ndarray]:
    """Values far from what the series would explain: the modified z-score
    (Iglewicz and Hoaglin) of each value's distance from its trend (a rolling
    median over one season) and its season (the median of each position),
    on a log scale when every value is positive. A short or unseasonal
    series is measured from a rolling median of 5. Returns the indices, and
    the series with each outlier capped at the limit."""
    n = len(y)
    if n < 8:
        return [], y
    logged = bool(np.all(y > 0))
    v = np.log(y) if logged else y.astype(float)
    if season_length >= 2 and n >= 2 * season_length:
        # A window of one season and one period, kept whole at both ends.
        width = season_length // 2 * 2 + 1
        lo = [min(max(0, i - width // 2), n - width) for i in range(n)]
        trend = np.array([np.median(v[a: a + width]) for a in lo])
        seas = np.array([np.median((v - trend)[p::season_length]) for p in range(season_length)])
        base = trend + (seas - np.median(seas))[np.arange(n) % season_length]
    else:
        base = np.array([np.median(v[max(0, i - 2): min(n, i + 3)]) for i in range(n)])
    r = v - base
    centre = np.median(r)
    mad = np.median(np.abs(r - centre))
    if mad == 0:
        return [], y
    z = 0.6745 * (r - centre) / mad
    idx = [int(i) for i in np.flatnonzero(np.abs(z) > OUTLIER_Z)]
    limit = OUTLIER_Z * mad / 0.6745
    capped = np.clip(r, centre - limit, centre + limit) + base
    return idx, (np.exp(capped) if logged else capped)


def prepare(read: dict[str, Any], s: Settings) -> Prepared:
    issues = Issues()
    assumptions: list[str] = []
    periods = read.get("time", {}).get("periods") or []
    if not periods:
        raise JobError("no_periods", "the time dimension has no periods to learn from")
    index = {p["code"]: i for i, p in enumerate(periods)}
    metrics = {m["id"]: m for m in read.get("metrics", [])}
    metric = metrics.get(s.metric_id)
    if metric is None:
        raise JobError("invalid_input", "the target metric is not in the read: it may be hidden from the person the job runs as")

    target = [x for x in read.get("series", []) if x["metric"] == s.metric_id]

    # The history: from..to, to being the cutoff (the last period holding a
    # value of the target, unless named).
    for name, code in (("history.from", s.history_from), ("history.to", s.history_to)):
        if code and code not in index:
            raise JobError("invalid_input", f"{name} {code!r} is not a period of the time dimension")
    first = index[s.history_from] if s.history_from else 0
    if s.history_to:
        cutoff = index[s.history_to]
    else:
        cutoff = -1
        for x in target:
            for i, v in enumerate(x["values"]):
                if v is not None and i > cutoff:
                    cutoff = i
        if cutoff < 0:
            raise JobError("no_history", "the target holds no value in any period you can see: there is nothing to learn from")
        assumptions.append(f"The data cutoff is {periods[cutoff]['code']}, the last period holding a value of the target.")
    if cutoff < first:
        raise JobError("invalid_input", "history.to is before history.from")
    future = periods[cutoff + 1: cutoff + 1 + s.horizon]
    if len(future) < s.horizon:
        raise JobError(
            "horizon_beyond_time",
            f"the time dimension has {len(future)} period(s) after {periods[cutoff]['code']}, and the horizon is {s.horizon}: "
            "add periods to the time dimension or forecast fewer",
        )

    grain, grain_season = _grain(periods[first: cutoff + 1 + s.horizon])
    season = s.season_length or grain_season
    if not s.season_length:
        if grain == "unknown":
            assumptions.append("The periods have no regular start dates, so no seasonality is assumed (season length 1).")
        else:
            assumptions.append(f"The periods are {grain}s, so a season is {season} periods.")
    assumptions.append(f"A value is reported as an outlier when its robust z-score from its combination's trend and season is above {OUTLIER_Z:g}.")
    min_history = s.min_history or max(2 * season, 4)
    if not s.min_history:
        assumptions.append(f"A combination needs at least {min_history} periods of history (two seasons) to be forecast.")

    # Units and aggregation.
    agg = (metric.get("agg_rule") or "sum").lower()
    fmt = metric.get("format") or "number"
    can_reconcile = True
    if s.reconcile_method:
        if agg not in ("sum", ""):
            can_reconcile = False
            issues.add("aggregation", "refused",
                       f"{metric.get('label') or metric.get('name')} totals its members by {agg}, not by sum, so its forecasts are not reconciled")
        elif fmt in ("percent", "percentage"):
            can_reconcile = False
            issues.add("aggregation", "refused", "a percentage does not add up across members, so its forecasts are not reconciled")

    # The target's series.
    out: list[Series] = []
    for n, x in enumerate(target):
        key = x["key"]
        vals = x["values"][first: cutoff + 1]
        states = (x.get("states") or [OK] * len(x["values"]))[first: cutoff + 1]
        present = [i for i, v in enumerate(vals) if v is not None]
        if not present:
            issues.add("no_history", "excluded", "no value in the history", key)
            continue
        start = present[0]
        body_states = states[start:]
        if "hidden" in body_states:
            issues.add("hidden_values", "excluded", "some of its history is hidden from the person the job runs as", key)
            continue
        if "not_calculated" in body_states:
            issues.add("not_calculated", "excluded", "some of its history is not calculated yet", key)
            continue
        body = vals[start:]
        blanks = [i for i, v in enumerate(body) if v is None]
        y = np.array([np.nan if v is None else float(v) for v in body], dtype=float)
        filled = 0
        if blanks:
            if s.gaps == "zero":
                y[blanks] = 0.0
                filled = len(blanks)
            else:
                trailing = all(i > max(present) - start for i in blanks)
                msg = ("no value after its last one, before the cutoff" if trailing
                       else "blank periods inside its history")
                issues.add("gaps", "excluded", msg, key)
                continue
        if len(y) < min_history:
            issues.add("insufficient_history", "excluded", f"fewer than {min_history} periods of history", key, needed=min_history)
            continue
        ser = Series(uid=f"s{n}", key=key, start=first + start, y=y, filled=filled)
        if filled:
            issues.add("gaps_filled", "filled", "blank periods counted as 0, as the request said", key)
        idx, capped = _robust_outliers(y, season)
        if idx:
            ser.outliers = [first + start + i for i in idx]
            if s.outliers == "cap":
                ser.y = capped
                ser.capped = ser.outliers
                issues.add("outliers_capped", "filled", "outliers capped at the robust limit, as the request said", key)
            else:
                issues.add("outliers", "warning", "values far from their neighbours; learnt from as they are", key)
        out.append(ser)

    # Features (covariates): their dimensions, leakage, and their values in
    # every period forecast.
    feats: dict[str, dict[str, np.ndarray]] = {}
    span = (first, cutoff + 1 + s.horizon)
    for f in s.features:
        fid, blank = f["metric_id"], f["blank"]
        fm = metrics.get(fid)
        label = (fm or {}).get("label") or (fm or {}).get("name") or fid
        if fm is None:
            issues.add("feature_refused", "refused", f"feature {fid} is not in the read: it may be hidden from the person the job runs as")
            continue
        if s.metric_id in (fm.get("depends_on") or []):
            issues.add("feature_leakage", "refused",
                       f"{label} is calculated from the target, so it would give the answer away: not used")
            continue
        fseries = [x for x in read.get("series", []) if x["metric"] == fid]
        fdims = set(fseries[0]["key"]) if fseries else set()
        tdims = set(target[0]["key"]) if target else set()
        if not fdims <= tdims:
            issues.add("feature_refused", "refused",
                       f"{label} is broken down by a dimension the target is not, so it cannot be matched to the target's combinations")
            continue
        by_key = {tuple(sorted(x["key"].items())): x for x in fseries}
        values: dict[str, np.ndarray] = {}
        missing_future = 0
        missing_past = 0
        for ser in out:
            fk = tuple(sorted((d, c) for d, c in ser.key.items() if d in fdims))
            x = by_key.get(fk)
            raw = (x["values"] if x else [None] * len(periods))[ser.start: span[1]]
            arr = np.array([np.nan if v is None else float(v) for v in raw], dtype=float)
            hist_len = cutoff + 1 - ser.start
            missing_past += int(np.isnan(arr[:hist_len]).sum())
            missing_future += int(np.isnan(arr[hist_len:]).sum())
            values[ser.uid] = arr
        if blank == "zero":
            for k in values:
                values[k] = np.nan_to_num(values[k], nan=0.0)
            if missing_past or missing_future:
                issues.add("feature_blanks_filled", "filled", f"{label}: {missing_past + missing_future:,} blank value(s) counted as 0, as the request said")
        elif missing_future:
            issues.add("feature_future_missing", "refused",
                       f"{label} is blank in {missing_future:,} of the {len(out) * s.horizon:,} values it needs for the periods forecast, so it is not used: "
                       "enter its planned values, or say its blanks count as 0")
            continue
        elif missing_past:
            issues.add("feature_refused", "refused",
                       f"{label} has {missing_past:,} blank value(s) in the history, so it is not used; say its blanks count as 0 if they mean 0")
            continue
        # A feature that moves exactly with the target in the same period may
        # be derived from it by a route the formulas do not show.
        ys = np.concatenate([ser.y for ser in out]) if out else np.array([])
        xs = np.concatenate([values[ser.uid][: len(ser.y)] for ser in out]) if out else np.array([])
        if len(ys) > 3 and np.std(xs) > 0 and np.std(ys) > 0:
            corr = float(np.corrcoef(xs, ys)[0, 1])
            if math.isfinite(corr) and abs(corr) >= 0.98:
                issues.add("feature_suspected_leakage", "warning",
                           f"{label} moves with the target almost exactly (correlation {corr:.3f}) in the same period: "
                           "check it is known before the target is")
        feats[fid] = values

    return Prepared(
        periods=periods, first=first, cutoff=cutoff, future=future, grain=grain, season_length=season,
        min_history=min_history, metric=metric, dimensions=read.get("dimensions", []), series=out,
        features=feats, issues=issues, assumptions=assumptions, can_reconcile=can_reconcile,
    )
