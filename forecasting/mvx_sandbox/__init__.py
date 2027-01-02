"""The custom-code sandbox (stage 5d of docs/ADVISOR_FORECASTING_PLAN.md): runs a
tenant's own forecasting function, on a self-hosted server whose operator
allowed it (D3), in its own container with no network and a read-only
filesystem. The engine reaches it only through a Unix socket."""

__version__ = "0.1.0"
