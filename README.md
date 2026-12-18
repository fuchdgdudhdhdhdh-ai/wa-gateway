# wa-gateway

Telegram-controlled WhatsApp client gateway.

## Stack

- Python 3.12, aiogram 3, FastAPI
- PostgreSQL via asyncpg
- Go sidecar under `wa/`
- Docker and Render

## Repository status

Phase 0 scaffold. Application implementation is intentionally not included in this commit.

## Configuration

Copy `.env.example` to `.env` and provide the required deployment secrets.

## Workflow

The GitHub Actions workflow `.github/workflows/vendor-whatsmeow.yml` can be started manually to vendor the upstream whatsmeow source into `wa/third_party/whatsmeow`.

## Допущения

- The service is deployed as one Render web service; the Go sidecar listens only on loopback.
- Secrets are supplied through the deployment environment and are never committed.
