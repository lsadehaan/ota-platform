// Example: TLV identity, AES-CMAC key derivation (SP 800-108, counter mode).
//
// Identity:  80 <label of the master key, ASCII>
//            81 <card number, BCD, the ICCID>
// Master key: AES, 16, 24 or 32 bytes.
// PSK:        16 bytes, label "PSK", context = card number (BCD) || KVN || KID.
//
// The layout is made up for this example.
function derive(input) {
  const label = bytes.toText(tlv.find(input.identity, "80"));
  const number = tlv.find(input.identity, "81");

  // The identity must name the card it is registered for.
  if (bytes.toBcd(number) !== digits(input.iccid)) {
    fail("the card number in the identity is not the card's ICCID");
  }
  const context = bytes.concat(number, bytes.of(input.kvn, input.kid));
  return crypto.kdfCounter("aes-cmac", keys.master(label), bytes.fromText("PSK"), context, 16);
}

// An ICCID of 19 digits may be stored with an F at its end.
function digits(iccid) {
  return iccid.endsWith("F") ? iccid.slice(0, -1) : iccid;
}
