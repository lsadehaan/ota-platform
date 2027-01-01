# OTA Platform REST API v1

Base path `/api/v1`. JSON only. The engine serves the web console from the same origin
(`OTA_WEB_DIR`); behind the IDNTEQ console's proxy the same paths sit under a prefix
(`/p/<instance>/api/v1/...`, see `integration.md`).

## Conventions

- **Auth:** machines send `Authorization: Bearer <api key>` (WebSocket: `/ws?token=<api key>`).
  People sign in to the console with a user name and password and then send the session
  cookie; behind the IDNTEQ console its signed identity header names the user. A request
  with the cookie or the identity header that changes something (anything but GET) must
  also carry `X-Requested-With` (any value), which a page on another site cannot send.
- **Single resource:** `{"data": {...}}`. **List:** `{"data": [...], "total": N, "page": 1,
  "page_size": 20, "total_pages": 1}` (`page`, `page_size` ≤ 100 as query parameters).
- **Errors:** `{"error": "text for a person"}` with
  400 (malformed request), 401 (not signed in, unknown key, session ended), 403 (the role
  does not allow it, or a password change is due),
  404 (unknown id), 409 (conflict: duplicate ICCID/MSISDN/name, campaign not in a state
  that allows the action), 422 (well-formed but invalid values, e.g. a bad PLMN),
  500 (engine fault).
- **Hex** is lowercase everywhere in responses (TARs, keys never returned, scripts,
  payloads). Requests accept either case and ignore spaces.
- **Times** are RFC 3339 UTC.
- **IDs** are UUIDs.
- **Deletes** answer `{"data": {"id": ...}}`.

## Users, roles and the audit trail

Every caller has one role. Users (people) and API keys (machines) use the same roles; the
IDNTEQ console forwards `viewer`, `operator` or `admin`.

| Role | Permissions | Can |
|---|---|---|
| `viewer` | read | every GET except keys, users and the audit trail |
| `operator` | read, operate | viewer + cards and card groups without keys, counter resync, scripts, CAP files, campaigns (create, start, pause, resume, abort, retry, throttle, schedule, send window, approve), template builds, simulations |
| `key_custodian` | read, keys | viewer + card keys: cards with keys, `POST /cards/import`, `PUT /cards/:id/scp81`, key imports, key rotations, key store status |
| `admin` | read, operate, keys, admin | everything: also profiles and applications, location tables, users, API keys, the audit trail, engine settings, the SMSC rate cap, debug |

A card write that carries a key (`kic`, `kid`, `kek`) needs the keys permission; the same
write without keys needs operate. Keys are never returned, only their check values.

The key in the engine's `API_KEY` environment variable is the bootstrap admin key (name
`bootstrap`). Other keys live in the database (only a SHA-256 hash is stored).

| Method and path | Permission | Body / result |
|---|---|---|
| `GET /auth/status` | none | `{data: {users}}`; `users: false` on a new installation |
| `POST /auth/setup` | none | `{api_key, username, display_name, password}`: the first user, an admin, only while there is none; `api_key` must be an admin key (the engine's `API_KEY`). 201 with the session cookie and Me; 403 for another key; 409 once a user exists |
| `POST /auth/sign-in` | none | `{username, password}` → Me and the session cookie `ota_session` (HttpOnly, SameSite Strict, Secure over HTTPS; 12 hours, ends after 2 hours without a request). 401 for a wrong name or password; after 5 failures for one name sign-in pauses (1, 2, 4, 8, 16 minutes), after 20 from one address in 10 minutes for 10 minutes (429 with `Retry-After`) |
| `POST /auth/sign-out` | read | 204; ends this session |
| `GET /me` | read | Me: `{kind, id, name, display_name?, role, permissions, must_change_password?}`; `kind` is `user`, `key` (`id` `bootstrap` for the env key) or `console` |
| `POST /me/password` | read | `{current_password, new_password}` (users only; at least 12 characters) → Me; ends the user's other sessions |
| `GET /users` | admin | `[{id, username, display_name, role, must_change_password, created_by, created_at, last_sign_in_at, disabled_at}]` |
| `POST /users` | admin | `{username, display_name, role, password}` → 201. User names are 2 to 64 of `a-z 0-9 . _ @ -`, stored in lower case. The user must change the password at the first sign-in |
| `PUT /users/:id` | admin | `{display_name?, role?, disabled?, password?}`. A new role, disabling and a password reset end the user's sessions; a reset password must be changed at the next sign-in. 409 when no enabled admin would be left, or for disabling yourself. Users are never deleted |
| `GET /keys` | admin | list of `{id, name, role, prefix, created_by, created_at, last_used_at, revoked_at}` (`prefix` = first 8 characters of the key) |
| `POST /keys` | admin | `{name, role}` → 201 `{data: {id, name, role, prefix, created_at, key}}`. `key` is shown only here |
| `DELETE /keys/:id` | admin | revokes → `{data: {...revoked_at}}` |
| `GET /audit?actor=&action=&object_type=&object_id=&outcome=&from=&to=` | admin | paginated AuditEvent list, newest first. `action` matches a prefix (`campaign.`), `actor` a part of the name, `from`/`to` are RFC 3339 |
| `GET /audit/export` (same filters) | admin | CSV, oldest first |

Until a user whose password an admin set has changed it, only `GET /me`, `POST
/me/password` and sign-out answer (403 otherwise).

**Audit trail.** Every request that changes something is recorded once it is answered,
also when it was refused (`denied`, a 403) or failed (`failed`); so are sign-ins (with the
name that was tried), card and campaign result exports, audit exports and the engine's own
scheduled starts (actor `engine`). Request bodies are never recorded: an event holds names,
counts and IDs, never key values, passwords or API keys. The table is append-only in the
database (a trigger refuses UPDATE, DELETE and TRUNCATE).

AuditEvent: `{id, at, actor_kind (user|key|console|engine|anonymous), actor_id, actor_name,
actor_role, action, object_type, object_id, outcome (ok|denied|failed), status, summary,
details, remote_addr}`. Actions: `campaign.create|start|pause|resume|abort|retry_failed|throttle|schedule|send_window|approve|export`,
`key_rotation.create`, `card.create|update|delete|import|export|scp81_keys|counter_resync`, `key.import`, `card_group.*`,
`profile.*`, `application.*`, `script.*`, `cap_file.*`, `simulation.*`, `locations.*`,
`user.create|update|password_change`, `api_key.create|revoke`, `auth.setup|sign_in|sign_out`,
`smsc_link.switch|rate_cap`, `settings.update`, `audit.export`, `template.build`.

`created_by` columns (campaigns, CAP files, key imports, users, API keys, simulations)
hold the actor: the user name, `key:<name>` or `console:<name>`.

## Profiles and applications (TARs and security)

A **profile** describes a card type: SMS framing and its OTA applications. An
**application** is one TAR on the card with its security settings (SPI, KIc, KID).
Applications are checked on save against the rules a card enforces (TS 102 225 5.1.1,
5.1.2, 5.1.3.1), with the same check the packet builder uses: 422 for a PoR RC/CC other
than the command's, a ciphered PoR without a ciphered command with a CC, or AES without
counter mode "higher" or "one higher".

Profile: `{id, name, pid, dcs, buffer_size, max_concat_sms, created_at, card_count, applications: [Application]}`

Application: `{id, profile_id, name, tar, kic_algo, kic_mode, kid_algo, kid_mode,
certification_mode, ciphered, counter_mode, por_mode, por_protocol, por_ciphered,
por_cert_mode}`. The key set is the card's own (`kvn` of the card), not the application's.

| Field | Values |
|---|---|
| `tar` | 6 hex digits, e.g. `b00012` |
| `kic_algo`, `kid_algo` | `DES`, `AES` |
| `kic_mode` | `DES_CBC`, `TRIPLE_DES_CBC_2_KEYS`, `TRIPLE_DES_CBC_3_KEYS`, `AES_CBC` |
| `kid_mode` | `DES_CBC`, `TRIPLE_DES_CBC_2_KEYS`, `TRIPLE_DES_CBC_3_KEYS`, `AES_CMAC` |
| `certification_mode`, `por_cert_mode` | `NO_SECURITY`, `RC`, `CC` |
| `counter_mode` | `NO_COUNTER`, `COUNTER_NO_REPLAY`, `COUNTER_MUST_BE_HIGHER`, `COUNTER_MUST_BE_ONE_HIGHER` |
| `por_mode` | `NO_REPLY`, `REPLY_ALWAYS`, `REPLY_ON_ERROR` |
| `por_protocol` | `SMS_DELIVER_REPORT` (PoR in the delivery report), `SMS_SUBMIT` (separate SMS from the card) |

| Method and path | Permission |
|---|---|
| `GET /profiles?search=` | read (list, each with `applications`) |
| `POST /profiles` `{name, pid, dcs, buffer_size, max_concat_sms, applications?: [...]}`; `buffer_size`: bytes of one SMS, 9 to 140 | admin → 201 |
| `GET /profiles/:id`, `PUT /profiles/:id`, `DELETE /profiles/:id` | read / admin / admin (409 if cards use it) |
| `POST /profiles/:id/applications`, `PUT /profiles/:id/applications/:appId`, `DELETE ...` | admin (409 on a duplicate TAR in the profile) |
| `GET /presets` | read: ready-made profile + application settings, e.g. `lab-onomondo` (`{id, name, description, profile: {...}, application: {...}}`) |

## Cards

Card: `{id, iccid, imsi, msisdn, profile_id, profile_name, status, kvn, key_state, key_state_at,
created_at, busy_campaign_id}`. `busy_campaign_id` is the campaign currently exchanging with the
card, or null.

`kvn` (1–15) is the card's SCP80 key set: every OTA SMS to the card is ciphered with its KIc
and signed with its KID. A key rotation moves the card to its new set as soon as the card
confirms the new keys. `key_state` is null, `rotation_not_applied` (a check found that the
card still works with its current keys; the new ones were not loaded) or `needs_attention`
(the card answered neither with its current keys nor with new ones; its keys were not
changed); `key_state_at` is when it was set.
Keys are write-only: they go to the key store (see Card keys), which lists them by key
check value, never by value.

| Method and path | Permission | Notes |
|---|---|---|
| `GET /cards?q=&profile_id=&status=` | read | `q` matches ICCID, IMSI or MSISDN |
| `POST /cards` `{iccid, imsi, msisdn, profile_id, kvn?, kic?, kid?, kek?, status?}` | operate, or keys with any key | 201; 409 if the ICCID or MSISDN exists; 422 on bad digits/keys. `kic`/`kid` are the card's KIc/KID key values in hex (16, 24 or 32 bytes for AES, 8, 16 or 24 for DES, checked against the algorithms of the profile's applications). ICCID 18–20 digits (a trailing F is allowed), IMSI 6–15 digits (not unique), MSISDN 1–15 digits without +. `kvn` is the card's key set (default 1); the keys are stored there at key identifiers 1, 2, 3 |
| `GET /cards/:id` | read | |
| `PUT /cards/:id` (same fields, all optional) | operate, or keys with any key or a new `kvn` | a given key replaces that key in the card's key set; `kek: ""` removes the KIK. A new `kvn` moves the card to that key set, which must then hold an active KIc and KID (422 otherwise) |
| `POST /cards/:id/check-keys` | keys | 201 with a started `key_check` campaign (never waits for an approval): the engine sends the card SELECT MF secured with its pending key set, if it has one, then with its own set, and records which works (see Key rotation). 422 when the card's profile has no ciphered application with `por_mode` `REPLY_ALWAYS` |
| `DELETE /cards/:id` | operate | 409 while a campaign exchanges with the card or a running, paused or scheduled campaign targets it |
| `GET /cards/:id/counters` | read | `{data: [{application_id, application_name, tar, counter_mode, counter, counter_hex, last_por, out_of_step}], time_floor, busy}`, one entry per application of the card's profile. `counter` is the last value the engine used (the next command uses a higher one); `last_por` `{counter, status_code, status_text, at}` is the card's last answer on that TAR, and `out_of_step` is true when it refused the counter (PoR status 02 counter low, 03 counter high, 04 counter blocked). `time_floor`: `ENGINE_COUNTER_FLOOR=unix_time`, new counters are at least the unix time. `busy`: the name of a running or paused campaign the card is in |
| `PUT /cards/:id/counters/:appId` | operate | `{counter: <number> \| "<10 hex digits>"}`, 0 to 2^40−1: the last counter the card has seen for the application; the next command uses one more. 409 while the card is in a running or paused campaign. Answers like the GET. Audited with the old and new value |
| `GET /cards/:id/messages` | read | paginated Message list for this card, newest first |
| `GET /cards/:id/keys` | read | `[{kvn, kid, type, usage, algorithm, length, kcv, kcv_method, kcv_source, status, import_batch_id, source_file, source_line, updated_at}]`, no values |
| `POST /cards/import` (multipart `file`, at most 64 MiB, and `dry_run`: `true` stores nothing) | keys | `{data: {dry_run, cards, created, skipped, errors, details: [string], warnings: [string], preview: [{line, iccid, imsi, msisdn, profile_name}]}}`. The file is read by `pkg/persofile`, like a key file: a CSV with the columns `iccid`, `imsi`, `msisdn`, `profile_name`, `kic` and `kid`, optional `kek` (the KIK) and `kvn`, and the SCP81 columns `psk` and `dek`. The good cards are registered; `errors` counts the others and `details` says why, by line. `skipped` = ICCID or MSISDN already exists. A missing column or an error in the header is 422 and nothing is stored. The keys go to the card's key set (`kvn`, default 1, one per new card) as key import batches with source `cards-import`; a file that gives another algorithm than the profile's applications is an error |
| `GET /cards/export` | read | CSV without keys (`iccid,imsi,msisdn,profile_name,kvn,status,created_at`) |

Card groups: `GET/POST /card-groups` (`{id, name, description, rule, created_at, member_count}`, 409 on a
duplicate name), `GET /card-groups/:id` (the same plus `members: [Card]`, at most 1000), `PUT/DELETE /card-groups/:id`,
`POST/DELETE /card-groups/:id/members {card_ids}` → `{data: {id, added|removed, member_count}}`.

A group either lists its cards (`rule` null; members are added and removed) or takes them by
rule: `rule: {iccid_from?, iccid_to?, imsi_prefix?, profile_id?}`, at least one field. Its cards
are the active cards that match every given field when a campaign is created (an ICCID range
compares ICCIDs of the same length), so it suits millions of cards. A rule group's members
cannot be added or removed (409); `PUT` with `rule` changes the rule. A list group cannot be
turned into a rule group (409).


### Card keys (key store)

Every card key is stored by (card, KVN, KID), wrapped under the key store master key
(AES-256-GCM, the row's card, KVN, KID and type bound as additional data). Key types:

| `type` | `usage` | `algorithm` | Lengths | GP key type |
|---|---|---|---|---|
| `scp80_kic` (KID 1 of an SCP80 key set) | `enc` | `des` or `aes` | DES 8/16/24, AES 16/24/32 | '80' / '88' |
| `scp80_kid` (KID 2) | `mac` | `des` or `aes` | as above | |
| `scp80_kik` (KID 3, KIK/DEK) | `dek` | `des` or `aes` | as above | |
| `scp81_psk` | `psk` | `psk` (implied) | 16–64 | '85' |
| `scp81_dek` | `dek` | `aes` (implied) | 16/24/32 | '88' |

KCV methods: `aes_zero` (AES-ECB of 16 zero bytes), `aes_01` (of 16 '01' bytes, GPCS
Amendment D), `des_zero` ((3)DES-ECB of 8 zero bytes), `sha1` (SHA-1 of the PSK,
Amendment B 3.8); the first 3 bytes. A KCV that comes with a key is checked against the
value (any method for the algorithm unless `kcv_method` names one; `kcv_source:
received`); without one the store computes it (`aes_01`, `des_zero` or `sha1`; `kcv_source:
computed`).

| Method and path | Permission | Body / result |
|---|---|---|
| `POST /key-imports` | keys | Loads the keys of up to 100 000 cards in one transaction: all or nothing. 201 `{data: ImportResult}`; with `dry_run` 200 and nothing stored; 422 `{error, error_count, details: [{line, iccid, kvn, kid, message}]}` (at most 1000 details) and nothing stored. No response carries key material |
| `POST /key-imports/file` | keys | multipart: `file` (the vendor's perso or key file, at most 64 MiB, read by `pkg/persofile`), `mode` (`insert-only` default, or `upsert`), `dry_run` (`true`: check only), `algorithm` (`aes` or `des` for key sets whose algorithm the file does not give), `transport_key` (for encrypted columns, `key=<hex> alg=aes\|3des [mode=cbc] ...` as in `persofile`; used for this request only, never stored or logged). Per OTA key set: KIc (KID 1), KID (2), KIK (3); per SCP81 key set PSK (1) and DEK (2). Ki, OPc and PIN codes are not kept. 201 (200 for a dry run) `{data: {result: ImportResult, file: {name, format, cards, key_sets, keys, warnings, skipped}}}`; 422 `{error, error_count, details, file?}` and nothing stored |
| `GET /key-imports` | keys | paginated `[{id, source, mode, verify_kcv, cards, keys, created_by, created_at}]` (committed batches) |

Request:

```json
{
  "source": "vendor-order-7.out",
  "mode": "insert-only",
  "verify_kcv": true,
  "dry_run": false,
  "cards": [
    {"iccid": "8988200000000000017", "imsi": "001010000000017", "line": 4,
     "keysets": [
       {"kvn": 2, "status": "active", "keys": [
         {"kid": 1, "type": "scp80_kic", "algorithm": "aes", "value": "<32 hex>", "kcv": "<6 hex>"},
         {"kid": 2, "type": "scp80_kid", "algorithm": "aes",
          "wrapped": {"transport_key": "vendor-tk-1", "alg": "aes-ecb", "ciphertext": "<32 hex>"},
          "kcv": "<6 hex>", "kcv_method": "aes_zero", "line": 5}
       ]},
       {"kvn": 64, "keys": [{"kid": 1, "type": "scp81_psk", "value": "<32 hex>"}]}
     ]}
  ]
}
```

- Cards are found by ICCID (normalised like `POST /cards`) and must exist; `imsi`, when
  given, must match. `line` (per card, optionally per key) is echoed in errors and stored
  with each key as `source_line`; without it the card's position (1-based) is used.
- `mode`: `insert-only` (default; a key the card already has rejects the batch) or
  `upsert` (replaces it).
- `verify_kcv`: every key must carry a `kcv`. A given `kcv` is checked either way.
- A key has `value` (clear hex; lab and test keys) or `wrapped` (under a transport key
  configured on the engine, `OTA_KEYSTORE_TRANSPORT_KEYS_FILE`; `alg` `aes-ecb`,
  `aes-cbc`, `3des-ecb` or `3des-cbc`, CBC with a zero IV, no padding). The KCV is checked
  after unwrapping.
- `status` of a key set: `active` (default), `pending` (loaded for a later PUT KEY
  rotation) or `retired`.
- SCP81 PSK identities of the affected cards are rebuilt in the same transaction.

ImportResult: `{batch_id, dry_run, cards, keys, inserted, updated, results: [{iccid, line,
card_id, status: inserted|updated|rejected, inserted, updated}], error_count, errors}`.

### SCP81 (admin over HTTPS)

Present when the engine runs with SCP81 (`SCP81_SOCKET_DIR`); otherwise these return
409 and the SCP81 templates are not listed. See [scp81.md](scp81.md).

| Method | Path | Permission | |
|---|---|---|---|
| GET | `/scp81` | read | `{enabled, admin_path, connect_ip, connect_port, http_host, rfm_aid, psk_methods}` (names of the derivation methods with an active version) |
| GET | `/cards/:id/scp81` | read | the card's settings and the endpoint in force (404 if none) |
| PUT | `/cards/:id/scp81` | keys | create or replace the settings |
| POST | `/cards/:id/scp81/check-psk` | keys | resolve the card's PSK as in a handshake → `[{kvn, kid, ok, kcv, error}]` (`kcv` method `sha1`; the PSK is never returned) |
| PUT | `/card-groups/:id/scp81-endpoint` | operate | `{connect_ip, connect_port, http_host}` for the group's cards |
| DELETE | `/card-groups/:id/scp81-endpoint` | operate | remove it |
| GET | `/scp81/sessions` | read | `?card_id=&campaign_id=&status=&limit=` (status `connected`, `interrupted`, `completed`, `failed`; limit 1–500, default 100), newest first; each session with the card's `iccid` and the campaign's `campaign_name` |

`PUT /cards/:id/scp81`:

```json
{"sd_aid": "a000000151000000", "identity_format": "opaque", "opaque_identity": "<1–255 bytes hex>",
 "kvn": 64, "psk_kid": 1, "psk_source": "stored",
 "connect_ip": "192.0.2.10", "connect_port": 8443, "http_host": "ras.example"}
```

- `identity_format` `sgp02` (the identity is built from `eid`, SGP.02 2.4.4) or `opaque`
  (the exact bytes the card sends; unique across cards, 409 if another card has it).
- `psk_source` `stored` (the PSK is key `psk_kid` of key set `kvn` in the key store) or
  `derived` (`psk_method`, the name of a derivation method with an active version, and
  `psk_master_keys`, the labels of 1 to 8 master keys the card may use).
- `connect_ip` must be an IP address; a host name needs the Amendment B v1.2 DNS tags
  (not supported).

Card statuses of SCP81 campaigns add `awaiting_session` (trigger delivered, waiting for
the card to connect) and `in_session` (admin session running).

### Key derivation (admin)

Methods that compute card keys from master keys, see [key-derivation.md](key-derivation.md).

| Method and path | Body / result |
|---|---|
| `GET /derivation-methods` | `[{id, name, description, active_version, latest_version, created_by, created_at, updated_at}]` |
| `POST /derivation-methods` | `{name, description, source, vectors}` → 201 with version 1, not active. 409 if the name exists; 422 if the script does not compile or a vector is malformed |
| `GET /derivation-methods/:id` | one |
| `DELETE /derivation-methods/:id` | 409 while cards use it |
| `GET /derivation-methods/:id/versions` | newest first: `[{version, active, sha256, created_by, created_at}]` |
| `POST /derivation-methods/:id/versions` | `{source, vectors}` → 201 with the next version, not active |
| `GET /derivation-methods/:id/versions/:version` | with `source` and `vectors` |
| `POST /derivation-methods/:id/versions/:version/activate` | runs the vectors; 200 `{method, results}`, or 422 with the results in `details` and nothing changed. An older version can be activated again |
| `POST /derivation-methods/dry-run` | `{source, vectors}` → `[{name, ok, psk, error}]`. Stores nothing, uses only the test keys in the vectors. Without `psk` and `error` in a vector the result is just shown |
| `GET /master-keys` | `[{label, algorithm, provider, length, hsm_label, kcv, kcv_method, created_by, created_at}]` |
| `POST /master-keys` | `{label, algorithm, kcv, kcv_method?}` with `value` (clear hex; lab and test keys) or `wrapped` as in key imports. In an HSM: `provider` and `hsm_label` instead of a value → 201. A label is never overwritten (409) |
| `DELETE /master-keys/:label` | 409 while a card may use it |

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
updated_at, created_by, send_window, send_window_open, send_window_changes_at,
approval_required, approved_by, approved_at, card_results_deleted, card_results_until, messages_deleted_before, stats: {total, pending, queued, in_progress, completed, failed,
unknown, skipped, progress_percent}, commands: [{sequence, application_id, application_name, tar,
script_hex, expect_response}]}`

- `card_results_deleted`: the result of each card is gone after the retention period
  ([settings](#settings)); the campaign and its `stats` stay. `cards`, `results.csv` and
  `retry-failed` then answer 410. `card_results_until`: not deleted before then; null if the
  campaign has not ended, for ever or gone. `held_by` and `waiting_for_phone` are only in the answer for one running
  campaign and only when there is something to say: `smsc_load` or `no_load_signal` (see `limited_by` of `GET /smsc/link`), and
  the number of cards whose SMS the SMSC keeps because the phone could not be reached. `messages_deleted_before`: set if SMS of the campaign
  are gone from the message log, those from before that time.
- `status`: `draft` (created, not started), `scheduled`, `running`, `paused`,
  `completed` (every card done, none failed), `completed_with_errors`, `failed` (all
  failed), `aborted`.
- `campaign_type`: `rfm` (from a template), `script` (raw commands), `scp81` (an SCP81
  template), `key_rotation` or `key_check` (see [Key rotation](#key-rotation)).
- `send_window`: `{start, end, time_zone, days?}` or null (any time). The campaign sends
  only from `start` to `end` (HH:MM, an end before the start runs over midnight) in
  `time_zone` (IANA, e.g. `Europe/Lisbon`), on `days` (1 Monday to 7 Sunday; none: every
  day). Outside it the planner hands out no card and activations wait; no card fails for
  it, and answers of SMS already sent still come in. `send_window_open` says whether it is
  open now and `send_window_changes_at` when that changes (both null without a window).
- `approval_required`: the engine setting `start_approval` asks a second person to approve
  this campaign before it starts; `approved_by`/`approved_at` record who did.
- `created_by`: who created it (user name, `key:<name>` or `console:<name>`).
- `throttle_sms_per_sec`: the most SMS per second of the campaign (each part of a long command counts); cards over the rate wait
  for a slot and are never failed for it. SMS held back count in
  `pipeline_stage_queue_depth`.
- `max_attempts`: sends per card and step (1 = no retry). Default 1. See
  [resends](#resends-and-unknown-outcomes).

| Method and path | Permission | Body / notes |
|---|---|---|
| `GET /campaigns?status=&type=&search=` | read | list (each with `stats`, without `commands`); `type` is a `campaign_type` |
| `POST /campaigns` | operate | see below → 201 `{data: Campaign}` |
| `GET /campaigns/:id` | read | |
| `GET /campaigns/:id/cards?status=` | read | paginated CampaignCard list. `total` without a status is that of `stats`: it includes cards deleted since |
| `POST /campaigns/:id/start` | operate | `draft`/`scheduled` → `running`, else 409 |
| `POST /campaigns/:id/pause`, `/resume`, `/abort` | operate | pause: `running` → `paused`; resume: `paused` → `running`; abort: `draft`/`scheduled`/`running`/`paused` → `aborted` (unfinished cards → `skipped`, `last_error` "aborted"); 409 otherwise |
| `POST /campaigns/:id/retry-failed` | operate | puts failed cards (not `unknown` ones) back to pending at the first command, campaign → running; 409 unless the campaign is `completed_with_errors`, `failed`, or `running`/`paused` with failed cards |
| `PUT /campaigns/:id/throttle` | operate | `{throttle_sms_per_sec: 1–10000 \| null}` in `draft`, `scheduled`, `running`, `paused` (409 otherwise). A running campaign takes the new rate at once (within 2 s on other engines); cards already waiting keep their slot |
| `PUT /campaigns/:id/schedule` | operate | `{scheduled_at: <future time> \| null}` for a `draft` or `scheduled` campaign: a time schedules or moves the start, null cancels it (→ `draft`); 422 for a past time, 409 in other states |
| `PUT /campaigns/:id/send-window` | operate | `{send_window: {start, end, time_zone, days?} \| null}` in `draft`, `scheduled`, `running`, `paused` (409 otherwise); 422 for a bad time or time zone. A running campaign follows it within 2 seconds |
| `POST /campaigns/:id/approve` | operate | the second-person approval: only a signed-in user (or a console user), not an API key (403), and not the one who created the campaign (403); `draft` or `scheduled` only, once (409); 409 when the campaign needs no approval |
| `GET /campaigns/:id/results.csv` | read | one row per target card by ICCID: `iccid, imsi, msisdn, result, step, steps, attempts, por_status, por_ok, last_sw, response_data_hex, por_transport, error, updated_at`. No keys |

The actions answer `{data: Campaign}`. `completed`, `completed_with_errors` and `failed` are set by the
engine. A campaign created with `scheduled_at` in the future is `scheduled` and starts at that time
(`start` is then ignored); otherwise it is a `draft`, started at once with `start: true`.
When it needs an approval, `start` (and the scheduled start) answers 409 until it is
approved; a scheduled campaign then waits past its time and starts once approved.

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
  "send_window": {"start": "08:00", "end": "20:00", "time_zone": "Europe/Lisbon", "days": [1, 2, 3, 4, 5]},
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
  `completed`, `failed` (the command did not run, or the card says that it failed), `unknown` (it
  may have run), `skipped`.
- `por`: the decoded PoR of the last exchange (below), or null.
- `response_data_hex`: the last command's response data from the PoR (e.g. the file
  read by `rfm_read_file`), or "".
- `step`: 1-based position of the card's current command; `attempts`: sends of that command
  (0 while `pending` or `queued`); `last_mt_id`: the card's last MT message.

### Resends and unknown outcomes

A resend of a step (`max_attempts` above 1) is the same command packet with the same counter. A
card that already processed it refuses the second copy (TS 102 225 5.1.4), so the command runs
once. This needs an application whose `counter_mode` is `COUNTER_MUST_BE_HIGHER` or
`COUNTER_MUST_BE_ONE_HIGHER`.

Three things leave open whether the card got the command: a receipt that says neither delivered
nor failed (`UNKNOWN`), no response from the SMSC to the submit, and no receipt or PoR within
`ENGINE_RESPONSE_TIMEOUT_SEC`. Then:

| Step | What the engine does |
|---|---|
| Expects a PoR | Waits for it until the response timeout, because it can still come. Then as below. |
| Card checks the counter | Sends the same packet again while attempts are left |
| Card does not check the counter | Does not send again, because the card could run the command twice |
| No attempt left | The card is `unknown` and `last_error` says why |

An answer to any attempt of the step counts until the card's status is final. Later answers are only
in the message list. If the card refuses a resend, for example with "counter
too low", while another attempt may have run, the card ends as `unknown`. A late receipt that an
attempt was not delivered settles that attempt.

`retry-failed` starts again at the first command with new counters, so commands that already succeeded
run again. It leaves `unknown` cards out. Check them first, for example by reading the file with
`rfm_read_file`, and then send to them in a new campaign. If the SMSC keeps trying for hours, a short
response timeout makes more cards `unknown`.

The engine stores each send before the SMS leaves. An engine that is killed at any point knows
of every send after the restart and resends the same packet, or ends the card `unknown`. An answer or
receipt that was stored before the crash counts: the engine applies it before it sends to the card. When it
cannot store card states for `ENGINE_STATE_WRITER_FAILSTOP_SEC` (default 30), it stops instead of
sending commands it could not record.

One case is not covered: SCP81. A trigger only makes the card connect, so a resend is a new
trigger. A new session runs the scripts from the first one, also those that a broken session
already ran (see `scp81.md`).

## Messages

Message: `{id, campaign_id, card_id, msisdn, direction, status, created_at, updated_at,
counter, smpp_message_id, dlr_status, script_hex, payload_hex, secured_hex, mt_id, mo_id,
deliver_report_hex, serving_node, error, por}`

- MT (to the card): `script_hex` = the remote commands, `secured_hex` = the TS 102 225
  command packet sent, `counter`, `smpp_message_id`, `dlr_status`, `mo_id` = the response
  that answered it, `deliver_report_hex` = the SMS-DELIVER-REPORT from the network when
  the PoR came back in the delivery receipt (empty on the direct path), `serving_node` =
  the global title (E.164 digits) of the MSC/VLR that served the card, from vendor TLV
  0x1402 of the delivery receipt ("" when the SMSC did not send it), `por`.
- MO (from the card): `payload_hex` = the payload as received, `secured_hex` = the response
  packet, `mt_id` = the MT it answers, `por`. `script_hex` is "" on MO, `payload_hex` "" on MT.
- `counter` is lowercase hex or null; `error` is the error text or "".

PoR: `{status_code, status_text, ok, authenticated, tar, counter, commands_executed,
last_sw, response_data_hex, transport}`; `counter` is 10 lowercase hex digits; `transport` is `deliver_report` (PoR carried in
the network's delivery receipt) or `mo_sms` (a separate deliver_sm).

| Method and path | Permission |
|---|---|
| `GET /monitoring/messages?campaign_id=&card_id=&msisdn=&direction=&status=&from=&to=` | read (newest first, paginated; without `campaign_id`, `card_id` and `from`: the last 30 days; `direction` `MT`/`MO`, `from`/`to` RFC 3339) |
| `GET /monitoring/messages/:id` | read |

## Campaign globe

Where the cards of a campaign are and how each area is doing, for campaigns of millions of
cards. The engine keeps running totals per map cell and outcome; clients never get single
cards except in the list of one cell. Data model, location sources and detection:
`campaign-globe.md`.

The globe is optional and off by default (`campaign_globe` in [Settings](#settings)). While
it is off every request below, the simulations and the location tables included, answers
`409 {"error": "The campaign globe is off.", "campaign_globe": "off", "can_turn_on": bool}`;
`can_turn_on` is true for an admin.

Outcomes, in the order of every count array: `not_started, waiting, done, not_delivered,
refused, no_reply, other_failed, skipped`. Map cells are S2 cells at levels 2, 4, 6, 8, 10
and 12 (about 1,800 km to 2 km across), named by their S2 token.

| Method and path | Permission | Result |
|---|---|---|
| `GET /campaigns/:id/globe` | read | `{data: {simulated: false, outcomes, totals, unlocated, sims, settled, rate_per_sec, eta_seconds, cursor, levels, max_cells, campaign: {id, name, status}}}`. `totals` counts every card, `unlocated` those without a position yet. `rate_per_sec` is cards settled per second over the last minute, `eta_seconds` null when nothing settles |
| `GET /campaigns/:id/globe/cells?level=&lat=&lon=&radius=&since=` | read | `{data: {simulated, level, since, cursor, cells: [[token, lat, lon, n0, ..., n7], ...], query_ms}}`. The cells within `radius` degrees (0.01 to 180, default 90: half the globe) of `lat`,`lon`. Without `since` at most 20,000 cells: a level with more drops to a coarser one (`level` says which). With `since` = an earlier `cursor`, only the cells changed since then, all-zero counts meaning the cell emptied. Gzip when the client accepts it |
| `GET /campaigns/:id/globe/issues` | read | `{data: {simulated, settled, baseline: {failure: rate}, thresholds: {min_settled, min_failures, min_ratio, alpha}, issues: [...], query_ms}}`. Issue: `{id, kind: "area"\|"region", outcome, label, region, lat, lon, radius_km, cells, sims, failures, rate, baseline, ratio, p, first_seen, shared: [{attribute: "radio_cell"\|"switch"\|"card_type"\|"region", value, sims, share}]}`, worst first, at most 20 |
| `GET /campaigns/:id/globe/cells/:cell/sims?outcome=` | read | list of `{id, iccid, msisdn, outcome, located_by: "radio_cell"\|"switch", lat, lon, region, switch, radio_cell, card_type}` in the cell (paginated) |

### Simulations

Made-up campaigns for trying the globe at scale. They live in their own tables, never touch
cards, campaigns or messages, and every answer carries `simulated: true`.

| Method and path | Permission | Body / result |
|---|---|---|
| `GET /simulations` | read | list of simulations |
| `POST /simulations` | operate | `{name, sims (1 to 10,000,000), rate_per_sec (1 to 100,000, default 400), start_percent (0 to 100), issues: [issue]}` → 201 simulation, status `generating` until its SIMs exist |
| `GET /simulations/:id` | read | `{data: {id, name, simulated: true, status: generating\|running\|paused\|completed\|failed, sims, rate_per_sec, sent, settled, issues, error, created_by, created_at, started_at, completed_at}}` |
| `POST /simulations/:id/pause`, `/resume` | operate | the simulation (409 in the wrong status) |
| `POST /simulations/:id/issues` | operate | issue → the simulation. Applies to results drawn from now on |
| `DELETE /simulations/:id` | operate | removes it and its SIMs |
| `GET /simulations/:id/globe`, `/globe/cells`, `/globe/issues`, `/globe/cells/:cell/sims` | read | as for campaigns, `simulated: true`, `simulation` instead of `campaign`; SIM ids are `SIM n` |

Issue: `{lat, lon, radius_km (above 0, at most 2,000), outcome (not_delivered, refused, no_reply,
other_failed), rate (above 0, at most 1: the share of SIMs in the area that get this outcome), card_type
(optional: only SIMs of this card type, "Batch A" to "Batch E")}`.

### Location tables

| Method and path | Permission | Body / result |
|---|---|---|
| `GET /locations` | read | `{data: {switches, regions, switches_imported_at, cells, cells_imported_at}}` |
| `GET /locations/switches` | read | list of `{gt_prefix, name, region, lat, lon}` |
| `POST /locations/switches` | admin | multipart `file`: CSV, replaces the switch table → `{data: {rows, error_count, errors}}` |
| `POST /locations/cells` | admin | multipart `file`: CSV, replaces the radio cell table → same |

A file with any bad row stores nothing and answers 422 with `{error, error_count, details}`
(the first 100 problems, by line). The CSV columns are in `campaign-globe.md`.

## Other

`GET /dashboard/kpis`, `GET /dashboard/activity`, `GET /dashboard/sms-throughput`, `GET /scripts`
etc., `GET /caps` etc. (CAP upload and inspection), `GET /debug/...` (admin): enveloped as above.
The KPIs and the throughput count SMS by their last receipt: delivered, not delivered (`undelivered_messages`, `failed`) and
unknown (`unknown_messages`, `unknown`), when the SMSC cannot say whether the phone got the SMS. An SMS without a receipt is
in none of them.
`GET /debug/queues` adds up all engines and lists them: `engines: [{id, name, started_at, can_send, card_groups}]`.

- `GET /monitoring/health` (read) always answers 200: `{data: {status: "healthy"|"degraded",
  timestamp, components: [{name, status, details?, latency_ms}]}}`. Each engine of the database
  is a component; one without a link to the SMSC is `down` and has no cards.
- `GET /monitoring/errors?campaign_id=` (read), last 24 h: `{data: {status_errors, dlr_errors,
  por_errors: [{key, count}], campaign_errors: [{campaign_id, campaign_name, failed_count}]}}`.
- Engine settings, see [Settings](#settings).
- Scripts have a `version` (1 at creation, one more at each save) and `updated_by`;
  `GET /scripts/:id/versions` (read) lists every saved state, newest first:
  `[{script_id, version, name, description, target_tar, commands, saved_by, saved_at}]`.
- `GET /healthz` (no key): `{"status": "ok"}`.
- `GET /metrics` (no key): every engine metric in Prometheus text format, each series with
  `instance="<OTA_INSTANCE>"`; `GET /.well-known/idnteq.json` (no key): the manifest. Both in
  `integration.md`.

### SMSC link

| Method and path | Permission | Body / result |
|---|---|---|
| `GET /smsc/link` | read | `{host, port, system_id, source_addr, connections, window_size, tls, state (bound \| partly_bound \| not_bound), active_connections, window_in_use, window_capacity, queue_depth, limited_by, sending, reason, changed_by, changed_at}`; no password. `limited_by` is what makes SMS wait at the engine now: `window` (the SMPP window is full), `rate` (a campaign throttle or the link's rate cap), `smsc_load` (the SMSC reports that it is full), `no_load_signal` (the SMSC does not report its load and there is no rate cap: nothing is sent) or empty ([tuning](tuning.md)). With several engines the numbers of connections, window and queue are the sums of all; one that does not answer counts as not connected |
| `PUT /smsc/link` | operate | `{sending: bool, reason?}` (reason at most 200 characters). Off holds the new SMS of every campaign: the planner hands out no card and activations wait; no card fails for it. The SMPP bind stays up for receipts and PoRs of SMS already sent. The switch is stored and survives a restart |
| `PUT /smsc/rate-cap` | admin | `{rate_cap_sms_per_sec: 1–100000 \| null}`: the most SMS per second all campaigns together send on the link (`rate_cap_sms_per_sec` in the GET). A campaign's own throttle still applies under it; cards over the rate wait. Several engines keep to it together. A change reaches all of them within 2 seconds |

### Settings

| Method and path | Permission | Body / result |
|---|---|---|
| `GET /settings` | read | `{data: {start_approval, default_send_window, message_retention_days, card_state_retention_days, campaign_globe, updated_by, updated_at, card_state_retention_from, messages_deleted_before, smsc_rate_cap_sms_per_sec, product_name, sim_view_url, lab, instance, version, commit, default_max_attempts, environment: [{name, value}]}}` |
| `PUT /settings` | admin | any of `{start_approval, default_send_window, message_retention_days, card_state_retention_days, campaign_globe}`, and `delete_card_results` (below); another field answers 422. Audited with the old and new values |

- `start_approval`: `off`, `key_changes` (key rotations: `key_rotation` campaigns and the
  SCP81 PSK rotation need a second person's approval) or `all` (every campaign).
- `default_send_window`: the send window new campaigns get in the console, or null.
- `message_retention_days`: 0 keeps every SMS; otherwise the message log drops SMS older
  than this, a day at a time, checked every hour. Nothing since the start of the oldest
  running or paused campaign is dropped.
- `card_state_retention_days`: how long after the end of a campaign the result of each card is
  kept: 397 (13 months) by default, 0 for ever ([what goes and what stays](tuning.md#how-long-results-are-kept)).
  If the new number deletes card results at once, the answer is 409 with
  `{error, campaigns, before}`: how many campaigns lose them and that they started before
  `before`. Send the same request with `delete_card_results: true` to go on.
- `card_state_retention_from`: nothing is deleted before then (the week after an upgrade that set
  the period), or null. `messages_deleted_before`: how far the engine has deleted messages.
  Each deletion of card results is in the audit trail as `card_results.delete`.
- `campaign_globe`: whether the [campaign globe](#campaign-globe) runs, `false` by default.
  It adds database work to every card state and delivery receipt (5 to 8 per cent fewer
  cards per second in the lab chain). Turning it on rebuilds its totals from the card states
  of all campaigns; turning it off drops its triggers and stops its projector and simulator.
  Answers 409 when the switch has to wait more than 15 seconds for running campaigns.
- `environment`: the engine's `ENGINE_*`, `PLANNER_*`, `CAMPAIGN_*`, `SMPP_*`, `OTA_*`,
  `SCP81_*`, `OTEL_*` and `ALLOWED_ORIGINS` variables, read-only; names with PASSWORD,
  SECRET, KEY, TOKEN, CREDENTIAL, DATABASE_URL or DSN are left out.

### Key rotation

`POST /key-rotations` (keys: key custodian or admin) creates a `key_rotation` campaign that
changes the SCP80 key set of its cards with PUT KEY (GlobalPlatform 11.8.2):

```json
{"name": "Key set 04", "application_id": "<application>", "to_kvn": 4,
 "new_keys": "generated", "card_ids": ["..."], "card_group_id": "...", "profile_ids": ["..."],
 "max_attempts": 1, "throttle_sms_per_sec": 10, "scheduled_at": null, "send_window": null, "start": false}
```

- The application must cipher its commands and answer with `por_mode` `REPLY_ALWAYS`.
  `to_kvn` is the new key set, 1–15. Every card needs an active KIc, KID and KIK at key
  identifiers 1, 2, 3 of its own key set (`kvn`), another key set than `to_kvn`, and no
  active keys at `to_kvn` (422 naming the card otherwise).
- `new_keys`: `generated` (default; the engine makes random keys of the same algorithm and
  length as the current ones and stores them pending at `to_kvn`; refused when the card
  already has pending keys there) or `imported` (a key import stored them as pending).
- Per card the engine builds `80 D8 <kvn> 81 <to_kvn> <KIc> <KID> <KIK>` with each key
  ciphered under the KIK of the card's key set, which also secures the command (3DES-ECB
  for a DES KIK, AES-CBC for an AES KIK), and its check value. When the card's answer
  carries `to_kvn` and the three check values, the new keys become active at once, the old
  set is retired and the card's `kvn` becomes `to_kvn`. An answer that refuses the command
  fails the card and changes no key.
- When the outcome is unknown (no answer, or an answer that does not confirm the keys) the
  engine checks before it changes anything: it sends the card SELECT MF secured with the new
  keys. If the card answers with PoR status 00 (whatever the status word), the new keys
  become active as above. Otherwise it sends the same with the card's current keys: if
  that works the card keeps them and its `key_state` becomes `rotation_not_applied` (the
  card ends failed; the pending keys stay for another rotation with `new_keys`
  `imported`). If neither works, `key_state` becomes `needs_attention` and nothing else
  changes. The engine writes every activation and key state to the audit log
  (`card.keys_activated`, `card.keys_not_applied`, `card.keys_need_attention`), without
  key values.
- `POST /cards/:id/check-keys` runs the same check on its own as a `key_check` campaign.
  With the new keys working it activates them; with only the current ones working it
  keeps them (`rotation_not_applied` if the card has pending keys, else the key state is
  cleared).

WebSocket `/ws?token=`: `{"type": "card_status", "campaign_id", "card_id", "data": {"status", ...}}`
`{"type": "campaign_status", "campaign_id", "data": {"status"}}` (start, pause, resume, abort, retry)
and `{"type": "campaign_completed", "campaign_id", "data": {"status"}}`.

## Console runtime config

The console fetches `/config.json` (no key). The engine answers it from `OTA_PRODUCT_NAME` (default
"OTA Platform"), `OTA_SIM_VIEW_URL` (default ":8811") and `OTA_LAB` (default false), with
the message retention from the engine settings:
`{"product_name": "OTA Platform", "sim_view_url": ":8811", "lab": true, "message_retention_days": 0}`.
`sim_view_url` is a full URL, or `:PORT` for the same host as the console on another
port; empty hides the SIM view.

## Serving the console

The engine serves the static console export in `OTA_WEB_DIR` for paths no route matches: `/x/` and
`/x` serve `x/index.html`, other files as they are, anything else `404.html` with status 404.
`/api/...`, `/ws` and `/debug/...` never fall back to the console. `ALLOWED_ORIGINS`
(comma-separated) adds CORS origins for other front ends.

**Embedded:** a request with `X-Idnteq-Embed: 1` or `?embed=1` gets its HTML page marked
(`<html data-embedded="1">`) and the page leaves out the console's sidebar and top bar, for
an app that frames the console. `?embed=1` is kept for the browser tab (`?embed=0` ends it).

**Prefix:** behind a proxy that mounts the console under a path, the proxy sends
`X-Forwarded-Prefix: /p/<instance>` and every page, script and API call of the console
uses that prefix.

**Widgets:** `/ui/widgets.js` is an ES module with the engine's custom elements, for its own
pages and for other apps: `<idnteq-ota-campaign-overview>` and `<idnteq-ota-campaign-globe>`
(see `integration.md` and `campaign-globe.md`).
