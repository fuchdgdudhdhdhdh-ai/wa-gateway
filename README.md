# wa-gateway

Telegram-controlled WhatsApp client gateway using Python 3.12, aiogram 3, FastAPI, PostgreSQL and a local Go whatsmeow sidecar.

## Runtime

- Python service: Telegram webhook, FSM, internal callbacks and /healthz.
- Go sidecar: listens only on 127.0.0.1:8765; every /api/* endpoint requires X-Internal-Secret.
- PostgreSQL: bot metadata and whatsmeow device store.
- One Render Docker web service; the sidecar runs as a child process.

## Configuration

Copy .env.example and set BOT_TOKEN, DATABASE_URL, INTERNAL_SECRET, WEBHOOK_URL and WEBHOOK_SECRET.

## Local development

    python -m pip install -r requirements.txt
    pytest -q
    cd wa
    GOPROXY=direct GOSUMDB=off GOPRIVATE=go.mau.fi/* GOFLAGS=-mod=mod go build ./...
    go vet ./...
    go mod vendor

The Docker build intentionally uses only -mod=vendor; wa/vendor/ and wa/go.sum must be generated and committed before building the image.

## Deployment

Render uses render.yaml, a managed PostgreSQL database and /healthz health checks. The Go sidecar binds to loopback and is not exposed publicly.

## User flow

1. /start → phone → SMS/voice → six-digit code → display name.
2. /status checks the current session; /logout removes it.
3. /link prompts the user to enter the eight-character browser pairing code; the sidecar reports completion to the bot.

## Допущения и непроверенное

- The vendor workflow fetches upstream whatsmeow at its current default branch. The current vendored upstream module declares Go 1.26.0; the sidecar Docker build therefore uses Go 1.26.0 while wa/go.mod remains the exact block supplied in the specification.
- The SQLStore driver name pgx and PostgreSQL connection-string compatibility must be confirmed by running the Go build and starting against a clean PostgreSQL database.
- WhatsApp registration, attestation requirements, SMS/voice delivery and browser pairing require live WhatsApp accounts and were not exercised here.
- wa/vendor/ and wa/go.sum have not yet been generated in this editing environment; the Docker build remains unverified until the dependency-vendor step is run and committed.
