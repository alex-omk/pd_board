# PD Board

**English** | [Українська](README.uk.md)

[![CI](https://github.com/alex-omk/pd_board/actions/workflows/ci.yml/badge.svg)](https://github.com/alex-omk/pd_board/actions/workflows/ci.yml)

A web board for PagerDuty: all of your teams' open alerts on one page.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/board-dark.png">
  <img alt="PD Board: open alerts, two groups and the on-call calendar" src="docs/board-light.png">
</picture>

- **Actions**: Acknowledge, Resolve, Reassign and Snooze, for one alert or several at once.
- **Details**: click a row to see the incident's alerts, notes and timeline.
- **History**: the Open | Resolved switch shows alerts resolved in the last 24 hours, 7 or 30 days.
- **Groups**: similar alerts are collected in their own tab or in one table row.
- **Filters**: by team and by assignee.
- **On call**: who is on call now, who is next, and a month calendar.

Every user has their own groups, filters, tab order and time zone.

## Quick start

```bash
docker run -d --name pdboard -p 8080:8080 -v pdboard-data:/data \
  -e BOARD_USERNAME=oncall -e BOARD_PASSWORD=change-me \
  ghcr.io/alex-omk/pd_board:v0.1.2
```

Open <http://localhost:8080>, sign in with that username and password and enter your PagerDuty
API key. If your PagerDuty account is in the EU, add `-e PD_API_URL=https://api.eu.pagerduty.com`.
The newest version is in [Packages](https://github.com/alex-omk/pd_board/pkgs/container/pd_board).

### Docker Compose

Builds the board from the source code.

1. Get the code and create `.env`:

   ```bash
   git clone https://github.com/alex-omk/pd_board.git
   cd pd_board
   cp .env.example .env
   ```

2. Set the sign-in password, `BOARD_PASSWORD`, in `.env` (the example's username is `oncall`).
   If your PagerDuty account is in the EU, change `PD_API_URL` too.

3. Start it:

   ```bash
   docker compose up -d --build
   ```

4. Open <http://localhost:8080>, sign in and enter your PagerDuty API key.

User settings are kept in the `pdboard-data` volume, so they survive restarts and updates.
`VERSION` sets the version shown at the bottom of the board; without it, that is `dev`:

```bash
VERSION=$(git describe --tags --always --dirty) docker compose up -d --build
```

## Sign-in

At least one method is required; you can use several at once.

| Method | Variables | Redirect URL |
|---|---|---|
| Password (one user) | `BOARD_USERNAME`, `BOARD_PASSWORD` | — |
| Authentik (OIDC) | `OIDC_ISSUER`, `OIDC_CLIENT_ID`, `OIDC_CLIENT_SECRET`, `BOARD_URL` | `BOARD_URL/auth/callback` |
| PagerDuty | `PD_OAUTH_CLIENT_ID`, `PD_OAUTH_CLIENT_SECRET`, `BOARD_URL` | `BOARD_URL/auth/pagerduty/callback` |

After a password or Authentik sign-in, the board asks for a PagerDuty API key. With a
personal key, actions are made in your name; with an account-level key, the board is
view-only. PagerDuty keys and tokens are kept only in memory, so they have to be entered
again after a restart.

- **Authentik**: Client type Confidential; make sure to pick a Signing Key.
- **PagerDuty**: a Scoped OAuth app, Confidential client, with the scopes `incidents.read`,
  `incidents.write`, `users.read`, `oncalls.read`, `schedules.read`,
  `escalation_policies.read`, `teams.read`.

## Configuration

Variables are set in `.env`; see [.env.example](.env.example) for a commented example.

| Variable | Default | |
|---|---|---|
| `PD_API_URL` | `https://api.pagerduty.com` | PagerDuty API address; `https://api.eu.pagerduty.com` for the EU |
| `PD_POLL_INTERVAL` | `30s` | how often alerts are refreshed, at least `5s` |
| `DB_FILE` | `/data/pdboard.db` in Docker, empty locally | SQLite database with user settings; if empty, they live in memory until a restart |
| `BOARD_PORT` | `8080` | board port; compose publishes the same one on the host, or `8880` if this isn't set |
| `METRICS_PORT` | `9090` | Prometheus metrics port, separate from the board |
| `BOARD_URL` | — | public address of the board, without a path; required for Authentik and PagerDuty sign-in |
| `BOARD_USERNAME`, `BOARD_PASSWORD` | — | password sign-in (one user) |
| `OIDC_ISSUER` | — | issuer address exactly as the provider gives it, including the trailing slash |
| `OIDC_CLIENT_ID`, `OIDC_CLIENT_SECRET` | — | OIDC client credentials |
| `OIDC_PROVIDER_NAME` | `Authentik` | name on the sign-in button |
| `OIDC_SCOPES` | `openid profile email` | OIDC scopes |
| `PD_OAUTH_CLIENT_ID`, `PD_OAUTH_CLIENT_SECRET` | — | PagerDuty app for signing in with PagerDuty |
| `PD_OAUTH_URL` | `https://identity.pagerduty.com` | PagerDuty OAuth server |
| `SESSION_TTL` | `12h` | how long a sign-in lasts, at least `5m` |
| `SESSION_SECRET` | — | key that signs sessions. You can set your own, 32 characters or more; if it isn't set, the board generates one once and keeps it in `session.key` next to `DB_FILE` |

## Group patterns

`*` means any text, `|` means or; case doesn't matter. For example, `*aws*|*gcp*` collects
every alert with "aws" or "gcp" in its title.

## Metrics

Prometheus metrics are served at `/metrics` on `METRICS_PORT`. Compose doesn't publish this
port. The metrics contain no user data or keys.

| Metric | What it shows | Labels |
|---|---|---|
| `pdboard_http_requests_total` | requests to the board | `route`, `method`, `code` |
| `pdboard_http_request_duration_seconds` | board response time | `route`, `method` |
| `pdboard_pagerduty_requests_total` | requests to the PagerDuty API (`code="error"`: no response) | `op`, `code` |
| `pdboard_pagerduty_request_duration_seconds` | PagerDuty API response time | `op` |
| `pdboard_polls_total` | alert list refreshes | `result`: `ok`, `error` |
| `pdboard_poll_duration_seconds` | how long a list refresh takes | — |
| `pdboard_incident_actions_total` | actions on alerts | `action`: `acknowledge`, `resolve`, `reassign`, `snooze`; `result`: `ok`, `already_resolved`, `not_acknowledged`, `error` |
| `pdboard_logins_total` | sign-in attempts | `method`: `local`, `oidc`, `pagerduty`, `api_key`; `result`: `ok`, `failed`, `blocked` |
| `pdboard_boards` | boards running in memory, one per PagerDuty key | — |
| `pdboard_pd_credentials` | sessions holding a PagerDuty key or token | — |
| `go_*`, `process_*` | Go runtime and process | — |

## Kubernetes

- Image: `ghcr.io/alex-omk/pd_board:v1.2.3`. There is no `latest` tag.
- Only one replica (`replicas: 1`, `strategy: Recreate`) and a volume on `/data`.
- Probes on the board port: `/livez` and `/readyz`.

## Release

A `v*` tag on a commit in `main` runs the tests, then builds and publishes the image. The
registry keeps the 5 latest versions.

```bash
git tag v1.2.3
git push origin v1.2.3
```

## Development

The Go code is in `src/`.

```bash
cd src
go test ./...
set -a && source ../.env && set +a && go run ./cmd/pdboard
```

---

PD Board is an independent project, not affiliated with or endorsed by PagerDuty, Inc.
