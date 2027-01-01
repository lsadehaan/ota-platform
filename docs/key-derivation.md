# Card keys computed from master keys

Some operators do not store a TLS PSK for each card. The card's PSK identity carries a label that names a master key, and the
server computes the card's PSK from that master key and the card's data. How exactly differs, so the engine does not know any
method by itself: an admin adds it as a small script.

| Part | What it is |
|---|---|
| Method | a name, and versions of a JavaScript function with test vectors. One version is active |
| Master key | a label, and the key: encrypted in the key store, or in an HSM |
| Card | `psk_source` `derived`, the method, and the master keys the card may use |

On a handshake the engine looks up the identity the card sent (an unknown one is refused), runs the active version of the
card's method, and hands the PSK to the TLS terminator.

## Add a method

All calls need the admin role ([API](api-v1.md#key-derivation-admin)). `examples/` is `internal/derive/examples/`.

1. Write the script and its test vectors. Try them: `POST /derivation-methods/dry-run` with `{source, vectors}`.
2. `POST /derivation-methods` with `{name, description, source, vectors}` stores version 1. It is not in use yet.
3. `POST /derivation-methods/:id/versions/1/activate` runs the test vectors. The version becomes active only if all pass.
4. `POST /master-keys` with `{label, algorithm, wrapped or value, kcv}` stores a master key. The check value is required.
5. `PUT /cards/:id/scp81` with `"psk_source": "derived", "psk_method": "<name>", "psk_master_keys": ["<label>"]` and the card's
   identity.
6. `POST /cards/:id/scp81/check-psk` computes the PSK and answers with its check value (first 3 bytes of its SHA-1).

A change is a new version: `POST /derivation-methods/:id/versions`, then activate it. Versions are never changed or removed;
each has the SHA-256 of its source. To go back, activate the older one. Every step is in the audit trail, without key values.

With several engines nothing else is needed. The active version is read from the database with each handshake, a master key
when a script asks for it. Each engine runs the test vectors itself before it uses a version for the first time, and refuses
the version if one fails.

## The script

```js
function derive(input) {
  const label = bytes.toText(tlv.find(input.identity, "80"));
  const number = tlv.find(input.identity, "81");
  if (bytes.toBcd(number) !== input.iccid) {
    fail("the card number in the identity is not the card's ICCID");
  }
  const context = bytes.concat(number, bytes.of(input.kvn, input.kid));
  return crypto.kdfCounter("aes-cmac", keys.master(label), bytes.fromText("PSK"), context, 16);
}
```

`input` has `purpose` (`"scp81_psk"`), `identity` (bytes), `iccid`, `imsi`, `eid` (strings, empty if the card has none), `kvn`
and `kid`. The result must be a key handle of 16 to 64 bytes.

**If the PSK depends on a card field, changing that field changes the PSK.** A card whose IMSI is changed over the air keeps its
old PSK, while a script that uses `input.imsi` then computes another one. Take such data from the identity.

There are two kinds of value:

- **Bytes** (`Uint8Array`): what the script may know, such as the identity.
- **Key handles**: master keys, and everything computed with them. A handle shows its length and nothing else. It can be used
  in further operations, whose results are handles too, and be returned.

| Call | Result |
|---|---|
| `keys.master(label)` | handle of a master key the card may use |
| `crypto.aesEcb(key, data)`, `crypto.aesCbc(key, iv, data)` | encryption, whole blocks, no padding |
| `crypto.des3Ecb(key, data)`, `crypto.des3Cbc(key, iv, data)` | the same with triple DES, 2 or 3 keys |
| `crypto.aesCmac(key, data)` | AES-CMAC, 16 bytes |
| `crypto.hmac(hash, key, data)` | HMAC with `"sha256"` or `"sha384"` |
| `crypto.kdfCounter(prf, key, label, context, length, counterBits = 32)` | SP 800-108 counter mode: `PRF(key, counter ‖ label ‖ 00 ‖ context ‖ length in bits as 32 bits)`, `prf` is `"aes-cmac"`, `"hmac-sha256"` or `"hmac-sha384"` |
| `crypto.hkdf(hash, key, salt, info, length)` | HKDF, extract and expand |
| `crypto.hkdfExpand(hash, key, info, length)` | the expand step alone |
| `crypto.hash(hash, data)` | SHA-256 or SHA-384; bytes for bytes, a handle for a handle |
| `crypto.equal(a, b)` | comparison in constant time |
| `bytes.concat(...)`, `bytes.slice(x, start, end)` | for bytes and handles |
| `bytes.xor(a, b)`, `bytes.of(1, 2, ...)` | bytes only |
| `bytes.fromHex(s)`, `bytes.toHex(b)`, `bytes.fromText(s)`, `bytes.toText(b)` | text is printable ASCII |
| `bytes.fromBcd(digits, swap)`, `bytes.toBcd(b, swap)` | an F fills an odd number of digits; `swap` as in EF.ICCID |
| `tlv.parse(b)`, `tlv.find(b, "80")`, `tlv.encode("80", b)` | BER-TLV. `find` wants the tag exactly once |
| `fail(text)` | ends the run; the text goes to the log |

An error in any of these ends the run. `try`/`catch` does not get around it.

A master key has one algorithm: `aes` (AES and CMAC), `des` (triple DES) or `hmac` (HMAC and HKDF). It does nothing else.

### Test vectors

```json
[{"name": "card 1", "identity": "8004...", "iccid": "8999...", "kvn": 64, "kid": 1,
  "keys": {"LABEL": {"algorithm": "aes", "value": "00112233445566778899aabbccddeeff"}},
  "psk": "..."},
 {"name": "wrong card", "identity": "8004...", "iccid": "8999...", "kvn": 64, "kid": 1,
  "keys": {"LABEL": {"algorithm": "aes", "value": "00112233445566778899aabbccddeeff"}},
  "error": "is not the card's ICCID"}]
```

Each has either the expected `psk` or a part of the expected `error`; at least one has a `psk`. **The keys in them are stored in
clear, so they must be made up.** The engine refuses a test key that has the check value of a stored master key, and a master
key that has the check value of a test key.

### Examples

Three layouts of our own, with vectors computed by Python `cryptography`:

| Script | Identity | Derivation |
|---|---|---|
| `label-tlv-cmac.js` | TLV: label, card number | SP 800-108 with AES-CMAC |
| `text-des3.js` | text `label/IMSI` | triple DES of the IMSI and its complement |
| `eid-hkdf.js` | label, EID and a check value | HKDF-SHA-256, 32-byte PSK |

## Master keys

`provider` `software` keeps the key in the table `master_keys`, encrypted under the key store's master key like the card keys
and bound to its label and algorithm. Send it encrypted under a transport key (`wrapped`, as in key imports). A clear `value` is
for lab keys.

| Algorithm | Length | Check value (`kcv`, 3 bytes) |
|---|---|---|
| `aes` | 16, 24, 32 | `aes_01` or `aes_zero`: AES of 16 bytes 01 or 00 |
| `des` | 16, 24 | `des_zero`: triple DES of 8 zero bytes |
| `hmac` | 16 to 64 | `hmac_sha256`: HMAC-SHA-256 of 16 zero bytes |

A label is never overwritten. A new key gets a new label, as the cards carry it in their identity.

### In an HSM

An engine built with the tag `pkcs11` uses master keys in an HSM through the vendor's PKCS#11 library. The normal build has no
cgo and no HSM support; it refuses to start with `OTA_MASTER_KEY_HSM` set.

    docker build -f cmd/ota-engine/Dockerfile --build-arg GO_TAGS=pkcs11 --build-arg CGO_ENABLED=1 .

| Variable | Value |
|---|---|
| `OTA_MASTER_KEY_HSM` | `pkcs11` |
| `OTA_PKCS11_MODULE` | path of the vendor's library |
| `OTA_PKCS11_TOKEN` | label of the token |
| `OTA_PKCS11_PIN_FILE` | file with the user PIN. A refused PIN is not tried again until a restart, as tokens lock |
| `OTA_PKCS11_SESSIONS` | sessions used at the same time, default 16 |

Create the key in the HSM with its own tools: a secret key with a label no other key has, sensitive and not extractable. An `aes`
or `des` key must be allowed to encrypt, which its check value needs; `aes` for CMAC and `hmac` must be allowed to sign.
An `hmac` key is a generic secret or a SHA-256 HMAC key. Then `POST /master-keys` with `{label, algorithm, provider: "pkcs11",
hsm_label, kcv}`. The engine refuses a key that can be read out, and compares the check value in each new session and every minute, so each engine notices an HSM that holds another key.

| Operation with the master key | In the HSM |
|---|---|
| `aesEcb`, `aesCbc`, `des3Ecb`, `des3Cbc` | yes |
| `aesCmac`, `kdfCounter` with `aes-cmac` | yes, if the HSM has `CKM_AES_CMAC` |
| `hmac`, `kdfCounter` with HMAC, `hkdfExpand` | yes; some HSMs (SoftHSM2 too) want a key at least as long as the hash |
| `hkdf` | no: its first step uses the master key as data. The run fails |

**The master key stays in the HSM, the card's PSK does not.** The result of each operation comes back to the engine, further steps
with it run there in software, and the TLS terminator gets the PSK in clear.

Tested with SoftHSM2 only. Other HSMs may lack a mechanism or need other session settings.

## What a script cannot do, and what remains

**Key values.** No call gives the bytes of a handle, so a script cannot log, return or compare them in part:

- A master key is only ever used as a key. It cannot be data, be hashed, cut, joined or returned.
- Bytes the script knows cannot be used as a key. Otherwise it could encrypt key material under a key somebody has.
- A slice, and a value that is compared, needs at least 8 secret bytes; a key, hashed key material and the result at least 16. With
  shorter pieces a script could try all values. `crypto.equal` works on handles at most 8 times per run.
- The result must come from a key operation. Bytes the script knows are not accepted as a PSK.

What remains possible for someone who may add methods:

- **A weak method.** The engine cannot tell whether the derivation is good. A script can compute the same PSK for every card, or
  repeat an 8-byte block. Have a method reviewed.
- **Any function of the master key that the calls allow.** The PSK goes to the TLS terminator, and the engine shows its 3-byte
  check value. Whoever reads the memory of the engine or the terminator has the PSK, as with stored ones.
- **Messages.** The text of `fail` can hold what the script knows (identity, ICCID, IMSI, EID) and the outcome of `crypto.equal`.
- **Software master keys are in the engine's memory while they are used.** The engine wipes
  its copies and the intermediate results after the run, but not what Go's crypto packages keep internally until the memory is
  used again.

### The sandbox

Scripts run in [goja](https://github.com/dop251/goja), a JavaScript interpreter in Go, inside the engine. Each run has a runtime of
its own, which is thrown away after it. There is no file, network, process, clock or random number access, and no `eval`.
Regular expressions, classes, `new`, async functions, generators, big integers and JSON are not available.
`+=` works on a variable, not on a field, `catch` takes a variable, errors are plain objects with `name` and `message`, and array methods take an empty place in an array as `undefined`.

| Limit | Value |
|---|---|
| Script | 64 KiB |
| Computing time, without key operations | 100 ms |
| Whole run, with key operations | 3 s, and the 5 s of the key service |
| Function calls in each other | 100 |
| Calls of `crypto`, `bytes`, `tlv` and `keys` | 256 |
| One value, all values | 4 KiB, 64 KiB |
| A text | 65,536 characters |

Two limits are not hard, because goja does not have them:

- **Memory is not limited**, only the time in which a script can fill it. Scripts written to fill memory reached about 80 MiB in
  our tests before the time limit ended them, and four scripts compute at a time.
- **A built-in function of goja cannot be interrupted.** We replaced those that walk an array, which can have a length of
  4 billion, and limit the length of a text. We know of no other that runs long. Should one be found, the handshake fails after 350 ms while the function goes on
  in the background. The engine then does not run that version again until it is restarted. At most four scripts compute at a
  time and the others wait, so at most four can get stuck; then the engine runs no script until one of them ends.

So a script is not hostile code that is safe to run from anyone. It is code an admin has read.

## Speed

A script adds about 0.6 ms to a TLS handshake, and one engine computes about 2,500 PSKs a second on a 6-core machine:
[the measurements](benchmarks/2027-01-01-key-derivation.md).
