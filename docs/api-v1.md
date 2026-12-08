# OTA Platform REST API v1

Base path `/api/v1`. JSON only. The engine serves the web console from the same origin
(`OTA_WEB_DIR`), so the console calls relative paths (`/api/v1/...`).

## Conventions

- **Auth:** `Authorization: Bearer <api key>`. WebSocket: `/ws?token=<api key>`.
- **Single resource:** `{"data": {...}}`. **List:** `{"data": [...], "total": N, "page": 1,
  "page_size": 20, "total_pages": 1}` (`page`, `page_size` ≤ 100 as query parameters).
- **Errors:** `{"error": "text for a person"}` with
  400 (malformed request), 401 (no or unknown key), 403 (key lacks the scope),
  404 (unknown id), 409 (conflict: duplicate ICCID/MSISDN/name, campaign not in a state
  that allows the action), 422 (well-formed but invalid values, e.g. a bad PLMN),
  500 (engine fault).
- **Hex** is lowercase everywhere in responses (TARs, keys never returned, scripts,
  payloads). Requests accept either case and ignore spaces.
- **Times** are RFC 3339 UTC.
- **IDs** are UUIDs.
- **Deletes** answer `{"data": {"id": ...}}`.

## Keys and scopes

| Scope | Can |
|---|---|
| `read` | every GET |
| `operate` | read + cards, card groups, scripts, CAP files, campaigns (create, start, pause, resume, abort, retry), template builds |
| `admin` | operate + profiles/applications (keysets, TARs), API keys, settings, debug |

The key in the engine's `API_KEY` environment variable is the bootstrap admin key
(name `bootstrap`). Other keys live in the database (only a SHA-256 hash is stored).

| Method and path | Scope | Body / result |
|---|---|---|
| `GET /me` | read | `{data: {id, name, scope}}` (`id` is `bootstrap` for the env key) |
| `GET /keys` | admin | list of `{id, name, scope, prefix, created_at, last_used_at, revoked_at}` (`prefix` = first 8 characters of the key) |
| `POST /keys` | admin | `{name, scope}` → 201 `{data: {id, name, scope, prefix, created_at, key}}`. `key` is shown only here |
| `DELETE /keys/:id` | admin | revokes → `{data: {...revoked_at}}` |

## Profiles and applications (keysets and TARs)

A **profile** describes a card type: SMS framing and its OTA applications. An
**application** is one TAR on the card with its security settings (SPI, KIc, KID).

Profile: `{id, name, pid, dcs, buffer_size, max_concat_sms, created_at, card_count, applications: [Application]}`

Application: `{id, profile_id, name, tar, kic_algo, kic_mode, kic_keyset_id, kid_algo,
kid_mode, kid_keyset_id, certification_mode, ciphered, counter_mode, por_mode,
por_protocol, por_ciphered, por_cert_mode}`

| Field | Values |
|---|---|
| `tar` | 6 hex digits, e.g. `b00012` |
| `kic_algo`, `kid_algo` | `DES`, `AES` |
| `kic_mode` | `DES_CBC`, `TRIPLE_DES_CBC_2_KEYS`, `TRIPLE_DES_CBC_3_KEYS`, `AES_CBC` |
| `kid_mode` | `DES_CBC`, `TRIPLE_DES_CBC_2_KEYS`, `TRIPLE_DES_CBC_3_KEYS`, `AES_CMAC` |
| `kic_keyset_id`, `kid_keyset_id` | 1–15 |
| `certification_mode`, `por_cert_mode` | `NO_SECURITY`, `RC`, `CC` |
| `counter_mode` | `NO_COUNTER`, `COUNTER_NO_REPLAY`, `COUNTER_MUST_BE_HIGHER`, `COUNTER_MUST_BE_ONE_HIGHER` |
| `por_mode` | `NO_REPLY`, `REPLY_ALWAYS`, `REPLY_ON_ERROR` |
| `por_protocol` | `SMS_DELIVER_REPORT` (PoR in the delivery report), `SMS_SUBMIT` (separate SMS from the card) |

| Method and path | Scope |
|---|---|
| `GET /profiles?search=` | read (list, each with `applications`) |
| `POST /profiles` `{name, pid, dcs, buffer_size, max_concat_sms, applications?: [...]}` | admin → 201 |
| `GET /profiles/:id`, `PUT /profiles/:id`, `DELETE /profiles/:id` | read / admin / admin (409 if cards use it) |
| `POST /profiles/:id/applications`, `PUT /profiles/:id/applications/:appId`, `DELETE ...` | admin (409 on a duplicate TAR in the profile) |
| `GET /presets` | read: ready-made profile + application settings, e.g. `lab-onomondo` (`{id, name, description, profile: {...}, application: {...}}`) |

## Cards

Card: `{id, iccid, imsi, msisdn, profile_id, profile_name, status, created_at, busy_campaign_id}`.
`busy_campaign_id` is the campaign currently exchanging with the card, or null.
Keys are write-only.

| Method and path | Scope | Notes |
|---|---|---|
| `GET /cards?q=&profile_id=&status=` | read | `q` matches ICCID, IMSI or MSISDN |
| `POST /cards` `{iccid, imsi, msisdn, profile_id, kic, kid, kek?, status?}` | operate | 201; 409 if the ICCID or MSISDN exists; 422 on bad digits/keys. `kic`/`kid` are the card's KIc/KID key values in hex (16, 24 or 32 bytes for AES, 8, 16 or 24 for DES, checked against the algorithms of the profile's applications). ICCID 18–20 digits (a trailing F is allowed), IMSI 6–15 digits (not unique), MSISDN 1–15 digits without + |
| `GET /cards/:id` | read | |
| `PUT /cards/:id` (same fields, all optional) | operate | |
| `DELETE /cards/:id` | operate | 409 while a campaign exchanges with the card or a running, paused or scheduled campaign targets it |
| `GET /cards/:id/counters` | read | `[{application_id, application_name, tar, counter}]` |
| `GET /cards/:id/messages` | read | paginated Message list for this card, newest first |
| `POST /cards/import` (multipart `file`, CSV `iccid,imsi,msisdn,profile_name,kic,kid`, optional `kek`) | operate | `{data: {created, skipped, errors, details: [string]}}`; `skipped` = ICCID or MSISDN already exists |
| `GET /cards/export` | read | CSV without keys |

Card groups: `GET/POST /card-groups` (`{id, name, description, created_at, member_count}`, 409 on a
duplicate name), `GET /card-groups/:id` (the same plus `members: [Card]`), `PUT/DELETE /card-groups/:id`,
`POST/DELETE /card-groups/:id/members {card_ids}` → `{data: {id, added|removed, member_count}}`.

## Files and templates

`GET /files` (read): the EFs the RFM templates know:
`[{fid: "6f7b", name: "EF.FPLMN", df: "ADF.USIM", structure: "transparent", size: 12, description}]`.

`GET /templates` (read):

```json
{"data": [
  {"id": "rfm_update_fplmn", "name": "Set forbidden networks (EF.FPLMN)", "category": "rfm",
   "available": true, "description": "...",
   "params": [{"name": "plmns", "label": "Forbidden PLMNs", "type": "plmn_list", "required": true,
               "help": "Up to 4 MCC+MNC values, e.g. 00102"}]},
  {"id": "ram_install_applet", "category": "ram", "available": false, "description": "Planned: ..."}
]}
```

| Template id | Params | Script (TS 102 226 compact) |
|---|---|---|
| `rfm_update_fplmn` | `plmns`: list of 5–6 digit MCC+MNC, max 4 | SELECT 6F7B + UPDATE BINARY 12 bytes (unused entries FF) |
| `rfm_update_spn` | `name` (≤ 16 GSM characters), `display_condition` (0–255, default 1) | SELECT 6F46 + UPDATE BINARY 17 bytes |
| `rfm_update_file` | `fid` (4 hex, an EF in ADF.USIM), `offset` (int, default 0), `data` (hex, ≤ 100 bytes) | SELECT + UPDATE BINARY |
| `rfm_read_file` | `fid`, `offset` (default 0), `length` (1–100, default: file size) | SELECT + READ BINARY; the file bytes come back in the PoR as `response_data` |
| `ram_install_applet`, `ram_delete_applet` | — | not available yet (`available: false`; building or using them answers 422) |

The RFM templates select the EF by FID with the TAR's own default DF: TS 31.116 USIM
RFM TARs (`b00010`–`b0001f`) start in ADF.USIM.

`POST /templates/:id/build` `{params}` (operate) → `{data: {template_id, summary,
script_hex, apdus: [{apdu_hex, description}]}}`; 422 with a message on bad params.

## Campaigns

Campaign: `{id, name, status, campaign_type, template_id, template_params, summary,
max_attempts, throttle_sms_per_sec, scheduled_at, started_at, completed_at, created_at,
updated_at, created_by, stats: {total, pending, queued, in_progress, completed, failed,
skipped, progress_percent}, commands: [{sequence, application_id, application_name, tar,
script_hex, expect_response}]}`

- `status`: `draft` (created, not started), `scheduled`, `running`, `paused`,
  `completed` (every card done, none failed), `completed_with_errors`, `failed` (all
  failed), `aborted`.
- `campaign_type`: `rfm` (from a template) or `script` (raw commands).
- `created_by`: the API key name.
- `max_attempts`: sends per card and step (1 = no retry). Default 1.

| Method and path | Scope | Body / notes |
|---|---|---|
| `GET /campaigns?status=&search=` | read | list (each with `stats`, without `commands`) |
| `POST /campaigns` | operate | see below → 201 `{data: Campaign}` |
| `GET /campaigns/:id` | read | |
| `GET /campaigns/:id/cards?status=` | read | paginated CampaignCard list |
| `POST /campaigns/:id/start` | operate | `draft`/`scheduled` → `running`, else 409 |
| `POST /campaigns/:id/pause`, `/resume`, `/abort` | operate | pause: `running` → `paused`; resume: `paused` → `running`; abort: `draft`/`scheduled`/`running`/`paused` → `aborted` (unfinished cards → `skipped`, `last_error` "aborted"); 409 otherwise |
| `POST /campaigns/:id/retry-failed` | operate | puts failed cards back to pending at the first command, campaign → running; 409 unless the campaign is `completed_with_errors`, `failed`, or `running`/`paused` with failed cards |

The actions answer `{data: Campaign}`. `completed`, `completed_with_errors` and `failed` are set by the
engine. A campaign created with `scheduled_at` in the future is `scheduled` and starts at that time
(`start` is then ignored); otherwise it is a `draft`, started at once with `start: true`.

Create body:

```json
{
  "name": "Forbid 001-02 on the lab cards",
  "template": {"id": "rfm_update_fplmn", "params": {"plmns": ["00102"]}},
  "application_id": "<application (TAR) to use>",
  "card_ids": ["..."], "card_group_id": "...", "profile_ids": ["..."],
  "max_attempts": 1,
  "throttle_sms_per_sec": 10,
  "scheduled_at": null,
  "start": true
}
```

or, instead of `template` + `application_id`, raw `commands: [{application_id,
script_hex, expect_response}]` (sequence = array order). Targets: at least one of
`card_ids`, `card_group_id`, `profile_ids`; every target card's profile must contain the
application (422 otherwise, naming the card). An unknown template or bad params answer 422 here.
`max_attempts` is 1–10; `throttle_sms_per_sec` is optional.

CampaignCard: `{card_id, iccid, imsi, msisdn, status, step, total_steps, attempts,
last_error, updated_at, last_mt_id, por, response_data_hex}`

- `status`: `pending`, `queued` (waiting: another campaign is exchanging with this card;
  a card runs one campaign at a time, in start order), `awaiting_dlr`, `awaiting_por`,
  `completed`, `failed`, `skipped`.
- `por`: the decoded PoR of the last exchange (below), or null.
- `response_data_hex`: the last command's response data from the PoR (e.g. the file
  read by `rfm_read_file`), or "".
- `step`: 1-based position of the card's current command; `attempts`: sends of that command
  (0 while `pending` or `queued`); `last_mt_id`: the card's last MT message.

## Messages

Message: `{id, campaign_id, card_id, msisdn, direction, status, created_at, updated_at,
counter, smpp_message_id, dlr_status, script_hex, payload_hex, secured_hex, mt_id, mo_id,
deliver_report_hex, error, por}`

- MT (to the card): `script_hex` = the remote commands, `secured_hex` = the TS 102 225
  command packet sent, `counter`, `smpp_message_id`, `dlr_status`, `mo_id` = the response
  that answered it, `deliver_report_hex` = the SMS-DELIVER-REPORT from the network when
  the PoR came back in the delivery receipt (empty on the direct path), `por`.
- MO (from the card): `payload_hex` = the payload as received, `secured_hex` = the response
  packet, `mt_id` = the MT it answers, `por`. `script_hex` is "" on MO, `payload_hex` "" on MT.
- `counter` is lowercase hex or null; `error` is the error text or "".

PoR: `{status_code, status_text, ok, authenticated, tar, counter, commands_executed,
last_sw, response_data_hex, transport}`; `counter` is 10 lowercase hex digits; `transport` is `deliver_report` (PoR carried in
the network's delivery receipt) or `mo_sms` (a separate deliver_sm).

| Method and path | Scope |
|---|---|
| `GET /monitoring/messages?campaign_id=&card_id=&msisdn=&direction=&status=&from=&to=` | read (newest first, paginated; `direction` `MT`/`MO`, `from`/`to` RFC 3339) |
| `GET /monitoring/messages/:id` | read |

## Other

`GET /dashboard/kpis`, `GET /dashboard/activity`, `GET /dashboard/sms-throughput`, `GET /scripts`
etc., `GET /caps` etc. (CAP upload and inspection), `GET /debug/...` (admin): enveloped as above.

- `GET /monitoring/health` (read) always answers 200: `{data: {status: "healthy"|"degraded",
  timestamp, components: [{name, status, details?, latency_ms}]}}`.
- `GET /monitoring/errors?campaign_id=` (read), last 24 h: `{data: {status_errors, dlr_errors,
  por_errors: [{key, count}], campaign_errors: [{campaign_id, campaign_name, failed_count}]}}`.
- `GET /settings` (read): the engine's console settings, read-only:
  `{data: {product_name, sim_view_url, lab, default_max_attempts}}`.
- `GET /healthz` (no key): `{"status": "ok"}`.

WebSocket `/ws?token=`: `{"type": "card_status", "campaign_id", "card_id", "data": {"status", ...}}`
`{"type": "campaign_status", "campaign_id", "data": {"status"}}` (start, pause, resume, abort, retry)
and `{"type": "campaign_completed", "campaign_id", "data": {"status"}}`.

## Console runtime config

The console fetches `/config.json` (no key). The engine answers it from `OTA_PRODUCT_NAME` (default
"OTA Platform"), `OTA_SIM_VIEW_URL` (default ":8811") and `OTA_LAB` (default false):
`{"product_name": "OTA Platform", "sim_view_url": ":8811", "lab": true}`.
`sim_view_url` is a full URL, or `:PORT` for the same host as the console on another
port; empty hides the SIM view.

## Serving the console

The engine serves the static console export in `OTA_WEB_DIR` for paths no route matches: `/x/` and
`/x` serve `x/index.html`, other files as they are, anything else `404.html` with status 404.
`/api/...`, `/ws` and `/debug/...` never fall back to the console. `ALLOWED_ORIGINS`
(comma-separated) adds CORS origins for other front ends.
