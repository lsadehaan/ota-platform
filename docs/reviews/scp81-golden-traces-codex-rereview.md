## Resolution

1. **Resolved** — The lab identity is explicitly a profile adaptation. `lab.sgp11_psk_id_resolved` correctly contains `4F10` plus the 16-byte ISD-R AID, matching SGP.02 Table 4.
2. **Resolved** — Both conflicting SGP.02 example forms are now optional tolerance cases; the other six receive-only cases carry `"required"`.
3. **Resolved** — Body offsets are 211 and 331; cuts at 222 and 340 fall inside the respective chunk payloads. Separate cuts at 105 and 165 fall inside the headers, consistent with Amendment B §3.5’s distinction.
4. **Resolved** — `220F` exceeds all nine remaining bytes, supporting `900102` under TS 102 226 §5.2.2. The old `2209` case is separately marked open, with `02`, `03`, or closure alternatives.
5. **Resolved at manifest/documentation level** — Both GnuTLS priorities contain `%NO_TICKETS`; all 34 captures report `no_session_ticket_ext: true`. Provenance correctly distinguishes a full handshake from evidence about resumption support. Capture bytes remain unverified.
6. **Partly** — All 34 captures now have syntactically valid SHA-256 hashes, but none of the pcaps is supplied here. Their contents and hash correspondence still cannot be independently checked.
7. **Resolved** — The documented exceptions and G5 defaults address the earlier schema issues. G3 suite/version strings, numeric lengths/MFL codes, structured alerts, and unspaced `alert_record_plaintext` are consistent with the revised conventions.
8. **Resolved** — All three `either` steps carry `on_close: "end"`; provenance explicitly skips subsequent steps after closure.
9. **Partly** — The scenario and provenance now acknowledge both readings of Amendment B §3.5. They still specify only complete local transmission, without stating whether the RAS received and accepted the POST.
10. **Partly** — The unavailable external citation is removed and illustrative values are listed, but the newly documented port is wrong. The blanket §1 claim excluding addresses outside labelled lab blocks also remains inconsistent with this illustrative vector.
- **(b) Resolved** — The default count encoder produces minimal positive two’s-complement values, including `0080` for 128, consistent with TS 102 226 §5.2.2’s INTEGER reference.
- **(d) Resolved** — All four G7 vectors explicitly require KVN `41` to be absent, making the creation-specific DEK selection in TS 102 226 §8.2.1.5.0 applicable.

## New issues

1. **doc — Incorrect illustrative port.**  
   `g1_trigger.json:800`, `gen_vectors.py:237`, and `PROVENANCE.md:190` say **2560**. The trigger contains `BC030201BB`: TCP client, port `01BB` = **443**, also correctly reported by `decoded`. Change the descriptions to 443.

2. **doc — The length-negative identity test does not test prefix matching.**  
   `g8_negative.json:922` claims “no prefix matching,” but the 74-byte client identity is not a prefix of the 128-byte server identity: they begin `4E285E39…` and `5D364038…`, respectively. Rejection demonstrates an unknown identity of a different length. To test prefix matching, send the first 74 bytes of the stored 128-byte identity.

## Verified

- Reproduced all four synthetic opaque identities from the documented SHA-256 rule; lengths, printable/binary transformations, manifest identity fields, and G8 capture references are internally consistent. These are explicitly supplemental operator-style cases, rather than literal SGP.02 Table 4 identities.
- Checked the revised malformed bodies, response alternatives, all three closure branches, and all four G6 cut points.
- Exercised count boundaries `0`, `1`, `127`, `128`, `255`, `256`, `32767`, and `32768`; signed values and minimal encodings passed.
- In-memory regeneration reports G4/G5/G6/G8 **identical** to the supplied JSON.
- PROVENANCE §7 appropriately limits the esp32-euicc claim to adapted SCP80/RFM tests. Its quoted response layouts and PoR checksum coverage agree with the supplied specifications. The checker, probe, checkout, and run output are absent here, so the claimed execution results remain unverified, as do the TLS captures.