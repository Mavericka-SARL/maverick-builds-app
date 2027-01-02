"""The Forecasting Engine: the optional service that runs forecasting and
optimisation jobs for the platform (docs/ADVISOR_FORECASTING_PLAN.md)."""

import os

__version__ = os.environ.get("SERVICE_VERSION", "0.1.0-dev")
