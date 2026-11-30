# mon-ngepet-be

Go API for the mon-ngepet web dashboard (monitoring and control for the SMC alert bots).

- Spec (single source of truth): `docs/specs/2026-11-27-web-dashboard-design.md` in the
  `trading-analysis` repo (copy in `../docs/specs/`).
- Contract: [`openapi.yaml`](openapi.yaml). Tagged `contract-v1` after owner review; later
  changes get a new tag and the FE regenerates its types from it.
- This repo never runs DDL. All migrations live in `trading-analysis/db/migrations/`
  (`2026-11-27-web.sql` for the web tables). The API refuses to start if they are missing.

Go ≥ 1.26, stdlib `net/http`, `pgx/v5`, `coder/websocket`. One flat `main` package.

## Run locally

```sh
cp .env.example .env            # fill WEB_OWNER_TELEGRAM_ID; secrets may come from ../.env
set -a; . ../.env; . ./.env; set +a
go run .                        # :8080
```

The FE dev server (`bun run dev` in `../mon-ngepet-fe`, `PUBLIC_API_MOCK=0`) proxies `/api` here.

Telegram login only works on a domain registered with BotFather (`/setdomain` on the v4 bot),
never on `localhost`. For local login put a tunnel (cloudflared / ngrok) in front of the FE dev
server, set `WEB_PUBLIC_URL` to the tunnel URL, and add its host to Vite's `server.allowedHosts`.

## Test

```sh
go test ./...                   # TestMetricsMatchView also runs when GOLD_JOURNAL_URI is set (read-only)
```

## Env

See [`.env.example`](.env.example). `WEB_PUBLIC_URL` is the only accepted `Origin` for mutating
requests; an `https://` URL also makes the `sid` cookie `Secure`.

## Container

```sh
docker build -t mon-ngepet-be .
docker run --rm -p 8080:8080 --env-file .env -v gold-smc-bot-v2_bot-var:/bot-var:ro mon-ngepet-be
```

Deploy next to the bots on the `npm-loop` network; Nginx Proxy Manager routes `/api/` here and
everything else to `web-ui` on the same host.
