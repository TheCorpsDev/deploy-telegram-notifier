# Docker digest updater integration

The notifier is intentionally a CLI, not a daemon. The updater calls it after a new image is pulled, after a service health check succeeds or fails, and after a pre-deploy or recreate error. The command is best-effort: its failure must only be logged and must never stop a deployment.

## VPS installation

The updater executes the notifier from the host, through `DEPLOY_TELEGRAM_NOTIFIER_BIN`. The binary can reach the host in two ways: through the installer container, which keeps it up to date with the same digest-based mechanism as the applications, or as a release binary installed by hand.

Both share the same configuration and state:

```bash
sudo install -d -m 700 /var/lib/deploy-telegram-notifier
sudo install -m 600 deploy/deploy-telegram-notifier.env.example /etc/deploy-telegram-notifier.env
sudoedit /etc/deploy-telegram-notifier.env
```

### Installer container (recommended)

The image `<user>/<repository>:deploy-telegram-notifier-production` contains only the static binary. Its default command, `install --target /host-bin --hold`, copies the binary into the mounted host directory (temporary file, mode `0755`, fsync, atomic rename) and then idles until `SIGTERM`. Its health check, `install --target /host-bin --check`, is healthy only when the host copy has the same SHA-256 as the image binary. The container has no network, a read-only root filesystem and no capabilities; it never receives the Telegram token.

```bash
sudo install -d -m 755 /opt/apps/deploy-telegram-notifier
sudo install -m 644 deploy/compose.yml /opt/apps/deploy-telegram-notifier/compose.yml
sudo install -m 644 deploy/compose.env.example /opt/apps/deploy-telegram-notifier/.env
sudoedit /opt/apps/deploy-telegram-notifier/.env
docker compose -f /opt/apps/deploy-telegram-notifier/compose.yml up -d
```

Leave `bin/` to Docker: it creates the directory owned by root, and the container (root without capabilities) can write only to a root-owned directory. Mount the directory rather than the file, otherwise the atomic rename cannot replace the binary.

Check that the container is healthy and that the host copy matches the image:

```bash
docker inspect -f '{{.State.Health.Status}}' deploy_telegram_notifier
/opt/apps/deploy-telegram-notifier/bin/deploy-telegram-notifier version
```

Then point the updater at the installed copy and restart it while no deployment is in progress:

```bash
sudo install -d -m 755 /etc/systemd/system/docker-digest-updater.service.d
sudo install -m 644 deploy/docker-digest-updater.override.conf /etc/systemd/system/docker-digest-updater.service.d/deploy-telegram-notifier.conf
sudo systemctl daemon-reload
sudo systemctl restart docker-digest-updater.service
sudo /opt/apps/deploy-telegram-notifier/bin/deploy-telegram-notifier test
```

From then on a new `v*` tag publishes the image, and the updater deploys it like any other service: it sends `started` with the old binary, recreates the container, which installs the new binary, waits for the health check and sends `succeeded` with the new binary. Telegram receives a `Deploy Succeeded` message for the project `deploy-telegram-notifier`.

Until the first installation the binary does not exist and the updater simply skips notifications (it only runs an executable file). If an installation fails, the previous binary stays in place and the health check turns unhealthy, so the updater reports the failure with the binary that is still working.

#### Moving from a manually installed binary

Keep `/usr/local/bin/deploy-telegram-notifier` as a fallback. Going back only takes setting `DEPLOY_TELEGRAM_NOTIFIER_BIN=/usr/local/bin/deploy-telegram-notifier` in the drop-in again, together with `EnvironmentFile=/etc/deploy-telegram-notifier.env` if that binary is `v0.4.0` or older, followed by `daemon-reload` and a restart of the updater.

#### Rollback

Run the `Release` workflow manually with `ref` set to an earlier tag: it republishes that version as `deploy-telegram-notifier-production`, and the updater installs it. Only tags from `v0.4.0` on contain the installer; older versions are rolled back through the manual fallback above. The workflow builds only existing `vX.Y.Z` tags on commits already merged into `main`. Up to `v0.4.0` the notifier reads its settings only from the environment: before going back to one of those versions, add `EnvironmentFile=/etc/deploy-telegram-notifier.env` to the drop-in, reload systemd and restart the updater. The notifier reports a republished revision that was already online as a rollback. Every release, and every version you roll back to, must read the `state.json` written by the others; keep state changes backward compatible.

#### Verifying the image

The installed binary runs as root on the host, so anyone able to push this tag could run code there. The release workflow therefore records a GitHub build provenance attestation for every image, and the updater checks it before pulling. The check is requested by this label in `deploy/compose.yml`:

```yaml
auto-update.verify-workflow: TheCorpsDev/deploy-telegram-notifier/.github/workflows/release.yml
```

An updater that supports the label fetches the attestation of the new digest from the public GitHub API and verifies it with `cosign` (2.6 or later, `apt install cosign`). It accepts only SLSA provenance signed by that workflow, run on `main` or on a `v*` tag. Anything else, including a network error or a missing `cosign`, keeps the running version. The image is pushed shortly before it is attested, so the updater retries quietly for ten minutes before it reports a `provenance verification` failure.

The updater reads the label from the running container. After adding it to an existing installation, recreate the container and check it:

```bash
docker compose -f /opt/apps/deploy-telegram-notifier/compose.yml up -d
docker inspect -f '{{index .Config.Labels "auto-update.verify-workflow"}}' deploy_telegram_notifier
```

An updater without support for the label ignores it. The first `docker compose up -d` is not checked either: verify that image by hand, from any machine logged in to Docker Hub:

```bash
gh attestation verify oci://index.docker.io/<user>/<repository>:deploy-telegram-notifier-production \
  --repo TheCorpsDev/deploy-telegram-notifier
```

In any case, keep the Docker Hub token restricted to the publishing workflow.

### Manual binary

Install a release binary and verify its checksum before making it executable:

```bash
sha256sum -c deploy-telegram-notifier-linux-amd64.sha256
sudo install -m 755 deploy-telegram-notifier-linux-amd64 /usr/local/bin/deploy-telegram-notifier
```

Then install the drop-in as above, with `DEPLOY_TELEGRAM_NOTIFIER_BIN=/usr/local/bin/deploy-telegram-notifier`, and repeat these steps for every release.

For a user systemd service, keep the settings in a private file of that user, point `DEPLOY_NOTIFIER_ENV_FILE` at it and set `DEPLOY_TELEGRAM_NOTIFIER_BIN` to the installed binary.

## Required Compose labels

Each updatable service must define the same project name, expected service set, and public health URL. The URL is checked only while a deployment is awaiting its terminal success notification.

```yaml
labels:
  auto-update.notify-project: my-project
  auto-update.notify-services: api,web
  auto-update.notify-health-url: https://app.example.com/healthz
  auto-update.notify-app-url: https://app.example.com
```

The project image workflow must add the OCI labels listed in the main README. The notifier groups API and web only when their `io.github.deploy-notifier.run-id` values match, so a rolling publication of mobile Docker tags cannot generate a premature success message.

## Operational behavior

- `pull`, `migration`, `recreate`, and health-check failures send one immediate, deduplicated message with a short safe reason.
- A failed pull is recorded under the image digest. When the same image is deployed later, the two records become one release and the success is reported as a recovery.
- A deployment still incomplete after five minutes sends one delayed notification; after ten minutes it sends the existing incomplete-release failure. Neither is sent for a release whose failure was already reported. Set `DEPLOY_NOTIFIER_DELAY_THRESHOLD` to change the first threshold.
- A successful notification is sent once all expected services for one run are healthy and the public health URL returns `200`. A release that had emitted a failure first is reported as recovered.
- Republishing a revision that was already successfully online after a newer revision is reported as a rollback.
- A newer release of the same project and repository supersedes the older ones still waiting for an outcome: the shared image tag already points past them, so they could never become fully healthy. Superseded releases send no delayed or failure messages, `pending` ignores them, and the newer release lists them in a `Supersedes: #59, #62` line. Build numbers decide which release is newer; a late event for an older build is recorded but stays silent. Releases of different repositories never supersede each other.
- `sweep` runs at every updater cycle: it sends the delay and incomplete-release messages and removes state older than thirty days.
- `history --project my-project` lists the local 30-day release history.
- The updater invokes `pending` at every cycle for the containers that already run the latest image. It succeeds only while their release still waits for an outcome, so a failed readiness check can recover without turning the notifier into uptime monitoring.
- Telegram delivery is retried at every cycle. A message that Telegram refuses as such, for example because it is too long, is sent once more as plain text without buttons. The bot token never appears in the logged errors.
- A damaged `state.json` is renamed to `state.json.corrupt`, reported once on Telegram, and replaced by an empty state.

## Safe notification tests

Run a synthetic scenario with the binary the updater uses (`/opt/apps/deploy-telegram-notifier/bin/deploy-telegram-notifier` with the installer container, `/usr/local/bin/deploy-telegram-notifier` otherwise). These commands work on a temporary state: they do not use Docker, modify a deployed application, or interfere with a deployment in progress.

```bash
sudo /opt/apps/deploy-telegram-notifier/bin/deploy-telegram-notifier test --scenario failure
sudo /opt/apps/deploy-telegram-notifier/bin/deploy-telegram-notifier test --scenario recovery
sudo /opt/apps/deploy-telegram-notifier/bin/deploy-telegram-notifier test --scenario delayed
sudo /opt/apps/deploy-telegram-notifier/bin/deploy-telegram-notifier test --scenario rollback
```
