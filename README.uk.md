# PD Board

[English](README.md) | **Українська**

[![CI](https://github.com/alex-omk/pd_board/actions/workflows/ci.yml/badge.svg)](https://github.com/alex-omk/pd_board/actions/workflows/ci.yml)

Вебборда для PagerDuty: усі відкриті алерти ваших команд на одній сторінці.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/board-dark.png">
  <img alt="PD Board: відкриті алерти, дві групи та календар чергувань" src="docs/board-light.png">
</picture>

- **Дії**: Acknowledge, Resolve, Reassign і Snooze для одного алерта або кількох одразу.
- **Деталі**: клік по рядку показує алерти, нотатки та хронологію інциденту.
- **Історія**: перемикач Open | Resolved показує алерти, закриті за 24 години, 7 або 30 днів.
- **Групи**: схожі алерти збираються в окрему вкладку або в один рядок таблиці.
- **Фільтри**: за командами та за тим, на кого призначено.
- **Чергування**: хто чергує зараз, хто наступний, календар на місяць.

Групи, фільтри, порядок вкладок і часовий пояс у кожного користувача свої.

## Швидкий старт

```bash
docker run -d --name pdboard -p 8080:8080 -v pdboard-data:/data \
  -e BOARD_USERNAME=oncall -e BOARD_PASSWORD=change-me \
  ghcr.io/alex-omk/pd_board:v0.1.2
```

Відкрийте <http://localhost:8080>, увійдіть із цим іменем і паролем та введіть свій ключ API
PagerDuty. Якщо ваш акаунт PagerDuty в ЄС, додайте `-e PD_API_URL=https://api.eu.pagerduty.com`.
Найновіша версія є в [Packages](https://github.com/alex-omk/pd_board/pkgs/container/pd_board).

### Docker Compose

Збирає борду з вихідного коду.

1. Завантажте код і створіть `.env`:

   ```bash
   git clone https://github.com/alex-omk/pd_board.git
   cd pd_board
   cp .env.example .env
   ```

2. Задайте в `.env` пароль для входу: `BOARD_PASSWORD` (ім'я користувача в прикладі `oncall`).
   Якщо ваш акаунт PagerDuty в ЄС, змініть ще `PD_API_URL`.

3. Запустіть:

   ```bash
   docker compose up -d --build
   ```

4. Відкрийте <http://localhost:8080>, увійдіть і введіть свій ключ API PagerDuty.

Налаштування користувачів лежать у томі `pdboard-data`, тому переживають перезапуск і
оновлення. Версію внизу борди задає `VERSION`, без неї там буде `dev`:

```bash
VERSION=$(git describe --tags --always --dirty) docker compose up -d --build
```

## Вхід

Потрібен хоча б один спосіб, можна кілька одразу.

| Спосіб | Змінні | Redirect URL |
|---|---|---|
| Пароль (один користувач) | `BOARD_USERNAME`, `BOARD_PASSWORD` | — |
| Authentik (OIDC) | `OIDC_ISSUER`, `OIDC_CLIENT_ID`, `OIDC_CLIENT_SECRET`, `BOARD_URL` | `BOARD_URL/auth/callback` |
| PagerDuty | `PD_OAUTH_CLIENT_ID`, `PD_OAUTH_CLIENT_SECRET`, `BOARD_URL` | `BOARD_URL/auth/pagerduty/callback` |

Після входу з паролем або через Authentik борда попросить ключ API PagerDuty. З особистим
ключем дії виконуються від вашого імені, з ключем рівня акаунта борду можна тільки
переглядати. Ключі й токени PagerDuty зберігаються лише в пам'яті, тому після перезапуску
їх треба ввести знову.

- **Authentik**: Client type Confidential; обов'язково виберіть Signing Key.
- **PagerDuty**: застосунок Scoped OAuth, Confidential client, дозволи `incidents.read`,
  `incidents.write`, `users.read`, `oncalls.read`, `schedules.read`,
  `escalation_policies.read`, `teams.read`.

## Налаштування

Змінні задаються в `.env`, приклад із поясненнями: [.env.example](.env.example).

| Змінна | За замовчуванням | |
|---|---|---|
| `PD_API_URL` | `https://api.pagerduty.com` | адреса API PagerDuty; для ЄС `https://api.eu.pagerduty.com` |
| `PD_POLL_INTERVAL` | `30s` | як часто оновлювати алерти, мінімум `5s` |
| `DB_FILE` | `/data/pdboard.db` у Docker, локально порожньо | база SQLite з налаштуваннями користувачів; якщо порожньо, вони живуть у пам'яті до перезапуску |
| `BOARD_PORT` | `8080` | порт борди; compose відкриває на хості той самий, а якщо змінну не задано, то `8880` |
| `METRICS_PORT` | `9090` | порт метрик Prometheus, окремий від борди |
| `BOARD_URL` | — | публічна адреса борди без шляху; обов'язкова для входу через Authentik і PagerDuty |
| `BOARD_USERNAME`, `BOARD_PASSWORD` | — | вхід з паролем (один користувач) |
| `OIDC_ISSUER` | — | адреса issuer точно як у провайдера, разом зі слешем у кінці |
| `OIDC_CLIENT_ID`, `OIDC_CLIENT_SECRET` | — | дані клієнта OIDC |
| `OIDC_PROVIDER_NAME` | `Authentik` | назва на кнопці входу |
| `OIDC_SCOPES` | `openid profile email` | дозволи OIDC |
| `PD_OAUTH_CLIENT_ID`, `PD_OAUTH_CLIENT_SECRET` | — | застосунок PagerDuty для входу через PagerDuty |
| `PD_OAUTH_URL` | `https://identity.pagerduty.com` | сервер OAuth PagerDuty |
| `SESSION_TTL` | `12h` | скільки діє вхід, мінімум `5m` |
| `SESSION_SECRET` | — | ключ, яким підписуються сесії. Можна задати свій, від 32 символів; якщо не задано, борда згенерує його один раз і збереже в `session.key` поруч із `DB_FILE` |

## Шаблони груп

`*` — будь-який текст, `|` — або, регістр не важливий. Наприклад, `*aws*|*gcp*` збере всі
алерти, у назві яких є «aws» або «gcp».

## Метрики

Метрики Prometheus віддаються за шляхом `/metrics` на порту `METRICS_PORT`. Compose цей порт
назовні не відкриває. Даних користувачів і ключів у метриках немає.

| Метрика | Що показує | Мітки |
|---|---|---|
| `pdboard_http_requests_total` | запити до борди | `route`, `method`, `code` |
| `pdboard_http_request_duration_seconds` | час відповіді борди | `route`, `method` |
| `pdboard_pagerduty_requests_total` | запити до API PagerDuty (`code="error"`: немає відповіді) | `op`, `code` |
| `pdboard_pagerduty_request_duration_seconds` | час відповіді API PagerDuty | `op` |
| `pdboard_polls_total` | оновлення списку алертів | `result`: `ok`, `error` |
| `pdboard_poll_duration_seconds` | скільки триває оновлення списку | — |
| `pdboard_incident_actions_total` | дії з алертами | `action`: `acknowledge`, `resolve`, `reassign`, `snooze`; `result`: `ok`, `already_resolved`, `not_acknowledged`, `error` |
| `pdboard_logins_total` | спроби входу | `method`: `local`, `oidc`, `pagerduty`, `api_key`; `result`: `ok`, `failed`, `blocked` |
| `pdboard_boards` | скільки борд працює в пам'яті, по одній на ключ PagerDuty | — |
| `pdboard_pd_credentials` | скільки сесій мають ключ або токен PagerDuty | — |
| `go_*`, `process_*` | стан Go і процесу | — |

## Kubernetes

- Образ: `ghcr.io/alex-omk/pd_board:v1.2.3`. Тегу `latest` немає.
- Тільки одна репліка (`replicas: 1`, `strategy: Recreate`) і том на `/data`.
- Проби на порту борди: `/livez` і `/readyz`.

## Реліз

Тег `v*` на комміті з `main` запускає тести, збірку й публікацію образу. У реєстрі
лишаються 5 останніх версій.

```bash
git tag v1.2.3
git push origin v1.2.3
```

## Розробка

Код на Go лежить у `src/`.

```bash
cd src
go test ./...
set -a && source ../.env && set +a && go run ./cmd/pdboard
```

---

PD Board — незалежний проєкт, не пов'язаний із компанією PagerDuty, Inc. і не схвалений нею.
