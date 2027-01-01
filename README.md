# beléptető.lite

A minimal, single-binary door access system. One Go process embeds an MQTT
broker, serves an HTMX web UI, and stores everything in a local SQLite file.
It is a lightweight alternative to the full beléptető backend, implementing
just card reads, door open/deny, and card pairing for a single door.

## What it does

- **Admins** register and deactivate users, and search and export the
  [access logs](#access-logs-and-csv-export).
- **Admins** can, in [advanced mode](#simple-and-advanced-mode), set people to
  always-allowed or time-limited entry, and manage multiple scheduled entry
  windows.
- **Users** pair cards to themselves from the web UI and manage their labels.
  They can also sign out their other sessions, which happens automatically when
  they change their password.
- A **door controller** (cardreader hardware) connects over MQTT. When a card
  is read, the server decides open or deny and replies to the controller. All
  access decisions live in the server; the device is stateless.

## Stack

- Go, single statically-linkable binary (no cgo).
- Routing: [chi](https://github.com/go-chi/chi).
- Database: SQLite via [GORM](https://gorm.io) with the pure-Go
  [glebarez/sqlite](https://github.com/glebarez/sqlite) driver.
- Embedded MQTT broker: [mochi-mqtt](https://github.com/mochi-mqtt/server).
- Frontend: Go `html/template` + [HTMX 4](https://htmx.org) +
  [Pico CSS](https://picocss.com), all embedded in the binary.

## Build & run

```sh
make build        # -> bin/belepteto
make run          # run from source
make test         # run the test suite
```

The whole app — broker, web server, templates, CSS, and JS — is one binary with
no external assets. Because the SQLite driver is pure Go, cross-compiling is
just a matter of `GOOS`/`GOARCH`:

```sh
make build-static GOOS=linux GOARCH=arm64
```

On first start with an empty database, an initial admin is created. If you did
not set `BELEPTETO_ADMIN_PASSWORD`, a random password is generated and printed
to the log **once** — save it.

## Configuration

All configuration is via environment variables:

| Variable | Default | Purpose |
| --- | --- | --- |
| `BELEPTETO_HTTP_ADDR` | `:8080` | Web UI / API listen address |
| `BELEPTETO_MQTT_ADDR` | `:1883` | MQTT broker listen address |
| `BELEPTETO_DB_PATH` | `belepteto.db` | SQLite database file |
| `BELEPTETO_CONTROLLER_ID` | `1619` | ID of the door controller this instance talks to |
| `BELEPTETO_ADMIN_EMAIL` | `admin@example.com` | Email for the seeded admin |
| `BELEPTETO_ADMIN_PASSWORD` | _(random)_ | Password for the seeded admin; random if unset |
| `BELEPTETO_ADVANCED_MODE` | `false` | Set to `true` to switch permanently to [advanced mode](#simple-and-advanced-mode) |
| `BELEPTETO_METRICS_TOKEN` | _(disabled)_ | Bearer token required to read the [Prometheus metrics](#metrics) |
| `EXTERNAL_API_ACCESS_TOKEN` | _(disabled)_ | Bearer token required by the external access API (advanced mode only) |
| `ISSUER_URL` | _(unset)_ | OIDC issuer URL; may be used instead of `WELL_KNOWN_URL` |
| `WELL_KNOWN_URL` | _(unset)_ | Explicit OIDC discovery document URL; may be used instead of `ISSUER_URL` |
| `CLIENT_ID` | _(unset)_ | Manually registered OIDC client ID |
| `CLIENT_SECRET` | _(unset)_ | Manually registered OIDC client secret |
| `SCOPES` | _(unset)_ | Space-separated OIDC scopes; must include `openid email` |
| `SSO_REDIRECT_URL` | _(unset)_ | Exact callback URL registered with the identity provider |
| `SSO_FRONTEND_URL` | _(unset)_ | Public frontend origin; successful SSO returns to its `/` path |
| `LOGIN_BUTTON_TEXT` | `Bejelentkezés SSO-val` | Optional text for the SSO login button |

The external API is disabled when `EXTERNAL_API_ACCESS_TOKEN` is empty. Set a
long, random secret and send it in the `Authorization: Bearer <token>` header.
Do not put the token in a URL or request body. Expose the API over HTTPS.

SSO is disabled when none of its core settings are set. If any are set, the
configuration must be complete; the application reports an error on startup for
partial or invalid configuration. Configure an OIDC client manually with the
authorization-code grant and `RS256` ID-token signing. `SSO_REDIRECT_URL` must
match the registered callback exactly, and it must share an origin with
`SSO_FRONTEND_URL` so the session cookie remains available after the redirect.
When both discovery variables are set, the document at `WELL_KNOWN_URL` is used
and its issuer must exactly match `ISSUER_URL`. If only `ISSUER_URL` is set, the
standard `/.well-known/openid-configuration` path is used.

SSO only links an identity to an existing active local account; it does not
create users. The first login requires a verified email claim matching that
account. Later logins use the issuer and OIDC `sub` saved on the local user.

## Simple and advanced mode

The app starts in **simple mode**. Every active user can always open the door,
and every paired card works until it is removed. There is no temporary access:
the admin page has no entry windows, recurring schedules, or always-allowed
setting, and the external API is not served.

**Advanced mode** adds everything under [Time-limited entry](#time-limited-entry),
including the external API. To enable it, start the app once with
`BELEPTETO_ADVANCED_MODE=true`. The switch is stored in the database and is
permanent: removing the variable or setting it to `false` does not switch back.
Nobody's access changes at the switch; existing users stay always allowed.

A database that already contains a user limited to scheduled times, for example
from a version without the two modes, is switched to advanced mode
automatically, so that upgrading never widens anyone's access.

The controller is handled identically in both modes, including the
[card list sync](#controller-card-list-sync).

## Connecting a controller

The controller communicates over MQTT under `controller/{id}/...`, where `{id}`
matches `BELEPTETO_CONTROLLER_ID`. This build uses the following subset of the
protocol:

- **Subscribes** to `controller/{id}/cardRead` — card scans reported by the
  reader (a batch of cards with a correlation `id`).
- **Subscribes** to `controller/{id}/entries` — card decisions the controller
  made without the server, and openings with the physical button. The controller
  reports them once the server is available again.
- **Subscribes** to `controller/{id}/heartbeat`, `doorState`, `doorCurrent`, and
  `syslog` — used only for the [metrics](#metrics).
- **Publishes** to `controller/{id}/doorControl` — plaintext `open <id>`,
  `deny <id>`, or `ignore <id>` for card reads (echoing the cardRead id), plus
  plain `open` for authorized remote opens from the signed-in web UI.
- **Publishes** to `controller/{id}/command` — `alternativeColorOn` /
  `alternativeColorOff` to signal pairing mode on the reader.
- **Publishes** to `controller/{id}/dbControl` — `get`, `add <uid>`, and
  `delete <uid>` to keep the controller's offline card list in sync.
- **Subscribes** to `controller/{id}/dbPush` — the controller's segmented
  localDB dump, sent in reply to `get`.
- **Publishes** to `backend/healthcheck` (a fixed topic, not under
  `controller/{id}`) — `true` at startup, every 10 seconds, and about a second
  after a client subscribes to it, and `false` on a graceful shutdown. A
  controller that gets no message for a while treats the server as offline.

Point the controller's MQTT client at `BELEPTETO_MQTT_ADDR`. The broker
currently accepts all connections (plaintext). Mutual TLS with client
certificates and topic ACLs are planned; the broker's listener config and auth
hook are where they will plug in.

### Testing without hardware

Any MQTT client can stand in for the controller. For example, publish a card
read and watch the door command come back:

```sh
# subscribe to the controller's door commands
mosquitto_sub -h localhost -p 1883 -t 'controller/1619/doorControl'

# in another shell, simulate a card scan
mosquitto_pub -h localhost -p 1883 -t 'controller/1619/cardRead' \
  -m '{"cards":[{"cardID":"AA:BB:CC:DD:00:00:00:00"}],"id":42,"timestamp":0}'
```

An unregistered card yields `deny 42`; a card paired to an active user yields
`open 42`.

## How access works

1. The reader publishes a `cardRead` (one or more cards, a correlation `id`).
2. The server uppercases each UID and looks it up exactly as received otherwise.
   Reader UIDs are expected in colon-separated hexadecimal form, so separators
   and other formatting are significant. Cards are looked up by a
   deterministic SHA-256 hash of the normalized UID. The card itself also keeps
   the normalized UID, which the controller card list sync needs; it is never
   shown in the UI, and card-read and entry logs store only the hash. The first
   two normalized characters are stored separately so the frontend can identify
   a card without receiving the full UID or its hash.
3. If any scanned card belongs to an active card owned by an active user, the
   server checks that user's door access. Always-allowed users can enter at any
   time; time-limited users need a current entry window (`valid_from <= now <
   valid_until`). The server then publishes `open <id>` and records an **entry**,
   or publishes `deny <id>`. Every scan is recorded as a **card read**.
   Denied reads also show whose card it was, including suspended cards and cards
   of deactivated users; only unpaired cards are logged as unknown.
4. Signed-in users with current door access can also use the floating remote-open
   control. It requires a two-press confirmation, and the server checks access
   again immediately before publishing the plain `open` command. The web log
   records the request as a remote entry; the success message confirms that the
   broker accepted the request, not that the controller physically opened the
   door.

Admins can expand each person's card list to rename a card or unpair it. Unpairing
removes that card assignment, so the card can be paired to another user later;
the stored UID hash is never shown in the UI. What people may do with their own
cards is set in the [card settings](#card-permissions-and-limit).

## Access logs and CSV export

The admin page has two logs: the **entry log** lists authorized entries, remote
open requests, and openings with the physical button, and **card reads** lists
every card presented to the reader. Both can be filtered by person and by date
and time, and card reads also by result. Filters combine, and they stay in
effect while paging.

Both logs show the **source** of each event:

| Source | Meaning |
| --- | --- |
| Server | The server made the decision |
| Offline | The controller decided from its own card list because the server was not available |
| Timeout | The controller decided from its own card list because the server did not answer in time |
| Manual | The door was opened with the physical button; entry log only, never linked to a person |

Events reported by the controller are logged at the time they happened, or at the
time of receipt if the controller sends no time or an implausible one: before
2024, or more than 5 minutes ahead of the server. An event that is delivered
twice with the same time is logged once. A card
belongs to whoever it is paired to when the report arrives; if it has been
unpaired since, the event is logged without a person. After a timeout, the server
may also have logged its own late decision, so one scan can appear twice: once as
Server and once as Timeout.

Dates and times in the filters use the browser's time zone, like the times shown
in the logs. A range includes its start and excludes its end.

**Export CSV** downloads every record that matches the active filters, not only
the visible page, newest first:

| Column | Content |
| --- | --- |
| `timestamp_utc` | When the event happened: RFC 3339 in UTC, to the second, for example `2026-03-03T12:00:00Z` |
| `user` | Email of the person; empty if the card was not paired to anyone or the door was opened with the button |
| `card_uid_prefix` | First two characters of the card UID; empty for remote opens and the button |
| `result` | `accepted` or `denied`; card reads only |
| `source` | `server`, `offline`, `timeout`, or `manual` |

Timestamps are always in UTC, regardless of the time zone used for filtering.
Exports never contain full card UIDs, UID hashes, or session data. A value that
starts with `=`, `+`, `-`, or `@` gets a leading `'` so that spreadsheet programs
do not run it as a formula.

## Metrics

`GET /metrics` serves the controller's health, door activity, and message
handling in the Prometheus format. It is turned off until
`BELEPTETO_METRICS_TOKEN` is set to a long, random secret:

```yaml
scrape_configs:
  - job_name: belepteto
    scrape_interval: 15s
    scheme: https # http if there is no reverse proxy
    authorization:
      credentials: YOUR_BELEPTETO_METRICS_TOKEN
    static_configs:
      - targets: ["belepteto.example.com"]
```

Prometheus keeps data for 15 days by default. Set
`--storage.tsdb.retention.time=90d` to keep it longer.
[`misc/grafana-dashboard.json`](misc/grafana-dashboard.json) is a dashboard that
can be imported into Grafana.

| Metric | Meaning |
| --- | --- |
| `belepteto_controller_up` | 1 if the controller sent a heartbeat in the last 60 seconds |
| `belepteto_controller_last_heartbeat_timestamp_seconds` | When the last heartbeat arrived |
| `belepteto_controller_uptime_seconds` | Time since the controller booted |
| `belepteto_controller_ram_bytes{stat}` | RAM as reported: `current`, `min` |
| `belepteto_controller_temperature_celsius` | Temperature |
| `belepteto_controller_voltage_volts{rail}` | `12v`, `5v`, `poe`; PoE is 0 on a 12 V supply |
| `belepteto_controller_external_power_ok` | Whether the external 12 V connector has power |
| `belepteto_controller_system_current_amperes` | Current used by the controller |
| `belepteto_controller_door_current_amperes{stat}` | Lock current: `current`, `min`, `max` |
| `belepteto_controller_wifi_signal_dbm` | Signal strength, only on WiFi |
| `belepteto_controller_reader_connected{reader}` | Whether reader `1` or `2` is connected; also 0 if it is not installed |
| `belepteto_controller_maintenance_mode` | Whether maintenance mode is on |
| `belepteto_controller_info{firmware,git,idf,board_rev,mac,connection}` | Always 1; the labels describe the controller |
| `belepteto_door_open` | Whether the door is open |
| `belepteto_door_opened_total{expected}` | Physical openings; `false` if the lock was closed, `unknown` if the firmware does not say |
| `belepteto_door_last_open_current_amperes{stat}` | Lock current during the last opening: `avg`, `min`, `max`; only for locks powered to open |
| `belepteto_controller_log_messages_total{level}` | Log messages sent by the controller |
| `belepteto_access_events_total{source,result}` | Access decisions, `accepted` or `denied` |
| `mqtt_messages_received_total{topic}` | Messages received from the controller |
| `mqtt_validation_errors_total{topic}` | Messages that could not be read |
| `mqtt_last_message_received_timestamp_seconds{topic}` | When the last message arrived |
| `mqtt_cardread_roundtrip_seconds` | Time from receiving a card read to sending `open` or `deny` (histogram) |
| `belepteto_build_info{version,commit}` | Always 1; the running version of the server |

The `belepteto_controller_*`, `belepteto_door_*`, and `belepteto_access_*`
metrics also have a `controller` label with the controller's ID. The standard
`go_*` and `process_*` metrics are included too. No metric contains people or
card UIDs.

- **Offline controller:** when `belepteto_controller_up` is 0, the values from
  the heartbeat and `belepteto_door_open` are absent, so that old readings do not
  look current.
- **Missing values:** a value that the firmware does not send is absent, not 0.
- **Door state:** the controller only reports changes, so after a server restart
  `belepteto_door_open` is absent until the door moves.
- **Access sources:** `server` and `remote` are decisions of this server for cards
  and the web UI. `offline`, `timeout`, and `manual` are
  [reported by the controller](#access-logs-and-csv-export). Do not add them up:
  a scan that the server answered too late counts as both `server` and `timeout`.

The broker accepts any client, so anyone who can reach the MQTT port can send
false values. Use the metrics for monitoring, not as evidence.

Alerts to start with:

```yaml
groups:
  - name: belepteto
    rules:
      - alert: ControllerOffline
        expr: belepteto_controller_up == 0
        for: 2m
      - alert: ReaderDisconnected # was connected in the last day
        expr: belepteto_controller_reader_connected == 0 and max_over_time(belepteto_controller_reader_connected[1d]) == 1
        for: 5m
      - alert: DoorOpenedWhileLocked
        expr: increase(belepteto_door_opened_total{expected="false"}[5m]) > 0
      - alert: ServerTooSlow
        expr: increase(belepteto_access_events_total{source="timeout"}[15m]) > 0
```

## Time-limited entry

This section applies to [advanced mode](#simple-and-advanced-mode) only.

Admins can add several independent entry windows for one person from the Admin
page. Existing users remain always allowed unless an admin changes their
setting to **Only during listed times**. Adding a time window does not change
that setting. Windows use the server's local time in the web form; the API uses
RFC 3339 timestamps with an explicit timezone. The end of a window is exclusive.
When registering a user, admins can choose always-allowed or scheduled-only
access; always-allowed is selected by default.

Admins can also add weekly recurring schedules. Each schedule selects weekdays,
local start/end times, an IANA time zone, and inclusive `from_date`/`to_date`
dates. The `to_date` is the last date on which a weekly window may start. An end
time earlier than its start time means the window continues into the next local
day. Start times are inclusive and end times are exclusive. Schedule evaluation
uses the selected time zone's wall clock and its daylight-saving rules. A
repeated fall-back clock interval applies in both occurrences; a spring-forward
interval begins at the first valid local time that falls within it.

### External API

`PUT /api/v1/access-grant-sets` replaces the complete desired list for one
generic source/scope pair. It is intended for systems that may retry or miss
updates: each `source`/`scope_ref` pair has a monotonically increasing
`revision`, and an omitted one-off grant or recurring schedule is revoked. The
full update is validated and applied atomically. All emails must match active,
existing users; this API does not create people or accounts. Existing clients
can omit `recurring_schedules` when sending only one-off grants. The `grants`
array remains required; use an empty array for a snapshot containing only
recurring schedules.
The API does not change a person's always-allowed setting. The response calls
out users who already have always-allowed access.
The sending system should retry until it receives a successful response and
periodically resend its latest full snapshot; replaying the same revision and
content is safe and reconciles the saved list.

```sh
curl -X PUT http://localhost:8080/api/v1/access-grant-sets \
  -H 'Authorization: Bearer YOUR_EXTERNAL_API_ACCESS_TOKEN' \
  -H 'Content-Type: application/json' \
  -d '{
    "source": "booking-system",
    "scope_ref": "access-list-123",
    "revision": 1,
    "grants": [
      {
        "external_ref": "registration-456",
        "email": "person@example.com",
        "valid_from": "2026-11-10T17:00:00+01:00",
        "valid_until": "2026-11-10T22:00:00+01:00"
      }
    ],
    "recurring_schedules": [
      {
        "external_ref": "weekly-access-789",
        "email": "person@example.com",
        "days_of_week": ["monday", "wednesday", "friday"],
        "start_time": "09:00",
        "end_time": "17:00",
        "from_date": "2026-11-01",
        "to_date": "2026-12-31",
        "time_zone": "Europe/Budapest"
      }
    ]
  }'
```

Retry the same revision with the same content safely. Reusing a revision with
different content or sending an older revision returns `409 Conflict`. To
remove every entry in a scope, send a newer revision with an empty `grants`
array. Read the last applied state with
`GET /api/v1/access-grant-sets?source=booking-system&scope_ref=access-list-123`,
using the same bearer header; the response includes both `grants` and
`recurring_schedules`. Recurring entries use full English weekday names, `HH:MM`
local times, and an IANA time-zone name. A successful retry reports
`"revision_advanced": false`; this does not prevent the server from reconciling
the snapshot again.

## Card pairing

Users add cards by pairing, not by typing a UID:

1. The user clicks **Pair a card**. The server enters pairing mode for that user
   and tells the reader to show its alternative color.
2. The next card scan is treated as an assignment, not an entry: the card is
   assigned to that user and the reader is told to `ignore` the scan (no open,
   no deny).
3. Pairing is a single global session — while one user is pairing, others are
   told the reader is busy. It times out after 10 seconds if no card is
   presented.

### Card permissions and limit

By default everyone can manage their own cards and have any number of them. The
**Card settings** section of the admin page can restrict this:

- **Permissions** are set separately for users and admins: pairing new cards,
  labeling them, and removing them, which includes suspending and reactivating.
  Each can be overridden for one person in the people list; an override stays in
  effect if the person's role changes. Permissions only cover a person's own
  cards on the home page. Admins can always manage anyone's cards, including
  their own, from the people list.
- **The active card limit** applies to every account, no matter whether the
  person or an admin pairs or reactivates a card. Suspended cards do not count.
  Lowering the limit never changes existing cards: they keep working, the
  account is marked in the people list, and it cannot get another active card
  until it is below the limit.

## Controller card list sync

The controller keeps its own card list (localDB) and uses it only when the
server does not answer a card read in time. The server keeps that list equal to
the cards that are **permanently allowed**: active cards owned by active users
set to always-allowed. Time-limited users are never on it, because the
controller cannot check their entry windows.

- **Full reconcile** at startup, every day at 04:00 server-local time (set
  `TZ` in containers), and about a second after a client subscribes to
  `controller/{id}/dbControl` (wildcard filters that cover it count), which
  happens whenever the controller connects or reconnects. The server sends `get`, waits for every segment of the
  `dbPush` reply, and compares it with the allowed cards. It then sends
  `delete <uid>` for extra cards and `add <uid>` for missing ones. A complete
  dump that arrives without a `get` is reconciled too.
- **Immediate revocation**: unpairing or suspending a card, deactivating a user,
  or switching them to time-limited access sends `delete <uid>` right away.
  Cards that become allowed, including reactivated ones, are added at the next
  reconcile.
- **Cards paired before this feature** only have a stored hash, so the server
  cannot send their UID yet. The UID is captured the next time the card is
  scanned, and the card is added at the next reconcile. Until then, such a card
  is left alone if the controller already has it.

A controller that reconnects with a persistent session (clean session off)
keeps its old subscriptions and does not subscribe again, so it waits for the
next 04:00 reconcile instead.

## Not implemented (by design)

This is the "lite" build. The following parts of the full protocol/system are
intentionally left out and may be added later: remote (button) door opening,
heartbeat/syslog/doorState telemetry, and mutual-TLS/ACL on the broker.
