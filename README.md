# pd_board

[![CI](https://github.com/alex-omk/pd_board/actions/workflows/ci.yml/badge.svg)](https://github.com/alex-omk/pd_board/actions/workflows/ci.yml)

Web board for open PagerDuty incidents (Go, Docker).

The backend polls `GET /incidents` (`statuses[]=triggered,acknowledged`, `date_range=all`,
for the teams users of that credential currently show — the union of their picks, no team
filter only if someone shows All teams; several pages at a time) every
`PD_POLL_INTERVAL` and keeps the result in memory;
the page renders from that cache, so viewers don't spend the PagerDuty rate limit.

**Teams** (the list next to the title). Each user picks what the board shows: **All
teams** (every team the credential can see), **My teams** (the user's own teams in
PagerDuty; the default when they have any) or any set of teams ticked in the list
(searchable; own teams first, marked "yours"). Every click applies at once; after a tick the
page reloads and the list stays open, so several teams can be ticked in a row. The choice is saved in the user's profile. Counters, the table and the on-call
sidebar all follow it; an incident of several teams shows if any of them is picked. An
account-level API key has no "my teams", so it starts with all teams. Needs `teams.read`
for PagerDuty OAuth sign-ins.

Tabs: **All** (open incidents) · **Acknowledged** · **High** · **Low**, then one tab per group.
Once there are groups, in Tabs mode All is called **Ungrouped** and lists only incidents
that are in no group; the other three list grouped incidents too (see Groups: Tabs | Rows).
No tab lists every incident then, so the header shows how many there are: **51 open**.
High and Low list only incidents nobody has acknowledged yet. Acknowledging from High/Low
fades the row out of that tab and moves it to Acknowledged. A tab's counter is always the
number of incidents it lists.
Columns: Urgency, Title, Created, Assigned to. Urgency, Created and Assigned to are
sortable (click the header; `?sort=urgency|created|assignee&dir=asc|desc`, kept across
tabs and auto-refresh). Default: newest first.

**Assigned to filter** (the funnel next to the "Assigned to" header). Ticks narrow the
table to incidents assigned to the ticked people: **Me** (the credential's PagerDuty user;
not shown for an account-level API key), **Unassigned**, and everyone assigned to the
shown teams' incidents (searchable), each with their number of incidents in the open tab.
Like the team list, every tick applies at once and the list stays open; **Clear** shows
everyone again. Tab counters, "N open", the table and pages follow the filter; the funnel shows how
many entries are ticked. The choice is saved in the user's profile.

The **Refresh** button in the header fetches from PagerDuty immediately (clicks within
3s of the last fetch reuse it, so spamming it costs one API call).

Under each title there are row actions:

- **Acknowledge** (triggered incidents) — `PUT /incidents/{id}` with `status=acknowledged`.
  The button turns into **✓ Acked** without a page reload and the board re-polls
  PagerDuty right away. Errors from PagerDuty are shown in a toast. Before acknowledging,
  the board reads the incident's current status: PagerDuty reopens a resolved incident
  that is set to acknowledged, so an incident resolved since the last poll is left alone
  ("Incident is already resolved"). Needs a credential with write access: a **user API
  token** or **Sign in with PagerDuty** (the ack is made as that user).
- **Resolve** (every open incident) — `PUT /incidents/{id}` with `status=resolved`, after
  reading the current status (an incident already resolved in PagerDuty is not touched).
  The row fades out and tab counters go down without a page reload; errors are shown
  in a toast. Same key requirements as Acknowledge.
- **Reassign** (every open incident) opens a picker next to the button: **People**
  (tick one or more) or **Escalation policy** (pick one), then **Reassign to …**.
  People are listed as **On call now** (the sidebar's schedule: L1, L2, next), then the
  selected teams' users (`GET /users?team_ids[]=`); the search also asks PagerDuty for
  anyone else (`GET /users?query=`). Policies are the selected teams' escalation
  policies. "assigned" marks who has the incident now. The change is
  `PUT /incidents/{id}` with `assignments` or `escalation_policy`, after reading the
  current status (a resolved incident is not touched). PagerDuty triggers a reassigned
  incident again, so an acknowledged one gets its Acknowledge button back; the row
  updates in place, and leaves the table if the "Assigned to" filter no longer shows
  it. Needs a credential with write access and the `users.read` and
  `escalation_policies.read` scopes for the lists.
- **Snooze** (acknowledged incidents; PagerDuty snoozes nothing else) opens a menu next
  to the button: **1 hour**, **4 hours**, **8 hours**, **24 hours**, or a number of
  hours or days (up to 7 days); a choice applies at once. The call is
  `POST /incidents/{id}/snooze` after reading the current status (a resolved incident
  is not touched, a triggered one is refused). When the time is up PagerDuty triggers
  the incident again. "Acked · until 15:30" shows when that happens, from the
  incident's pending actions in PagerDuty, so it also shows a snooze set in PagerDuty
  and the service's acknowledgement timeout. Reassigning cancels a snooze (PagerDuty).
  Needs `incidents.write`, like Acknowledge.
- **Multi-select**: checkboxes in the first column (the header one selects the whole
  tab). A bar floating at the bottom of the screen shows "N selected" with
  **Acknowledge N** (only triggered ones count), **Resolve N**, **Snooze N** (only
  acknowledged ones count) and **Reassign N**, plus Clear. Bulk
  actions go through `POST /incidents/bulk` with the same per-incident checks
  (4 at a time, max 100 per request); rows update in place, failures are reported in a
  toast and stay selected. Auto-refresh waits while anything is selected.
- **Group** (regular tabs) opens a small form under the row with a title pattern
  suggested from the incident (words with digits become `*`, e.g.
  `Disk usage *% on logs-node-*`) and a group name; it shows how many open incidents
  match while you edit. **Create group** adds a tab that collects every matching
  incident, now and in the future; they leave Ungrouped but stay in
  Acknowledged/High/Low, where the group's name (a link to its tab) takes the place of
  the Group button. **✎** on the
  tab edits the group's pattern and name (same form, **Save**); **×** deletes the group.

**Groups are personal.** Every user has their own groups, their own Tabs | Rows
choice, tab order, time zone, rows per page, on-call schedule, teams and "Assigned to" filter; nobody sees or changes anyone else's, and a new user starts with none. They are
stored per user in SQLite (`DB_FILE`, `/data/pdboard.db` in the image, on the
`pdboard-data` volume). A user is identified per sign-in method: `local:<username>`,
`oidc:<sub>` or `pagerduty:<PagerDuty user ID>`, so the same person signing in with
Authentik and with PagerDuty has two separate profiles. The database holds no
PagerDuty keys or tokens.

**Groups: Tabs | Rows** (switch above the table, saved in the user's profile and kept
in the URL as `?groups=rows`):
- **Tabs** — each group is its own tab (✎ edit, × delete). The first tab is called
  **Ungrouped** and lists only incidents that are in no group; Acknowledged, High and Low
  list grouped and ungrouped ones alike. A group tab's counter is red while the group has a high
  incident, acknowledged or not. A group with no incidents has no tab until an
  incident lands in it again; the open tab stays even when it empties.
- **Rows** — no group tabs. Incidents stay in All/Acknowledged/High/Low (and their
  counters) but each group is shown as one collapsible row: name, "N incidents" (red
  while the group has a high incident, acknowledged or not),
  pattern, highest urgency, newest age, assignee(s), and **Acknowledge N**,
  **Resolve N**, **Snooze N**, **Reassign N**, **Edit**, **Ungroup**. Click the row to expand/collapse (remembered
  in the browser); its checkbox selects all members for the bottom bar.

**Tab order.** Drag a tab (group tabs too) to another place to build your own order;
the tabs move while you drag, dropping saves the order in your profile, Escape puts it
back. A new group's tab is added at the end. A hidden (empty) group tab keeps its place
and comes back there; Rows mode shows the regular tabs in the same order.

**Pages.** Under the table: "1–20 of 57", **Rows per page** (10 / 20 / 50, saved in the
user's profile, default 20) and page links (`?page=2`). In Rows mode a group with its
incidents counts as one row. Changing the tab, sort or page size goes back to page 1.

**Redirect alerts** (top of the sidebar, only with `REDIRECTOR_URL` and `REDIRECTOR_TOKEN`)
sends a project's alerts to another person for a while, through pd-redirector. Its token
stays on the server; the page never sees it.
- The form: **Project** (the projects pd-redirector has seen), **To** (a PagerDuty user,
  picked like in Reassign: the selected teams' people, and a search by name or email
  over everyone; pd-redirector gets their email) and **How long**: **For** a duration
  (`2h`, `90m`, `1h30m`) or **Until** a
  date and time in the user's time zone. A project has at most one redirect; pd-redirector
  refuses a second one and its message is shown under the form.
- Under the form, the active redirects: project → email, until when. A click opens the
  redirect in the modal: who gets the alerts, until when, when and by whom it was created
  and, once it was changed, when and by whom it was last changed. There you pick another
  person and/or a new end (what isn't changed stays) and **Save**, or **End redirect** to
  send the project's alerts to on-call again now. The list updates without reloading the page.
- pd-redirector records who creates and changes a redirect (`created_by`, `updated_by`):
  the board sends the email of the PagerDuty user it acts as, the same user as for
  Acknowledge and Resolve (`GET /users/me`). An account-level API key has no user, so with
  one redirects are view-only: a warning instead of the form and in the modal, no Save
  and no End redirect, and the server refuses such changes too.
- Folds like On call now and the calendar (same `pdboard_side` cookie). The list is cached
  for 10 seconds and fetched again after every change made on the board.

**On call** (sidebar on the right, under the table on narrow screens), for the picked
teams: the schedules their escalation policies page (schedules rarely name their team, so
PagerDuty's team filter on schedules alone finds nothing), plus schedules tagged with the
teams; with no schedules, the escalation policies themselves (found through the teams'
services if the policies carry no team); everything the credential sees for All teams:
- **On call now** in the selected schedule, by escalation level, with when the shift
  ends, and who is **next**.
- A **month calendar** with each day's on-call person (initials, a colour per person, the
  exact shifts on hover). ‹ › change the month (PagerDuty gives up to 90 days ahead); with
  several schedules a list picks one, saved in the profile.
- Both panels fold by their header row (the chevron, or anywhere but the links, ‹ › and
  the list): On call now keeps its title and schedule, the calendar shows "Calendar" and
  the month. Which are folded is remembered in this browser (the `pdboard_side` cookie,
  which the server reads, so the auto-refresh doesn't make them blink).
- Times follow the user's time zone. Answers are cached per credential for 3 minutes.
- Needs `oncalls.read`, `schedules.read` and `escalation_policies.read`: a read-only account key has them; the
  PagerDuty OAuth app must have these scopes (users sign in again after adding them).

**Time zone** (the button after "Updated" in the header, e.g. `Europe/Kyiv ▾`). Every
time on the board — Created, Updated, the incident modal — is shown in it; "4m ago" doesn't
depend on it. **Auto (browser)** is the default: the browser reports its zone in the
`pdboard_tz` cookie (the very first page load reloads once to pick it up). Picking a
zone from the list (search over all IANA zones, with the current UTC offset) saves it in
the user's profile, so it is the same on every device; **Auto** goes back. Unknown zones
are refused; with nothing known the board shows UTC.

**Theme: Auto | Light | Dark** (switch in the header; icon-only in the corner of the
sign-in and API key pages). Auto follows the system setting. The choice is remembered
per browser in the `pdboard_theme` cookie and the server renders pages in it, so there is
no flash of the other theme. In the light theme Acknowledge is amber, Resolve green and
the other buttons gray; the dark theme keeps outlined buttons with coloured icons.

Pattern syntax: `*` = any text, `|` = or, everything else is literal; case-insensitive,
matched against the whole title. Example: `*aws*|*gcp*` = title contains "aws" or
"gcp". If several of your groups match, the oldest wins.

Clicking a row opens a modal with the full incident: overview (service, escalation
policy, teams, assignees, acknowledgements, priority, key, alert counts), alerts with
their details/links, notes and the timeline. It is loaded on demand from
`GET /incidents/{id}`, `/alerts`, `/notes`, `/log_entries?is_overview=true` and cached
for 15s. Cmd/Ctrl/middle-click on a row opens the incident in PagerDuty; `#incident=<ID>` in the
URL opens the modal directly. Auto-refresh pauses while the modal is open. Next to
**Open in PagerDuty** the modal has **Acknowledge** (becomes "Acked", the modal stays open
and the table row updates), **Snooze** (acknowledged only; the modal reloads with the
new time), **Resolve** (closes the modal, the row leaves the board) and
**Reassign** (the modal reloads with the new assignment).

## Sign-in

The board always requires a sign-in. Which methods the login page offers depends on
what is set in `.env`:

| Set | Login page |
|---|---|
| `BOARD_USERNAME` + `BOARD_PASSWORD` | username/password form |
| `OIDC_ISSUER` + `OIDC_CLIENT_ID` + `OIDC_CLIENT_SECRET` + `BOARD_URL` | "Sign in with Authentik" button |
| `PD_OAUTH_CLIENT_ID` + `PD_OAUTH_CLIENT_SECRET` + `BOARD_URL` | "Sign in with PagerDuty" button |
| several | all of them (local sign-in keeps working while Authentik is down) |
| none | the board refuses to start |

After sign-in the header shows the user's name and **Sign out**. Sessions are signed
cookies (HttpOnly, SameSite=Lax, Secure when `BOARD_URL` is https), valid for
`SESSION_TTL`. The signing key is `SESSION_SECRET`, or a random key generated once into
`/data/session.key`. Changing `BOARD_PASSWORD` signs out local sessions; removing the OIDC
settings signs out OIDC sessions. After 10 wrong passwords from one IP within 5 minutes,
local sign-in from that IP pauses for the rest of the window.

**Authentik setup** (Applications → Providers → OAuth2/OpenID Provider):

- Client type **Confidential**; copy Client ID and Client Secret.
- Redirect URI (strict): `https://<board>/auth/callback`, the same host as `BOARD_URL`.
- **Signing Key**: pick a certificate (e.g. the self-signed one). The board verifies ID
  tokens with the provider's public keys (RS256/ES256); tokens signed with the client
  secret (no signing key) are rejected.
- Scopes: `openid`, `profile`, `email` (the defaults).
- Create an Application with this provider; who may sign in is controlled there
  (policy/group bindings).
- `OIDC_ISSUER` is the provider's "OpenID Configuration Issuer", e.g.
  `https://authentik.example.com/application/o/pd-board/`. Copy it exactly, including
  the trailing slash.

**Sign in with PagerDuty** gives each user their own PagerDuty token: Acknowledge, Resolve
and the incident details are then done as that user (PagerDuty's timeline shows them,
and their PagerDuty role applies). The token is kept only in the board's memory, tied to
the session: it is never written to disk or sent to the browser, the refresh token is
thrown away, the session ends when the token does (1 day) or at `SESSION_TTL`, Sign out
forgets it, and a restart signs these users out.

**No PagerDuty key in the configuration.** Users who sign in with the password or Authentik
are asked for a PagerDuty REST API key right after signing in (`/pd-key`). The board checks
it with one read from PagerDuty and keeps it the same way as the OAuth tokens: in memory
only, tied to the session, never on disk or in the browser. Sign out forgets it; after a
restart the session stays but the key is asked for again. A personal user API token makes
Acknowledge/Resolve appear as that user; an account-level key only reads.

Each PagerDuty credential (OAuth token or API key) gets its own board in memory: its own
poller, incident details cache and Acknowledge/Resolve, so nobody's actions or view go
through someone else's credential. Sessions with the same key share one board. A board
stops, and its credential is dropped, when every session holding it has signed out or
expired, or after 10 minutes with no requests (an open board tab keeps it alive).

PagerDuty app setup (Integrations → Developer Tools → App Registration → New App; needs a
Manager, Global Admin or Account Owner base role):

- Functionality **OAuth 2.0** → Add → **Scoped OAuth**, keep **Confidential client** on.
- Scopes: `incidents.read`, `incidents.write`, `users.read`, `oncalls.read`, `schedules.read`,
  `escalation_policies.read`, `teams.read`.
- Redirect URL: `BOARD_URL/auth/pagerduty/callback`, e.g.
  `http://127.0.0.1:8080/auth/pagerduty/callback` locally (PagerDuty may reject
  `http://localhost`; open the board as `http://127.0.0.1:8080` then).
- Save and put the Client ID and Client Secret into `PD_OAUTH_CLIENT_ID` /
  `PD_OAUTH_CLIENT_SECRET`.

Sign out ends the board session only; the Authentik session stays, so "Sign in with
Authentik" may log you straight back in.

OIDC uses `github.com/coreos/go-oidc/v3` (discovery, ID token verification) and
`golang.org/x/oauth2` (authorization code flow with PKCE, state and nonce).

## Run

```bash
cp .env.example .env   # set a sign-in method
docker compose up -d --build
open http://localhost:8080
```

**Version.** The board shows the copyright year, its name (a link to the repository) and its
version centred at the bottom, under a line across the table and the sidebar
(`© 2026 PD Board · v1.2.3`). The version is built
into the binary from `git describe --tags --always`: CI does that by itself (`v1.2.3` on a
tag, `v1.2.3-4-gabc1234` after it, the short commit before the first tag). Compose takes
it from `VERSION`, `dev` without it:

```bash
VERSION=$(git describe --tags --always --dirty) docker compose up -d --build
```

Locally without Docker (the Go module lives in `src/`; the version is `dev`):

```bash
cd src && set -a && source ../.env && set +a && go run ./cmd/pdboard
```

## Configuration

| Env | Default | |
|---|---|---|
| `PD_API_URL` | `https://api.pagerduty.com` | `https://api.eu.pagerduty.com` for EU |
| `PD_POLL_INTERVAL` | `30s` | min `5s` |
| `DB_FILE` | `/data/pdboard.db` in Docker, empty locally | SQLite with per-user settings; empty = in memory only |
| `BOARD_PORT` | `8080` | board port: the board, `/livez`, `/readyz` (compose publishes the same port on the host) |
| `METRICS_PORT` | `9090` | Prometheus `/metrics` port, separate from the board |
| `BOARD_USERNAME`, `BOARD_PASSWORD` | — | local sign-in (one user) |
| `OIDC_ISSUER` | — | OIDC sign-in: issuer URL exactly as in the discovery document |
| `OIDC_CLIENT_ID`, `OIDC_CLIENT_SECRET` | — | OIDC client credentials |
| `BOARD_URL` | — | public URL of the board, required with OIDC; callback is `BOARD_URL/auth/callback` |
| `OIDC_PROVIDER_NAME` | `Authentik` | text on the login button |
| `OIDC_SCOPES` | `openid profile email` | |
| `PD_OAUTH_CLIENT_ID`, `PD_OAUTH_CLIENT_SECRET` | — | "Sign in with PagerDuty" (Scoped OAuth app); callback is `BOARD_URL/auth/pagerduty/callback` |
| `PD_OAUTH_URL` | `https://identity.pagerduty.com` | PagerDuty OAuth server |
| `SESSION_TTL` | `12h` | how long a sign-in lasts, min `5m` |
| `SESSION_SECRET` | generated into `session.key` next to `DB_FILE` | at least 32 characters |
| `REDIRECTOR_URL` | — | pd-redirector's address without `/api/v1`, e.g. `http://pd-redirector:8080`; with `REDIRECTOR_TOKEN` shows the Redirect alerts card |
| `REDIRECTOR_TOKEN` | — | pd-redirector's `API_TOKEN` (server-side only) |

## Layout

```
README.md
docker-compose.yml       run with `docker compose up -d --build` from here
.env.example             copy to .env (never committed)
Dockerfile               image build from here; .dockerignore lets only src/ in (no .env, .git, docs)
.dockerignore
docs/                    PagerDuty API notes
src/                     Go code (module pdboard)
  go.mod, go.sum
  cmd/pdboard            entrypoint, graceful shutdown, `healthcheck` subcommand (compose healthcheck)
  internal/config        env parsing
  internal/auth          sign-in: local user, OIDC (Authentik), PagerDuty OAuth, sessions,
                         in-memory PD credentials, login and API key pages
  internal/workspace     one in-memory board per PagerDuty credential, stopped on sign-out or idle
  internal/pagerduty     REST client: pagination, 429/5xx retry with ratelimit-reset
  internal/redirector    pd-redirector API client (Redirect alerts)
  internal/board         poller cache, HTTP handlers, sorting, embedded templates/CSS/JS
  internal/groups        title-pattern groups (matching, validation)
  internal/profiles      per-user settings in SQLite (groups, Tabs/Rows)
  internal/theme         Auto | Light | Dark choice from the cookie
  internal/probes        /livez, /readyz
  internal/metrics       Prometheus metrics and the /metrics handler
  internal/jsonfile      atomic JSON state files
```

Tests:

```bash
cd src && go test ./...
```

Without compose:

```bash
VERSION=$(git describe --tags --always --dirty)
docker build --build-arg VERSION="$VERSION" -t pd-board:"$VERSION" .
```

## Kubernetes

**Probes** (on the board port, no sign-in needed):

| Path | Means | Fails when |
|---|---|---|
| `/livez` | the process serves HTTP | never while it can answer; use for `livenessProbe` |
| `/readyz` | the pod can take traffic | the SQLite database doesn't answer, or shutdown has started; use for `readinessProbe` |

PagerDuty is not part of readiness on purpose: every user brings their own credential,
and an outage there isn't fixed by moving traffic. On SIGTERM `/readyz` turns 503 at once,
open requests finish (up to 10 s) and the process exits.

**Metrics**: Prometheus text format on `METRICS_PORT` (default 9090) at `/metrics`, a
separate port that isn't routed through the board or an Ingress. Labels never contain user
or credential data.

| Metric | Labels |
|---|---|
| `pdboard_http_requests_total`, `pdboard_http_request_duration_seconds` | `route` (mux pattern), `method`, `code` |
| `pdboard_pagerduty_requests_total`, `pdboard_pagerduty_request_duration_seconds` | `op` (e.g. `GET /incidents/{id}`), `code` (`error` = no response) |
| `pdboard_polls_total`, `pdboard_poll_duration_seconds` | `result` (`ok`, `error`) |
| `pdboard_incident_actions_total` | `action` (`acknowledge`, `resolve`, `reassign`, `snooze`), `result` (`ok`, `already_resolved`, `not_acknowledged` (snooze), `error`) |
| `pdboard_logins_total` | `method` (`local`, `oidc`, `pagerduty`, `api_key`), `result` (`ok`, `failed`, `blocked`) |
| `pdboard_boards` | boards running in memory (one per PagerDuty credential in use) |
| `pdboard_pd_credentials` | sessions holding a PagerDuty token or key in memory |
| `go_*`, `process_*` | Go runtime and process |

**Run one replica.** Sessions' PagerDuty credentials live in the process memory and the
settings are in one SQLite file, so use `replicas: 1`, `strategy: Recreate` and a
`ReadWriteOnce` volume on `/data`.

```yaml
containers:
  - name: pdboard
    image: ghcr.io/alex-omk/pd_board:v1.2.3   # a release tag; there is no latest
    ports:
      - { name: http, containerPort: 8080 }
      - { name: metrics, containerPort: 9090 }
    envFrom:
      - secretRef: { name: pdboard }     # BOARD_*, OIDC_*, PD_OAUTH_*, SESSION_SECRET, REDIRECTOR_*
    livenessProbe:
      httpGet: { path: /livez, port: http }
      periodSeconds: 10
      failureThreshold: 3
    readinessProbe:
      httpGet: { path: /readyz, port: http }
      periodSeconds: 5
      failureThreshold: 2
    securityContext:
      runAsNonRoot: true
      readOnlyRootFilesystem: true
      allowPrivilegeEscalation: false
    volumeMounts:
      - { name: data, mountPath: /data }
terminationGracePeriodSeconds: 30
```

## CI

`.github/workflows/ci.yml` runs on every push to `main`, on `v*` tags, on pull requests and
by hand (Actions → CI → Run workflow):

- **Format, vet, tests**: `gofmt`, `go mod tidy` must change nothing, `go vet`,
  `go test -race`, on the latest Go 1.26.x.
- **Known vulnerabilities**: `govulncheck` on the code and its dependencies.
- **Docker image**, only for a `v*` tag, after both jobs above pass. Pushes to `main` and pull
  requests stop at the tests. The tagged commit must be in `main`, otherwise the job fails.
  It builds `Dockerfile` (version from `git describe --tags --always`, shown at the bottom of
  the board) with layer caching, starts it read-only with a volume on `/data` and a local
  sign-in, and checks `/livez`, `/readyz`, `/metrics`, `/login` and the redirect to the login
  page.
- **Publish**: then the image is pushed to GitHub Container Registry as
  `ghcr.io/alex-omk/pd_board`, for `linux/amd64` and `linux/arm64`. Nothing has to be
  created by hand: the workflow logs in with the built-in `GITHUB_TOKEN`
  (`packages: write`) and the first push creates the package, linked to this repository.

| Event | Image tags |
|---|---|
| tag `v1.2.3` on `main` | `v1.2.3`, `v1.2`, `sha-<short commit>` |

There is no `latest`: a deploy names the version it runs.

A release is a tag on a commit that is already in `main`:

```bash
git tag v1.2.3
git push origin v1.2.3
```

- **Clean up old images** (after a publish): [`dataaxiom/ghcr-cleanup-action`](https://github.com/marketplace/actions/ghcr-io-cleanup-action)
  keeps the 5 newest tagged images and deletes the older ones and untagged leftovers; an
  image's amd64 and arm64 parts and attestations go with it, so the images kept stay whole.
  Deleting needs the repository to have the **Admin** role on the package: Package
  settings → Manage Actions access.

A new package usually starts **private**. To pull it without logging in, open the package
(repository page → Packages → pd_board → Package settings) and change its visibility to
public. Otherwise log in first with a personal access token that has `read:packages`:

```bash
echo "$GHCR_TOKEN" | docker login ghcr.io -u <github-user> --password-stdin
docker pull ghcr.io/alex-omk/pd_board:v1.2.3
```
