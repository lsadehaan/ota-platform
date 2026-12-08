# SCP81: remote administration over HTTPS (GlobalPlatform Amendment B)

The engine runs the server side of SCP81: it sends the card a trigger (an SCP80
secured SMS to the ISD, TAR B20100), the card opens a BIP channel and a TLS-PSK
connection to the remote administration server (RAS), and the engine drives an
HTTP admin session over it (Amendment B 3.4/3.5, SGP.02 2.4.4): RAM/RFM scripts
in expanded format, PUT KEY for PSK rotation.

This document covers the key store the session depends on. The rest of the
SCP81 design (TLS terminator, admin server, session orchestration, API and
console) is described in the sections added with that work.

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
