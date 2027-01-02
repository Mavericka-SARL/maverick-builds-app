"""Custom methods that run in the AI provider's sandbox (D19), against a
stand-in for the gateway's call: no sandbox is needed here, the series leave
under opaque ids with their history and nothing else of the model, a hundred
a call, the answer is used as given, and the method and the run say it is
not reproducible."""

from __future__ import annotations

import pytest

from mvx_forecasting import library
from mvx_forecasting.forecast import forecast

from test_forecast import FakeRun, base_input, by_key, history_frame, make_read
from test_remote import drift

SPEC = {"custom_drift": {"name": "Drift (at the provider)", "version": 1, "version_text": "custom:custom_drift@v1",
                         "code": "def forecast(series, horizon, season_length, levels):\n    return []\n",
                         "max_horizon": 12, "min_history": 12, "levels": [], "backtest": True, "runs_in": "provider"}}


class ProviderRun(FakeRun):
    def __init__(self, inp: dict, read: dict):
        super().__init__(inp, read)
        self.calls: list[dict] = []

    def provider(self, method: str, payload: dict) -> dict:
        self.calls.append(payload)
        return {"series": [{"id": s["id"], "mean": drift(s["values"], payload["horizon"])} for s in payload["series"]],
                "provider": "OpenAI", "reproducible": False}


@pytest.fixture(autouse=True)
def forget_custom(monkeypatch):
    monkeypatch.setattr(library, "sandbox_available", lambda: False)
    yield
    for mid in list(library.CUSTOM):
        library.CUSTOM.pop(mid, None)
        library.METHODS.pop(mid, None)


# Requirements: FCT-01
def test_provider_forecasts_are_the_answer_and_say_they_are_not_reproducible():
    read = make_read()
    run = ProviderRun(base_input(methods=["custom_drift"], validation={"windows": 2, "step": 6}, custom_methods=SPEC), read)
    res = forecast(run)
    hist = history_frame(read)
    got = by_key(res)
    for k in sorted(hist["unique_id"].unique()):
        y = hist[hist["unique_id"] == k].sort_values("ds")["y"].tolist()
        assert got[k]["forecasts"]["custom_drift"]["mean"] == pytest.approx(drift(y, 6))
    sent = [s for c in run.calls for s in c["series"]]
    assert sent and all(set(s) == {"id", "values"} and s["id"].startswith("s") for s in sent)
    assert all(len(c["series"]) <= 100 for c in run.calls)
    codes = {c for k in hist["unique_id"].unique() for c in k.split("|")}
    assert not any(f"'{c}'" in str(run.calls) for c in codes)  # no member code went out
    m = next(x for x in res["methods"] if x["id"] == "custom_drift")
    assert m["reproducible"] is False and m["runs_at"] == "the AI provider"
    calls = res["provenance"]["provider_calls"]["custom_drift"]
    assert calls["calls"] == len(run.calls) and calls["reproducible"] is False and calls["provider"] == "OpenAI"
