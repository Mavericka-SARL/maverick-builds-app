# Self-hosted stack (Docker Compose)

maverickbuilds.app on a single server: the gateway, the console, the
integration worker, PostgreSQL, Keycloak, the object storage (Versity S3 Gateway), a nightly backup and Caddy
for automatic HTTPS, and if you choose them forecasting and the AI
Advisor (`./setup.sh services`) — from a release's published images, or built from this
repository's source.

```bash
./setup.sh install                       # asks: simple, or full
```

The full installation, step by step:

```bash
./setup.sh env                           # .env with generated secrets
$EDITOR .env                             # host names, e-mail relay
./setup.sh pull                          # published images (x86-64, ARM), signatures checked
docker compose up -d
./setup.sh backup-key                    # encrypt the backups; shows the private key once
./setup.sh keycloak                      # sign-in service, user provisioning
./setup.sh admin you@example.com "Your Name"
./setup.sh check
```

The published images are used because `.env` sets
`COMPOSE_FILE=docker-compose.yml:docker-compose.release.yml` and
`MAVERICKS_RELEASE`, as `.env.example` does (see `docker-compose.release.yml`);
remove both to build from source with `docker compose up -d --build`.

Requirements, every setting, backups and restores, upgrades and
troubleshooting: [docs/SELF_HOSTING.md](../../docs/SELF_HOSTING.md).

This is not the development stack: `deploy/docker/docker-compose.dev.yml` runs
only the infrastructure, for `dev.sh` (docs/DEVELOPMENT.md).
