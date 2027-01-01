// Example: text identity, diversification with triple DES.
//
// Identity:  "<label of the master key>/<IMSI>", ASCII
// Master key: triple DES, 16 or 24 bytes.
// PSK:        3DES-ECB(block) || 3DES-ECB(block xor FF..FF), 16 bytes;
//             block = IMSI in BCD, padded with FF to 8 bytes.
//
// The layout is made up for this example.
function derive(input) {
  const parts = split(bytes.toText(input.identity));
  if (parts.subscriber !== input.imsi) {
    fail("the IMSI in the identity is not the card's IMSI");
  }
  let block = bytes.fromBcd(input.imsi);
  if (block.length > 8) {
    fail("the IMSI is too long");
  }
  while (block.length < 8) {
    block = bytes.concat(block, bytes.of(0xff));
  }
  const key = keys.master(parts.label);
  const inverted = bytes.xor(block, bytes.fromHex("ffffffffffffffff"));
  return bytes.concat(crypto.des3Ecb(key, block), crypto.des3Ecb(key, inverted));
}

function split(text) {
  const at = text.indexOf("/");
  if (at < 1 || text.indexOf("/", at + 1) >= 0) {
    fail("the identity is not <label>/<IMSI>");
  }
  return { label: text.slice(0, at), subscriber: text.slice(at + 1) };
}
