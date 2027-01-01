// Example: binary identity, HKDF-SHA-256 and a check value.
//
// Identity:  <length of the label, 1 byte> <label, ASCII>
//            <EID, BCD, 16 bytes> <check value, 8 bytes>
// Master key: HMAC, 16 to 64 bytes.
// Keys:       HKDF(salt = "example", info = EID || KVN, 64 bytes):
//             the first 32 are the PSK, the last 32 the check key.
// Check:      HMAC-SHA-256(check key, label || EID), first 8 bytes.
//
// HKDF takes the master key as the message of an HMAC. An HSM does not do
// that with a key it does not give out, so this example needs a software
// master key; crypto.kdfCounter with hmac-sha256 works in an HSM.
//
// The layout is made up for this example.
function derive(input) {
  const id = input.identity;
  const n = id[0];
  if (id.length !== 1 + n + 16 + 8) {
    fail("the identity has the wrong length");
  }
  const label = bytes.slice(id, 1, 1 + n);
  const eid = bytes.slice(id, 1 + n, 1 + n + 16);
  const check = bytes.slice(id, 1 + n + 16);
  if (bytes.toBcd(eid) !== input.eid) {
    fail("the EID in the identity is not the card's EID");
  }
  const info = bytes.concat(eid, bytes.of(input.kvn));
  const out = crypto.hkdf("sha256", keys.master(bytes.toText(label)), bytes.fromText("example"), info, 64);
  const mac = crypto.hmac("sha256", bytes.slice(out, 32), bytes.concat(label, eid));
  if (!crypto.equal(bytes.slice(mac, 0, 8), check)) {
    fail("the check value of the identity is wrong");
  }
  return bytes.slice(out, 0, 32);
}
