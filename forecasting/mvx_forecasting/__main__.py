"""python -m mvx_forecasting: the engine, with its health service on PORT."""

import json
import logging
import os
import sys

import uvicorn

from .app import create_app
from .worker import Config


class JSONLines(logging.Formatter):
    """One JSON object per line, as the Go services log."""

    def format(self, record: logging.LogRecord) -> str:
        out = {"time": self.formatTime(record, "%Y-%m-%dT%H:%M:%S%z"), "level": record.levelname.lower(),
               "service": "forecasting", "message": record.getMessage()}
        if record.exc_info:
            out["error"] = self.formatException(record.exc_info)
        return json.dumps(out, ensure_ascii=False)


def main() -> None:
    handler = logging.StreamHandler(sys.stdout)
    handler.setFormatter(JSONLines())
    logging.basicConfig(level=os.environ.get("LOG_LEVEL", "INFO").upper(), handlers=[handler])
    # One line per request to the gateway says nothing the worker's own lines
    # do not; refusals and failures are logged by the worker.
    logging.getLogger("httpx").setLevel(logging.WARNING)
    cfg = Config.from_env()
    if not cfg.gateway_url or not cfg.token:
        sys.exit("GATEWAY_SERVICE_URL and FORECASTING_TOKEN are both needed: the gateway's service address and the token it was given")
    uvicorn.run(create_app(cfg), host=os.environ.get("HOST", "0.0.0.0"), port=int(os.environ.get("PORT", "8080")),
                log_level="warning", access_log=False)


if __name__ == "__main__":
    main()
