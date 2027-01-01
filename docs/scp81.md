# SCP81: remote administration over HTTPS (GlobalPlatform Amendment B)

The engine runs the server side of SCP81: it sends the card a trigger (an SCP80
secured SMS to the ISD, TAR B20100), the card opens a BIP channel and a TLS-PSK
connection to the remote administration server (RAS), and the engine drives an
HTTP admin session over it (Amendment B 3.4/3.5, SGP.02 2.4.4): RAM/RFM scripts
in expanded format, PUT KEY for PSK rotation.


## Architecture

```
card --BIP/TCP--> scp81-tlsd (C, OpenSSL)  --key.sock-->  engine key service (keystore)
                  TLS 1.2 PSK terminator   --admin.sock-> engine admin server (HTTP, sessions)
engine executor --SMPP (go-smsc)--> trigger SMS (SCP80, TAR B20100) --> card
```

- **`scp81-tlsd`** (`cmd/scp81-tlsd`, C, OpenSSL 3) terminates TLS. TLS 1.2 only;
  PSK-AES128-CBC-SHA256 and PSK-AES128-GCM-SHA256; PSK-NULL-SHA256 only with
  `--allow-null` (a lab flag, `@SECLEVEL=0`). No session tickets, no session cache, no
  renegotiation; max fragment length (RFC 6066) as the client asks, down to 512.
  Handshake and idle timeouts (`--handshake-timeout`, `--idle-timeout`). Above `--max-conns`
  connections the next ones wait in the kernel's accept queue (`net.core.somaxconn`, 4,096 by
  default); none is refused.
- The PSK callback asks the engine over `key.sock` (`PSK <hex identity>` →
  `OK <ticket> <hex psk>` or `NO`); an unknown identity aborts the handshake. The PSK
  is cleansed after use and never logged; the identity is logged sanitised. A handshake
  that fails after the identity was known is reported (`FAIL <ticket> <reason>`); it is
  telemetry only, since the peer never proved the key (see below).
- An established connection that ends with a fatal TLS error (bad record MAC, decode
  error, a fatal alert from the card) is reported as `END <ticket> <reason>` before the
  terminator closes its side of `admin.sock`; a report the engine does not acknowledge
  is logged. A close_notify (answered with one), a TCP close or reset and an unexpected
  EOF are transport ends, not reported; after a fatal TLS or system error no further
  TLS I/O is done (no `SSL_shutdown`). The engine marks the connection failed for good:
  an `END` that arrives before the connection is bound to `admin.sock` is applied when
  it binds, one that arrives after it closed still ends its session (tickets of closed
  connections stay known for two minutes), and a request still buffered on a failed
  connection gets 400.
- Plaintext goes to `admin.sock` behind a header line
  `SCP81/1 <ticket> <cipher> <version> <peer> <mfl>\r\n`. The ticket is one-time
  (2 minutes, at most 4096 outstanding) and ties the connection to the identity that
  was resolved; the admin server never trusts an identity from the plaintext side.
- With several engines each has a terminator of its own, and a card can connect to any of
  them. The engine it reaches passes the plain connection on to the engine that has the
  card, over a signed call ([tuning](tuning.md#several-engines)). An engine keeps a card as
  long as it has a session open; if the engine dies, the session is lost, the card times out
  and gets a new trigger. A trigger is not lost: an engine that restarted or took the card
  over finds it in the card's state when the card connects.
- Both sockets live in `SCP81_SOCKET_DIR` (0700), mode 0600; the engine checks the
  peer uid with `SO_PEERCRED` (`SCP81_SIDECAR_UID`). A terminator under its own uid
  needs `SCP81_SOCKET_GID`, a group only the engine and the terminator share: the
  directory is then 0750 and the sockets 0660 in that group (the uid check stays).
  The engine refuses to start with a foreign sidecar uid and no group.
- The key service reads one bounded line per connection (1 KiB), serves at most 64
  requests at a time and gives each 5 seconds, the key lookup included.

Why a separate C terminator rather than Go `crypto/tls`: Go's TLS has no PSK cipher
suites. The alternatives were cgo OpenSSL inside the engine or a young pure-Go PSK
library. The sidecar:

- keeps memory-unsafe TLS parsing of card input out of the process that holds the
  key store;
- keeps the engine `CGO_ENABLED=0`;
- uses OpenSSL, which is independent of the TLS stacks cards and simulators use
  (typically mbed TLS), so interop tests compare two implementations;
- avoids `tlsx`-style Go PSK libraries, which are young and lack the NULL suites.

Build: `make -C cmd/scp81-tlsd` (needs `libssl-dev`); `make -C cmd/scp81-tlsd asan`
for the sanitizer build the interop tests use. `docker build cmd/scp81-tlsd` makes an image;
it runs as uid and gid 10081 (`SCP81_SIDECAR_UID`, `SCP81_SOCKET_GID`) and has `scp81-healthcheck SOCKET_DIR HOST:PORT MAX_CONNS`:
the engine answers (`scp81-tlsd --check`) and a handshake gets as far as the identity, or waits because all connections are in use. Give it a limit of open files of three
times `--max-conns` and more.

## Trigger and endpoint

The trigger is an SCP80 secured SMS to the ISD's TAR (application of the campaign,
e.g. B20100) whose secured data is the Amendment B trigger
`81{83 84 85 86 89{8A 8B 8C}}`. The engine sends it through the normal SMS path
(SMPP to go-smsc); nothing in go-smsc is SCP81-specific.

The RAS is a plain TCP endpoint. The address and port the card is told to connect to
(tag '84') and the HTTP Host ('8A') are set at three levels, the most specific wins:

1. card (`PUT /api/v1/cards/:id/scp81`, `connect_ip`, `connect_port`, `http_host`);
2. card group (`PUT /api/v1/card-groups/:id/scp81-endpoint`);
3. deployment (`SCP81_CONNECT=ip:port`, `SCP81_HTTP_HOST`).

They are independent of where `scp81-tlsd` listens (NAT, VPN, relays). Only IP
addresses are supported: a host name needs the DNS tags of Amendment B v1.2, which
are not implemented.

## Engine configuration

SCP81 is on when `SCP81_SOCKET_DIR` is set.

| Variable | Meaning |
|---|---|
| `SCP81_SOCKET_DIR` | directory for `key.sock` and `admin.sock` |
| `SCP81_SIDECAR_UID` | uid of `scp81-tlsd` (default: the engine's) |
| `SCP81_SOCKET_GID` | group shared with `scp81-tlsd` when it runs under its own uid |
| `SCP81_CONNECT`, `SCP81_HTTP_HOST` | deployment default endpoint ('84', '8A') |
| `SCP81_ADMIN_PATH` | first POST URI ('8C'), default `/scp81/admin` |
| `SCP81_BEARER`, `SCP81_BUFFER_SIZE`, `SCP81_APN` | OPEN CHANNEL parameters |
| `SCP81_RETRY` | `<counter>/<delay s>` retry policy ('86') |
| `SCP81_SESSION_TIMEOUT_SEC`, `SCP81_RESUME_WINDOW_SEC` | session deadline, resume window |
| `SCP81_MAX_SESSIONS` | cards at a time, per engine, with a session open or expected to connect now. The other cards of a campaign wait without a trigger; none fails for it. Default 256. With everything on one server with 4 vCPU 1,000 was three times as fast as 256, and 2,000 no faster ([measured](benchmarks/2027-01-01-sms-and-scp81.md)). `--max-conns` of `scp81-tlsd` (1,024) should be higher, so that late cards find room too |
| `SCP81_MAX_WAITING` | cards at a time, per engine, that were sent a trigger and have not connected. Default 20 times `SCP81_MAX_SESSIONS`. See [Cards that connect late or never](#cards-that-connect-late-or-never) |
| `SCP81_RFM_AID` | default RFM application AID for the templates |
| `SCP81_AGENT_ID` | `on` (default); `off` drops the SGP.02 Agent ID ('8B') |

## Campaigns and sessions

An SCP81 campaign is created like a template campaign
(`template.id` = `scp81_rfm_read_file`, `scp81_rfm_update_file`, ...;
`application_id` = the trigger application with its SCP80 keys). The session plan is
stored in `template_params.scp81`. Every target card needs SCP81 settings.

Per card: the executor builds the trigger, sends it (card status `awaiting_dlr`), and
on delivery waits for the connection (`awaiting_session`). When the card connects with
the identity of that card, the session runs (`in_session`); the admin server sends the
plan's scripts, collects the responses and finishes the card `completed` or `failed`.
A card that does not connect before the deadline fails; another attempt
(`max_attempts`) sends a new trigger.

### Cards that connect late or never

Most cards connect within seconds after their trigger. Some never do: the phone has no data
connection, or the card cannot open a channel. They fail after `ENGINE_RESPONSE_TIMEOUT_SEC`
(120 s), and until then they must not keep the others waiting. So a card that was sent a trigger
counts in one of three ways:

| State | Counts for | Until |
|---|---|---|
| expected | `SCP81_MAX_SESSIONS`, as its session starts any moment | 95 % of the last 200 cards that connected did so in less time, plus a quarter. 30 seconds as long as fewer than 20 have connected |
| late | `SCP81_MAX_WAITING` | the time limit for a receipt: `ENGINE_RESPONSE_TIMEOUT_SEC` after the trigger |
| phone off | nothing: its SMS waits in the SMSC | it connects, or the SMSC gives up |

A late card that connects gets its session at once, also above `SCP81_MAX_SESSIONS`. New triggers then wait until the
number is below it again. In the worst case all late cards connect together. `scp81-tlsd` then serves `--max-conns` of
them and the others wait for their turn. `SCP81_MAX_WAITING` keeps that wait bounded.

Each engine counts its own cards, and only the triggers it sent itself: for two minutes after a restart or after it
took cards over there can be up to twice as many late cards. `ota_scp81_cards{state}` shows them (`in_line`, `expected`, `late`, `phone_off`,
`session`), and `ota_scp81_connect_time_seconds` how long a card is expected.

Failures and recovery:

- A failed TLS handshake with the card's identity does not end the card's pending
  session: whoever sent the identity never proved the key, and an attacker who knows
  an identity must not be able to fail a card or burn its attempts. The failure is
  logged with the key reference; a card that really holds another key runs into the
  session deadline, and the retry sends a new trigger.
- A fatal TLS error on an authenticated connection (`END` from the terminator) ends the
  session at once (Amendment B 3.3.1, 3.3.4: a TLS failure ends administration),
  retryable with a new trigger.
- Requests must name exactly a URI the server handed out: the admin path or a
  Next-URI, no query and no escaped variants (else 400).
- A dropped connection (transport) leaves the session interrupted for
  `SCP81_RESUME_WINDOW_SEC`. The card resumes with `X-Admin-Resume: true` on the first
  request of a new connection (Amendment B 3.5), either repeating its last request
  (same URI, body, `Content-Type` and `X-Admin-Script-Status`), which gets the same
  response again, or posting the results of the last script to its Next-URI. Only the
  last exchange can be repeated: an older URI, a different body or a bad
  `X-Admin-Protocol` is refused (400) without touching the session, so no script runs
  twice through a resume. A valid resume takes the session over from the old
  connection, whose requests then get 409.
- A resume for a session the server no longer holds (ended, expired, lost) gets 204:
  Amendment B 3.5 lets the server restart a resumed session from its beginning, and
  with no state left there is nothing to run. A continuation URI without
  `X-Admin-Resume` and no session gets 400 (Amendment B 3.4.2).
- A fresh first POST (no resume) to the admin path on an interrupted session restarts
  the plan from its first script. This is a recovery extension for cards that do not
  resume, with the same effect as the retry trigger: scripts that ran already run
  again, so plans should be idempotent (reads, updates to fixed values). A PUT KEY
  that the card executed before the interruption is refused when sent again (P1 '00'
  adds a key set, which then exists); the key set
  stays pending and the old one active.

Scripts always go in the indefinite length coding, whatever the card: SGP.02 2.4.4.4
requires it and TS 102 226 recommends it for RAM/RFM over HTTPS (the identity format
says nothing about the card's profile). A custom plan's definite length script is
re-encoded.

Locking: a session's lock is held while its request is handled, including the key
store, HSM and database work, which is bounded to 15 seconds per request; the
manager's lock is never held while waiting for a session's, so a slow session does
not hold up other cards. Session rows are written in the order their states were
taken (a late snapshot never overwrites a later state).

`GET /api/v1/scp81/sessions` lists sessions (TLS cipher, version, max fragment length,
scripts and responses, error); the console shows them on the card page.

## Key store

All card keys live in `card_keys`, one row per (card, KVN, KID):

| Type | Usage | Algorithm | KID | Used by |
|---|---|---|---|---|
| `scp80_kic` | enc | des / aes | 1 | SCP80 secured packets (KIc of key set KVN) |
| `scp80_kid` | mac | des / aes | 2 | SCP80 (KID of key set KVN) |
| `scp80_kik` | dek | des / aes | 3 | key provisioning (KIK) |
| `scp81_psk` | psk | psk ('85') | per card (`psk_kid`) | TLS PSK |
| `scp81_dek` | dek | aes ('88') | PSK KID + 1 | PUT KEY of a new PSK |

Each row also holds the length, the KCV (3 bytes, with the method and whether it
was received or computed), the status (`active`, `pending` for a key set loaded
ahead of a PUT KEY rotation, `retired`) and the provenance: import batch, source
file and line.

The executor secures every command with the KIc and KID of the card's own key
set (`cards.kvn`), so cards of one profile can be on different key sets, and a
card can hold several (an old one retired, a new one pending).

### Encryption at rest

Values are wrapped (envelope encryption) by a `KeyWrapper`, the key store master
key:

- The software wrapper is AES-256-GCM under a 32-byte master key from
  `OTA_KEYSTORE_MASTER_KEY` (64 hex digits) or `OTA_KEYSTORE_MASTER_KEY_FILE`
  (a file holding them). Each value gets a fresh 96-bit nonce; the stored form
  is nonce || ciphertext || tag. Generate a key with `openssl rand -hex 32`.
  The engine does not start without one; `db-migrate` needs it only when there
  are plaintext card keys to move.
- The additional authenticated data binds a value to its row: a version
  label, the card ID, KVN, KID and key type. A wrapped value copied to
  another card, another KID or relabelled as another type fails
  authentication (tested).
- `wrap_key_id` names the master key that wrapped the row (`sw:` and a 32-bit
  fingerprint), so a new master key can be introduced later; rows wrapped
  under another key fail with an explicit error rather than garbage.
- An HSM keeps the master key inside: it implements `KeyWrapper`
  (`KeyID`, `Wrap`, `Unwrap`) and registers itself with
  `keystore.RegisterWrapper(name, factory)`; `OTA_KEYSTORE_WRAPPER` selects it.
  HSM backends that also keep the card keys inside (MAC and ciphering in the
  HSM) register a `KeyStore`/`CryptoProvider` with `keystore.Register` and an
  SCP81 provider with `keystore.RegisterPSK` (`OTA_KEYSTORE_BACKEND`).

Clear values exist only in memory while used (secured packet building, the PSK
handed to the TLS terminator, PUT KEY building) and are zeroised after use where
the code owns the buffer; the executor keeps a process-local cache of unwrapped
SCP80 keys, as before. No log line carries a key value.

### Migration of the plaintext card keys

Migration `006_keystore` creates `card_keys` and `key_import_batches`. The Go
step `006_keystore_encrypt` (run by `db-migrate` right after it, same
transaction rules as the SQL steps) moves `cards.enc_key`, `auth_key` and `kek`
into `card_keys` as KIc, KID and KIK, wrapped, over the key sets the card's
profile uses, then drops the three columns. It needs the master key when there
are keys to move. The old values remain in dead row versions until the table
is rewritten: run `VACUUM FULL cards;` after the migration. There is no
fallback to the old columns.

### Bulk import

`keystore.Store.ImportCards` loads the keys of thousands of cards in one
PostgreSQL transaction, all or nothing (multi-row inserts of 1000 rows;
1500 cards / 4500 keys take about 0.9 s on the lab box). The REST form is
`POST /api/v1/key-imports` (docs/api-v1.md). Go types:

```go
func (s *Store) ImportCards(ctx context.Context, b ImportBatch, o ImportOptions) (*ImportResult, error)

type ImportBatch struct {
	Source    string // file name or origin; stored with every key
	CreatedBy string // API key name; stored with the batch
	Cards     []CardKeys
}
type CardKeys struct {
	ICCID   string
	IMSI    string // optional; must match the card's
	Line    int    // source line for errors and provenance
	Keysets []Keyset
}
type Keyset struct {
	KVN    int
	Status string // active (default), pending, retired
	Keys   []Key
}
type Key struct {
	KID       int
	Type      string // scp80_kic, scp80_kid, scp80_kik, scp81_psk, scp81_dek
	Usage     string // optional; must match the type
	Algorithm string // des or aes for SCP80 keys
	Value     []byte            // clear, or
	Wrapped   *TransportWrapped // under a transport key
	KCV       []byte            // optional, 3 bytes, as received
	KCVMethod string            // optional: aes_zero, aes_01, des_zero, sha1
	Line      int               // optional; defaults to the card's line
}
type TransportWrapped struct {
	TransportKeyRef string
	Alg             string // aes-ecb, aes-cbc, 3des-ecb, 3des-cbc (zero IV, no padding)
	Ciphertext      []byte
}
type ImportOptions struct {
	Mode      ImportMode // ModeInsertOnly ("insert-only", default) or ModeUpsert ("upsert")
	VerifyKCV bool       // every key must carry a KCV (a given KCV is always checked)
	DryRun    bool       // validate everything, write nothing
}
type ImportResult struct {
	BatchID    string
	DryRun     bool
	Cards, Keys, Inserted, Updated int
	Results    []CardResult  // {ICCID, Line, CardID, Status: inserted|updated|rejected, Inserted, Updated}
	ErrorCount int
	Errors     []ImportError // {Line, ICCID, KVN, KID, Message}; at most 1000
}
```

On any error the result comes back with `ErrImportRejected` and nothing is
written. Each key is unwrapped from its transport key if needed, its KCV
checked against the clear value, then wrapped under the master key. Error
messages never contain key material. Transport keys come from
`OTA_KEYSTORE_TRANSPORT_KEYS_FILE` (lines `name = hex`); an HSM backend would
implement `TransportUnwrapper` instead.

## PSK identities

A card's TLS PSK identity is whatever its profile was personalised with. The
server never derives a card from the identity's content (it is not the ICCID,
not necessarily the SGP.02 format): it looks the identity up.

- `scp81_cards.identity_format` is `sgp02` (the SGP.02 2.4.4.1 hex form, built
  from EID, ISD AID, KID and KVN, one identity per active or pending PSK key
  set) or `opaque` (bytes stored per card, any content).
- Opaque identities are 1 to 255 bytes (OpenSSL's server-side limit is 256);
  operator identities of 74 bytes and longer are covered by tests with
  synthetic values. They match exactly, byte for byte. An opaque identity cannot
  have the SGP.02 format (it would be matched as SGP.02, case-insensitively): such a
  card uses `identity_format` `sgp02`.
- `scp81_identities` maps `lookup_key` (primary key, so an exact-match index)
  to (card, KVN, KID). The lookup key is `opaque:` + the exact bytes, or for a
  valid SGP.02 identity `sgp02:` + the decoded TLVs, so SGP.02 hex matches in
  either case. An identity belongs to one card; a collision is rejected.

## PSK providers: stored or derived

`scp81_cards.psk_source` says where a card's PSK comes from:

- `stored` (default): the `scp81_psk` row of the identity's key set, active or
  pending, unwrapped from the key store.
- `derived`: computed on each handshake from a master key, by the script of the card's
  method (`psk_method`). `psk_master_keys` lists the master keys the card may use; the label
  in its identity selects one of them, and the lookup is refused for any other label. The
  identity must be registered for the card as with a stored PSK: an unknown one is refused
  before any script runs. Methods, master keys and limits:
  [key-derivation.md](key-derivation.md).

A derivation that fails (script error, unknown or forbidden label, HSM not reachable) fails
the handshake: the key service answers NO and logs the reason. There is no fallback to a
stored PSK. `POST /api/v1/cards/:id/scp81/check-psk` tells whether a card's PSK resolves
and gives its check value.

Derived PSKs cannot be rotated with PUT KEY from stored values (the server would go
on deriving the old PSK): a put_key script for such a card fails before anything is
sent. Such cards keep their DEK (`scp81_dek`) in the key store for other key loads.

## PSK rotation (PUT KEY)

A `scp81_rotate_psk` plan loads the card's pending key set `rotate_kvn` with PUT KEY,
ciphered under the session key set's DEK (GlobalPlatform Amendment B 3.8). Checks:

- before sending: the pending set holds the PSK at the card's `psk_kid` and its DEK at
  `psk_kid + 1` (consecutive key identifiers); the card's PSK is stored, not derived;
- the card's answer: status 9000 and the new KVN followed by the key check value of
  every key sent (GP Card Specification 11.8.3); anything else (a warning status, a
  KVN without KCVs) leaves the old set active;
- activation: the pending set's revision (a hash of its wrapped rows, taken in the same
  snapshot as the keys PUT KEY carried) must be unchanged; if an import replaced the
  set meanwhile, nothing is activated, the session fails and says so. Then, in one
  transaction, exactly the rows sent become active (a pending row inserted meanwhile
  stays pending), the old set is retired, the card's KVN moves and its identities are
  rebuilt.

## Interop tests

`go test -tags scp81interop -run TestInterop ./internal/scp81` runs the real
`scp81-tlsd` (CI: the ASan/UBSan build) in front of the admin server and drives it
with independent TLS stacks. Every tool is required; a missing one fails the test.

| Variable | |
|---|---|
| `SCP81_TLSD` | the terminator binary |
| `MBEDTLS_SSL_CLIENT2` | Mbed TLS 3.6 `programs/ssl/ssl_client2` |
| `SCP81_PYTHON` | Python 3.13 or later (ssl PSK callbacks) |
| `SCP81_INTEROP_ADDR`, `SCP81_INTEROP_NULL_ADDR`, `SCP81_INTEROP_FEW_ADDR` | listen addresses (default `127.0.0.1:18443`, `:18444`, `:18445`) |
| `OPENSSL`, `GNUTLS_CLI` | default `openssl`, `gnutls-cli` |

Cases:

- full admin sessions (RAM script, then RFM script, then 204) through
  `openssl s_client` (both suites, max fragment length 512) and `gnutls-cli` (both
  suites); the session record shows the cipher, TLS 1.2 and MFL 512;
- `ssl_client2` handshakes (both suites, MFL 512 negotiated both ways, no tickets);
- an unknown identity (text, 128 bytes, an SGP.02 identity with another KVN) gets
  alert 115 (`unknown_psk_identity`); a wrong PSK fails the handshake and leaves the
  card's pending session waiting; TLS 1.1 gets alert 70
  (`protocol_version`); PSK-NULL-SHA256 gets alert 40 unless `--allow-null`; no
  session ID and no ticket in the ServerHello, and `gnutls-cli -r` gets a full
  handshake; client renegotiation is refused;
- 50 connections to a terminator that takes two: the others wait, none is refused;
- a record with a corrupted GCM tag after the first exchange
  (`cmd/scp81-tlsd/interop/corrupt_record.py`) gets alert 20 (`bad_record_mac`) and
  ends the session as a TLS failure, without a resume window;
- the G4/G6/G8 vector scenarios a RAS takes part in (`testdata/scp81`), played by
  `cmd/scp81-tlsd/interop/replay_adaptive.py`. It is the vectors' `replay_client.py`
  with two changes: requests follow the Next-URIs the RAS sends (the vectors' RAS
  uses `?cmd=N`, ours per-session unguessable paths; Amendment B leaves the URI to
  the RAS; a vector URI this RAS never sent, such as A.4's resume, becomes a
  continuation URI of ours it did not hand out), and a RAS response the vector cuts short (`partial_bytes`, a simulated
  link drop) is read whole before the client drops the link.

Scenarios that test how a card handles unusual RAS responses (G4 `rx_*`, G8 4xx/5xx,
malformed scripts, `intermediate_204_next_uri`, `final_200_without_next_uri`) are card
tests: this RAS does not send those responses.
