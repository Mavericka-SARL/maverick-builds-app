"""Custom methods (stage 5d) in the engine, with a stand-in for the sandbox's
socket: the code and each series' history under an opaque id go to the
sandbox, nothing else; its answer is the forecast; a refusal fails that
method alone; a test job says how the code did."""

from __future__ import annotations

import numpy as np
import pytest

from mvx_forecasting import jobs, library
from mvx_forecasting.forecast import forecast

from test_forecast import FakeRun, base_input, by_key, history_frame, make_read

CODE = "def forecast(series, horizon, season_length, levels):\n    return [{'mean': [y[-1]] * horizon} for y in series]\n"
SPEC = {"custom_last": {"name": "Last value (custom)", "version": 2, "version_text": "custom:custom_last@v2+code.abc",
                        "code": CODE, "timeout_seconds": 5, "memory_mb": 256, "max_horizon": 12, "min_history": 4,
                        "levels": [], "backtest": True}}


@pytest.fixture
def sandbox(monkeypatch):
    calls: list[dict] = []

    def fake(req: dict) -> dict:
        calls.append(req)
        if "refuse" in req["code"]:
            return {"ok": False, "kind": "refused", "error": "the network is not reachable from a custom method"}
        return {"ok": True, "series": [{"id": s["id"], "mean": [s["values"][-1]] * req["horizon"]} for s in req["series"]], "ms": 5}

    monkeypatch.setattr(library, "sandbox_available", lambda: True)
    monkeypatch.setattr(library, "sandbox_call", fake)
    yield calls
    for mid in list(library.CUSTOM):
        library.CUSTOM.pop(mid, None)
        library.METHODS.pop(mid, None)


def test_custom_forecasts_are_the_sandbox_answer(sandbox):
    read = make_read()
    res = forecast(FakeRun(base_input(methods=["custom_last"], validation={"windows": 2, "step": 6}, custom_methods=SPEC), read))
    hist = history_frame(read)
    got = by_key(res)
    for k in hist["unique_id"].unique():
        y = hist[hist["unique_id"] == k].sort_values("ds")["y"].tolist()
        assert got[k]["forecasts"]["custom_last"]["mean"] == pytest.approx([y[-1]] * 6)
        assert "custom_last" in got[k]["scores"]
    assert all(c["code"] == CODE and all(set(s) == {"id", "values"} for s in c["series"]) for c in sandbox)
    assert res["provenance"]["custom_calls"]["custom_last"]["calls"] == len(sandbox)
    assert next(m for m in res["methods"] if m["id"] == "custom_last")["version"] == "custom:custom_last@v2+code.abc"


def test_a_refusal_fails_that_method_alone(sandbox):
    spec = {"custom_last": {**SPEC["custom_last"], "code": CODE + "# refuse\n"}}
    res = forecast(FakeRun(base_input(methods=["auto_ets", "custom_last"], validation={"windows": 0}, custom_methods=spec), make_read()))
    m = {x["id"]: x for x in res["methods"]}
    assert "network is not reachable" in m["custom_last"]["failed"] and m["auto_ets"]["series"] > 0


def test_a_test_job_says_how_the_code_did(sandbox):
    run = FakeRun({"custom": {"code": CODE, "version": 3, "levels": [], "min_history": 4}, "horizon": 6}, {})
    res = jobs.custom_test(run)
    assert res["passed"] and res["version"] == 3 and sandbox[-1]["horizon"] == 6 and len(sandbox[-1]["series"]) == 3
    run = FakeRun({"custom": {"code": CODE + "# refuse\n", "version": 3}, "horizon": 6}, {})
    res = jobs.custom_test(run)
    assert not res["passed"] and res["error_kind"] == "refused"
