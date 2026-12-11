# stay-alive

A single-binary Go service with a web UI that keeps free-tier **Supabase** projects and **Upstash Redis** databases from being paused for inactivity, plus any **Postgres** database or **HTTP** endpoint. Add targets from the browser, pick a cron schedule, and it pings them for you. Targets and ping history are stored in **Neon** (serverless Postgres).

## Inspiration
> "Been learning Go on the side, so I decided to build something to fix a recurring pain point as a dev. My serverless Redis instances from [Upstash](https://upstash.com/) kept shutting down due to inactivity. (I don't blame them - I have 20+ instances!)"  
> — @MrMarciaOng

![Stay-Alive Banner](https://img.shields.io/badge/STAY--ALIVE-Go_Keep--Alive_Monitor-1E1E1E?style=for-the-badge&logo=go&logoColor=00ADD8&labelColor=3ECF8E)

![Go Version](https://img.shields.io/badge/go-1.25+-00ADD8?logo=go)
![Supabase](https://img.shields.io/badge/supabase-3ECF8E?logo=supabase&logoColor=white)
![Upstash](https://img.shields.io/badge/upstash-00E9A3?logo=upstash&logoColor=white)
![Neon](https://img.shields.io/badge/neon-00E599?logo=neon&logoColor=black)
![License](https://img.shields.io/badge/license-MIT-blue)

## Features

- **Keep-alive pingers**
  - **Supabase**: queries a real table through the REST API (`GET /rest/v1/<table>?select=*&limit=1`), which counts as database activity and resets the 7-day pause timer. Works with both the new `sb_publishable_…` keys and legacy `anon` JWT keys.
  - **Upstash**: paste either the **REST URL + token** or the **`rediss://` connection string** from the Upstash console; sends `PING`.
  - **Postgres**: runs `SELECT 1` (or your SQL). Compatible with Supabase's transaction pooler on port 6543.
  - **Redis**: any `redis://` / `rediss://` server.
  - **HTTP**: `GET`/`HEAD`/`POST` health checks.
- **Web UI** (embedded in the binary, no build step): add/edit/pause/delete targets, **Test Connection** before saving, **Ping Now**, uptime sparklines, next-run countdown, activity log. Schedule changes take effect immediately.
- **Neon storage**: targets and the last 200 results per target live in Neon. Credentials are **encrypted with AES-256-GCM** before they leave your VPS (`STAY_ALIVE_ENCRYPTION_KEY`), and ping history is written in batches so Neon can scale to zero.
- **Built for a VPS behind NGINX**: required login (Basic Auth), CSRF protection, security headers, loopback-only listener. Ships with an NGINX site config, a systemd unit, and Docker Compose.
- No database? It falls back to local JSON files (`config.json` / `history.json`).

## How it works

```
 browser ──HTTPS──> NGINX (your domain) ──> stay-alive :8080 (127.0.0.1 only)
                                              │  in-memory targets + cron scheduler
                                              │
                              writes only ──> │ ──> Neon Postgres (stay_alive_targets, stay_alive_pings)
                                              │
                         scheduled pings ──>  Supabase REST · Upstash · Postgres · HTTP
```

Everything is loaded from Neon into memory at startup. The UI and scheduler read from memory. Neon is touched only when you change a target, and when the batch of new ping results is written (every 10 minutes by default). Idle database connections close after 45 seconds, so **Neon can scale to zero** instead of burning compute hours.

## Quick start (local)

```bash
# Local JSON storage, no database, no login (only localhost requests are served):
go run . -insecure-no-auth -addr 127.0.0.1:8080

# Or with Neon:
export DATABASE_URL='postgresql://…neon.tech/neondb?sslmode=require&channel_binding=require'
export STAY_ALIVE_ENCRYPTION_KEY="$(openssl rand -base64 32)"   # save this somewhere safe
export STAY_ALIVE_PASSWORD='pick-a-password'
go run . -addr 127.0.0.1:8080
```

Open http://127.0.0.1:8080 and click **+ Add Target**. The tables are created automatically on first start. The same encryption key is needed on every start.

## Adding targets

### Supabase

| Field | Where to find it |
|---|---|
| Project URL | Supabase Dashboard → Project Settings → Data API (`https://<ref>.supabase.co`) |
| API key | Project Settings → API Keys → **publishable** key (`sb_publishable_…`) or the legacy `anon` key |
| Table | Any table. To use a dedicated empty one, run this in the SQL editor: |

```sql
create table if not exists public.keep_alive (id int primary key);
alter table public.keep_alive enable row level security;
```

With RLS on and no policies, nothing is readable by the key, but PostgREST still runs the `SELECT` against Postgres, and that is the activity Supabase looks for. A daily schedule (`0 9 * * *`) leaves plenty of margin before the 7-day limit.

### Upstash

In the Upstash console, open your database and copy one of:

- **REST**: `UPSTASH_REDIS_REST_URL` (`https://<db>.upstash.io`) **and** `UPSTASH_REDIS_REST_TOKEN`, or
- **TCP**: the `rediss://default:<password>@<db>.upstash.io:6379` URL (no token needed).

Pick the **Upstash** type in the UI and paste. The token field only appears for REST URLs.

## Deploying on your VPS (Neon + NGINX)

### 1. Create the Neon database

Create a project at [neon.tech](https://neon.tech), then copy the connection string from **Connect**. The pooled and direct strings both work.

### 2. Run Stay Alive (pick one)

**systemd + static binary**

```bash
# On your laptop: build for the VPS (use arm64 for ARM servers)
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o stay-alive-linux-amd64 .
scp stay-alive-linux-amd64 deploy/stay-alive.service .env.example you@vps:/tmp/

# On the VPS:
sudo install -m 755 /tmp/stay-alive-linux-amd64 /usr/local/bin/stay-alive
sudo useradd --system --home /var/lib/stay-alive --shell /usr/sbin/nologin stayalive
sudo install -d -o stayalive -g stayalive /var/lib/stay-alive
sudo install -d -m 700 /etc/stay-alive
sudo install -m 600 /tmp/.env.example /etc/stay-alive/stay-alive.env
sudo nano /etc/stay-alive/stay-alive.env      # DATABASE_URL, STAY_ALIVE_ENCRYPTION_KEY, STAY_ALIVE_PASSWORD, TZ
sudo install -m 644 /tmp/stay-alive.service /etc/systemd/system/stay-alive.service
sudo systemctl daemon-reload
sudo systemctl enable --now stay-alive
journalctl -u stay-alive -f
```

**Docker Compose**

```bash
git clone <this repo> && cd stay-alive
cp .env.example .env && chmod 600 .env
nano .env                                     # DATABASE_URL, STAY_ALIVE_ENCRYPTION_KEY, STAY_ALIVE_PASSWORD, TZ
docker compose up -d --build
docker compose logs -f
```

Both listen on `127.0.0.1:8080` only.

### 3. Expose it on your domain with NGINX

```bash
# DNS: point keepalive.yourdomain.com at the VPS first.
sudo cp deploy/nginx/stay-alive.conf /etc/nginx/sites-available/stay-alive
sudo sed -i 's/keepalive.example.com/keepalive.yourdomain.com/' /etc/nginx/sites-available/stay-alive
sudo ln -s /etc/nginx/sites-available/stay-alive /etc/nginx/sites-enabled/stay-alive
sudo nginx -t && sudo systemctl reload nginx

# HTTPS (do this before logging in: Basic Auth needs TLS)
sudo certbot --nginx -d keepalive.yourdomain.com

# Firewall: only SSH + NGINX are public; 8080 stays closed
sudo ufw allow OpenSSH && sudo ufw allow 'Nginx Full' && sudo ufw enable
```

Open `https://keepalive.yourdomain.com`, log in with `STAY_ALIVE_USER` / `STAY_ALIVE_PASSWORD`, and add your Supabase and Upstash projects.

### Moving existing targets into Neon

`-import` copies targets from any config file (v1 `"servers"` or v2 `"targets"`) into the active storage and exits. Re-running it is safe because targets that already exist are skipped:

```bash
DATABASE_URL=… STAY_ALIVE_ENCRYPTION_KEY=… stay-alive -import prod-config.json
```

## Configuration

| Flag | Environment variable | Default | Description |
|---|---|---|---|
| `-database-url` | `DATABASE_URL` | *(empty)* | Neon/Postgres connection string. When empty, JSON files are used. |
| — | `STAY_ALIVE_ENCRYPTION_KEY` | *(empty)* | Encrypts stored credentials. `openssl rand -base64 32`. **Back it up.** |
| `-addr` | `STAY_ALIVE_ADDR` / `PORT` | `:8080` | Listen address. Use `127.0.0.1:8080` behind NGINX. |
| `-auth-user` | `STAY_ALIVE_USER` | `admin` | UI username. |
| `-auth-pass` | `STAY_ALIVE_PASSWORD` | *(required)* | UI password. The server refuses to start without one. |
| `-insecure-no-auth` | `STAY_ALIVE_INSECURE_NO_AUTH` | `false` | Local development only: run without a password. Only requests made from the same machine to `localhost` are served, so it does not work through Docker port mapping or NGINX. |
| `-history-flush` | `STAY_ALIVE_HISTORY_FLUSH` | `10m` (database) / `0` (files) | Batch interval for writing ping history. `0` writes immediately. |
| `-ping-on-startup` | `STAY_ALIVE_PING_ON_STARTUP` | `true` | Ping every enabled target once at startup. |
| `-config` | `STAY_ALIVE_CONFIG` | `config.json` | Targets file (only without `DATABASE_URL`). |
| `-history` | `STAY_ALIVE_HISTORY` | `history.json` next to config | History file (only without `DATABASE_URL`). |
| `-import <file>` | — | — | Import targets from a JSON file and exit. |
| `-encrypt-existing` | — | — | Encrypt credentials stored before a key was set, then exit. |
| `-once` | — | `false` | Ping all enabled targets once and exit (for a host crontab). |
| — | `TZ` | system | Time zone for cron schedules. |

Schedules use standard 5-field cron (`minute hour day-of-month month day-of-week`).

## Notes on Neon usage

- Neon's free plan suspends compute after 5 minutes idle and bills compute only while it is awake. Stay Alive wakes Neon only when you change a target and when it writes the batch of new ping results (at most once per `STAY_ALIVE_HISTORY_FLUSH`, default 10 minutes, and only if there is something to write).
- With daily keep-alive schedules Neon is awake a few minutes a day. Even frequent schedules wake it at most once per flush interval; raise the interval (e.g. `30m`) to save more compute. Results always appear in the UI immediately.
- On shutdown, pending results are flushed (Docker gets a 45s stop grace period for this).
- The app creates two tables, `stay_alive_targets` and `stay_alive_pings`, so it can share a database with other projects.

## Security

- Run behind HTTPS (NGINX + certbot). `STAY_ALIVE_PASSWORD` is required; the app refuses to start without it unless you pass `-insecure-no-auth`, which then only answers requests made from the same machine to `localhost`.
- Credentials never go back to the browser. The UI receives masked previews (passwords in URLs, password/token query parameters, API keys, auth-like headers). When you edit a target, a blank or masked secret keeps the stored one, **but only if the URL still points at the same host, port and user**. Change the host and you must re-enter the secret, so a stored key can never be sent to a new server.
- Supabase keys and custom headers are dropped if a target redirects to a different host.
- Cross-site `POST`/`PUT`/`DELETE` requests are rejected (Go's `http.CrossOriginProtection`), so another website can't use your logged-in browser to change targets.
- With `STAY_ALIVE_ENCRYPTION_KEY` set, URLs, API keys, and headers are encrypted in Neon with AES-256-GCM. Each value is bound to its target and to the fields that control how it is used (type, SQL query, table…). Editing those columns directly in the database, or swapping in an unencrypted URL, makes the target fail to load rather than sending your credentials somewhere new.
- Added the key after storing targets without one? Run `stay-alive -encrypt-existing` once (with `DATABASE_URL` and the key set) to encrypt them.

## Development

```bash
go test -race ./...

# Neon/Postgres store integration tests (drops and recreates the stay_alive_* tables):
STAY_ALIVE_TEST_DATABASE_URL='postgres://postgres:postgres@localhost:5432/postgres?sslmode=disable' \
  go test ./internal/pgstore/
```

## Release Process

```bash
git tag -a v2.1.0 -m "Neon storage, Upstash REST, NGINX deploy"
git push origin v2.1.0
```

GitHub Actions (`.github/workflows/release.yml`) runs the tests and publishes static binaries for `linux/amd64`, `linux/arm64`, `darwin/arm64`, and `darwin/amd64`.

## Contributors

<table>
  <tr>
    <td align="center">
      <a href="https://github.com/MrMarciaOng">
        <img src="https://avatars.githubusercontent.com/u/24979131" width="100px;" alt="MrMarciaOng"/>
        <br />
        <sub><b>MrMarciaOng</b></sub>
      </a>
      <br />Project Creator
    </td>
    <td align="center">
      <a href="https://github.com/sayyidkhan">
        <img src="https://avatars.githubusercontent.com/u/22993048" width="100px;" alt="sayyidkhan"/>
        <br />
        <sub><b>sayyidkhan</b></sub>
      </a>
      <br />Contributor
    </td>
  </tr>
</table>
