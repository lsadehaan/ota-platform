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
  Handshake and idle timeouts and a connection cap (`--handshake-timeout`,
  `--idle-timeout`, `--max-conns`).
- The PSK callback asks the engine over `key.sock` (`PSK <hex identity>` →
  `OK <ticket> <hex psk>` or `NO`); an unknown identity aborts the handshake. The PSK
  is cleansed after use and never logged; the identity is logged sanitised. A handshake
  that fails after the identity was known is reported (`FAIL <ticket> <reason>`).
- Plaintext goes to `admin.sock` behind a header line
  `SCP81/1 <ticket> <cipher> <version> <peer> <mfl>\r\n`. The ticket is one-time
  (2 minutes, at most 4096 outstanding) and ties the connection to the identity that
  was resolved; the admin server never trusts an identity from the plaintext side.
- Both sockets live in `SCP81_SOCKET_DIR` (0700), mode 0600; the engine checks the
  peer uid with `SO_PEERCRED` (`SCP81_SIDECAR_UID`).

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
for the sanitizer build the interop tests use.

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
| `SCP81_CONNECT`, `SCP81_HTTP_HOST` | deployment default endpoint ('84', '8A') |
| `SCP81_ADMIN_PATH` | first POST URI ('8C'), default `/scp81/admin` |
| `SCP81_BEARER`, `SCP81_BUFFER_SIZE`, `SCP81_APN` | OPEN CHANNEL parameters |
| `SCP81_RETRY` | `<counter>/<delay s>` retry policy ('86') |
| `SCP81_SESSION_TIMEOUT_SEC`, `SCP81_RESUME_WINDOW_SEC` | session deadline, resume window |
| `SCP81_MAX_SESSIONS` | sessions at a time |
| `SCP81_RFM_AID` | default RFM application AID for the templates |
| `SCP81_AGENT_ID` | `off` drops the SGP.02 Agent ID ('8B') |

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
(`max_attempts`) sends a new trigger. An interrupted session can resume within
`SCP81_RESUME_WINDOW_SEC` (Amendment B 3.5, `X-Admin-Resume`).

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

The executor picks a command's KIc from key set `kic_keyset_id` and its KID from
key set `kid_keyset_id` of the application, so a card can hold several SCP80 key
sets.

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
  synthetic values. They match exactly, byte for byte.
- `scp81_identities` maps `lookup_key` (primary key, so an exact-match index)
  to (card, KVN, KID). The lookup key is `opaque:` + the exact bytes, or for a
  valid SGP.02 identity `sgp02:` + the decoded TLVs, so SGP.02 hex matches in
  either case. An identity belongs to one card; a collision is rejected.

## PSK providers: stored or derived

`scp81_cards.psk_source` says where a card's PSK comes from:

- `stored` (default): the `scp81_psk` row of the identity's key set, active or
  pending, unwrapped from the key store.
- `derived`: computed on each handshake by a `keystore.PSKDeriver` named in
  `psk_deriver`, given `psk_master_key_ref`, the exact identity bytes the card
  sent, the card (ID, ICCID, IMSI, EID) and the key reference:

```go
type PSKDeriver interface {
	DerivePSK(ctx context.Context, req DeriveRequest) ([]byte, error) // 16-64 bytes
}
type DeriveRequest struct {
	MasterKeyRef string
	Identity     []byte
	Card         DeriveCard // {ID, ICCID, IMSI, EID}
	Ref          KeyRef     // {CardID, KVN, KID}
}
func RegisterDeriver(name string, f DeriverFactory)
```

Only the interface and the registry are in this repository. A derivation method
(for example an operator's PSKs derived from a master key and a label) is a
backend registered under its name, typically next to the HSM that holds the
master key; none is implemented or assumed here. A card set to `derived` with
an unknown deriver fails the handshake (the key service answers NO and logs the
reason).

Derived PSKs cannot be rotated with PUT KEY from stored values; such cards keep
their DEK (`scp81_dek`) in the key store for other key loads.

## Interop tests

`go test -tags scp81interop -run TestInterop ./internal/scp81` runs the real
`scp81-tlsd` (CI: the ASan/UBSan build) in front of the admin server and drives it
with independent TLS stacks. Every tool is required; a missing one fails the test.

| Variable | |
|---|---|
| `SCP81_TLSD` | the terminator binary |
| `MBEDTLS_SSL_CLIENT2` | Mbed TLS 3.6 `programs/ssl/ssl_client2` |
| `SCP81_PYTHON` | Python 3.13 or later (ssl PSK callbacks) |
| `SCP81_INTEROP_ADDR`, `SCP81_INTEROP_NULL_ADDR` | listen addresses (default `127.0.0.1:18443`, `:18444`) |
| `OPENSSL`, `GNUTLS_CLI` | default `openssl`, `gnutls-cli` |

Cases:

- full admin sessions (RAM script, then RFM script, then 204) through
  `openssl s_client` (both suites, max fragment length 512) and `gnutls-cli` (both
  suites); the session record shows the cipher, TLS 1.2 and MFL 512;
- `ssl_client2` handshakes (both suites, MFL 512 negotiated both ways, no tickets);
- an unknown identity (text, 128 bytes, an SGP.02 identity with another KVN) gets
  alert 115 (`unknown_psk_identity`); a wrong PSK fails the handshake and the
  pending session of the card (retryable); TLS 1.1 gets alert 70
  (`protocol_version`); PSK-NULL-SHA256 gets alert 40 unless `--allow-null`; no
  session ID and no ticket in the ServerHello, and `gnutls-cli -r` gets a full
  handshake; client renegotiation is refused;
- the G4/G6/G8 vector scenarios a RAS takes part in (`testdata/scp81`), played by
  `cmd/scp81-tlsd/interop/replay_adaptive.py`. It is the vectors' `replay_client.py`
  with two changes: requests follow the Next-URIs the RAS sends (the vectors' RAS
  uses `?cmd=N`, ours per-session unguessable paths; Amendment B leaves the URI to
  the RAS), and a RAS response the vector cuts short (`partial_bytes`, a simulated
  link drop) is read whole before the client drops the link.

Scenarios that test how a card handles unusual RAS responses (G4 `rx_*`, G8 4xx/5xx,
malformed scripts, `intermediate_204_next_uri`, `final_200_without_next_uri`) are card
tests: this RAS does not send those responses.
