"""Remote methods (stage 5c) against a stand-in for the gateway's call: the
engine sends each series' history under an opaque id and nothing else of the
model, in batches of the registration's size; it uses the answer as given,
backtests it on the same windows as the other methods, and a wrong answer
fails that method alone."""

from __future__ import annotations

import numpy as np
import pytest

from mvx_forecasting import library
from mvx_forecasting.forecast import forecast

from test_forecast import FakeRun, base_input, by_key, history_frame, make_read

SPEC = {"remote_drift": {"name": "Drift (remote)", "version": 3, "version_text": "remote:remote_drift@v3+mvx-forecast/1",
                         "provider": "Example Analytics", "max_series_per_call": 4, "max_horizon": 12, "min_history": 12,
                         "levels": [80], "backtest": True}}


def drift(values: list[float], h: int) -> list[float]:
    y = np.array(values, dtype=float)
    slope = (y[-1] - y[0]) / (len(y) - 1)
    return [float(y[-1] + slope * (k + 1)) for k in range(h)]


class RemoteRun(FakeRun):
    def __init__(self, inp: dict, read: dict, broken: bool = False):
        super().__init__(inp, read)
        self.calls: list[dict] = []
        self.broken = broken

    def remote(self, method: str, payload: dict) -> dict:
        self.calls.append(payload)
        out = []
        for s in payload["series"]:
            mean = drift(s["values"], payload["horizon"])
            if self.broken:
                mean = mean[:-1]
            out.append({"id": s["id"], "mean": mean, "lo": {"80": [m - 5 for m in mean]}, "hi": {"80": [m + 5 for m in mean]}})
        return {"series": out}


@pytest.fixture(autouse=True)
def forget_remote():
    yield
    for mid in list(library.REMOTE):
        library.REMOTE.pop(mid, None)
        library.METHODS.pop(mid, None)


# Requirements: DEP-04, SEC-03
def test_remote_forecasts_are_the_answer_and_nothing_but_history_leaves():
    read = make_read()
    run = RemoteRun(base_input(methods=["remote_drift"], levels=[80], validation={"windows": 2, "step": 6},
                               remote_methods=SPEC), read)
    res = forecast(run)
    hist = history_frame(read)
    got = by_key(res)
    for k in sorted(hist["unique_id"].unique()):
        y = hist[hist["unique_id"] == k].sort_values("ds")["y"].tolist()
        f = got[k]["forecasts"]["remote_drift"]
        assert f["mean"] == pytest.approx(drift(y, 6)) and f["lo"]["80"] == pytest.approx([m - 5 for m in drift(y, 6)])
        assert "remote_drift" in got[k]["scores"]
    sent = [s for c in run.calls for s in c["series"]]
    assert all(set(s) == {"id", "values"} and s["id"].startswith("s") for s in sent)
    assert all(len(c["series"]) <= 4 for c in run.calls)
    codes = {c for k in hist["unique_id"].unique() for c in k.split("|")}
    blob = str(run.calls)
    assert not any(f"'{c}'" in blob for c in codes)  # no member code went out
    m = next(x for x in res["methods"] if x["id"] == "remote_drift")
    assert m["version"] == "remote:remote_drift@v3+mvx-forecast/1"
    assert res["provenance"]["remote_calls"]["remote_drift"]["calls"] == len(run.calls)


def test_a_wrong_answer_fails_that_method_alone():
    res = forecast(RemoteRun(base_input(methods=["auto_ets", "remote_drift"], validation={"windows": 0}, remote_methods=SPEC),
                             make_read(), broken=True))
    m = {x["id"]: x for x in res["methods"]}
    assert "failed" in m["remote_drift"] and "not 6 numbers" in m["remote_drift"]["failed"]
    assert m["auto_ets"]["series"] > 0


def test_a_remote_method_not_backtested_is_said_so():
    spec = {"remote_drift": {**SPEC["remote_drift"], "backtest": False}}
    run = RemoteRun(base_input(methods=["auto_ets", "remote_drift"], validation={"windows": 2}, remote_methods=spec), make_read())
    res = forecast(run)
    assert "not_backtested" in {i["code"] for i in res["issues"]}
    # The forecast only, 4 series a call: no backtest window was sent.
    assert all(c["horizon"] == 6 for c in run.calls) and len(run.calls) == -(-len(res["series"]) // 4)
