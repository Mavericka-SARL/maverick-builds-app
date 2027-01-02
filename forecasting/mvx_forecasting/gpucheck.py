"""The GPU check of the pretrained engine, for the machine with the GPU:

    docker compose exec pretrained python -m mvx_forecasting.gpucheck
    docker run --rm --gpus all --entrypoint python <image> -m mvx_forecasting.gpucheck

It says which CUDA the image is built for and which GPU it sees, then
forecasts the same made-up series with Chronos-Bolt on the CPU and on the GPU,
in a process under this engine's job memory limit (JOB_MEMORY_MB) as a job
would be, and compares the two. Exit 0: the GPU works for this engine;
1: no GPU, or not the GPU image; 2: the GPU's forecasts differ from the
CPU's; 3: the forecast failed on the GPU.
"""

from __future__ import annotations

import multiprocessing as mp
import resource
import sys
import time
import traceback
from typing import Any

from .worker import Config

SERIES, HISTORY, HORIZON = 200, 72, 12
QUANTILES = [0.1, 0.5, 0.9]
# Float32 on two devices: the same model gives forecasts this close.
SAME_WITHIN = 1e-3


def runs_on(major: int, minor: int, arch: list[str]) -> bool:
    """Whether a GPU of this compute capability runs this torch's kernels: one
    built for its major version and an equal or lower minor (sm_86 runs on
    8.9), or PTX (compute_XY) it can compile, of a capability up to its own."""
    for a in arch:
        kind, _, num = a.partition("_")
        if not num.isdigit() or len(num) < 2:
            continue
        a_major, a_minor = int(num[:-1]), int(num[-1])
        if kind == "sm" and a_major == major and a_minor <= minor:
            return True
        if kind == "compute" and (a_major, a_minor) <= (major, minor):
            return True
    return False


def _series() -> list[Any]:
    import numpy as np

    rng = np.random.default_rng(7)
    t = np.arange(HISTORY)
    out = []
    for i in range(SERIES):
        level = 100 + 40 * (i % 9)
        season = 0.25 * level * np.sin(2 * np.pi * (t + i % 12) / 12)
        trend = 0.002 * level * t * ((i % 3) - 1)
        out.append((level + season + trend + rng.normal(0, 0.05 * level, HISTORY)).astype("float32"))
    return out


def _forecast(on: str, series: list[Any]) -> tuple[Any, float]:
    import torch
    from chronos import BaseChronosPipeline

    from . import library

    pipe = BaseChronosPipeline.from_pretrained(library.CHRONOS_DIR, device_map=on, dtype=torch.float32)
    ctx = [torch.tensor(s) for s in series]
    pipe.predict_quantiles(ctx[:4], prediction_length=HORIZON, quantile_levels=QUANTILES)  # warm up
    if on == "cuda":
        torch.cuda.synchronize()
    t0 = time.perf_counter()
    q, _ = pipe.predict_quantiles(ctx, prediction_length=HORIZON, quantile_levels=QUANTILES)
    if on == "cuda":
        torch.cuda.synchronize()
    return q.cpu().numpy(), time.perf_counter() - t0


def _probe(memory_mb: int, cpu_too: bool, out: Any) -> None:
    """In a process of its own, under the job memory limit set before any
    package loads, as worker._child does for a job."""
    if memory_mb > 0:
        limit = memory_mb * 1024 * 1024
        resource.setrlimit(resource.RLIMIT_DATA, (limit, limit))
    res: dict[str, Any] = {}
    try:
        import torch

        from . import library

        res["torch"] = torch.__version__
        res["cuda"] = library.cuda_build()
        res["chronos"] = library.chronos_available()
        if res["cuda"]:
            try:
                res["cudnn"] = torch.backends.cudnn.version()
            except Exception:  # noqa: BLE001 - only reported
                res["cudnn"] = None
        res["gpu_visible"] = bool(torch.cuda.is_available())
        if res["gpu_visible"]:
            major, minor = torch.cuda.get_device_capability(0)
            res["gpu"] = torch.cuda.get_device_name(0)
            res["capability"] = f"{major}.{minor}"
            res["gpu_memory_gb"] = round(torch.cuda.get_device_properties(0).total_memory / 1e9, 1)
            res["arch_list"] = torch.cuda.get_arch_list()
        if not res["chronos"] or not res["cuda"]:
            out.put(res)
            return
        series = _series()
        if cpu_too:
            res["cpu_q"], res["cpu_s"] = _forecast("cpu", series)
        if res["gpu_visible"]:
            try:
                res["gpu_q"], res["gpu_s"] = _forecast("cuda", series)
                res["gpu_peak_gb"] = round(torch.cuda.max_memory_allocated() / 1e9, 2)
            except Exception as e:  # noqa: BLE001 - the check reports it
                res["gpu_error"] = f"{type(e).__name__}: {str(e)[:300]}"
        res["peak_mb"] = round(resource.getrusage(resource.RUSAGE_SELF).ru_maxrss / 1024)
    except Exception:  # noqa: BLE001 - the check reports it
        res["error"] = traceback.format_exc()[-1500:]
    out.put(res)


def _run(memory_mb: int, cpu_too: bool) -> dict[str, Any]:
    ctx = mp.get_context("spawn")
    q = ctx.Queue()
    p = ctx.Process(target=_probe, args=(memory_mb, cpu_too, q), daemon=True)
    p.start()
    try:
        res = q.get(timeout=900)
    except Exception:  # noqa: BLE001 - a process that died says nothing
        res = {"error": f"the check's process ended with code {p.exitcode} and said nothing"}
    p.join(10)
    return res


def main() -> int:
    memory_mb = Config.from_env().job_memory_mb
    say = print
    say("GPU check of the pretrained engine")
    r = _run(memory_mb, cpu_too=True)
    if "error" in r:
        say("The check failed before it could forecast:\n" + r["error"])
        return 3
    if not r.get("chronos"):
        say("This image has no pretrained model: run the check in the pretrained engine's image.")
        return 1
    if not r.get("cuda"):
        say(f"  torch {r['torch']}: this image is built for the CPU only. The GPU image is built with --build-arg TORCH=cuda.")
        return 1
    say(f"  torch {r['torch']}, built for CUDA {r['cuda']}" + (f", cuDNN {r['cudnn']}" if r.get("cudnn") else ""))
    if "cpu_q" in r:
        say(f"  Chronos-Bolt on the CPU: {SERIES} series of {HISTORY} periods, {HORIZON} ahead, in {r['cpu_s']:.2f} s")
    if not r.get("gpu_visible"):
        say("  No GPU is visible to this container. Check, in order:\n"
            "    1. on the host, nvidia-smi lists the GPU, and its \"CUDA Version\" is 13.0 or higher (the driver's newest CUDA);\n"
            "    2. the NVIDIA Container Toolkit is installed, and Docker was restarted after\n"
            "       sudo nvidia-ctk runtime configure --runtime=docker;\n"
            "    3. the container has the GPU: docker run --gpus all …, or ./setup.sh services … gpu.")
        return 1
    major, minor = (int(x) for x in r["capability"].split("."))
    arch = r.get("arch_list") or []
    say(f"  GPU: {r['gpu']}, compute capability {r['capability']}, {r['gpu_memory_gb']} GB"
        + ("" if runs_on(major, minor, arch) else f" (this torch has no kernels it can run: {', '.join(arch)})"))
    if "gpu_error" in r:
        alone = _run(0, cpu_too=False)
        if "gpu_q" in alone:
            say(f"  The forecast failed on the GPU under the job memory limit ({memory_mb} MB, JOB_MEMORY_MB) and ran without it:\n"
                f"    {r['gpu_error']}\n"
                f"  Raise the limit (PRETRAINED_JOB_MEMORY_MB with Compose) above {alone.get('peak_mb', '?')} MB, and the container's with it.")
        else:
            say(f"  The forecast failed on the GPU, with the job memory limit and without it:\n    {r['gpu_error']}")
        return 3
    import numpy as np

    cpu, gpu = r["cpu_q"], r["gpu_q"]
    scale = np.maximum(np.abs(cpu).mean(axis=(1, 2), keepdims=True), 1e-9)
    worst = float((np.abs(gpu - cpu) / scale).max())
    say(f"  Chronos-Bolt on the GPU: the same series in {r['gpu_s']:.2f} s ({r['cpu_s'] / max(r['gpu_s'], 1e-9):.1f} times the CPU's speed), "
        f"{r['gpu_peak_gb']} GB of GPU memory at most")
    say(f"  In a process with the job memory limit ({memory_mb} MB): {r['peak_mb']} MB used at most")
    say(f"  Largest difference between the GPU's and the CPU's forecasts: {worst:.6%} of the series' level")
    if worst > SAME_WITHIN:
        say(f"The GPU's forecasts differ from the CPU's by more than {SAME_WITHIN:.1%}: do not use this GPU for the engine.")
        return 2
    say("Result: the GPU works for this engine, with the same forecasts as the CPU.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
