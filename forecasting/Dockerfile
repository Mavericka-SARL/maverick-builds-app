# The Forecasting Engine (docs/ADVISOR_FORECASTING_PLAN.md): an optional
# service, built from the repository's root:
#
#   docker build -f forecasting/Dockerfile -t forecasting .
#
# It runs as an unprivileged user on a read-only root filesystem; jobs write
# only to /tmp (a tmpfs in Compose). It needs to reach the gateway's service
# listener and nothing else.
FROM python:3.13-slim AS build
ENV PIP_NO_CACHE_DIR=1 PIP_DISABLE_PIP_VERSION_CHECK=1
WORKDIR /src
# The exact packages of requirements.lock and nothing else (--no-deps), then
# the engine itself.
COPY forecasting/requirements.lock ./
RUN pip install --prefix=/install --no-deps -r requirements.lock
COPY forecasting/pyproject.toml ./
COPY forecasting/mvx_forecasting ./mvx_forecasting
RUN pip install --prefix=/install --no-deps .

FROM python:3.13-slim
# The base's system packages with every fix Debian has today: the base itself
# may have been built weeks ago. REFRESH differs in every CI run, so that the
# build cache does not keep an earlier one's (scripts/scan-images.sh looks at them).
ARG REFRESH=
# LightGBM needs the GNU OpenMP runtime.
RUN echo "packages as of ${REFRESH:-this build}" && apt-get update && apt-get upgrade -y \
 && apt-get install -y --no-install-recommends libgomp1 && rm -rf /var/lib/apt/lists/*
ENV PYTHONUNBUFFERED=1 PYTHONDONTWRITEBYTECODE=1 PORT=8080 \
    MPLCONFIGDIR=/tmp/matplotlib OMP_NUM_THREADS=1
COPY --from=build /install /usr/local
# The licences of what is installed, at /licenses/ (docs/LICENSING.md).
RUN mkdir -p /licenses && pip list --format=freeze > /licenses/PYTHON_PACKAGES.txt
COPY --chmod=0444 LICENSE /licenses/LICENSE
USER 65534:65534
EXPOSE 8080
HEALTHCHECK --interval=15s --timeout=3s --retries=5 CMD ["python", "-c", "import urllib.request,sys; urllib.request.urlopen('http://127.0.0.1:8080/healthz', timeout=2)"]
ENTRYPOINT ["python", "-m", "mvx_forecasting"]
