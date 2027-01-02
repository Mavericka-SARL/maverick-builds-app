import logging
import os

from .server import serve

logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(name)s %(message)s")
serve(os.environ.get("SANDBOX_SOCKET", "/run/sandbox/sandbox.sock"))
