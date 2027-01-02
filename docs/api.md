# API guide

Everything the web UI can do is also available as JSON under `/api/v1`, for
external apps and alternative frontends. This guide explains the concepts. The
complete list of endpoints and fields is the OpenAPI specification:
[openapi.yaml](openapi.yaml), which every instance also serves at
`/api/v1/openapi.yaml`.

Use HTTPS outside your own machine. Credentials are sent with every request.

```sh
BASE=https://door.example.com/api/v1
curl "$BASE/instance"
# {"advanced_mode":true,"sso_enabled":false,"version":"v1.2.0"}
```

## Authentication

Send a credential in the `Authorization: Bearer <credential>` header. The web
session cookie is not accepted. There are three kinds of credentials:

| Credential | Acts as | Use it for |
| --- | --- | --- |
| Personal token (`blt_…`) | One user, with exactly their rights | Mobile apps, alternative frontends |
| API client (`blc_…`) | A machine, limited to its scopes | Integrations without a user |
| `EXTERNAL_API_ACCESS_TOKEN` | One trusted system | [Access snapshots](../README.md#external-api) only |

The server stores only hashes of tokens and API clients, so each secret is shown
once, when it is created.

### Personal tokens

Sign in with an email and password:

```sh
curl "$BASE/auth/token" -H 'Content-Type: application/json' \
  -d '{"email":"person@example.com","password":"…","name":"My phone"}'
# {"token":"blt_…","id":1,"name":"My phone","expires_at":"2026-11-08T12:00:00Z",…}

TOKEN=blt_…
curl "$BASE/me" -H "Authorization: Bearer $TOKEN"
```

A token expires after 7 days, like a web session. Set `expires_in_days` (1 to
365) for a different time.

**SSO:** only a browser can complete an SSO sign-in. SSO users sign in to the web
UI, create a token under **API tokens** on the home page, and paste it into the
app.

To sign out, revoke the token with `DELETE /auth/token`. `GET /me/tokens` lists
all tokens of the user, and `DELETE /me/tokens/{id}` revokes one of them. Changing
the password and signing out other sessions, in the web UI or the API, also revoke
all other personal tokens. Deactivating a user revokes all of them at once.

### API clients

Administrators create API clients with their own personal token:

```sh
curl "$BASE/api-clients" -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"name":"Log archive","scopes":["logs:read"],"expires_in_days":365}'
# {"token":"blc_…","id":1,"name":"Log archive","scopes":["logs:read"],…}
```

Without `expires_in_days`, a client works until it is revoked with
`DELETE /api-clients/{id}`.

| Scope | Allows |
| --- | --- |
| `people:read` | List people |
| `people:write` | Create, activate, and deactivate people who are not administrators |
| `cards:read` | List anyone's cards and follow pairings |
| `cards:write` | Pair, label, suspend, reactivate, and unpair anyone's cards |
| `card-policy:read`, `card-policy:write` | Read and change card settings and per-person overrides |
| `logs:read` | Read and export the entry log and card reads |
| `access:read`, `access:write` | Read and change always-allowed access, entry windows, and recurring schedules |
| `door:open` | Open the door on behalf of anyone who may enter at that moment |

A `write` scope does not include the `read` scope. API clients can never:

- use the endpoints under `/me`, or open the door without naming a person, because
  entries always belong to someone;
- create, activate, or deactivate administrators, or change anyone's admin role;
- set a password;
- manage API clients.

The account and role of an administrator are protected, but their door access and
cards are not. The other write scopes apply to administrators like to anyone else:

- `access:write` can make an administrator scheduled only, which ends their
  always-allowed access, and can add and revoke their entry windows and recurring
  schedules.
- `cards:write` can pair, label, suspend, reactivate, and unpair an administrator's
  cards.
- `card-policy:write` can change what administrators may do with their own cards,
  for the whole role or for one person.
- `door:open` can open the door on behalf of an administrator.

None of this affects signing in or the admin page, so an administrator can undo
changes there. An unpaired card has to be paired again.

A client creates people without a password, so that it cannot sign in as them.
They sign in with SSO, which links the account by its verified email address:

```sh
curl "$BASE/users" -H "Authorization: Bearer $CLIENT" \
  -H 'Content-Type: application/json' \
  -d '{"email":"person@example.com","permanent_access":false}'
```

`permanent_access` is `true` unless you send `false`. In advanced mode, creating an
always-allowed person also needs `access:write`; without it the answer is
`403 insufficient_scope`. In simple mode everyone is always allowed, so
`people:write` alone is enough to give someone door access there.

Choose scopes with care. `people:write` can activate a person again with the access
they had before, and `cards:write` can give someone a working card.

Treat a secret with `door:open` like a key to the door. It is not limited to some
people, and user IDs are easy to guess. If anyone is always allowed, the client can
open the door at any time, and the entry log shows that person's name next to the
client's. With `access:write` it can also let people in who are not allowed yet.

An API client belongs to the instance, so it keeps working when the administrator
who created it is deactivated. `GET /api-clients` shows `created_by_user_id`;
review the list when an administrator leaves.

## Permissions

- Endpoints under `/me` act on the signed-in user. The
  [card permissions](../README.md#card-permissions-and-limit) in `GET /me` tell
  what the user may do with their own cards: `pair`, `label`, and `remove`, which
  includes suspending and reactivating.
- All other endpoints need an administrator or an API client with the right scope.
- The API applies the same rules as the web UI. For example, administrators cannot
  deactivate themselves, a user cannot reactivate a card that an administrator
  suspended, and the active card limit applies to everyone.

## Errors

Errors have a matching HTTP status and a JSON body. `error` is a stable code for
programs, and `message` is English text that may change:

```json
{"error": "card_limit_reached", "message": "this account has reached its active card limit"}
```

| Status | Codes |
| --- | --- |
| 400 | `invalid_json`, `invalid_request`, `password_too_long`, `invalid_scope`, `invalid_time_window`, `invalid_recurring_schedule` |
| 401 | `unauthorized`, `invalid_credentials` |
| 403 | `user_required`, `client_required`, `admin_required`, `insufficient_scope`, `admin_account`, `password_not_allowed`, `wrong_password`, `access_denied`, `card_permission_denied`, `card_suspended_by_admin` |
| 404 | `not_found`, `advanced_mode_required` |
| 405 | `method_not_allowed` |
| 409 | `email_taken`, `own_account`, `last_admin`, `card_limit_reached`, `pairing_busy`, `inactive_user` |
| 413 | `request_too_large` |
| 422 | `unknown_user` |
| 429 | `rate_limited` |
| 500, 503 | `internal_error`, `controller_offline`, `open_failed` |

The access snapshot endpoints have a few more codes, for example
`stale_revision`. Their `401` and `503` responses are plain text.

Unknown fields in a request body and unknown query parameters are errors, so that
a misspelled filter cannot silently return more than you asked for.

### Rate limits

- Signing in: 10 failed attempts per email in 15 minutes. Existing tokens keep
  working.
- Changing a password: 10 failed attempts per user in 15 minutes, counted apart
  from sign-ins.
- Opening the door: 10 requests per person in a minute, and 60 per API client.

Failed sign-ins and password changes in the web UI count toward the same limits.

A `429` response has a `Retry-After` header with the seconds to wait. The counters
are in memory and start again when the server restarts.

## Lists, paging, and times

Lists that can grow take `page` (from 1) and `per_page` (1 to 100, 20 by default):

```sh
curl -G "$BASE/logs/card-reads" -H "Authorization: Bearer $TOKEN" \
  -d result=denied -d per_page=50 \
  --data-urlencode 'from=2026-11-01T00:00:00+01:00'
# {"items":[…],"page":1,"per_page":50,"total":3}
```

Times are RFC 3339 with an explicit time zone, and responses are always in UTC. In
a query string, write the `+` of an offset as `%2B`. Ranges include their start
and exclude their end.

`GET /users` lists only active people unless you set `status=all` or
`status=inactive`.

The logs can also be downloaded as CSV from `/logs/entries.csv` and
`/logs/card-reads.csv`, with the same filters and the
[same format](../README.md#access-logs-and-csv-export) as in the web UI. That
section also explains the `source` of an event. Entries with the physical button
have the method `button` and no person.

## Simple and advanced mode

`GET /instance` tells which mode the instance runs in. In
[simple mode](../README.md#simple-and-advanced-mode), everyone is always allowed,
so these answer `404` with `advanced_mode_required`:

- `/users/{id}/access`, `/access-grants`, and `/recurring-schedules`
- `/access-grant-sets`
- creating a person with `"permanent_access": false`

Everything else works the same in both modes.

## Opening the door

```sh
curl "$BASE/me/door" -H "Authorization: Bearer $TOKEN"
# {"can_open":true}
curl -X POST "$BASE/me/door/open" -H "Authorization: Bearer $TOKEN"
# {"status":"requested"}
```

The server checks the user's access again on every request and logs a remote entry.
`202 Accepted` means that the request was sent, not that the door opened. Ask the
user for confirmation first, as the web UI does.

If the controller is not connected or sent no heartbeat in the last 60 seconds, the
answer is `503` with `controller_offline`, and nothing is sent or logged. A
controller that loses power or network can therefore count as online for up to 60
seconds. After a server restart it counts as offline until its first heartbeat.

The command expires after a second, so the server does not keep it for a controller
that disconnects. This does not rule out a late opening: if the network connection to
the controller stalls and then recovers, a command that was already sent still
arrives and opens the door.

### From another application

An application with its own users can open the door for them, so they need no
second account to sign in with. Its server uses an API client with `door:open` and
names the person:

```sh
curl "$BASE/users/42/door" -H "Authorization: Bearer $CLIENT"
# {"can_open":true}
curl -X POST "$BASE/users/42/door/open" -H "Authorization: Bearer $CLIENT"
# {"status":"requested"}
```

- Find the person's ID once by their email address and store it. This needs
  `people:read`, which also lets the client list everyone; an administrator can look
  up the IDs instead. Use `email`, which matches the whole address. `search` also
  finds other people whose address contains the text.

  ```sh
  curl -G "$BASE/users" -H "Authorization: Bearer $CLIENT" \
    --data-urlencode "email=person@example.com"
  # {"items":[{"id":42,"email":"person@example.com",…}],…}
  ```

  Only active people are listed unless you add `status=all`. Look people up only by
  an address that your application has verified.
- The application is responsible for knowing who is asking. Keep the secret on its
  server, never in a mobile app or a web page.
- The person must be allowed to enter at that moment, by the same rules as for a
  card. Otherwise the answer is `403 access_denied` and nothing is sent.
- The entry log shows the person, and the name and ID of the client.
- Do not retry a failed request automatically.
- Administrators cannot use it with a personal token (`client_required`), because
  the log would not show who really opened the door.

## Pairing a card

1. Start pairing with `POST /me/pairing`, or `POST /users/{id}/pairing` for
   someone else. `202` means that the reader is waiting for a card. Only one
   pairing can run at a time, so the answer is `409 pairing_busy` while the reader
   waits for someone else's card. Starting again for the same person continues the
   running pairing.
2. Poll the same path with `GET`, about once a second, while `state` is `waiting`.
3. The pairing ends when a card is presented, or after 10 seconds:

| `state` | Meaning |
| --- | --- |
| `paired` | The card now belongs to the user |
| `duplicate` | The card is already registered |
| `timeout` | No card was presented |
| `denied` | The card permissions or the active card limit do not allow it |
| `busy` | The last attempt to start failed because the reader was busy |
| `error` | Something went wrong; try again |

The status is the result of the user's last attempt, and `idle` if there was none
since the server started.

```sh
curl -X POST "$BASE/me/pairing" -H "Authorization: Bearer $TOKEN"
# {"state":"waiting","message":"Waiting for a card swipe…"}
curl "$BASE/me/pairing" -H "Authorization: Bearer $TOKEN"
# {"state":"paired","message":"Card paired successfully."}
```

Full card UIDs are never returned, only `uid_prefix`, their first two characters.

## Browser apps on another origin

Browsers block pages on other origins by default. To allow an app, list its exact
origin in `BELEPTETO_API_ALLOWED_ORIGINS`, separated by commas:

```sh
BELEPTETO_API_ALLOWED_ORIGINS=https://app.example.com,http://localhost:5173
```

Origins need HTTPS, except on loopback hosts, and there is no wildcard. Cookies are
never allowed across origins; the app sends its token in the header.

## Versioning and compatibility

Within `/api/v1`:

- Existing endpoints, fields, error codes, and their meaning do not change, and
  nothing required is added to requests.
- New endpoints, optional request fields, response fields, scopes, error codes, and
  enum values can be added at any time. Clients must ignore response fields and
  tolerate codes and values that they do not know.
- `message` texts are not part of the contract.

A change that breaks these rules gets a new version, such as `/api/v2`. Only a
security problem can justify an exception, and the release notes will say so.
