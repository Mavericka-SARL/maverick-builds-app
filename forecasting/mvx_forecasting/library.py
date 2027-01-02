"""The method library (LIB-01, LIB-02): what the engine offers, and how each
method is called.

Every caller discovers these through the gateway (GET /api/forecasting/methods),
which keeps what the running workers report with their claims. A method here
is an adapter around an open-source package: its id, version and package
version go into every result that used it, so a job stays traceable to the
code that produced it.

The optimisation solvers (HiGHS, CP-SAT) are listed with them (stage 5a);
remote, pretrained and custom methods follow in the rest of stage 5.
"""

from __future__ import annotations

import functools
import importlib.util
import logging
import os
import platform
from dataclasses import dataclass, field
from importlib.metadata import PackageNotFoundError
from importlib.metadata import version as package_version
from typing import Any, Callable

from . import __version__

# The adapters' own version: it changes when an adapter calls its package
# differently, so a result names exactly how it was made.
ADAPTER_VERSION = "1"

# The default LightGBM settings: fixed, so a forecast can be repeated exactly.
LIGHTGBM_PARAMS: dict[str, Any] = {
    "n_estimators": 200,
    "learning_rate": 0.05,
    "num_leaves": 31,
    "min_child_samples": 10,
    "random_state": 0,
    "deterministic": True,
    "force_row_wise": True,
    "n_jobs": 1,
    "verbosity": -1,
}


def _pkg(name: str) -> str:
    try:
        return package_version(name)
    except PackageNotFoundError:
        return ""


def _public(version: str) -> str:
    """A package's version without its local label: torch's "2.16.0+cpu" and
    its CUDA build's "2.16.0" are the same release. An algorithm's version is
    made of public versions, so the CPU and the GPU image offer the same
    version of it; the build each run used is in its record (packages,
    device)."""
    return version.split("+", 1)[0]


@dataclass(frozen=True)
class Method:
    id: str
    name: str
    category: str  # baseline | statistical | machine_learning
    package: str
    licence: str
    source: str
    description: str
    # Whether the method gives prediction intervals; a method without them
    # reports so.
    intervals: bool
    # Covariates: takes other metrics as features.
    covariates: bool
    # Learns across all series at once (global), or one series at a time.
    global_model: bool
    # Suited to series with many zero periods.
    intermittent: bool
    # The fewest periods of history the method itself can use.
    min_history: Callable[[int, int], int]
    min_history_rule: str
    cost: str
    # Among the candidates when a job names none.
    default: bool
    parameters: dict[str, Any] = field(default_factory=dict)
    # How the intervals are made: native (the model's own) or conformal (from
    # the method's errors on held-out windows).
    interval_kind: str = "native"
    # Other packages whose version the results depend on.
    also: tuple[str, ...] = ()
    # The interval levels it can give (None: any asked for).
    levels: tuple[int, ...] | None = None
    # A remote method's version, as its registration names it.
    version_text: str = ""

    def describe(self) -> dict[str, Any]:
        return {
            "id": self.id,
            "name": self.name,
            "category": self.category,
            "description": self.description,
            # A pretrained method's weights are part of its version, as a
            # package at its commit.
            "version": self.version_text or (";".join([f"{p}=={_public(_pkg(p))}" for p in (self.package, *self.also)]
                                + ([f"chronos-bolt-small=={chronos_revision()[:12]}"] if self.category == "pretrained" else []))
            + f"+adapter.{ADAPTER_VERSION}"),
            "package": self.package,
            "package_version": _pkg(self.package),
            "adapter_version": ADAPTER_VERSION,
            "licence": self.licence,
            "source": self.source,
            "runtime": "local",
            "owner": "built-in",
            "credential_ref": None,
            **({"requires_engine": "pretrained", "accelerated": True} if self.category == "pretrained" else {}),
            "scopes": ["forecast"],
            "status": "enabled",
            "default_candidate": self.default,
            "capabilities": {
                "intervals": self.interval_kind if self.intervals else "none",
                "covariates": self.covariates,
                "global": self.global_model,
                "intermittent": self.intermittent,
                "min_history": self.min_history_rule,
                **({"interval_levels": list(self.levels)} if self.levels else {}),
            },
            "input_schema": {
                "series": "one numeric value per period, oldest first, without gaps",
                "season_length": "integer ≥ 1",
                "horizon": "integer ≥ 1",
                **({"covariates": "per period, known for every period forecast"} if self.covariates else {}),
            },
            "output_schema": {
                "mean": "one value per period forecast",
                **({"intervals": "lower and upper bound per level asked for"} if self.intervals else {}),
            },
            "parameters": self.parameters,
            "resources": {"cost": self.cost},
        }


METHODS: dict[str, Method] = {
    m.id: m
    for m in [
        Method(
            id="naive", name="Naive", category="baseline", package="statsforecast", licence="Apache-2.0",
            source="https://github.com/Nixtla/statsforecast",
            description="Every period forecast is the last value seen.",
            intervals=True, covariates=False, global_model=False, intermittent=False,
            min_history=lambda s, h: 1, min_history_rule="1 period", cost="negligible", default=False,
        ),
        Method(
            id="seasonal_naive", name="Seasonal naive", category="baseline", package="statsforecast",
            licence="Apache-2.0", source="https://github.com/Nixtla/statsforecast",
            description="Each period forecast is the value one season earlier: the baseline every result is compared with.",
            intervals=True, covariates=False, global_model=False, intermittent=False,
            min_history=lambda s, h: max(1, s), min_history_rule="1 season", cost="negligible", default=True,
        ),
        Method(
            id="moving_average", name="Moving average", category="baseline", package="statsforecast",
            licence="Apache-2.0", source="https://github.com/Nixtla/statsforecast",
            description="The average of the last 3 periods, for every period forecast.",
            intervals=False, covariates=False, global_model=False, intermittent=False,
            min_history=lambda s, h: 3, min_history_rule="3 periods", cost="negligible", default=False,
            parameters={"window_size": 3},
        ),
        Method(
            id="auto_ets", name="Exponential smoothing (AutoETS)", category="statistical", package="statsforecast",
            licence="Apache-2.0", source="https://github.com/Nixtla/statsforecast",
            description="Error, trend and seasonality chosen per series by information criterion.",
            intervals=True, covariates=False, global_model=False, intermittent=False,
            min_history=lambda s, h: 3, min_history_rule="3 periods; seasonality from 2 seasons", cost="about 10 ms per series",
            default=True, parameters={"model": "ZZZ"},
        ),
        Method(
            id="auto_theta", name="Theta (AutoTheta)", category="statistical", package="statsforecast",
            licence="Apache-2.0", source="https://github.com/Nixtla/statsforecast",
            description="The theta method, its variant chosen per series.",
            intervals=True, covariates=False, global_model=False, intermittent=False,
            min_history=lambda s, h: 3, min_history_rule="3 periods; seasonality from 2 seasons", cost="about 10 ms per series",
            default=True, parameters={"decomposition_type": "multiplicative"},
        ),
        Method(
            id="auto_arima", name="ARIMA (AutoARIMA)", category="statistical", package="statsforecast",
            licence="Apache-2.0", source="https://github.com/Nixtla/statsforecast",
            description="ARIMA orders chosen per series by stepwise search. Slow on many series, so not a default candidate.",
            intervals=True, covariates=False, global_model=False, intermittent=False,
            min_history=lambda s, h: 3, min_history_rule="3 periods; seasonality from 2 seasons", cost="about 120 ms per series",
            default=False,
        ),
        Method(
            id="croston", name="Croston (optimised)", category="statistical", package="statsforecast",
            licence="Apache-2.0", source="https://github.com/Nixtla/statsforecast",
            description="For irregular demand: the size of the non-zero periods and the gaps between them, each smoothed.",
            intervals=False, covariates=False, global_model=False, intermittent=True,
            min_history=lambda s, h: 2, min_history_rule="2 periods", cost="negligible", default=False,
        ),
        Method(
            id="lightgbm", name="Gradient boosting (LightGBM)", category="machine_learning", package="lightgbm",
            licence="MIT", source="https://github.com/microsoft/LightGBM (through Nixtla mlforecast, Apache-2.0)",
            description=(
                "One model learnt across all series from their recent values (lags 1 and one season, "
                "the mean of the last 3), the position in the season and any features."
            ),
            intervals=True, covariates=True, global_model=True, intermittent=False,
            min_history=lambda s, h: max(1, s) + 3, min_history_rule="1 season + 3 periods; intervals need 2 horizons more",
            cost="about 1 ms per series", default=False,
            parameters={**LIGHTGBM_PARAMS, "lags": ["1", "season_length"], "rolling_mean_of_lag_1": 3,
                        "intervals": "conformal, 2 windows of the horizon"},
            interval_kind="conformal", also=("mlforecast",),
        ),
    ]
}

# Pretrained methods (stage 5b): only in the forecasting-pretrained image,
# whose weights come in at build time (forecasting/Dockerfile.pretrained);
# nothing is downloaded when a job runs (LIB-03).
PRETRAINED_DIR = os.environ.get("MVX_PRETRAINED_DIR", "/opt/models")
CHRONOS_DIR = os.path.join(PRETRAINED_DIR, "chronos-bolt-small")


def chronos_available() -> bool:
    return os.path.isfile(os.path.join(CHRONOS_DIR, "config.json")) and importlib.util.find_spec("chronos") is not None


def chronos_revision() -> str:
    try:
        return open(os.path.join(CHRONOS_DIR, "REVISION")).read().strip()
    except OSError:
        return ""


CHRONOS = Method(
    id="chronos_bolt_small", name="Chronos-Bolt (small)", category="pretrained", package="chronos-forecasting",
    licence="Apache-2.0 (package and weights)", source="https://huggingface.co/amazon/chronos-bolt-small",
    description=(
        "A pretrained time-series model (Amazon, about 48 million parameters): it forecasts each series from its own "
        "history without being trained on it. The forecast is its median; the 80% interval its 10% and 90% quantiles."
    ),
    intervals=True, covariates=False, global_model=False, intermittent=False,
    min_history=lambda s, h: 8, min_history_rule="8 periods", cost="about 6 ms per series on one CPU",
    default=False, parameters={"quantiles": [0.1, 0.5, 0.9], "context": "the series' whole history, up to 2,048 periods"},
    also=("torch",), levels=(80,),
)
if chronos_available():
    METHODS[CHRONOS.id] = CHRONOS


def cuda_available() -> bool:
    """Whether this process sees a CUDA GPU (never true without torch)."""
    try:
        import torch
    except ImportError:
        return False
    return bool(torch.cuda.is_available())


@functools.lru_cache(maxsize=1)
def device() -> str:
    """What this worker says it runs on, for the gateway's routing (DEP-04):
    "gpu" or "cpu". MVX_DEVICE=auto (the default) looks for a CUDA GPU;
    MVX_DEVICE=gpu or cpu says so outright (a CPU worker labelled gpu runs on
    the CPU; the label only routes jobs to it)."""
    want = (os.environ.get("MVX_DEVICE", "auto") or "auto").strip().lower()
    if want in ("gpu", "cpu"):
        return want
    return "gpu" if cuda_available() else "cpu"


def cuda_build() -> str | None:
    """The CUDA version this process's torch is built for ("13.2" in the GPU
    image), or None: the CPU build, or no torch. Asks nothing of a GPU."""
    try:
        import torch
    except ImportError:
        return None
    return getattr(torch.version, "cuda", None) or None


def runs_on() -> dict[str, Any]:
    """Where this process runs the pretrained model, for a run's record: on
    the GPU, which one and with which CUDA; otherwise the CPU."""
    if device() == "gpu" and cuda_available():
        import torch

        return {"device": "gpu", "gpu": torch.cuda.get_device_name(0), "cuda": torch.version.cuda}
    return {"device": "cpu"}


def device_note() -> tuple[int, str] | None:
    """What an engine with the pretrained model says when it starts (a
    logging level and a line): where the model runs, and why not on a GPU
    when the image or MVX_DEVICE expected one. None without the model."""
    if CHRONOS.id not in METHODS:
        return None
    want = (os.environ.get("MVX_DEVICE", "auto") or "auto").strip().lower()
    built = cuda_build()
    if device() == "gpu" and cuda_available():
        import torch

        return logging.INFO, f"the pretrained model runs on the GPU: {torch.cuda.get_device_name(0)} (CUDA {built})"
    if want == "gpu":
        return logging.WARNING, ("MVX_DEVICE=gpu, but no GPU is visible: this engine takes the pretrained model's jobs "
                                 "and runs them on the CPU" + ("" if built else " (this image is built for the CPU only)"))
    if built and want != "cpu":
        return logging.WARNING, (f"this image is built for CUDA {built}, but no GPU is visible: the pretrained model "
                                 "runs on the CPU. To see why: python -m mvx_forecasting.gpucheck")
    return logging.INFO, "the pretrained model runs on the CPU"


@functools.lru_cache(maxsize=1)
def chronos_pipeline() -> Any:
    """The Chronos-Bolt pipeline, loaded once per job process, offline: on the
    GPU when this worker has one, otherwise on the CPU."""
    import torch
    from chronos import BaseChronosPipeline

    torch.set_num_threads(int(os.environ.get("OMP_NUM_THREADS", "1") or 1))
    on = "cuda" if device() == "gpu" and cuda_available() else "cpu"
    return BaseChronosPipeline.from_pretrained(CHRONOS_DIR, device_map=on, dtype=torch.float32)


# Remote methods (stage 5c): a tenant's registrations, described in the job's
# input by the gateway, which alone calls them (the engine asks it, through
# Run.remote). Registered here for the job's own process.
REMOTE_PROTOCOL = "mvx-forecast/1"
REMOTE: dict[str, dict[str, Any]] = {}


def register_remote(specs: dict[str, Any]) -> None:
    for mid, sp in (specs or {}).items():
        if not mid.startswith("remote_"):
            continue
        n = int(sp.get("min_history") or 12)
        levels = tuple(int(x) for x in sp.get("levels") or ())
        REMOTE[mid] = sp
        METHODS[mid] = Method(
            id=mid, name=str(sp.get("name") or mid), category="remote", package="remote", licence="",
            source=str(sp.get("provider") or ""), description=f"A remote algorithm of {sp.get('provider') or 'another service'}",
            intervals=bool(levels), covariates=False, global_model=False, intermittent=False,
            min_history=lambda s, h, n=n: n, min_history_rule=f"{n} periods", cost="remote", default=False,
            levels=levels or None, version_text=str(sp.get("version_text") or f"remote:{mid}"),
        )


# Custom methods (stage 5d): a tenant's own code, run in the sandbox container
# (forecasting/mvx_sandbox) that this engine reaches on a Unix socket, on a
# self-hosted server whose operator allowed it (D3). Described, code
# included, in the job's input by the gateway.
SANDBOX_SOCKET = os.environ.get("SANDBOX_SOCKET", "")
CUSTOM: dict[str, dict[str, Any]] = {}


def sandbox_available() -> bool:
    import stat

    try:
        return bool(SANDBOX_SOCKET) and stat.S_ISSOCK(os.stat(SANDBOX_SOCKET).st_mode)
    except OSError:
        return False


def sandbox_call(req: dict[str, Any]) -> dict[str, Any]:
    """One call of the sandbox: a request, its answer (length-prefixed JSON)."""
    import json
    import socket
    import struct

    raw = json.dumps(req).encode()
    with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as s:
        s.settimeout(float(req.get("timeout_seconds") or 30) + 30)
        s.connect(SANDBOX_SOCKET)
        s.sendall(struct.pack(">I", len(raw)) + raw)
        head = b""
        while len(head) < 4:
            chunk = s.recv(4 - len(head))
            if not chunk:
                raise ConnectionError("the sandbox closed the connection")
            head += chunk
        (n,) = struct.unpack(">I", head)
        body = bytearray()
        while len(body) < n:
            chunk = s.recv(min(1 << 20, n - len(body)))
            if not chunk:
                raise ConnectionError("the sandbox closed the connection")
            body += chunk
    return json.loads(bytes(body))


def register_custom(specs: dict[str, Any]) -> None:
    for mid, sp in (specs or {}).items():
        if not mid.startswith("custom_"):
            continue
        n = int(sp.get("min_history") or 12)
        levels = tuple(int(x) for x in sp.get("levels") or ())
        CUSTOM[mid] = sp
        at_provider = sp.get("runs_in") == "provider"
        METHODS[mid] = Method(
            id=mid, name=str(sp.get("name") or mid), category="custom", package="custom", licence="",
            source="the tenant's own code",
            description=("A custom algorithm: the tenant's own code, run in the AI provider's sandbox (not reproducible)"
                         if at_provider else "A custom algorithm: the tenant's own code, run in the sandbox"),
            intervals=bool(levels), covariates=False, global_model=False, intermittent=False,
            min_history=lambda s, h, n=n: n, min_history_rule=f"{n} periods", cost="custom", default=False,
            levels=levels or None, version_text=str(sp.get("version_text") or f"custom:{mid}"),
        )


RECONCILIATION: dict[str, dict[str, Any]] = {
    "bottom_up": {"name": "Bottom-up", "description": "Totals are the sums of the leaves' forecasts.", "class": "BottomUp"},
    "min_trace_ols": {
        "name": "MinTrace (OLS)",
        "description": "Every level's forecast adjusted the least, by ordinary least squares, so the totals add up.",
        "class": "MinTrace", "method": "ols",
    },
    "min_trace_wls_struct": {
        "name": "MinTrace (structural)",
        "description": "As MinTrace (OLS), weighting each series by how many leaves it sums.",
        "class": "MinTrace", "method": "wls_struct",
    },
}


# The optimisation solvers (stage 5): id → what the catalogue says of each.
SOLVERS: dict[str, dict[str, Any]] = {
    "highs": {
        "name": "HiGHS",
        "description": "Linear and mixed-integer programming: continuous or whole-number decisions, a linear objective "
                       "and linear limits. Proves a plan optimal, or reports the best found and its gap at the time limit.",
        "package": "highspy", "licence": "MIT", "source": "https://github.com/ERGO-Code/HiGHS",
        "abilities": "continuous and whole-number decisions; proven optimal or gap at the time limit",
        "needs_upper_bound": False, "whole_numbers_only": False,
        "version": lambda: f"highspy=={_pkg('highspy')}+adapter.{ADAPTER_VERSION}",
    },
    "cp_sat": {
        "name": "CP-SAT (OR-Tools)",
        "description": "Constraint programming over whole numbers: every decision is whole and bounded; coefficients and "
                       "bounds are counted in hundredths.",
        "package": "ortools", "licence": "Apache-2.0", "source": "https://github.com/google/or-tools",
        "abilities": "whole-number decisions with lower and upper bounds; proven optimal or gap at the time limit",
        "needs_upper_bound": True, "whole_numbers_only": True,
        "version": lambda: f"ortools=={_pkg('ortools')}+adapter.{ADAPTER_VERSION}",
    },
}

# The accuracy figures a backtest scores each method by, per series: the ids
# its results carry (forecast._scores), and what people read. A save may keep
# any of them in a metric (D20); the console and the gateway take this list
# from the catalogue, so a figure added here is offered everywhere.
ACCURACY: dict[str, tuple[str, str]] = {
    "mape": ("MAPE", "mean absolute percentage error: each error over its actual, averaged (actuals of 0 left out)"),
    "wape": ("WAPE", "weighted absolute percentage error: the absolute errors over the actual total"),
    "mae": ("MAE", "mean absolute error, in the metric's own unit"),
    "rmse": ("RMSE", "root mean squared error: large errors count more"),
    "bias": ("Bias", "mean error, in the metric's own unit: above 0, forecasts too high"),
}


def baseline_for(season_length: int) -> str:
    """The baseline every result shows: seasonal naive when there is a season."""
    return "seasonal_naive" if season_length > 1 else "naive"


def default_candidates() -> list[str]:
    return [m.id for m in METHODS.values() if m.default]


def catalogue() -> dict[str, Any]:
    """What the engine offers, as the gateway keeps it."""
    packages = {p: _pkg(p) for p in ("statsforecast", "mlforecast", "lightgbm", "hierarchicalforecast", "highspy", "ortools",
                                     "numpy", "pandas")}
    if CHRONOS.id in METHODS:
        packages.update({"chronos-forecasting": _pkg("chronos-forecasting"), "torch": _pkg("torch"),
                         "chronos-bolt-small": chronos_revision()})
        if cuda_build():
            packages["cuda"] = cuda_build()
    return {
        "engine": {"version": __version__, "python": platform.python_version(), "packages": packages},
        # The gateway routes an accelerated algorithm's jobs to GPU workers
        # while one that offers it is running (DEP-04).
        "device": device(),
        "methods": [m.describe() for m in METHODS.values()],
        "reconciliation": [
            {
                "id": rid,
                "name": r["name"],
                "category": "reconciliation",
                "description": r["description"],
                "package": "hierarchicalforecast",
                "package_version": packages["hierarchicalforecast"],
                "version": f"hierarchicalforecast=={packages['hierarchicalforecast']}+adapter.{ADAPTER_VERSION}",
                "licence": "Apache-2.0",
                "source": "https://github.com/Nixtla/hierarchicalforecast",
                "runtime": "local",
                "owner": "built-in",
                "requires": "a metric whose totals are sums of its members",
            }
            for rid, r in RECONCILIATION.items()
        ],
        "optimisation": [
            {
                "id": sid, "name": d["name"], "category": "optimisation", "description": d["description"],
                "package": d["package"], "package_version": packages[d["package"]], "version": d["version"](),
                "licence": d["licence"], "source": d["source"], "runtime": "local", "owner": "built-in",
                "abilities": d["abilities"], "needs_upper_bound": d["needs_upper_bound"],
                "whole_numbers_only": d["whole_numbers_only"],
            }
            for sid, d in SOLVERS.items()
        ],
        "accuracy": [{"id": k, "name": n, "description": desc} for k, (n, desc) in ACCURACY.items()],
        "selection": {"rules": ["per_series", "best_overall", "fixed"], "metrics": ["wape", "mae", "rmse"]},
        # Remote methods run through the gateway's call (stage 5c); custom
        # ones in the sandbox, when this engine has one (stage 5d).
        "adapters": ["remote", "provider"] + (["custom"] if sandbox_available() else []),
        "remote_protocol": REMOTE_PROTOCOL,
    }


def statsforecast_model(method_id: str, season_length: int) -> Any:
    """The statsforecast model a method id stands for."""
    from statsforecast.models import (
        AutoARIMA,
        AutoETS,
        AutoTheta,
        CrostonOptimized,
        Naive,
        SeasonalNaive,
        WindowAverage,
    )

    s = max(1, season_length)
    return {
        "naive": lambda: Naive(alias="naive"),
        "seasonal_naive": lambda: SeasonalNaive(season_length=s, alias="seasonal_naive"),
        "moving_average": lambda: WindowAverage(window_size=3, alias="moving_average"),
        "auto_ets": lambda: AutoETS(season_length=s, alias="auto_ets"),
        "auto_theta": lambda: AutoTheta(season_length=s, alias="auto_theta"),
        "auto_arima": lambda: AutoARIMA(season_length=s, alias="auto_arima"),
        "croston": lambda: CrostonOptimized(alias="croston"),
    }[method_id]()


def lightgbm_forecaster(season_length: int) -> Any:
    """The mlforecast set-up of the lightgbm method."""
    from lightgbm import LGBMRegressor
    from mlforecast import MLForecast
    from mlforecast.lag_transforms import RollingMean

    lags = sorted({1, max(1, season_length)})
    return MLForecast(
        models={"lightgbm": LGBMRegressor(**LIGHTGBM_PARAMS)},
        freq=1,
        lags=lags,
        lag_transforms={1: [RollingMean(window_size=3)]},
        num_threads=1,
    )
