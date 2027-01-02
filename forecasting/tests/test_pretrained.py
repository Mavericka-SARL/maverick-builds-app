"""The pretrained method (stage 5b): Chronos-Bolt small, only where the
forecasting-pretrained image put its weights. Its forecasts and backtest
errors are Chronos's own, called directly; it gives the 80% interval only,
and says so when 95% is asked for. Skipped in the core image."""

from __future__ import annotations

import logging
import os
import subprocess
import sys

import numpy as np
import pytest

from mvx_forecasting import library
from mvx_forecasting.forecast import forecast

pytestmark = pytest.mark.skipif(not library.chronos_available(), reason="the core image has no pretrained methods")

from test_forecast import HISTORY, FakeRun, base_input, by_key, history_frame, make_read  # noqa: E402


def direct(contexts: list[np.ndarray], h: int, quantiles: list[float]) -> np.ndarray:
    import torch
    from chronos import BaseChronosPipeline

    # On the device the engine uses: a GPU's float32 is not the CPU's to 1e-6.
    on = "cuda" if library.runs_on()["device"] == "gpu" else "cpu"
    pipe = BaseChronosPipeline.from_pretrained(library.CHRONOS_DIR, device_map=on, dtype=torch.float32)
    q, _ = pipe.predict_quantiles([torch.tensor(c, dtype=torch.float32) for c in contexts], prediction_length=h,
                                  quantile_levels=quantiles)
    return q.numpy().astype(float)


# Requirements: LIB-02, LIB-03
def test_the_library_lists_it_with_its_weights():
    cat = library.catalogue()
    m = next(x for x in cat["methods"] if x["id"] == "chronos_bolt_small")
    assert m["category"] == "pretrained" and m["capabilities"]["interval_levels"] == [80]
    assert f"chronos-bolt-small=={library.chronos_revision()[:12]}+adapter." in m["version"] and m["requires_engine"] == "pretrained"
    assert cat["engine"]["packages"]["chronos-bolt-small"] == library.chronos_revision()


# Requirements: FCT-03, LIB-01
def test_forecasts_and_intervals_are_chronos_called_directly():
    read = make_read()
    res = forecast(FakeRun(base_input(methods=["chronos_bolt_small"], levels=[80, 95], validation={"windows": 0}), read))
    hist = history_frame(read)
    keys = sorted(hist["unique_id"].unique())
    contexts = [hist[hist["unique_id"] == k].sort_values("ds")["y"].to_numpy(dtype=float) for k in keys]
    q = direct(contexts, 6, [0.1, 0.5, 0.9])
    got = by_key(res)
    for i, k in enumerate(keys):
        f = got[k]["forecasts"]["chronos_bolt_small"]
        assert np.allclose(f["mean"], q[i, :, 1], rtol=0, atol=1e-6), k
        assert np.allclose(f["lo"]["80"], q[i, :, 0], rtol=0, atol=1e-6) and np.allclose(f["hi"]["80"], q[i, :, 2], rtol=0, atol=1e-6)
        assert "95" not in f["lo"]
    codes = {i["code"] for i in res["issues"]}
    assert "unsupported_capability" in codes


def test_backtest_errors_are_chronos_on_the_held_out_windows():
    read = make_read()
    res = forecast(FakeRun(base_input(methods=["chronos_bolt_small"], validation={"windows": 2, "step": 6}), read))
    hist = history_frame(read)
    k = sorted(hist["unique_id"].unique())[0]
    y = hist[hist["unique_id"] == k].sort_values("ds")["y"].to_numpy(dtype=float)
    assert len(y) == HISTORY
    errors = []
    for w in range(2):
        cut = len(y) - 6 - (1 - w) * 6
        pred = direct([y[:cut]], 6, [0.5])[0, :, 0]
        errors.extend(pred - y[cut: cut + 6])
    e = np.array(errors)
    score = by_key(res)[k]["scores"]["chronos_bolt_small"]
    assert score["mae"] == pytest.approx(float(np.mean(np.abs(e))), rel=1e-6)
    assert score["bias"] == pytest.approx(float(np.mean(e)), rel=1e-6, abs=1e-6)


# Requirements: LIB-02, DEP-04
def test_its_version_is_the_same_in_the_cpu_and_the_gpu_image():
    """Its version names torch's public release (2.16.0, not 2.16.0+cpu), so
    the CPU and the GPU image offer one version of it and a pin holds on
    both; the build is in the engine's packages, CUDA's in the GPU image."""
    cat = library.catalogue()
    m = next(x for x in cat["methods"] if x["id"] == "chronos_bolt_small")
    torch_version = cat["engine"]["packages"]["torch"]
    assert f"torch=={torch_version.split('+')[0]};" in m["version"] and "+cpu" not in m["version"]
    assert ("cuda" in cat["engine"]["packages"]) == bool(library.cuda_build())
    assert "device" not in m["parameters"]


# Requirements: LIB-03, DEP-04
def test_a_run_records_where_the_pretrained_model_ran():
    res = forecast(FakeRun(base_input(methods=["chronos_bolt_small"], validation={"windows": 0}), make_read()))
    assert res["provenance"]["pretrained_on"] == library.runs_on()
    assert res["provenance"]["pretrained_on"]["device"] in ("cpu", "gpu")
    plain = forecast(FakeRun(base_input(methods=["seasonal_naive"], validation={"windows": 0}), make_read()))
    assert "pretrained_on" not in plain["provenance"]


# Requirements: DEP-04
def test_the_engine_says_when_it_starts_where_the_model_runs(monkeypatch):
    import torch

    monkeypatch.setattr(torch.cuda, "get_device_name", lambda i=0: "Test GPU")
    cases = [
        ("auto", True, "13.2", logging.INFO, "runs on the GPU: Test GPU (CUDA 13.2)"),
        ("auto", False, None, logging.INFO, "runs on the CPU"),
        ("auto", False, "13.2", logging.WARNING, "built for CUDA 13.2, but no GPU is visible"),
        ("gpu", False, "13.2", logging.WARNING, "MVX_DEVICE=gpu, but no GPU is visible"),
        ("gpu", False, None, logging.WARNING, "built for the CPU only"),
        ("cpu", True, "13.2", logging.INFO, "runs on the CPU"),
    ]
    try:
        for want, visible, built, level, says in cases:
            monkeypatch.setenv("MVX_DEVICE", want)
            monkeypatch.setattr(library, "cuda_available", lambda v=visible: v)
            monkeypatch.setattr(library, "cuda_build", lambda b=built: b)
            library.device.cache_clear()
            got = library.device_note()
            assert got is not None and got[0] == level and says in got[1], (want, visible, built, got)
    finally:
        library.device.cache_clear()


def test_the_gpu_check_says_what_it_finds():
    """python -m mvx_forecasting.gpucheck: without a GPU it forecasts on the
    CPU and says why the GPU is not used (exit 1); with one, the GPU's
    forecasts are the CPU's (exit 0)."""
    env = {**os.environ, "JOB_MEMORY_MB": os.environ.get("JOB_MEMORY_MB", "2048")}
    r = subprocess.run([sys.executable, "-m", "mvx_forecasting.gpucheck"], capture_output=True, text=True, env=env, timeout=900)
    if library.cuda_build() is None:
        assert r.returncode == 1 and "built for the CPU only" in r.stdout, r.stdout + r.stderr
    elif not library.cuda_available():
        assert r.returncode == 1, r.stdout + r.stderr
        assert "Chronos-Bolt on the CPU: 200 series" in r.stdout and "No GPU is visible" in r.stdout
    else:
        assert r.returncode == 0 and "the GPU works for this engine" in r.stdout, r.stdout + r.stderr
