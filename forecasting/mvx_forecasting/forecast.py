"""The forecast job (FCT-02 to FCT-04): one read, the data checks, a
chronological backtest of every candidate against the baseline, selection,
forecasts with their intervals, and reconciliation when asked.

The numbers are the packages' own: each method is called as its package
documents it, with the settings the catalogue publishes, so the same call
made directly gives the same values (stage 2's check).
"""

from __future__ import annotations

import itertools
import math
import resource
import time
import warnings
from datetime import datetime, timezone
from typing import Any

import numpy as np
import pandas as pd

from . import __version__, library
from .checks import Prepared, Series, Settings, prepare
from .jobs import JobError, Run

# Interval columns for a level, as the packages name them.
def _lo(alias: str, level: int) -> str:
    return f"{alias}-lo-{level}"


def _hi(alias: str, level: int) -> str:
    return f"{alias}-hi-{level}"


def _floats(a: Any) -> list[float | None]:
    return [float(v) if v is not None and math.isfinite(float(v)) else None for v in a]


class Node:
    """A series the methods run on: a leaf of the target, or (when
    reconciling) a total of leaves."""

    def __init__(self, uid: str, ds: np.ndarray, y: np.ndarray, leaf: Series | None, key: dict[str, str], level: str = ""):
        self.uid = uid
        self.ds = ds
        self.y = y
        self.leaf = leaf
        self.key = key
        self.level = level

    def __len__(self) -> int:
        return len(self.y)


def _frame(nodes: list[Node]) -> pd.DataFrame:
    return pd.DataFrame({
        "unique_id": np.concatenate([[n.uid] * len(n) for n in nodes]) if nodes else [],
        "ds": np.concatenate([n.ds for n in nodes]).astype("int64") if nodes else [],
        "y": np.concatenate([n.y for n in nodes]) if nodes else [],
    })


def _scores(cv: pd.DataFrame, alias: str) -> dict[str, dict[str, float | None]]:
    """Each series' errors over its backtest windows: the forecast minus the
    actual value, so a positive bias is a forecast above the actuals."""
    out: dict[str, dict[str, float | None]] = {}
    for uid, g in cv.groupby("unique_id", sort=False):
        y = g["y"].to_numpy(dtype=float)
        e = g[alias].to_numpy(dtype=float) - y
        if not np.all(np.isfinite(e)):
            continue
        denom = float(np.abs(y).sum())
        nonzero = y != 0
        out[str(uid)] = {
            # MAPE: the mean of each error over its actual, the actuals of 0
            # left out (none left: no MAPE).
            "mape": float(np.mean(np.abs(e[nonzero]) / np.abs(y[nonzero]))) if nonzero.any() else None,
            "mae": float(np.mean(np.abs(e))),
            "rmse": float(math.sqrt(np.mean(e ** 2))),
            "wape": float(np.abs(e).sum() / denom) if denom > 0 else None,
            "bias": float(np.mean(e)),
            "bias_pct": float(e.sum() / denom) if denom > 0 else None,
            "_abs": float(np.abs(e).sum()), "_sq": float((e ** 2).sum()), "_e": float(e.sum()), "_y": denom, "_n": len(e),
        }
    return out


def _pooled(rows: list[dict[str, Any]]) -> dict[str, float | None]:
    n = sum(r["_n"] for r in rows)
    if not n:
        return {}
    ab, sq, e, y = (sum(r[k] for r in rows) for k in ("_abs", "_sq", "_e", "_y"))
    return {
        "wape": ab / y if y > 0 else None, "mae": ab / n, "rmse": math.sqrt(sq / n), "bias": e / n,
        "bias_pct": e / y if y > 0 else None, "series": len(rows),
        # Pooled MAPE: the series' MAPEs averaged.
        "mape": (sum(m) / len(m)) if (m := [r["mape"] for r in rows if r.get("mape") is not None]) else None,
    }


def _out_of_memory(e: BaseException) -> bool:
    """An allocation that failed inside a package's own code (LightGBM's
    std::bad_alloc), which is the job's memory limit as much as a MemoryError."""
    from .worker import _out_of_memory as oom

    return oom(e)


def _metric(score: dict[str, Any], name: str) -> float | None:
    """The selection metric of a score; WAPE falls back to MAE where it is
    undefined (all actuals 0)."""
    if name == "wape":
        return score["wape"] if score["wape"] is not None else None
    return score[name]


class Engine:
    def __init__(self, run: Run, s: Settings, prep: Prepared):
        self.run = run
        self.s = s
        self.p = prep
        self.h = s.horizon
        self.season = prep.season_length
        self.times: dict[str, int] = {}
        self.feature_ids = list(prep.features)
        self.remote_calls: dict[str, int] = {}
        self.provider_calls: dict[str, int] = {}
        self.custom_calls: dict[str, int] = {}
        # Where the pretrained model ran, once it has (the GPU's name on one).
        self.pretrained_on: dict[str, Any] | None = None

    # ── method execution ────────────────────────────────────────────────

    def eligible(self, method: str, nodes: list[Node]) -> list[Node]:
        m = library.METHODS[method]
        need = m.min_history(self.season, self.h)
        if method == "lightgbm":
            need = max(need, self.season + 3 + (2 * self.h if self.s.levels else 0))
            nodes = [n for n in nodes if n.leaf is not None]  # totals use the statistical methods
        return [n for n in nodes if len(n) >= need]

    def _external(self, method: str, contexts: list[np.ndarray], levels: list[int]) -> list[dict[str, Any]]:
        """A remote or custom method's forecasts of contexts."""
        if library.METHODS[method].category == "custom":
            if library.CUSTOM.get(method, {}).get("runs_in") == "provider":
                return self._provider(method, contexts, levels)
            return self._custom(method, contexts, levels)
        return self._remote(method, contexts, levels)

    def _provider(self, method: str, contexts: list[np.ndarray], levels: list[int]) -> list[dict[str, Any]]:
        """A custom method's forecast of each context in the AI provider's
        sandbox (D19), through the gateway, under opaque ids, a hundred series a
        call. The provider's environment is not ours: not reproducible."""
        sp = library.CUSTOM[method]
        name = library.METHODS[method].name
        if self.h > int(sp.get("max_horizon") or self.h):
            raise RuntimeError(f"{name} forecasts at most {sp['max_horizon']} periods ahead")
        out: list[dict[str, Any]] = []
        for start in range(0, len(contexts), 100):
            batch = contexts[start: start + 100]
            ids = [f"s{start + i + 1}" for i in range(len(batch))]
            ans = self.run.provider(method, {"horizon": self.h, "season_length": self.season, "levels": levels,
                                             "series": [{"id": sid, "values": [float(v) for v in c]} for sid, c in zip(ids, batch)]})
            self.provider_calls[method] = self.provider_calls.get(method, 0) + 1
            by = {str(s.get("id")): s for s in ans.get("series") or [] if isinstance(s, dict)}
            for sid in ids:
                s = by.get(sid)
                if s is None:
                    raise RuntimeError(f"{name} did not answer every combination")
                f: dict[str, Any] = {"mean": np.array(s["mean"], dtype=float)}
                for lv in levels:
                    f.setdefault("lo", {})[str(lv)] = np.array((s.get("lo") or {}).get(str(lv), []), dtype=float)
                    f.setdefault("hi", {})[str(lv)] = np.array((s.get("hi") or {}).get(str(lv), []), dtype=float)
                out.append(f)
        return out

    def _custom(self, method: str, contexts: list[np.ndarray], levels: list[int]) -> list[dict[str, Any]]:
        """A custom method's forecast of each context, in the sandbox, under
        opaque ids, a thousand series a call."""
        sp = library.CUSTOM[method]
        name = library.METHODS[method].name
        if not library.sandbox_available():
            raise RuntimeError("this engine has no sandbox to run custom code in")
        if self.h > int(sp.get("max_horizon") or self.h):
            raise RuntimeError(f"{name} forecasts at most {sp['max_horizon']} periods ahead")
        out: list[dict[str, Any]] = []
        for start in range(0, len(contexts), 1000):
            batch = contexts[start: start + 1000]
            ids = [f"s{start + i + 1}" for i in range(len(batch))]
            ans = library.sandbox_call({"code": sp["code"], "horizon": self.h, "season_length": self.season, "levels": levels,
                                        "series": [{"id": sid, "values": [float(v) for v in c]} for sid, c in zip(ids, batch)],
                                        "timeout_seconds": sp.get("timeout_seconds") or 30, "memory_mb": sp.get("memory_mb") or 512})
            self.custom_calls[method] = self.custom_calls.get(method, 0) + 1
            if not ans.get("ok"):
                raise RuntimeError(f"{name}: {ans.get('error') or 'no answer'} ({ans.get('kind', 'error')})")
            by = {str(s["id"]): s for s in ans.get("series", [])}
            for sid in ids:
                s = by[sid]
                f: dict[str, Any] = {"mean": np.array(s["mean"], dtype=float)}
                for lv in levels:
                    f.setdefault("lo", {})[str(lv)] = np.array(s["lo"][str(lv)], dtype=float)
                    f.setdefault("hi", {})[str(lv)] = np.array(s["hi"][str(lv)], dtype=float)
                out.append(f)
        return out

    def _remote(self, method: str, contexts: list[np.ndarray], levels: list[int]) -> list[dict[str, Any]]:
        """A remote method's forecast of each context, through the gateway, in
        batches of its registration's size. The series go under opaque ids:
        no member's code leaves with them."""
        sp = library.REMOTE[method]
        name = library.METHODS[method].name
        if self.h > int(sp.get("max_horizon") or self.h):
            raise RuntimeError(f"{name} forecasts at most {sp['max_horizon']} periods ahead")
        size = max(1, int(sp.get("max_series_per_call") or 500))
        out: list[dict[str, Any]] = []
        for start in range(0, len(contexts), size):
            batch = contexts[start: start + size]
            ids = [f"s{start + i + 1}" for i in range(len(batch))]
            payload = {"protocol": library.REMOTE_PROTOCOL, "horizon": self.h, "season_length": self.season, "levels": levels,
                       "series": [{"id": sid, "values": [float(v) for v in c]} for sid, c in zip(ids, batch)]}
            ans = self.run.remote(method, payload)
            self.remote_calls[method] = self.remote_calls.get(method, 0) + 1
            by = {str(s.get("id")): s for s in ans.get("series", []) if isinstance(s, dict)}
            for sid in ids:
                s = by.get(sid)
                if s is None:
                    raise RuntimeError(f"{name} did not answer every combination")
                mean = np.array(s.get("mean") or [], dtype=float)
                if len(mean) != self.h or not np.all(np.isfinite(mean)):
                    raise RuntimeError(f"{name} answered {len(mean)} values for a combination, not {self.h} numbers")
                f: dict[str, Any] = {"mean": mean}
                for lv in levels:
                    lo = np.array((s.get("lo") or {}).get(str(lv)) or [], dtype=float)
                    hi = np.array((s.get("hi") or {}).get(str(lv)) or [], dtype=float)
                    if len(lo) != self.h or len(hi) != self.h or not (np.all(np.isfinite(lo)) and np.all(np.isfinite(hi))):
                        raise RuntimeError(f"{name} gave no {lv}% interval, which its registration says it gives")
                    f.setdefault("lo", {})[str(lv)] = lo
                    f.setdefault("hi", {})[str(lv)] = hi
                out.append(f)
        return out

    def _chronos(self, contexts: list[np.ndarray], levels: list[int]) -> tuple[np.ndarray, dict[int, tuple[np.ndarray, np.ndarray]]]:
        """Chronos-Bolt's median and the asked levels' bounds for each context,
        in one call."""
        import torch

        qs = sorted({0.5} | {round(q, 10) for lv in levels for q in ((1 - lv / 100) / 2, 1 - (1 - lv / 100) / 2)})
        pipe = library.chronos_pipeline()
        if self.pretrained_on is None:
            self.pretrained_on = library.runs_on()
        q, _mean = pipe.predict_quantiles([torch.tensor(c, dtype=torch.float32) for c in contexts],
                                          prediction_length=self.h, quantile_levels=qs)
        q = q.numpy().astype(float)
        mid = q[:, :, qs.index(0.5)]
        bands = {lv: (q[:, :, qs.index(round((1 - lv / 100) / 2, 10))], q[:, :, qs.index(round(1 - (1 - lv / 100) / 2, 10))])
                 for lv in levels}
        return mid, bands

    def _ml_frame(self, nodes: list[Node], future: bool) -> pd.DataFrame:
        rows: dict[str, list[Any]] = {"unique_id": [], "ds": [], "season": []}
        if not future:
            rows["y"] = []
        for fid in self.feature_ids:
            rows[fid] = []
        for n in nodes:
            ds = (np.arange(n.ds[-1] + 1, n.ds[-1] + 1 + self.h) if future else n.ds).astype("int64")
            rows["unique_id"].extend([n.uid] * len(ds))
            rows["ds"].extend(ds.tolist())
            rows["season"].extend((ds % max(1, self.season)).tolist())
            if not future:
                rows["y"].extend(n.y.tolist())
            for fid in self.feature_ids:
                vals = self.p.features[fid][n.leaf.uid if n.leaf is not None else n.uid]
                hist = len(n.y)
                rows[fid].extend((vals[hist: hist + self.h] if future else vals[:hist]).tolist())
        return pd.DataFrame(rows)

    def backtest(self, method: str, nodes: list[Node], windows: int) -> dict[str, dict[str, Any]]:
        if not nodes or windows <= 0:
            return {}
        if method == "lightgbm":
            fc = library.lightgbm_forecaster(self.season)
            cv = fc.cross_validation(self._ml_frame(nodes, False), n_windows=windows, h=self.h, step_size=self.s.step,
                                     static_features=[])
        elif library.METHODS[method].category in ("remote", "custom"):
            spec = (library.REMOTE if library.METHODS[method].category == "remote" else library.CUSTOM)[method]
            if not spec.get("backtest", True):
                return {}
            ctxs, meta = [], []
            for n in nodes:
                for w in range(windows):
                    cut = len(n) - self.h - (windows - 1 - w) * self.s.step
                    if cut < library.METHODS[method].min_history(self.season, self.h):
                        continue
                    ctxs.append(n.y[:cut])
                    meta.append((n, cut))
            if not ctxs:
                return {}
            preds = self._external(method, ctxs, [])
            rows_r: dict[str, list[Any]] = {"unique_id": [], "ds": [], "cutoff": [], "y": [], method: []}
            for (n, cut), f in zip(meta, preds):
                rows_r["unique_id"].extend([n.uid] * self.h)
                rows_r["ds"].extend(n.ds[cut: cut + self.h].tolist())
                rows_r["cutoff"].extend([int(n.ds[cut - 1])] * self.h)
                rows_r["y"].extend(n.y[cut: cut + self.h].tolist())
                rows_r[method].extend(f["mean"].tolist())
            cv = pd.DataFrame(rows_r)
        elif library.METHODS[method].category == "pretrained":
            # The windows statsforecast's cross_validation uses: the last ends
            # with the series, each earlier one step periods before.
            ctxs, meta = [], []
            for n in nodes:
                for w in range(windows):
                    cut = len(n) - self.h - (windows - 1 - w) * self.s.step
                    if cut < library.METHODS[method].min_history(self.season, self.h):
                        continue
                    ctxs.append(n.y[:cut])
                    meta.append((n, cut))
            if not ctxs:
                return {}
            mid, _ = self._chronos(ctxs, [])
            rows: dict[str, list[Any]] = {"unique_id": [], "ds": [], "cutoff": [], "y": [], method: []}
            for (n, cut), pred in zip(meta, mid):
                rows["unique_id"].extend([n.uid] * self.h)
                rows["ds"].extend(n.ds[cut: cut + self.h].tolist())
                rows["cutoff"].extend([int(n.ds[cut - 1])] * self.h)
                rows["y"].extend(n.y[cut: cut + self.h].tolist())
                rows[method].extend(pred.tolist())
            cv = pd.DataFrame(rows)
        else:
            from statsforecast import StatsForecast

            sf = StatsForecast(models=[library.statsforecast_model(method, self.season)], freq=1, n_jobs=1)
            cv = sf.cross_validation(h=self.h, df=_frame(nodes), n_windows=windows, step_size=self.s.step)
        return _scores(cv, method)

    def predict(self, method: str, nodes: list[Node]) -> dict[str, dict[str, Any]]:
        if not nodes:
            return {}
        m = library.METHODS[method]
        levels = self.s.levels if (self.s.levels and m.intervals) else None
        if levels and m.levels:
            levels = [lv for lv in levels if lv in m.levels] or None
        if m.category in ("remote", "custom"):
            return {n.uid: f for n, f in zip(nodes, self._external(method, [n.y for n in nodes], levels or []))}
        if m.category == "pretrained":
            mid, bands = self._chronos([n.y for n in nodes], levels or [])
            res_p: dict[str, dict[str, Any]] = {}
            for i, n in enumerate(nodes):
                f: dict[str, Any] = {"mean": mid[i]}
                if levels:
                    f["lo"] = {str(lv): bands[lv][0][i] for lv in levels}
                    f["hi"] = {str(lv): bands[lv][1][i] for lv in levels}
                res_p[n.uid] = f
            return res_p
        if method == "lightgbm":
            from mlforecast.utils import PredictionIntervals

            fc = library.lightgbm_forecaster(self.season)
            fc.fit(self._ml_frame(nodes, False), static_features=[],
                   prediction_intervals=PredictionIntervals(n_windows=2, h=self.h) if levels else None)
            out = fc.predict(self.h, X_df=self._ml_frame(nodes, True), level=levels)
        else:
            from statsforecast import StatsForecast

            sf = StatsForecast(models=[library.statsforecast_model(method, self.season)], freq=1, n_jobs=1)
            out = sf.forecast(h=self.h, df=_frame(nodes), level=levels)
        res: dict[str, dict[str, Any]] = {}
        for uid, g in out.groupby("unique_id", sort=False):
            g = g.sort_values("ds")
            f: dict[str, Any] = {"mean": g[method].to_numpy(dtype=float)}
            if levels:
                f["lo"] = {str(lv): g[_lo(method, lv)].to_numpy(dtype=float) for lv in levels}
                f["hi"] = {str(lv): g[_hi(method, lv)].to_numpy(dtype=float) for lv in levels}
            res[str(uid)] = f
        return res

    # ── the whole job ───────────────────────────────────────────────────

    def candidates(self) -> tuple[list[str], str]:
        s, p = self.s, self.p
        chosen = s.methods or library.default_candidates()
        unknown = [m for m in chosen if m not in library.METHODS]
        if unknown:
            raise JobError("unknown_method", f"not in this engine's library: {', '.join(unknown)}")
        baseline = library.baseline_for(self.season)
        out = [baseline] + [m for m in chosen if m != baseline]
        if baseline not in chosen:
            p.assumptions.append(f"The baseline ({library.METHODS[baseline].name}) is always forecast too, for comparison.")
        if self.feature_ids and not any(library.METHODS[m].covariates for m in out):
            p.issues.add("features_unused", "info",
                         "features are used only by algorithms that take covariates (lightgbm), and none was chosen")
        for m in out:
            meth_m = library.METHODS[m]
            spec_m = library.REMOTE.get(m) or library.CUSTOM.get(m) or {}
            if meth_m.category in ("remote", "custom") and not spec_m.get("backtest", True) and len(out) > 1:
                p.issues.add("not_backtested", "info",
                             f"{library.METHODS[m].name} is not backtested (its registration says so): it is not compared "
                             "with the others, and chosen only when it is the one algorithm")
        if self.s.levels:
            for m in out:
                meth = library.METHODS[m]
                if not meth.intervals:
                    p.issues.add("unsupported_capability", "info",
                                 f"{meth.name} gives no prediction intervals; its forecasts have none")
                elif meth.levels and (missing := [lv for lv in self.s.levels if lv not in meth.levels]):
                    p.issues.add("unsupported_capability", "info",
                                 f"{meth.name} gives {', '.join(f'{lv}%' for lv in meth.levels)} intervals only; "
                                 f"not {', '.join(f'{lv}%' for lv in missing)}")
        return out, baseline

    def timed(self, name: str, started: float) -> None:
        self.times[name] = self.times.get(name, 0) + round((time.monotonic() - started) * 1000)


def _hierarchy(eng: Engine, leaves: list[Node]) -> tuple[list[Node], pd.DataFrame, dict[str, np.ndarray], dict[str, Node], list[str]] | None:
    """The totals of the leaves along the dimensions' member trees, as
    HierarchicalForecast's aggregate builds them. None (and an issue) when
    there is nothing to reconcile."""
    from hierarchicalforecast.utils import aggregate

    p, s = eng.p, eng.s
    key_dims = [d["id"] for d in p.dimensions if any(d["id"] in n.key for n in leaves)]
    rdims = s.reconcile_dims or key_dims
    stray = [d for d in rdims if d not in key_dims]
    if stray:
        p.issues.add("reconcile_refused", "refused", f"not a dimension the combinations are made of: {', '.join(stray)}")
        return None
    parents = {d["id"]: {m["code"]: m.get("parent") or "" for m in d.get("members", [])} for d in p.dimensions}
    tokens: dict[str, tuple[str, str]] = {}
    tok_of: dict[tuple[str, str], str] = {}

    def tok(dim: str, code: str) -> str:
        k = (dim, code)
        if k not in tok_of:
            tok_of[k] = f"t{len(tok_of)}"
            tokens[tok_of[k]] = k
        return tok_of[k]

    paths: dict[str, dict[str, list[str]]] = {d: {} for d in rdims}
    for d in rdims:
        for n in leaves:
            code, path, seen = n.key[d], [], set()
            while code and code not in seen:
                seen.add(code)
                path.append(code)
                code = parents[d].get(code, "")
            paths[d][n.key[d]] = list(reversed(path))
    depth = {d: max(len(v) for v in paths[d].values()) for d in rdims}
    multi_root = {d: len({v[0] for v in paths[d].values()}) > 1 for d in rdims}
    fixed = [d for d in key_dims if d not in rdims]

    rows = []
    for n in leaves:
        r: dict[str, Any] = {"all": "all"}
        for d in fixed:
            r[f"f{key_dims.index(d)}"] = tok(d, n.key[d])
        for d in rdims:
            path = paths[d][n.key[d]]
            path = path + [path[-1]] * (depth[d] - len(path))
            for k, code in enumerate(path):
                r[f"c{key_dims.index(d)}_{k}"] = tok(d, code)
        for ds, y in zip(n.ds, n.y, strict=True):
            rows.append({**r, "ds": int(ds), "y": float(y)})
    frame = pd.DataFrame(rows)
    choices = [([-1] if multi_root[d] else []) + list(range(depth[d])) for d in rdims]
    spec = []
    for combo in itertools.product(*choices):
        cols = ["all"] + [f"f{key_dims.index(d)}" for d in fixed]
        # A level names each dimension's path from its root down to depth k,
        # as aggregate needs every level's columns within the bottom one's.
        cols += [f"c{key_dims.index(d)}_{j}" for d, k in zip(rdims, combo, strict=True) for j in range(k + 1)]
        spec.append((sum(k + 1 for k in combo), cols))
    spec.sort(key=lambda x: x[0])
    levels = []
    for _, cols in spec:
        if cols not in levels:
            levels.append(cols)
    if len(levels) < 2:
        p.issues.add("reconcile_refused", "refused", "the combinations have no totals to reconcile with")
        return None
    y_df, s_df, tags = aggregate(frame, levels)
    y_df = y_df.sort_values(["unique_id", "ds"])

    def key_of(uid: str) -> dict[str, str]:
        key: dict[str, str] = {}
        for part in uid.split("/"):
            if part in tokens:
                d, code = tokens[part]
                key[d] = code
        return {d: key.get(d, "*") for d in key_dims}

    bottom_uid = {}
    for n in leaves:
        parts = ["all"] + [tok(d, n.key[d]) for d in fixed]
        for d in rdims:
            path = paths[d][n.key[d]]
            parts += [tok(d, c) for c in path + [path[-1]] * (depth[d] - len(path))]
        bottom_uid["/".join(parts)] = n
    nodes: list[Node] = []
    by_uid: dict[str, Node] = {}
    for uid, g in y_df.groupby("unique_id", sort=False):
        uid = str(uid)
        leaf_node = bottom_uid.get(uid)
        if leaf_node is not None and uid in tags[list(tags)[-1]]:
            node = Node(uid, leaf_node.ds, leaf_node.y, leaf_node.leaf, leaf_node.key, "leaf")
        else:
            node = Node(uid, g["ds"].to_numpy(dtype="int64"), g["y"].to_numpy(dtype=float), None, key_of(uid), "total")
        nodes.append(node)
        by_uid[uid] = node
    return nodes, s_df, tags, by_uid, rdims


def forecast(run: Run) -> dict[str, Any]:
    warnings.filterwarnings("ignore")
    started_at = datetime.now(timezone.utc).isoformat()
    t_all = time.monotonic()
    s = Settings.parse(run.input)
    library.register_remote(run.input.get("remote_methods") or {})
    library.register_custom(run.input.get("custom_methods") or {})
    run.progress({"stage": "read"})
    t = time.monotonic()
    read = run.read(s.spec())
    read_ms = round((time.monotonic() - t) * 1000)
    t = time.monotonic()
    p = prepare(read, s)
    eng = Engine(run, s, p)
    eng.timed("checks", t)
    eng.times["read"] = read_ms
    candidates, baseline = eng.candidates()
    run.progress({"stage": "checks", "series": len(p.series)})

    result: dict[str, Any] = {
        "kind": "forecast",
        "metric": {k: p.metric.get(k) for k in ("id", "lineage_id", "name", "label", "format", "agg_rule", "is_input")},
        "time": {
            "dimension_id": read["time"]["dimension_id"], "lineage_id": read["time"].get("lineage_id"),
            "name": read["time"].get("name"), "grain": p.grain, "season_length": p.season_length,
            "history_from": p.periods[p.first]["code"], "cutoff": p.periods[p.cutoff]["code"],
            "periods": [{k: q.get(k) for k in ("code", "lineage_id", "label", "start")} for q in p.future],
        },
        "dimensions": [{k: d.get(k) for k in ("id", "lineage_id", "name", "label")} for d in p.dimensions],
        "settings": {
            "methods": candidates, "baseline": baseline, "selection": s.selection, "selection_metric": s.selection_metric,
            "validation": {"windows": s.windows, "step": s.step}, "levels": s.levels, "min_history": p.min_history,
            "gaps": s.gaps, "outliers": s.outliers, "features": s.features,
            "reconcile": {"method": s.reconcile_method, "dimension_ids": s.reconcile_dims} if s.reconcile_method else None,
        },
        "data": {"series_read": sum(1 for x in read.get("series", []) if x["metric"] == s.metric_id),
                 "series_usable": len(p.series), "features_used": list(p.features)},
    }

    def finish(status: str) -> dict[str, Any]:
        eng.timed("total", t_all)
        result["status"] = status
        result["issues"] = p.issues.list()
        result["assumptions"] = p.assumptions
        result["provenance"] = {
            "job_id": run.job.get("id"), "attempt": run.job.get("attempt_count"), "started_at": started_at,
            "revision_id": read.get("revision_id"), "read_etag": read.get("etag"), "data_cutoff": p.periods[p.cutoff]["code"],
            "engine_version": __version__, "adapter_version": library.ADAPTER_VERSION,
            "packages": library.catalogue()["engine"]["packages"],
            "runtime_ms": eng.times,
            # The calls the gateway made for this job's remote methods.
            **({"remote_calls": {m: {"calls": c, "provider": library.REMOTE[m].get("provider"),
                                     "version": library.REMOTE[m].get("version_text")} for m, c in eng.remote_calls.items()}}
               if eng.remote_calls else {}),
            **({"custom_calls": {m: {"calls": c, "version": library.CUSTOM[m].get("version_text")} for m, c in eng.custom_calls.items()}}
               if eng.custom_calls else {}),
            # Custom methods run in the AI provider's sandbox (D19).
            **({"provider_calls": {m: {"calls": c, "provider": "OpenAI", "version": library.CUSTOM[m].get("version_text"),
                                       "reproducible": False} for m, c in eng.provider_calls.items()}}
               if eng.provider_calls else {}),
            **({"pretrained_on": eng.pretrained_on} if eng.pretrained_on else {}),
            "peak_memory_mb": round(resource.getrusage(resource.RUSAGE_SELF).ru_maxrss / 1024),
        }
        return result

    if s.validate_only:
        return finish("validated")
    if not p.series:
        codes = sorted(p.issues.codes())
        raise JobError("insufficient_history" if "insufficient_history" in codes else "no_usable_series",
                       "no combination can be forecast: " + "; ".join(f"{i['count']} combination{'' if i['count'] == 1 else 's'}: {i['message']}"
                                                               for i in p.issues.list() if i["severity"] == "excluded"))

    leaves = [Node(x.uid, np.arange(x.start, x.start + len(x.y), dtype="int64"), x.y, x, x.key, "leaf") for x in p.series]
    hier = None
    if s.reconcile_method and p.can_reconcile:
        t = time.monotonic()
        hier = _hierarchy(eng, leaves)
        eng.timed("hierarchy", t)
    nodes = hier[0] if hier else leaves

    # The backtest: every candidate on the series long enough for it.
    windows = s.windows
    need_bt = p.min_history + s.horizon + max(0, windows - 1) * s.step
    backtestable = [n for n in nodes if windows > 0 and len(n) >= need_bt]
    if windows > 0 and len(backtestable) < len(nodes):
        for n in nodes:
            if n.leaf is not None and len(n) < need_bt:
                p.issues.add("not_backtested", "info",
                             f"too short for {windows} backtest window(s) of {s.horizon} period(s) ({need_bt} periods needed); "
                             "its algorithm is the one that did best overall", n.key)
    scores: dict[str, dict[str, dict[str, Any]]] = {}
    failed: dict[str, str] = {}
    for i, m in enumerate(candidates):
        run.progress({"stage": "backtest", "method": m, "done": i, "of": len(candidates)})
        t = time.monotonic()
        try:
            scores[m] = eng.backtest(m, eng.eligible(m, backtestable), windows)
        except Exception as e:  # noqa: BLE001 - reported, the other methods go on
            if _out_of_memory(e):
                raise MemoryError(str(e)) from e
            failed[m] = f"{type(e).__name__}: {e}"[:300]
            scores[m] = {}
        eng.timed("backtest", t)

    # Pooled over the series every method that ran was backtested on.
    ran = [m for m in candidates if scores.get(m)]
    common = set.intersection(*(set(scores[m]) for m in ran)) if ran else set()
    overall = {m: _pooled([scores[m][u] for u in common]) for m in ran}

    def rank(m: str) -> float:
        v = overall[m].get(s.selection_metric) if overall.get(m) else None
        if v is None and s.selection_metric == "wape":
            v = overall[m].get("mae") if overall.get(m) else None
        return math.inf if v is None else v

    best_overall = min(ran, key=lambda m: (rank(m), candidates.index(m))) if ran else baseline

    # The forecasts.
    forecasts: dict[str, dict[str, dict[str, Any]]] = {}
    for i, m in enumerate(candidates):
        run.progress({"stage": "forecast", "method": m, "done": i, "of": len(candidates)})
        t = time.monotonic()
        if m in failed:
            forecasts[m] = {}
        else:
            try:
                forecasts[m] = eng.predict(m, eng.eligible(m, nodes))
            except Exception as e:  # noqa: BLE001
                if _out_of_memory(e):
                    raise MemoryError(str(e)) from e
                failed[m] = f"{type(e).__name__}: {e}"[:300]
                forecasts[m] = {}
        eng.timed("forecast", t)
    for m, why in failed.items():
        p.issues.add("method_failed", "refused", f"{library.METHODS[m].name} failed and gave no forecast: {why}")

    # Selection.
    selected: dict[str, tuple[str | None, str]] = {}
    for n in nodes:
        have = [m for m in candidates if n.uid in forecasts.get(m, {})]
        if not have:
            selected[n.uid] = (None, "none")
            continue
        if s.selection == "fixed":
            m = s.methods[0]
            selected[n.uid] = (m, "fixed") if m in have else (None, "none")
            if m not in have and n.leaf is not None:
                p.issues.add("method_not_applicable", "excluded",
                             f"{library.METHODS[m].name} cannot forecast it (too little history for the algorithm)", n.key)
            continue
        if s.selection == "best_overall" and best_overall in have:
            selected[n.uid] = (best_overall, "best_overall")
            continue
        scored = [(m, _metric(scores[m][n.uid], s.selection_metric) if n.uid in scores.get(m, {}) else None) for m in have]
        if s.selection_metric == "wape" and scored and all(v is None for _, v in scored):
            scored = [(m, scores[m][n.uid]["mae"] if n.uid in scores.get(m, {}) else None) for m in have]
        scored = [(m, v) for m, v in scored if v is not None]
        if scored:
            m = min(scored, key=lambda mv: (mv[1], candidates.index(mv[0])))[0]
            selected[n.uid] = (m, "backtest")
        elif best_overall in have:
            selected[n.uid] = (best_overall, "best_overall")
        else:
            selected[n.uid] = (have[0], "baseline" if have[0] == baseline else "first_available")
    if not ran:
        p.assumptions.append("No backtest was run, so each combination uses the baseline.")

    # Reconciliation.
    reconciled: dict[str, dict[str, Any]] = {}
    recon_info: dict[str, Any] | None = None
    if hier:
        t = time.monotonic()
        run.progress({"stage": "reconcile"})
        reconciled, recon_info = _reconcile(eng, hier, forecasts, selected)
        eng.timed("reconcile", t)

    # The result.
    def fc_json(f: dict[str, Any]) -> dict[str, Any]:
        o: dict[str, Any] = {"mean": _floats(f["mean"])}
        if "lo" in f:
            o["lo"] = {k: _floats(v) for k, v in f["lo"].items()}
            o["hi"] = {k: _floats(v) for k, v in f["hi"].items()}
        return o

    series_out = []
    for n in nodes:
        if n.leaf is None:
            continue
        x = n.leaf
        sel, why = selected[n.uid]
        item: dict[str, Any] = {
            "key": x.key, "start": p.periods[x.start]["code"], "values": len(x.y),
            # What it learnt from, from start to the cutoff (filled or capped
            # values as they were used): actuals beside its forecast.
            "history": _floats(x.y),
            "selected": sel, "selected_by": why,
            "scores": {m: {k: v for k, v in scores[m][n.uid].items() if not k.startswith("_")}
                       for m in candidates if n.uid in scores.get(m, {})},
            "forecasts": {m: fc_json(forecasts[m][n.uid]) for m in candidates if n.uid in forecasts.get(m, {})},
        }
        if n.uid in reconciled:
            item["reconciled"] = fc_json(reconciled[n.uid])
        if x.outliers:
            item["outliers"] = [p.periods[i]["code"] for i in x.outliers]
            item["outliers_capped"] = bool(x.capped)
        if x.filled:
            item["filled"] = x.filled
        series_out.append(item)
    result["series"] = series_out
    if hier:
        result["aggregates"] = [
            {"key": n.key, "selected": selected[n.uid][0], "selected_by": selected[n.uid][1],
             "start": p.periods[int(n.ds[0])]["code"], "history": _floats(n.y),
             "forecast": fc_json(forecasts[selected[n.uid][0]][n.uid]) if selected[n.uid][0] else None,
             "reconciled": fc_json(reconciled[n.uid]) if n.uid in reconciled else None}
            for n in nodes if n.leaf is None
        ]
        result["reconciliation"] = recon_info
    counts: dict[str, int] = {}
    for n in nodes:
        if n.leaf is not None and selected[n.uid][0]:
            counts[selected[n.uid][0]] = counts.get(selected[n.uid][0], 0) + 1
    result["backtest"] = {
        "windows": windows, "step": s.step, "series": len([n for n in backtestable if n.leaf is not None]),
        "compared_on": len([u for u in common if not hier or hier[3][u].leaf is not None]),
        "overall": overall, "best_overall": best_overall if ran else None, "baseline": baseline,
        "selected": counts,
    }
    result["methods"] = [
        {**{k: library.METHODS[m].describe()[k] for k in ("id", "name", "category", "version", "package_version")},
         "intervals": bool(s.levels) and library.METHODS[m].intervals,
         **({"runs_at": "the AI provider", "reproducible": False} if library.CUSTOM.get(m, {}).get("runs_in") == "provider" else {}),
         "features": list(p.features) if library.METHODS[m].covariates else [],
         "series": len(forecasts.get(m, {})), **({"failed": failed[m]} if m in failed else {})}
        for m in candidates
    ]
    excluded = any(i["severity"] in ("excluded", "refused") for i in p.issues.list())
    return finish("partial" if excluded else "ok")


def _reconcile(eng: Engine, hier: tuple, forecasts: dict, selected: dict) -> tuple[dict[str, dict[str, Any]], dict[str, Any]]:
    from hierarchicalforecast.core import HierarchicalReconciliation
    from hierarchicalforecast.methods import BottomUp, MinTrace

    nodes, s_df, tags, by_uid, rdims = hier
    s, p = eng.s, eng.p
    spec = library.RECONCILIATION[s.reconcile_method]
    missing = [n for n in nodes if selected[n.uid][0] is None]
    if missing:
        p.issues.add("reconcile_refused", "refused", f"{len(missing)} combinations of the hierarchy have no forecast, so none is reconciled")
        return {}, {"method": s.reconcile_method, "done": False}
    # Only the levels every selected forecast gave.
    levels = [lv for lv in (s.levels or []) if all(str(lv) in forecasts[selected[n.uid][0]][n.uid].get("lo", {}) for n in nodes)]
    if s.levels and not levels:
        p.issues.add("unsupported_capability", "info",
                     "some selected algorithms give no intervals, so the reconciled forecasts have none")
    elif s.levels and len(levels) < len(s.levels):
        p.issues.add("unsupported_capability", "info",
                     f"some selected algorithms give no {', '.join(f'{lv}%' for lv in s.levels if lv not in levels)} interval, "
                     f"so the reconciled forecasts have {', '.join(f'{lv}%' for lv in levels)} only")
    rows: dict[str, list[Any]] = {"unique_id": [], "ds": [], "selected": []}
    for lv in levels:
        rows[_lo("selected", lv)] = []
        rows[_hi("selected", lv)] = []
    for n in nodes:
        f = forecasts[selected[n.uid][0]][n.uid]
        ds = np.arange(n.ds[-1] + 1, n.ds[-1] + 1 + eng.h)
        rows["unique_id"].extend([n.uid] * eng.h)
        rows["ds"].extend(ds.tolist())
        rows["selected"].extend(f["mean"].tolist())
        for lv in levels:
            rows[_lo("selected", lv)].extend(f["lo"][str(lv)].tolist())
            rows[_hi("selected", lv)].extend(f["hi"][str(lv)].tolist())
    y_hat = pd.DataFrame(rows)
    rec = BottomUp() if spec["class"] == "BottomUp" else MinTrace(method=spec["method"])
    y_df = _frame(nodes)
    out = HierarchicalReconciliation(reconcilers=[rec]).reconcile(
        Y_hat_df=y_hat, tags=tags, S_df=s_df, Y_df=y_df, level=levels or None, intervals_method="normality")
    col = next(c for c in out.columns if c.startswith("selected/") and "-lo-" not in c and "-hi-" not in c)
    res: dict[str, dict[str, Any]] = {}
    for uid, g in out.groupby("unique_id", sort=False):
        g = g.sort_values("ds")
        f: dict[str, Any] = {"mean": g[col].to_numpy(dtype=float)}
        if levels:
            f["lo"] = {str(lv): g[_lo(col, lv)].to_numpy(dtype=float) for lv in levels}
            f["hi"] = {str(lv): g[_hi(col, lv)].to_numpy(dtype=float) for lv in levels}
        res[str(uid)] = f
    # Coherence: every total equals the sum of its leaves.
    bottom = [c for c in s_df.columns if c != "unique_id"]
    smat = s_df.set_index("unique_id")[bottom]
    worst = 0.0
    for uid in smat.index:
        parts = [b for b, w in zip(bottom, smat.loc[uid].to_numpy(), strict=True) if w]
        total = sum(res[b]["mean"] for b in parts)
        scale = max(1.0, float(np.max(np.abs(total))))
        worst = max(worst, float(np.max(np.abs(res[uid]["mean"] - total))) / scale)
    return res, {
        "method": s.reconcile_method, "done": True, "dimension_ids": rdims, "series": len(nodes),
        "totals": sum(1 for n in nodes if n.leaf is None), "levels": len(tags),
        "coherent": worst < 1e-6, "largest_relative_difference": worst,
        "intervals": bool(levels), "version": library.catalogue()["reconciliation"][0]["version"],
    }
