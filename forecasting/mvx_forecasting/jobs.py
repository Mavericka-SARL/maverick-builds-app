"""The jobs the engine runs, one process each.

A job runs in a process of its own (worker.py), so stopping it, or limiting
its memory, is stopping or limiting that process. It reads its data through
the gateway with the run's current grant, which the worker renews with the
lease and keeps in a file the job reads before each request.
"""

from __future__ import annotations

import math
import time
from pathlib import Path
from typing import Any, Callable

from .gateway import Gateway


class JobError(Exception):
    """A job that cannot be done as asked: its outcome is "failed" with this
    code and message, never a filled-in result."""

    def __init__(self, code: str, message: str):
        super().__init__(message)
        self.code = code
        self.message = message


class Run:
    """What a job's code holds: its job, and the gateway as its person."""

    def __init__(self, job: dict[str, Any], gateway: Gateway, grant_file: Path, progress: Callable[[dict], None]):
        self.job = job
        self.gateway = gateway
        self._grant_file = grant_file
        self.progress = progress

    @property
    def grant(self) -> str:
        return self._grant_file.read_text().strip()

    @property
    def input(self) -> dict[str, Any]:
        return self.job.get("input") or {}

    def read(self, spec: dict[str, Any]) -> dict[str, Any]:
        return self.gateway.read(self.job["id"], self.grant, spec)

    def changes(self, spec: dict[str, Any], etag: str, wait_seconds: int) -> dict[str, Any]:
        return self.gateway.changes(self.job["id"], self.grant, spec, etag, wait_seconds)

    def remote(self, method: str, payload: dict[str, Any]) -> dict[str, Any]:
        """A remote method's answer: the gateway calls it (stage 5c)."""
        return self.gateway.remote(self.job["id"], self.grant, method, payload)

    def provider(self, method: str, payload: dict[str, Any]) -> dict[str, Any]:
        """A custom method run in the AI provider's sandbox (D19): the gateway
        sends its code and the batch there with the AI Advisor's key."""
        return self.gateway.provider(self.job["id"], self.grant, method, payload)


def summarize(read: dict[str, Any]) -> dict[str, Any]:
    """What a read holds: its counts, the periods it runs along, and each
    metric's total of the values it could read."""
    totals: dict[str, float] = {}
    for s in read.get("series", []):
        for v in s.get("values", []):
            if v is not None and math.isfinite(v):
                totals[s["metric"]] = totals.get(s["metric"], 0.0) + v
    periods = read.get("time", {}).get("periods", [])
    return {
        "revision_id": read.get("revision_id"),
        "counts": read.get("counts", {}),
        "periods": len(periods),
        "first_period": periods[0]["code"] if periods else None,
        "last_period": periods[-1]["code"] if periods else None,
        "metric_totals": totals,
        "recalc_pending": bool(read.get("recalc_pending")),
    }


def probe(run: Run) -> dict[str, Any]:
    """Reads the series the input names and answers what it found. With
    watch_seconds, it then waits that long for a change to what it read, and
    reads again when one comes: the connection's own check (stage 1)."""
    spec = run.input.get("spec")
    if not isinstance(spec, dict) or not spec.get("grid_id"):
        raise JobError("invalid_input", "a probe names what it reads: input.spec with grid_id and metric_ids")
    watch = int(run.input.get("watch_seconds") or 0)
    watch = max(0, min(watch, 25))

    started = time.monotonic()
    first = run.read(spec)
    out: dict[str, Any] = {"read_ms": round((time.monotonic() - started) * 1000), **summarize(first)}
    run.progress({"stage": "read", "series": out["counts"].get("series", 0)})
    if watch:
        waited = time.monotonic()
        ch = run.changes(spec, first.get("etag", ""), watch)
        out["changed"] = bool(ch.get("changed"))
        out["watch_ms"] = round((time.monotonic() - waited) * 1000)
        if out["changed"]:
            again = time.monotonic()
            second = run.read(spec)
            out["after_change"] = {"read_ms": round((time.monotonic() - again) * 1000), **summarize(second)}
    return out


def forecast(run: Run) -> dict[str, Any]:
    """A forecast (forecast.py), its packages imported only in its own
    process."""
    from .forecast import forecast as run_forecast

    return run_forecast(run)


def optimise(run: Run) -> dict[str, Any]:
    """An optimisation (optimise.py), its solvers imported only in its own
    process."""
    from .optimise import optimise as run_optimise

    return run_optimise(run)


def custom_test(run: Run) -> dict[str, Any]:
    """A custom method's test (stage 5d): its code run in the sandbox on
    made-up series (no model data), and its answer checked. The job
    succeeds either way; passed says how the code did."""
    from . import library

    inp = run.input
    spec = inp.get("custom") or {}
    at_provider = spec.get("runs_in") == "provider"
    if not at_provider and not library.sandbox_available():
        raise JobError("no_sandbox", "this engine has no sandbox to run custom code in")
    horizon = int(inp.get("horizon") or 6)
    levels = [int(x) for x in spec.get("levels") or []]
    n = max(int(spec.get("min_history") or 12), 24)
    series = [{"id": f"test-{k + 1}", "values": [round((100 + 50 * k) * (1 + 0.2 * math.sin(2 * math.pi * t / 12)), 2) for t in range(n)]}
              for k in range(3)]
    if at_provider:
        try:
            got = run.provider(str(spec.get("method_id") or ""), {"series": series, "horizon": horizon, "season_length": 12, "levels": levels})
            ans = {"ok": True, "series": got.get("series")}
        except Exception as e:  # noqa: BLE001 - the test says how the code did
            ans = {"ok": False, "error": str(e)[:500], "kind": "provider"}
    else:
        ans = library.sandbox_call({"code": spec.get("code", ""), "series": series, "horizon": horizon, "season_length": 12,
                                    "levels": levels, "timeout_seconds": spec.get("timeout_seconds") or 30,
                                    "memory_mb": spec.get("memory_mb") or 512})
    return {"kind": "custom_test", "passed": bool(ans.get("ok")), "error": ans.get("error", ""), "error_kind": ans.get("kind", ""),
            "ms": ans.get("ms"), "series": len(series), "horizon": horizon, "version": spec.get("version")}


KINDS: dict[str, Callable[[Run], dict[str, Any]]] = {"probe": probe, "forecast": forecast, "optimise": optimise,
                                                    "custom_test": custom_test}
