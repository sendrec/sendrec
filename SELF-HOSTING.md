# Self-Hosting Guide

SendRec is designed to run on a single server with Docker Compose. A small VPS (2 vCPU, 4 GB RAM) is enough.

## Quick start

```bash
git clone https://github.com/sendrec/sendrec.git
cd sendrec
cp .env.example .env
docker compose -f docker-compose.dev.yml up --build
```

Open http://localhost:8080, register an account, and start recording or uploading videos.

Compose hands the app only the variables listed under `environment` in `docker-compose.dev.yml`; a variable you add to `.env` that is not listed there never reaches the app.

## Kubernetes with Helm

SendRec includes a Helm chart at `helm/sendrec` for Kubernetes deployments.

### Prerequisites

- Kubernetes cluster with an ingress controller (Traefik, nginx, etc.)
- Helm 3
- PostgreSQL database
- S3-compatible object storage
- **Memory for the app container:** the chart requests 512Mi with no limit, measured for one edit on the default image. Measure your own workload using [Sizing the container](#sizing-the-container). ffmpeg is a child process in the HTTP server's container: memory pressure can take down live traffic as well as the edit. High-resolution sources, local transcription and concurrent jobs can require more.

### 1. Create a values file

Create a deployment-specific values file (for example `values-prod.yaml`) and keep your environment settings there:

```yaml
sendrec:
  env:
    baseUrl: "https://sendrec.yourdomain.com"
    s3Endpoint: "https://s3.amazonaws.com"
    s3PublicEndpoint: "https://s3.amazonaws.com"
    s3Bucket: "recordings"
    s3Region: "eu-central-1"
    transcriptionEnabled: "false"
    googleAuthAllowedDomains: "example.com"

  secrets:
    databaseUrl: "postgres://sendrec:secret@postgres:5432/sendrec"
    jwtSecret: "change-me-to-a-long-random-string"
    s3AccessKey: "your-access-key"
    s3SecretKey: "your-secret-key"
```

### 2. Install the chart

```bash
helm install sendrec ./helm/sendrec \
  --namespace sendrec \
  --create-namespace \
  -f values-prod.yaml
```

### 3. Verify rollout

```bash
kubectl -n sendrec get pods
kubectl -n sendrec get svc
```

### 4. Create the first account

The chart ships `registrationEnabled: "false"`, so a fresh install has no account and nobody to invite one. Turn registration on for the first sign-up:

```bash
helm upgrade sendrec ./helm/sendrec -n sendrec -f values-prod.yaml \
  --set sendrec.env.registrationEnabled=true
```

Register the owner at `https://<baseUrl>/register` (accounts are verified automatically when no email backend is configured; otherwise confirm the email). Then run the same `helm upgrade` without the `--set` line to make the instance invite-only again. Bring in everyone else with a workspace invite from the workspace's Members settings: an invited address can register while registration is off.

### 5. Upgrade after changes

```bash
helm upgrade sendrec ./helm/sendrec \
  --namespace sendrec \
  -f values-prod.yaml
```

### Optional: preview rendered manifests

```bash
helm template sendrec ./helm/sendrec -f values-prod.yaml
```

### Helm notes

- Non-secret environment variables are configured under `sendrec.env` (camelCase keys).
- Sensitive values are configured under `sendrec.secrets`.
- Transcription model resources (init container, model volume, and optional PVC) are controlled by `sendrec.env.transcriptionEnabled`.
- To persist the Whisper model, set `sendrec.transcription.type: volume`.

## Standalone binary

SendRec builds to a single executable with the React frontend, database migrations, and HTML templates all embedded. No Docker required, but it needs more than the executable:

- a PostgreSQL database and S3-compatible storage;
- `ffmpeg` and `ffprobe` on `PATH`, for probing, thumbnails, transcoding and edits (the Docker image ships them);
- for local transcription only, `whisper-cli` on `PATH` and a model at `WHISPER_MODEL_PATH` (see [Enabling transcription](#enabling-transcription)).

Releases publish container images, not binaries, so build it from source. This needs Go and pnpm:

```bash
git clone https://github.com/sendrec/sendrec.git
cd sendrec
make build   # builds the frontend, then the Go binary at bin/sendrec
```

Set the required environment variables and run it:

```bash
export DATABASE_URL=postgres://sendrec:secret@localhost:5432/sendrec?sslmode=disable
export JWT_SECRET=$(openssl rand -hex 32)
export BASE_URL=https://videos.example.com
export S3_ENDPOINT=https://storage.example.com
export S3_ACCESS_KEY=your-key
export S3_SECRET_KEY=your-secret
export S3_BUCKET=recordings

./bin/sendrec
```

Migrations run automatically on startup. See the [environment variables](#environment-variables) section for all configuration options.

## Production setup

SendRec uses [Garage](https://garagehq.deuxfleurs.fr/) for S3-compatible object storage. Garage is lightweight (uses ~50 MB RAM), open source (AGPL-3.0), and purpose-built for self-hosted deployments. Any S3-compatible storage works — just change the `S3_ENDPOINT` and credentials.

First, create a `garage.toml` configuration file:

```toml
# garage.toml
metadata_dir = "/var/lib/garage/meta"
data_dir = "/var/lib/garage/data"
db_engine = "sqlite"

replication_factor = 1

rpc_bind_addr = "[::]:3901"
rpc_public_addr = "127.0.0.1:3901"
rpc_secret = "<generate with: openssl rand -hex 32>"

[s3_api]
s3_region = "eu-central-1"
api_bind_addr = "[::]:3900"

[admin]
api_bind_addr = "[::]:3903"
admin_token = "<generate with: openssl rand -base64 32>"
```

Next, create `docker-compose.yml`. The `S3_ACCESS_KEY` and `S3_SECRET_KEY` placeholders are filled in after Garage is initialized below:

```yaml
# docker-compose.yml
services:
  sendrec:
    image: ghcr.io/sendrec/sendrec:latest
    restart: unless-stopped
    ports:
      - "127.0.0.1:8080:8080"  # reached through your reverse proxy
    environment:
      - DATABASE_URL=postgres://sendrec:secret@postgres:5432/sendrec?sslmode=disable
      - JWT_SECRET=change-me-to-a-long-random-string
      - BASE_URL=https://videos.example.com
      - S3_ENDPOINT=http://garage:3900
      - S3_PUBLIC_ENDPOINT=https://storage.example.com
      - S3_BUCKET=recordings
      - S3_ACCESS_KEY=GKxxxxxxxxxxxxxxxxxxxxxxxx
      - S3_SECRET_KEY=xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx
      - AWS_REQUEST_CHECKSUM_CALCULATION=when_required
      - AWS_RESPONSE_CHECKSUM_VALIDATION=when_required
      - TRUSTED_PROXY=true  # the app is only reachable through the proxy; see below
    depends_on:
      postgres:
        condition: service_healthy

  postgres:
    image: postgres:18-alpine
    environment:
      POSTGRES_USER: sendrec
      POSTGRES_PASSWORD: secret
      POSTGRES_DB: sendrec
    volumes:
      - db-data:/var/lib/postgresql
    healthcheck:
      test: ["CMD-SHELL", "pg_isready -U sendrec"]
      interval: 5s
      timeout: 5s
      retries: 5

  garage:
    image: dxflrs/garage:v2.2.0
    restart: unless-stopped
    volumes:
      - ./garage.toml:/etc/garage.toml:ro
      - s3-meta:/var/lib/garage/meta
      - s3-data:/var/lib/garage/data
    ports:
      - "127.0.0.1:3900:3900"  # S3 API; browsers reach it through your proxy at S3_PUBLIC_ENDPOINT

volumes:
  db-data:
  s3-meta:
  s3-data:
```

Put a reverse proxy (Caddy, nginx, Traefik) in front to handle TLS. It routes your app domain to port 8080 and your storage domain (`S3_PUBLIC_ENDPOINT`) to Garage port 3900. Browsers upload to and play from that storage domain directly, so it must be reachable. Both ports are published on `127.0.0.1` for a proxy on the host; a proxy running in the same Compose project can use `sendrec:8080` and `garage:3900` instead (see the [Caddy example](#reverse-proxy-example-caddy)).

Start Garage on its own and initialize it by running a few commands inside the container:

```bash
# Start Garage
docker compose up -d garage

# Initialize the cluster layout
NODE_ID=$(docker compose exec garage /garage status 2>/dev/null | grep -oE '[a-f0-9]{16}' | head -1)
docker compose exec garage /garage layout assign -z dc1 -c 1G "$NODE_ID"
docker compose exec garage /garage layout apply --version 1

# Create an API key and bucket
docker compose exec garage /garage key create sendrec-key
docker compose exec garage /garage bucket create recordings
docker compose exec garage /garage bucket allow --read --write --owner recordings --key sendrec-key
```

Copy the `Key ID` (starts with `GK`) and `Secret key` from the output — put them in `S3_ACCESS_KEY` and `S3_SECRET_KEY` in `docker-compose.yml`, then start everything:

```bash
docker compose up -d
```

### Rate limiting behind a proxy (`TRUSTED_PROXY`)

Per-IP rate limiting keys on the connection's source address. Behind a reverse proxy every request arrives from the *proxy's* address, so the setting matters:

- **`TRUSTED_PROXY` unset or `false`, behind a proxy** — all traffic looks like it comes from the proxy IP, so every user shares a single rate-limit bucket. One busy client trips the limit for everyone — a self-inflicted denial of service.
- **`TRUSTED_PROXY=true`** — the app believes the last `X-Forwarded-For` entry and limits per real client IP.

Set `TRUSTED_PROXY=true` **only** when an edge proxy you control always sets `X-Forwarded-For` (Caddy, nginx, and Traefik do by default). If the app is exposed to the internet directly, leave it `false`: otherwise clients forge the header and evade rate limiting entirely.

## Sizing the container

ffmpeg runs as a child process in the HTTP server's container. Encoder settings do not impose a container memory ceiling: decoders still hold full-resolution input frames, even when the output is scaled down.

`MAX_CONCURRENT_ENCODES` (default `1`) caps simultaneous encodes per app process. Extra edits queue. It does not cover local transcription, probes, thumbnails, or downloads/uploads. Raise concurrency and the memory allowance together.

The Helm chart requests **512Mi** (`sendrec.resources` in `helm/sendrec/values.yaml`) and sets no memory limit. That figure comes from one measurement on image `v1.90.6`, which bounds the edit output to 1920×1080 at 60 fps: a 200-cut edit of the largest staging recording (3242×2626, 43 seconds, with audio) peaked at **311 MiB** anon, **373 MiB** with 20% headroom, about 139 MiB under 512Mi.

**512Mi covers that single completed job, not every accepted input or worker combination.** Decoding larger sources, local transcription and other workers can exceed it. Change the request only from a measurement on the image and workload you actually deploy.

**Image matters:** these figures are for `v1.90.6` or newer, which bounds the edit output and honours `MAX_CONCURRENT_ENCODES`. Running an older image reintroduces the unbounded path — the same edit that peaks at 311 MiB here peaked at 757 MiB before the fix — so measure again if you pin one.

### Measuring your own floor

Use staging or a disposable copy of a recording. Confirm the container serves the intended hostname and its image contains the changes being tested; a later image creation date alone does not prove which code it contains. Wait for unrelated work to finish. These commands require Bash on the host and cgroup v2 in the container:

```bash
C=$(docker inspect --format '{{.Id}}' sendrec)  # replace sendrec with your container
docker inspect --format 'name={{.Name}} image={{.Image}} restarts={{.RestartCount}}' "$C"
docker image inspect --format 'created={{.Created}} labels={{json .Config.Labels}}' \
  "$(docker inspect --format '{{.Image}}' "$C")"
docker exec "$C" sh -c 'cat /proc/1/cgroup /proc/self/cgroup; cat /sys/fs/cgroup/memory.max /sys/fs/cgroup/memory.swap.current /sys/fs/cgroup/memory.events; df -T /tmp'

# Require a private cgroup namespace with its root mounted here. Matching
# /proc paths alone can still mean memory.stat belongs to the host root.
# Do not certify a run with swapping, OOMs, or a restart.
sample() {
  docker exec "$C" sh -c '
    test "$(cat /proc/1/cgroup)" = "0::/" &&
    test "$(cat /proc/self/cgroup)" = "0::/" &&
    awk '\''$4=="/" && $5=="/sys/fs/cgroup" && / - cgroup2 / {ok=1}
      END{exit !ok}'\'' /proc/self/mountinfo || {
      echo "Unsupported cgroup scope: resolve the app cgroup before sampling" >&2
      exit 1
    }
    awk '\''$1=="anon"{a=$2} $1=="shmem"{s=$2}
      END{printf "bytes %.0f %.0f %.0f\n", a, s, a+s}'\'' /sys/fs/cgroup/memory.stat &&
    ps -o pid,ppid,comm'
}
sample  # idle baseline: bytes anon shmem sum; check the process list

# Trigger the heaviest edit on a COPY in another terminal. Record whether it
# completes. The loop is on the HOST, bounded to 900 samples, with no remote
# sleep/loop to survive Ctrl-C. Every exec is a single short-lived snapshot.
for ((i=0; i<900; i++)); do
  date -u +%FT%TZ
  sample || { echo "Sampling failed; discard this run" >&2; break; }
  sleep 1
done | awk '$1=="bytes" {if ($4>m) m=$4;
  printf "anon=%.2f MiB shmem=%.2f MiB total=%.2f MiB peak=%.2f MiB\n", $2/1048576, $3/1048576, $4/1048576, m/1048576;
  next} {print} {fflush()}'

# After stopping: verify no sampler or edit remains inside the container.
docker exec "$C" sh -c 'ps -o pid,ppid,comm; ls -la /tmp; cat /sys/fs/cgroup/memory.events'
docker inspect --format 'restarts={{.RestartCount}}' "$C"
```

If the scope check fails, stop: on a host-cgroup-namespace container, resolve the app's exact cgroup path and mount before adapting the sampler. Do not remove the guard and read the host root instead. Also check ancestor limits from the host; they may not be visible inside a private namespace.

The samples must rise when ffmpeg starts and fall when it exits. Keep timestamps and PIDs: a second job taking the slot, another process, or an unexpected shared cgroup changes what the peak means. Report the peak and time held within 5% of it. A failed/timed-out encode supplies only a lower bound; repeat through successful completion before certifying a size. Compare each stream's output duration as well as the job status.

Use **(idle + N × (peak − idle)) × 1.2** as a starting memory reservation, with idle and peak both measured as anon + shmem, and N taken from the running app's `MAX_CONCURRENT_ENCODES` setting/startup log. At N=1 this is peak × 1.2. Test actual concurrency before relying on the extrapolation; queued downloads, thumbnails and transcription need their own allowance.

**This is not a formula for a hard limit.** `mem_limit` (Compose) and `--memory` include kernel memory and page cache too. Measure their behavior under the proposed limit with headroom for larger inputs; a request/reservation does not enforce a limit. Docker/Coolify does not perform Kubernetes request-based scheduling.

Read **anon + shmem**, not `docker stats`, `memory.current` or `memory.peak`, for this resident working-set estimate. Those totals include reclaimable disk page cache from temporary files, and a constrained total can merely report the limit. Anonymous memory and tmpfs/shmem cannot be reclaimed without swapping; the sampler includes shmem automatically. They are not the whole charged footprint: kernel memory and actively used file-backed pages can also matter. One-second snapshots can miss brief spikes. If the container or an ancestor has a tight limit, or `memory.swap.current` is nonzero, do not treat its resident peak as unconstrained demand.

Re-measure when you change resolution limits, enable transcription or noise reduction, or raise the concurrency limit — each moves the floor.

## Environment variables

### Required

| Variable | Description |
|----------|-------------|
| `DATABASE_URL` | PostgreSQL connection string |
| `JWT_SECRET` | Secret for signing auth tokens. Must be set in production (app exits if empty when `BASE_URL` is HTTPS) |
| `BASE_URL` | Public URL of the app (e.g. `https://videos.example.com`). Used for CORS, share links, and cookies |

### Storage (S3-compatible)

| Variable | Description | Default |
|----------|-------------|---------|
| `S3_ENDPOINT` | S3-compatible API endpoint. For Garage in Docker, use the internal hostname (e.g. `http://garage:3900`) | `http://localhost:3900` |
| `S3_PUBLIC_ENDPOINT` | Public URL for the same S3 service, used to generate presigned URLs that browsers can reach. When Garage runs behind a reverse proxy, this should be the external URL (e.g. `https://storage.example.com`). If not set, `S3_ENDPOINT` is used — which works in dev but breaks in Docker where `S3_ENDPOINT` points to an internal hostname | — |
| `S3_BUCKET` | Bucket name for video storage | `recordings` |
| `S3_ACCESS_KEY` | S3 access key | — |
| `S3_SECRET_KEY` | S3 secret key | — |
| `S3_REGION` | S3 region. Must match the `s3_region` in your `garage.toml` | `eu-central-1` |
| `AWS_REQUEST_CHECKSUM_CALCULATION` | Set to `when_required` for S3-compatible storage providers | — |
| `AWS_RESPONSE_CHECKSUM_VALIDATION` | Set to `when_required` for S3-compatible storage providers | — |

### Limits

| Variable | Description | Default |
|----------|-------------|---------|
| `MAX_UPLOAD_BYTES` | Maximum upload size in bytes (applies to both recordings and file uploads) | `524288000` (500 MB) |
| `MAX_VIDEOS_PER_MONTH` | Maximum videos a user can create per month (recordings + uploads). Set to `0` for unlimited | `0` (unlimited); `25` when billing is configured |
| `MAX_VIDEO_DURATION_SECONDS` | Maximum recording duration in seconds. Set to `0` for unlimited | `0` (unlimited); `300` (5 min) when billing is configured |
| `MAX_PLAYLISTS` | Maximum playlists a free-tier user can create. Set to `0` for unlimited | `0` (unlimited); `3` when billing is configured |
| `MAX_WORKSPACES` | Maximum workspaces a free-tier user can own. Set to `0` for unlimited | `0` (unlimited); `1` when billing is configured |

### API Documentation

| Variable | Description | Default |
|----------|-------------|---------|
| `API_DOCS_ENABLED` | Serve interactive API docs at `/api/docs` | `false` |

### Branding

| Variable | Description | Default |
|----------|-------------|---------|
| `BRANDING_ENABLED` | Allow users to customize watch page branding (logo, colors, footer) | `false` |
| `BRANDING_DEFAULT_NAME` | Name shown in place of "SendRec": on every watch, embed and playlist page, and in the app itself — the browser tab, the navigation and the sign-in pages. Users' own branding still takes precedence on viewer pages. The `BRANDING_DEFAULT_*` variables apply whether or not `BRANDING_ENABLED` is on | — |
| `BRANDING_DEFAULT_LOGO_URL` | Logo for those same pages, and the app's favicon: an `https://` URL or a path on this host such as `/images/acme.png` | — |
| `BRANDING_DEFAULT_COLOR_BACKGROUND` | Page background, as `#rrggbb` | — |
| `BRANDING_DEFAULT_COLOR_SURFACE` | Card and panel colour, as `#rrggbb` | — |
| `BRANDING_DEFAULT_COLOR_TEXT` | Text colour, as `#rrggbb` | — |
| `BRANDING_DEFAULT_COLOR_ACCENT` | Accent colour for buttons and links, as `#rrggbb`: on viewer pages and across the app. In the app, each theme shifts it toward white or black only as far as needed to read on that theme's background (WCAG AA, 4.5:1), and button text turns white or black, whichever reads better | — |
| `BRANDING_DEFAULT_FOOTER_TEXT` | Footer text on those pages | — |

### Registration

| Variable | Description | Default |
|----------|-------------|---------|
| `REGISTRATION_ENABLED` | Allow new user signups. Set to `false` to disable the registration form and API endpoint | `true` |
| `SOCIAL_REGISTRATION_ENABLED` | Allow a first-time Google, Microsoft, GitHub or OIDC sign-in to create an account, independently of the registration form. Provider restrictions such as `GOOGLE_AUTH_ALLOWED_DOMAINS` and `OIDC_AUTH_ALLOWED_DOMAINS` still apply. Only Google and OIDC have a domain allowlist, so with Microsoft or GitHub configured this lets any account on those services sign up | value of `REGISTRATION_ENABLED` |
| `PLAN_BADGE_ENABLED` | Show the plan badge ("Free"/"Pro"/"Business") next to the SendRec logo. Off by default for self-hosters; set to `true` to surface upgrade tiers | `false` |

### Analytics (optional)

| Variable | Description | Default |
|----------|-------------|---------|
| `ANALYTICS_SCRIPT` | A `<script>` tag to inject on every watch page. Works with any analytics provider (Umami, Plausible, Matomo, etc.). The CSP nonce is added automatically. Example: `<script defer src="/script.js" data-website-id="xxx"></script>` | — |

### Nextcloud integration (optional)

| Variable | Description | Default |
|----------|-------------|---------|
| `ALLOWED_FRAME_ANCESTORS` | Space-separated list of domains allowed to embed SendRec in iframes (CSP `frame-ancestors`). Set to your Nextcloud URL for rich link previews. Example: `https://nextcloud.example.com` | `'self'` |

API keys for machine-to-machine access (used by the Nextcloud integration for video search) are managed per-user in **Settings > API Keys**. Each user generates their own keys — no server-side configuration needed.

### Transcription (optional)

| Variable | Description | Default |
|----------|-------------|---------|
| `TRANSCRIPTION_ENABLED` | Enable automatic video transcription | `false` |
| `TRANSCRIPTION_PROVIDER` | `local`, `openai`, or `deepgram` | `local` |
| `WHISPER_MODEL_PATH` | Path to the whisper.cpp model file (only for `local`) | `/models/ggml-small.bin` |
| `TRANSCRIPTION_API_URL` | Base URL for OpenAI-compatible providers (omit for `https://api.openai.com`) | — |
| `TRANSCRIPTION_API_KEY` | API key for cloud providers | — |
| `TRANSCRIPTION_MODEL` | Model name; defaults `whisper-1` (openai), `nova-3` (deepgram) | — |
| `TRANSCRIPTION_TIMEOUT_SECONDS` | HTTP timeout for cloud calls (seconds) | `300` |

**Provider notes:**
- `local` — runs `whisper-cli` on the app container; CPU-bound. Best for full privacy or offline deployments.
- `openai` — POSTs audio to any OpenAI-compatible `/v1/audio/transcriptions` endpoint. Works with OpenAI Whisper, Groq Whisper, Scaleway Speech-to-Text, self-hosted Faster-Whisper, etc.
- `deepgram` — POSTs audio to `https://api.deepgram.com/v1/listen`. US-hosted.

### AI Summaries (optional)

Generate automatic summaries and chapter markers for transcribed videos using any OpenAI-compatible API.

| Variable | Description | Default |
|----------|-------------|---------|
| `AI_ENABLED` | Enable AI summary generation after transcription | `false` |
| `AI_BASE_URL` | OpenAI-compatible API base URL | — |
| `AI_API_KEY` | API key for the AI provider | — |
| `AI_MODEL` | Model name to use | `mistral-small-latest` |
| `AI_TIMEOUT` | HTTP timeout for AI API requests. Applies to all providers. Increase for slower endpoints like local Ollama. Uses Go duration format (`60s`, `5m`, `10m`) | `60s` |

**Supported providers:** Any OpenAI-compatible API — Mistral AI, OpenAI, Ollama (local), and others.

Examples:
- **Mistral AI:** `AI_BASE_URL=https://api.mistral.ai`, `AI_API_KEY=your-key`, `AI_MODEL=mistral-small-latest`
- **OpenAI:** `AI_BASE_URL=https://api.openai.com`, `AI_API_KEY=your-key`, `AI_MODEL=gpt-4o-mini`
- **Ollama (local):** `AI_BASE_URL=http://ollama:11434`, `AI_API_KEY=` (empty), `AI_MODEL=llama3.2`, `AI_TIMEOUT=5m`

### Webhooks (optional)

Receive real-time event notifications via HTTP POST to any URL. Events include video created, ready, deleted, viewed, commented, milestone reached, and CTA clicked. Each request includes an `X-Webhook-Signature` header (HMAC-SHA256) for payload verification.

1. In SendRec **Settings > Webhooks**, enter your endpoint URL and click Save
2. A signing secret is auto-generated — copy it to verify signatures on your end
   - Optional: add **Custom headers**, one `Name: value` per line, such as `Authorization: Bearer <token>` for endpoints that require an API token. They are sent with every delivery
3. Click **Send test event** to verify delivery
4. Recent deliveries (last 50) are shown in Settings with status codes and response bodies

No server-side configuration is needed — each user configures their own webhook URL and secret in Settings.

### Slack notifications (optional)

Receive view and comment notifications in a Slack channel via incoming webhooks.

1. Go to [api.slack.com/apps](https://api.slack.com/apps) and create a new app (From scratch)
2. Under **Incoming Webhooks**, activate and add a webhook to your channel
3. Copy the webhook URL
4. In SendRec **Settings > Slack Notifications**, paste the URL and click Save
5. Click **Send test message** to verify

No server-side configuration is needed — each user configures their own webhook URL in Settings.

### Billing (optional)

Enable subscription billing with [Creem](https://creem.io) (EU merchant of record). When configured, users see a billing section in Settings where they can upgrade to Pro. Without these variables, all users get the free tier and no billing UI is shown.

| Variable | Description |
|----------|-------------|
| `CREEM_API_KEY` | Creem API key. Test keys (`creem_test_` prefix) auto-route to `test-api.creem.io`; production keys use `api.creem.io` |
| `CREEM_PRO_PRODUCT_ID` | Creem product ID for the Pro plan. Must be a recurring/subscription product, not one-time |
| `CREEM_WEBHOOK_SECRET` | Signing secret for verifying Creem webhook payloads (HMAC-SHA256) |

**Creem webhook URL:** Configure `https://your-domain.com/api/webhooks/creem` in the Creem dashboard. Subscribe to all subscription events (`subscription.active`, `subscription.paid`, `subscription.canceled`, `subscription.expired`).

**Self-hosters without billing:** Skip these variables entirely. Without billing there are no limits by default; set `MAX_VIDEOS_PER_MONTH`, `MAX_VIDEO_DURATION_SECONDS`, `MAX_PLAYLISTS` or `MAX_WORKSPACES` to cap usage.

### Email notifications (optional)

SendRec supports two email backends: [Listmonk](https://listmonk.app) (preferred when configured) and direct SMTP. If neither is configured, **email confirmation is automatically skipped** at signup so new users can sign in immediately.

#### Listmonk

Only the base URL and credentials are required — all template IDs are optional. When a template ID is not set, a plain HTML fallback email is sent automatically.

| Variable | Description |
|----------|-------------|
| `LISTMONK_URL` | Listmonk instance URL |
| `LISTMONK_USER` | Listmonk API username |
| `LISTMONK_PASSWORD` | Listmonk API password |
| `LISTMONK_TEMPLATE_ID` | Template ID for share link emails (optional — fallback sends plain email) |
| `LISTMONK_COMMENT_TEMPLATE_ID` | Template ID for new comment notifications (optional) |
| `LISTMONK_VIEW_TEMPLATE_ID` | Template ID for view notifications and weekly digest (optional) |
| `LISTMONK_CONFIRM_TEMPLATE_ID` | Template ID for email confirmation on signup (optional). Template variables: `{{ .Tx.Data.name }}`, `{{ .Tx.Data.confirmLink }}`. Confirmation emails bypass the allowlist |
| `LISTMONK_WELCOME_TEMPLATE_ID` | Template ID for the welcome email after email confirmation (optional). Template variables: `{{ .Tx.Data.name }}`, `{{ .Tx.Data.dashboardURL }}`. Bypasses the allowlist |
| `LISTMONK_ONBOARDING_DAY2_TEMPLATE_ID` | Template ID for day 2 onboarding email (optional). Bypasses the allowlist |
| `LISTMONK_ONBOARDING_DAY7_TEMPLATE_ID` | Template ID for day 7 onboarding email (optional). Bypasses the allowlist |
| `LISTMONK_ORG_INVITE_TEMPLATE_ID` | Template ID for workspace invitation emails (optional). Template variables: `{{ .Tx.Data.orgName }}`, `{{ .Tx.Data.inviterName }}`, `{{ .Tx.Data.acceptLink }}`. Bypasses the allowlist |
| `LISTMONK_RETENTION_WARNING_TEMPLATE_ID` | Template ID for data retention warning emails (optional). Template variables: `{{ .Tx.Data.videos }}`, `{{ .Tx.Data.expiryDate }}`. Bypasses the allowlist |
| `EMAIL_ALLOWLIST` | Comma-separated list of allowed recipient domains (`@example.com`) and addresses (`alice@example.com`). When set, emails are only sent to matching recipients (except confirmation, welcome, onboarding, invite, and retention emails). Useful for staging/preview environments |

#### SMTP (used when Listmonk is not set)

Set `SMTP_HOST` to enable a direct SMTP relay (Gmail, SES, Postmark, your own server). All transactional emails use the same plain HTML bodies as the Listmonk fallback.

| Variable | Description |
|----------|-------------|
| `SMTP_HOST` | SMTP server hostname (e.g. `smtp.gmail.com`) |
| `SMTP_PORT` | SMTP server port (default `587`) |
| `SMTP_USERNAME` | Auth username (omit for unauthenticated relays) |
| `SMTP_PASSWORD` | Auth password / app password |
| `SMTP_TLS` | `starttls` (default — fails if server does not advertise STARTTLS), `tls` (implicit TLS, use port 465), `auto` (try STARTTLS, fall back to plaintext — **plaintext-only relays must be unauthenticated**: when `SMTP_USERNAME` is set, the Go stdlib refuses PLAIN auth on a non-TLS connection unless the host is `localhost`, so configure either `starttls`/`tls` for authenticated relays or omit credentials entirely), or `none` (plaintext, same auth restriction). Any other value (typo, whitespace, unsupported keyword) is coerced to `starttls` with a startup warning so a misconfigured `start_tls` cannot silently downgrade to plaintext. |
| `EMAIL_FROM_ADDRESS` | `From:` address used for both Listmonk and SMTP (default `noreply@sendrec.eu`) |
| `EMAIL_FROM_NAME` | Optional `From:` display name. Leave unset to keep the current bare-address header. The SMTP/sendmail envelope sender (`MAIL FROM`) always stays `EMAIL_FROM_ADDRESS`. The header is built with Go's `mail.Address`, which quotes names containing `,` `<` `"` and RFC 2047-encodes non-ASCII. |

#### File templates (SMTP / sendmail)

Set `EMAIL_TEMPLATE_DIR` to a directory of optional overrides. SendRec supplies a built-in subject and HTML body for every transactional mail; you only need the files you want to change. Templates are parsed at startup — a broken or empty file logs a warning and that part falls back to the built-in. Template changes require an application restart (no hot reload).

Precedence for each mail type:

1. Configured Listmonk template ID, if set. Listmonk then owns subject and body. SendRec does **not** send `txRequest.subject` on the Listmonk JSON payload, so a Listmonk template's own subject wins even if a `*.subject.tmpl` file exists. The file templates are still rendered into the JSON `body` field and are used if Listmonk fails and sendmail fallback is enabled.
2. A valid file in `EMAIL_TEMPLATE_DIR`, if present (subject and HTML independently).
3. The built-in SendRec template.

Expected layout:

```text
/app/email-templates/
  password-reset.subject.tmpl
  password-reset.html.tmpl
  org-invite.html.tmpl          # subject falls back to built-in
```

Bodies are `html/template` (dynamic values are escaped for HTML). Subjects are `text/template` so names like `AT&T` are not turned into `AT&amp;T` in the Subject header.

| File stem | Mail | Template data |
|-----------|------|----------------|
| `password-reset` | Password reset | `{{.Name}}`, `{{.ResetLink}}` |
| `comment-notification` | New comment | `{{.Name}}`, `{{.VideoTitle}}`, `{{.CommentAuthor}}`, `{{.CommentBody}}`, `{{.WatchURL}}` |
| `view-notification` | Single-video view | `{{.Name}}`, `{{.VideoTitle}}`, `{{.WatchURL}}`, `{{.ViewCount}}` |
| `email-confirmation` | Signup confirmation | `{{.Name}}`, `{{.ConfirmLink}}` |
| `welcome` | Welcome after confirmation | `{{.Name}}`, `{{.DashboardURL}}`, `{{.GitHubURL}}` |
| `onboarding-day2` | Day-two onboarding | `{{.Name}}`, `{{.DashboardURL}}` |
| `onboarding-day7` | Day-seven onboarding | `{{.Name}}`, `{{.DashboardURL}}` |
| `weekly-digest` | Weekly digest | `{{.Name}}`, `{{.TotalViews}}`, `{{.TotalComments}}`, `{{.Videos}}` (each: `.Title`, `.ViewCount`, `.CommentCount`, `.WatchURL`) |
| `org-invite` | Workspace invitation | `{{.OrgName}}`, `{{.InviterName}}`, `{{.AcceptLink}}` |
| `retention-warning` | Retention warning | `{{.ExpiryDate}}`, `{{.Videos}}` (each: `.Title`, `.WatchURL`) |
| `invoice-email-changed` | Notice to the old invoice address after it changes (always uses this body, never a Listmonk template) | `{{.NewEmail}}` |
| `viewer-code` | One-time code for a verified email gate (always uses this body, never a Listmonk template) | `{{.Code}}` |

Helm: set `env.emailTemplateDir` and mount the files with `deployment.extraVolumes` / `extraVolumeMounts`.

Listmonk templates keep the existing `{{ .Tx.Data.* }}` variables documented above; those are independent of the file-template fields.

#### Sendmail (opt-in fallback)

If you run a local MTA (postfix, exim, etc.) and want SendRec to use the `sendmail(8)` binary, set:

| Variable | Description |
|----------|-------------|
| `EMAIL_USE_SENDMAIL` | `true` to enable. Off by default. The binary must be on `$PATH` — if it isn't, the deployment is treated as having no email backend (registrations auto-verify). |

When enabled, sendmail is also used as a fallback if Listmonk is set but the request fails.

**No email backend at all:** Leave `LISTMONK_URL`, `SMTP_HOST`, and `EMAIL_USE_SENDMAIL` unset. New accounts skip email confirmation and can sign in immediately. Existing unverified users from a previous configuration will be blocked from login until `email_verified` is flipped manually:

```sql
UPDATE users SET email_verified = true WHERE email_verified = false;
```

**Upgrade note:** Pre-1.85 builds silently used `sendmail(8)` whenever Listmonk wasn't configured. With this release, sendmail is opt-in via `EMAIL_USE_SENDMAIL=true`. If your deployment relied on the implicit sendmail fallback, set the variable explicitly.

### Social login / SSO (optional)

SendRec supports Google, Microsoft, GitHub and one self-hosted OpenID Connect identity provider (Authentik, Keycloak, Zitadel…) as login providers. Set the client ID and secret pair for each provider you want to enable; providers without credentials are simply not advertised on the login screen.

To let anyone in your Google Workspace domain sign up while the registration form stays closed, set `REGISTRATION_ENABLED=false`, `SOCIAL_REGISTRATION_ENABLED=true` and `GOOGLE_AUTH_ALLOWED_DOMAINS=yourcompany.com`, and configure only Google. Microsoft and GitHub have no domain allowlist.

| Variable | Description |
|----------|-------------|
| `GOOGLE_CLIENT_ID` | Google OAuth 2.0 client ID |
| `GOOGLE_CLIENT_SECRET` | Google OAuth 2.0 client secret |
| `MICROSOFT_CLIENT_ID` | Microsoft (Entra ID) OAuth 2.0 client ID |
| `MICROSOFT_CLIENT_SECRET` | Microsoft (Entra ID) OAuth 2.0 client secret |
| `GITHUB_SSO_CLIENT_ID` | GitHub OAuth App client ID |
| `GITHUB_SSO_CLIENT_SECRET` | GitHub OAuth App client secret |
| `GOOGLE_AUTH_ALLOWED_DOMAINS` | Comma-separated list of email domains permitted to sign in with Google (e.g. `example.com,partner.com`). When set, only verified Google accounts whose email domain matches one of these entries can authenticate. Exact match only — `example.com` does **not** imply `mail.example.com`. Leave unset to allow any Google account |
| `OIDC_ISSUER_URL` | Issuer URL of your OpenID Connect provider (e.g. `https://auth.example.com/application/o/sendrec/`). Enables the OIDC button. If discovery fails at startup, the button is left out and the error is logged |
| `OIDC_CLIENT_ID` | OIDC client ID |
| `OIDC_CLIENT_SECRET` | OIDC client secret |
| `OIDC_DISPLAY_NAME` | Provider name on the login button ("Continue with Authentik"). Default `SSO` |
| `OIDC_AUTH_ALLOWED_DOMAINS` | Like `GOOGLE_AUTH_ALLOWED_DOMAINS`, for the OIDC provider. Leave unset to allow anyone your identity provider lets sign in to SendRec |
| `OIDC_REQUIRE_EMAIL_VERIFIED` | Reject sign-in unless the identity provider sends `email_verified: true`. Default `true`. Some providers (Authentik included) send `false` unless configured otherwise; set `false` only if your identity provider controls every user's email address, since SendRec links a sign-in to the existing account with that email |
| `OIDC_DEFAULT_WORKSPACE` | Workspace ID to add users to as members the first time they sign in with OIDC, so new colleagues need no invite. Removing someone from the workspace later is not undone by their next sign-in |

Configure the following authorized redirect URIs in each provider's console (replace `<your-base-url>` with your `BASE_URL`, no trailing slash):

| Provider | Redirect URI |
|----------|--------------|
| Google | `https://<your-base-url>/api/auth/sso/google/callback` |
| Microsoft | `https://<your-base-url>/api/auth/sso/microsoft/callback` |
| GitHub | `https://<your-base-url>/api/auth/sso/github/callback` |
| OIDC | `https://<your-base-url>/api/auth/sso/oidc/callback` |

For SAML / per-organization OIDC enforcement, see the in-app workspace settings.

Workspace SSO refuses OIDC issuers and SAML metadata URLs that resolve to loopback, private or link-local addresses, because workspace admins choose those URLs. If your identity provider is on an internal network, set `SSO_ALLOW_PRIVATE_ISSUERS=true`, and only if you trust every workspace admin. The `OIDC_ISSUER_URL` provider above is set by you, so it isn't restricted.

The first time someone with an existing account signs in through workspace SSO, they confirm the connection once with their SendRec password. People without a password set one through "Forgot password" first, which needs a working email backend. Accounts the workspace created, through SSO or SCIM, sign in directly.

## S3_PUBLIC_ENDPOINT explained

Video recordings and file uploads use presigned S3 URLs. The app generates these URLs using `S3_PUBLIC_ENDPOINT` so the browser can upload directly to storage (MP4, WebM, and MOV files are supported).

- **In development:** Garage is exposed on `localhost:3900`, no `S3_PUBLIC_ENDPOINT` needed
- **In production:** Garage typically runs behind a reverse proxy. `S3_ENDPOINT` points to the internal Docker hostname (`http://garage:3900`), but browsers can't reach that. Set `S3_PUBLIC_ENDPOINT` to the external URL (e.g. `https://storage.example.com`) so presigned URLs work

## Using other S3-compatible storage

SendRec works with any S3-compatible storage provider. Just set the `S3_ENDPOINT`, `S3_ACCESS_KEY`, `S3_SECRET_KEY`, and `S3_BUCKET` environment variables. Examples:

- **Hetzner Object Storage:** `S3_ENDPOINT=https://fsn1.your-objectstorage.com`
- **Cloudflare R2:** `S3_ENDPOINT=https://<account-id>.r2.cloudflarestorage.com`
- **Backblaze B2:** `S3_ENDPOINT=https://s3.eu-central-003.backblazeb2.com`
- **AWS S3:** `S3_ENDPOINT=https://s3.eu-central-1.amazonaws.com`

When using a managed S3 provider, you don't need the `garage` service in your Docker Compose file — just the `sendrec` and `postgres` services.

## Removing usage limits

By default, SendRec enforces free tier limits (25 videos/month, 5 min max duration, 3 playlists, 1 workspace). For self-hosted instances, disable them:

```yaml
environment:
  - MAX_VIDEOS_PER_MONTH=0        # 0 = unlimited
  - MAX_VIDEO_DURATION_SECONDS=0  # 0 = unlimited
  - MAX_PLAYLISTS=0               # 0 = unlimited
  - MAX_WORKSPACES=0              # 0 = unlimited
```

## Enabling transcription

The Docker image includes `whisper-cli`. To enable transcription, download a whisper model and mount it:

```yaml
services:
  sendrec:
    volumes:
      - ./models:/models:ro
    environment:
      - TRANSCRIPTION_ENABLED=true
      - WHISPER_MODEL_PATH=/models/ggml-small.bin
```

Download the model (~466 MB):
```bash
mkdir -p models
curl -L -o models/ggml-small.bin \
  https://huggingface.co/ggerganov/whisper.cpp/resolve/main/ggml-small.bin
```

Without the model, transcription requests are marked failed; everything else works normally.

## Updating

To update a running instance to the latest version:

```bash
docker compose pull sendrec
docker compose up -d sendrec
```

Database migrations run automatically on startup — no manual steps needed. The app checks for pending migrations and applies them before accepting requests.

Migration 75 enforces each new video's transcription preference even while older instances are still running. Keep this migration applied to retain that protection. Route manual transcription requests for opted-out videos to an instance that supports the account setting. Earlier versions use the same queue operation for manual and automatic requests.

To pin a specific version instead of `latest`:

```yaml
services:
  sendrec:
    image: ghcr.io/sendrec/sendrec:v1.70.0
```

Check the [releases page](https://github.com/sendrec/sendrec/releases) for available versions and changelogs.

**Backup first.** Before major updates, back up your PostgreSQL database:

```bash
docker compose exec postgres pg_dump -U sendrec sendrec > backup.sql
```

## Reverse proxy example (Caddy)

```
videos.example.com {
    reverse_proxy sendrec:8080
}

storage.example.com {
    reverse_proxy garage:3900
}
```
