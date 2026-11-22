# PagerDuty REST API — довідка для pd_board

Джерело істини: офіційна OpenAPI-специфікація
`https://raw.githubusercontent.com/PagerDuty/api-schema/main/reference/REST/openapiv3.json`
(PagerDuty API v2.0.0, 279 шляхів; перевірено 2026-11-19). Документація: https://docs.pagerduty.com/developer

## 1. Базове

| Що | Значення |
|---|---|
| Base URL (US) | `https://api.pagerduty.com` |
| Base URL (EU) | `https://api.eu.pagerduty.com` — токени регіон-специфічні, US-токен не працює з EU і навпаки |
| Auth | `Authorization: Token token=<API_KEY>` (точно в такому форматі, інакше 401) |
| Версія | `Accept: application/vnd.pagerduty+json;version=2` |
| Content-Type | `application/json` |
| Write-операції | `PUT/POST /incidents...` з account-токеном вимагають `From: <email валідного користувача>` |

**Типи токенів**
- *Account API key* — прив'язаний до акаунта, може бути **read-only** (для борди — саме він). Генерує лише адмін.
- *User API key* — права конкретного користувача (лише на акаунтах з Advanced Permissions).
- *OAuth scoped app* — scope для списку інцидентів: `incidents.read`.

## 2. Ліміти

- **960 запитів/хв** на ключ (account key) / на користувача (user keys, спільний ліміт на всі його ключі).
- Перевищення → `429`, тіло `{"error":{"code":2020,"message":"Rate Limit Exceeded"}}`.
- Заголовки: `ratelimit-limit`, `ratelimit-remaining`, `ratelimit-reset` (секунди до скидання). Деякі 429 приходять **без** заголовків → потрібен fallback-backoff.
- Рекомендація PD: запити послідовно в межах одного токена, не полити часто, для real-time — webhooks.

## 3. Пагінація

**Classic (offset)** — використовують майже всі ендпоінти, зокрема `/incidents`:
- `limit` (default 25, **max 100**), `offset`.
- Відповідь: `limit`, `offset`, `more` (bool), `total` (**null**, якщо не передати `total=true` — повільніше).
- **`offset + limit ≤ 10000`**, інакше `400`. Далі 10 000 записів не дістати — лише звужуючи фільтри (наприклад, дробити діапазон `since/until`).
- Цикл: поки `more == true` → `offset += limit`.

**Cursor** (`cursor` / `next_cursor`) — лише окремі ендпоінти (`/audit/records`), для інцидентів не застосовується.

## 4. `GET /incidents` — основа борди

Параметри query (масиви повторюються: `statuses[]=triggered&statuses[]=acknowledged`):

| Параметр | Тип | Примітки |
|---|---|---|
| `limit`, `offset`, `total` | int/int/bool | див. пагінацію |
| `date_range` | `all` | ігнорує `since/until` та дефолти |
| `since`, `until` | ISO 8601 | **max діапазон 6 міс, дефолт — 1 місяць** |
| `statuses[]` | `triggered`\|`acknowledged`\|`resolved` | |
| `urgencies[]` | `high`\|`low` | потрібна ability `urgencies` |
| `service_ids[]` | []string | |
| `team_ids[]` | []string | потрібна ability `teams` |
| `user_ids[]` | []string | лише поточні призначення → тільки triggered/acknowledged |
| `incident_key` | string | dedup key (для інцидентів з алертами — шукає по `alert_key`) |
| `sort_by` | `field:asc\|desc`, ≤2 полів через кому | поля: `incident_number`, `created_at`, `resolved_at`, `urgency` |
| `time_zone` | tzinfo | рендер timestamp-ів + інтерпретація since/until |
| `include[]` | enum | `acknowledgers`, `agents`, `assignees`, `conference_bridge`, `escalation_policies`, `first_trigger_log_entries`, `priorities`, `services`, `teams`, `users` |

⚠️ **Фільтра за priority, title/текстом, incident_type, custom fields у `GET /incidents` немає** → або фільтруємо на нашому боці (кеш), або через Analytics API (`priority_ids`, `incident_type_ids`, `major`).

Відповідь: `{ "incidents": [...], "limit", "offset", "more", "total" }`.

### Модель Incident (ключові поля)

Базові (Reference): `id`, `type`, `summary`, `self`, `html_url`.

| Поле | Опис |
|---|---|
| `incident_number` | унікальний номер в акаунті |
| `title` | заголовок |
| `status` | `triggered` / `acknowledged` / `resolved` |
| `urgency` | `high` / `low` |
| `priority` | `{id, summary, name, description, ...}` або `null` (повний об'єкт з `include[]=priorities`) |
| `created_at`, `updated_at`, `resolved_at`, `last_status_change_at` | ISO 8601 |
| `last_status_change_by` | reference (user/service/integration; повний з `include[]=agents`) |
| `service` | reference (повний з `include[]=services`) |
| `escalation_policy` | reference (`include[]=escalation_policies`) |
| `teams` | []reference (`include[]=teams`) |
| `assignments` | `[{at, assignee}]`, порожній для resolved (`include[]=assignees`) |
| `acknowledgements` | `[{at, acknowledger}]`, лише для acknowledged |
| `assigned_via` | `escalation_policy` / `direct_assignment` |
| `alert_counts` | `{all, triggered, resolved}` |
| `incident_key`, `is_mergeable`, `incident_type`, `alert_grouping` | |
| `pending_actions` | заплановані escalate/unacknowledge/resolve/urgency_change |
| `resolve_reason` | напр. merged |
| `conference_bridge` | лише з `include[]=conference_bridge` |
| `incidents_responders`, `responder_requests` | якщо є доступ до responder requests |
| `first_trigger_log_entry` | `include[]=first_trigger_log_entries` |

## 5. Інші корисні ендпоінти

**Деталі інциденту**
- `GET /incidents/{id}` · `GET /incidents/{id}/alerts` · `GET /incidents/{id}/notes`
- `GET /incidents/{id}/log_entries` (timeline; `is_overview`, `include[]`) · `GET /log_entries` (по всьому акаунту, `team_ids[]`, since/until)
- `GET /incidents/{id}/custom_fields/values`, `GET /incidents/custom_fields`
- `GET /incidents/{id}/related_incidents`, `/past_incidents`, `/outlier_incident`, `/related_change_events`
- `GET /incidents/{id}/business_services/impacts`

**Довідники для фільтрів у UI** (classic пагінація, `query=` пошук за назвою)
- `GET /services` (`query`, `team_ids[]`, `include[]`) · `GET /teams` (`query`) · `GET /users` (`query`, `team_ids[]`)
- `GET /escalation_policies` · `GET /priorities` · `GET /incidents/types`
- `GET /users/me` (з user-токеном) · `GET /abilities` — що підтримує акаунт (`teams`, `urgencies` тощо)

**Analytics** (POST, тіло JSON з `filters`; добре для агрегатів/звітів)
- `POST /analytics/raw/incidents` — фільтри: `created_at_start/end`, `updated_after`, `urgency`, `major`, `team_ids`, `service_ids`, `priority_ids`, `priority_names`, `incident_type_ids`
- `POST /analytics/metrics/incidents/{all|services|teams|escalation_policies}` — MTTA/MTTR тощо
- Дані аналітики мають затримку (не real-time).

**Дії (якщо колись знадобиться write)**
- `PUT /incidents` (bulk), `PUT /incidents/{id}` (ack/resolve/reassign/priority), `POST /incidents/{id}/notes`, `POST /incidents/{id}/snooze`, `PUT /incidents/{id}/merge` — всі з `From`.

## 6. Webhooks v3 (на майбутнє — push замість polling)

- Підписка: `GET/POST /webhook_subscriptions`; фільтр `service_reference` / `team_reference` / `account_reference`; доставка `http_delivery_method` на наш URL (потрібна вхідна доступність борди).
- Події: `incident.triggered`, `.acknowledged`, `.unacknowledged`, `.resolved`, `.reopened`, `.escalated`, `.reassigned`, `.delegated`, `.priority_updated`, `.annotated`, `.status_update_published`, `.service_updated`, `.incident_type.changed`, `.responder.added/replied`, `.custom_field_values.updated`, ...
- Payload: `{ "event": { id, event_type, resource_type, occurred_at, agent, client, data } }`.
- Підпис: заголовок `X-PagerDuty-Signature: v1=<hex HMAC-SHA256(raw body, secret)>`, під час ротації кілька значень через кому; secret видається один раз при створенні підписки. *(з пам'яті — перевірити перед реалізацією)*

## 7. Go-клієнт

- Офіційний `github.com/PagerDuty/go-pagerduty` — останній реліз **v1.8.0 від 2024-01-09**, фактично не оновлюється; не покриває новіші поля/ендпоінти.
- Рекомендація: власний тонкий клієнт на `net/http` під потрібні нам ендпоінти (типізовані структури, пагінація-ітератор, retry на 429 з `ratelimit-reset`, контекст/таймаути).

## 8. Наслідки для архітектури борди

1. Ключ PD тримаємо **лише на бекенді** (env/secret), фронт ходить у наш Go API.
2. Бекенд періодично полить `/incidents` (напр. кожні 30–60 с, лише `triggered,acknowledged` + оновлені за останній період) і тримає кеш → UI фільтрує з кешу без удару по ліміту 960/хв.
3. Фільтри, яких немає в API (priority, текст, custom fields) — на нашому боці.
4. Історичні вибірки > 10 000 інцидентів — дробити `since/until` на вікна.
5. Довідники (services/teams/priorities/users) кешувати довше (хвилини–години).
