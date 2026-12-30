# Deploy Telegram Notifier

`deploy-telegram-notifier` is a small, static Go CLI for deployment events produced by a Docker Compose updater. It has no listening port, database, or runtime dependency beyond the Linux binary. An optional installer image delivers that binary to the host and keeps it up to date through the same updater (see [docs/UPDATER-INTEGRATION.md](docs/UPDATER-INTEGRATION.md)).

It receives Docker image inspection JSON on standard input, groups the services that belong to the same GitHub Actions run, checks the public health URL once all services are healthy, and sends one Telegram message per completed release. Failures are sent immediately and deduplicated.

## Configuration

Create `/etc/deploy-telegram-notifier.env` with permissions `0600`. The notifier reads it at every run; a variable already set in its environment takes precedence, and `DEPLOY_NOTIFIER_ENV_FILE` selects another file:

```dotenv
TELEGRAM_BOT_TOKEN=123456:replace-with-the-bot-token
TELEGRAM_CHAT_ID=-1001234567890
# TELEGRAM_MESSAGE_THREAD_ID=42
# DEPLOY_NOTIFIER_STATE_DIR=/var/lib/deploy-telegram-notifier
# DEPLOY_NOTIFIER_APP_URL=https://app.example.com
# DEPLOY_NOTIFIER_DELAY_THRESHOLD=5m
```

The notifier expects these OCI labels in each deployed image:

```text
io.github.deploy-notifier.repository
io.github.deploy-notifier.branch
io.github.deploy-notifier.build-number
io.github.deploy-notifier.run-id
io.github.deploy-notifier.pipeline-url
io.github.deploy-notifier.commit
io.github.deploy-notifier.author
org.opencontainers.image.revision
```

## Commands

```bash
deploy-telegram-notifier test
docker image inspect example/image:tag | deploy-telegram-notifier event \
  --project worth-split --service api --status succeeded --stage healthcheck \
  --expected-services api,web --health-url https://example.com/healthz \
  --app-url https://example.com
deploy-telegram-notifier sweep
docker image inspect example/image:tag | deploy-telegram-notifier pending --project worth-split
deploy-telegram-notifier history --project worth-split
deploy-telegram-notifier test --scenario recovery --app-url https://example.com
deploy-telegram-notifier version
deploy-telegram-notifier install --target /host-bin [--hold | --check]
```

`event` accepts `started`, `succeeded`, and `failed`. A failure event may use `--previous-online` when the old container was kept running and `--reason` for a short, non-sensitive diagnostic. `sweep` reports a deployment delay after five minutes by default, then an incomplete release after ten minutes. It stays silent about a release whose failure was already reported. Configure the first threshold with `DEPLOY_NOTIFIER_DELAY_THRESHOLD`.
When several pushes land close together, a newer release of the same project and repository supersedes the older pending ones: they stay silent and the newer message lists them under `Supersedes`.
`pending` is used by the updater to retry only releases that still wait for their final outcome.
`history` prints the release events kept locally for up to 30 days. It is intentionally a local operational history, not a database or central audit system.
`version` prints the version set at build time. `install` copies the running executable to `<target>/deploy-telegram-notifier` atomically; `--hold` then waits for `SIGTERM`, and `--check` only verifies that the installed copy has the same SHA-256. Neither needs the Telegram configuration: they are the installer image's command and health check.
`test --scenario failure|recovery|delayed|rollback` sends synthetic Telegram events through the same state machine without touching Docker, migrations, a real project, or the saved history. `rollback` sends the preceding two synthetic successful deploys as context, then the rollback result.

## Build and release

```bash
go test ./...
CGO_ENABLED=0 go build -trimpath -ldflags='-s -w -X main.version=dev' -o deploy-telegram-notifier ./cmd/deploy-telegram-notifier
docker build --build-arg VERSION=dev -t deploy-telegram-notifier:dev .
```

When a `v*` tag is pushed, the release workflow publishes Linux `amd64` and `arm64` binaries with checksums, then the `amd64` installer image as `<user>/<repository>:deploy-telegram-notifier-production` and `deploy-telegram-notifier-<commit sha>`, with a build provenance attestation. It needs the `DOCKERHUB_USERNAME` and `DOCKERHUB_TOKEN` secrets and the `DOCKERHUB_REPOSITORY` variable; with an optional `DOCKERHUB_CLEANUP_TOKEN` it keeps only the newest `DOCKERHUB_IMAGE_RETENTION_COUNT` (default 3) commit tags. Running the workflow manually with an earlier tag republishes that version for a rollback.
