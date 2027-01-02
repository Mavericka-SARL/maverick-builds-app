"""The engine's process: a small HTTP service for health checks, and the
worker threads that ask the gateway for jobs."""

from __future__ import annotations

import logging
from contextlib import asynccontextmanager

from fastapi import FastAPI
from fastapi.responses import JSONResponse

from . import __version__, library
from .worker import Config, State, Worker

log = logging.getLogger("mvx_forecasting")


def create_app(cfg: Config | None = None, start_worker: bool = True) -> FastAPI:
    state = State()
    holder: dict[str, Worker] = {}

    @asynccontextmanager
    async def lifespan(_: FastAPI):
        if start_worker:
            worker = Worker(cfg or Config.from_env(), state)
            holder["worker"] = worker
            worker.start()
            log.info("Forecasting Engine %s started as %s, asking %s for work", __version__, worker.cfg.worker_id, worker.cfg.gateway_url)
            # Where the pretrained model runs, and why not on a GPU when the
            # image or MVX_DEVICE expected one.
            note = library.device_note()
            if note:
                log.log(note[0], note[1])
        yield
        if "worker" in holder:
            holder["worker"].stop.set()

    app = FastAPI(title="Forecasting Engine", version=__version__, lifespan=lifespan, docs_url=None, redoc_url=None, openapi_url=None)

    @app.get("/healthz")
    def healthz():
        # Alive: the process answers. Whether the gateway does is in the body,
        # so an orchestrator does not restart a worker for the gateway's sake.
        return {"ok": True, "version": __version__, **state.snapshot()}

    @app.get("/readyz")
    def readyz():
        snap = state.snapshot()
        return JSONResponse(snap, status_code=200 if snap["gateway_ok"] else 503)

    return app
