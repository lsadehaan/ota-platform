## Findings

The core encodings checked out. I found interoperability risks and documentation defects, but no confirmed error in the supplied SCP80 crypto inputs, PUT KEY layouts, or G5 TC1–TC18 response bytes. AES/CBC and CMAC outputs were not verified.

1. **risk — `g1_trigger.json`, lab PSK identity; reused in G3.**  
   **Spec:** SGP.02 §2.4.4.1, Table 4 fixes “Length of security domain AID 1 ‘10’” and “Security domain AID value 16”.  
   **What you have:** `4F08A000000151000000`, described as the SGP.02 format adjusted for an eight-byte AID.  
   **Recommended:** Keep this identity for the generic GP lab profile, explicitly identify it as a profile adaptation, and add a literal Table 4 identity using the 16-byte ISD-R AID.  
   **Why:** `4F08` correctly describes the actual AID, but Table 4 does not specify a variable-length AID. SGP.02 permits a dedicated PSK-ID format, so the lab identity is defensible; claiming unqualified Table 4 conformance is stronger than the text supports. Provenance records the change but not this qualification.

2. **risk — `g4_http.json`, `rx_status_line_without_reason` and `rx_content_type_space_before_colon`.**  
   **Spec:** SGP.02 §2.4.4.3 says the response “SHALL strictly follow the GlobalPlatform Card Specification Amendment B [8].” Amendment B §3.4.2 prints `HTTP/1.1 200 OK CRLF` and `Content-Type: ...`, whereas the SGP.02 examples print `HTTP/1.1 200 CRLF` and `Content-Type : ...`.  
   **What you have:** Both malformed example forms are mandatory receive-side acceptance cases: “the card must accept”.  
   **Recommended:** Classify them as optional compatibility cases or unresolved specification conflicts.  
   **Why:** The examples justify testing tolerance, but do not resolve the conflict in favour of mandatory acceptance. Another implementation can reasonably follow Amendment B’s required format. Provenance acknowledges the syntax differences but overstates the resulting receiver obligation.

3. **doc — `g6_resume.json`, `drop_mid_script` and `drop_mid_response`.**  
   **Spec:** Amendment B §3.5 distinguishes having “received a complete script” from a breakdown “at any other point in time”.  
   **What you have:** `drop_mid_script` sends 117 bytes, but its HTTP body starts at byte offset 211. `drop_mid_response` sends 174 bytes, but its body starts at offset 331. Both drops occur during headers.  
   **Recommended:** Choose cut points inside the actual bodies, retaining separate header-breakdown cases if useful.  
   **Why:** The expected retry behaviour remains plausible, but these fixtures do not exercise partial script reception or partial response-body transmission as advertised. This coverage discrepancy is absent from provenance.

4. **risk — `g8_negative.json`, `malformed_ae_length_overrun`.**  
   **Spec:** TS 102 226 §5.2.1.0, Table 5.2a specifies an indefinite template with an “End of content indicator (value '00 00')”; §5.2.2 includes “length of Command TLV exceeding end of Command Scripting template” as a bad-format example.  
   **What you have:** `AE80 2209 00A4000C023F00 0000`, with an obligatory `AF809001020000` response.  
   **Recommended:** Use a length exceeding all remaining bytes, such as the test specification’s `22 0F`, for an unambiguous overrun fixture. Keep this particular encoding as a separate malformed-template ambiguity.  
   **Why:** A BER parser following the declared `09` length consumes the final two zero bytes as C-APDU value bytes; it then has no template EOC. The generator instead strips the final EOC before parsing children. That distinction matters: trailing zero bytes cannot generally be identified as EOC without respecting child lengths. Provenance acknowledges malformed-template uncertainty elsewhere but treats this case as settled.

5. **doc — `g3_tls.json`, `g3_openssl_srv_gnutls_cli_cbc` and `g3_openssl_srv_gnutls_cli_gcm`; `PROVENANCE.md` §3/G3.**  
   **Spec:** SGP.02 §2.4.4.1 states that the peers “SHALL NOT support TLS Session resumption (RFC 4507 or RFC 5077)”.  
   **What you have:** Both positive captures report `no_session_ticket_ext: false`. Provenance says “all other Annex H checks pass” and “`-no_ticket` set, so no session ticket extension”.  
   **Recommended:** Correct provenance and mark these captures explicitly as general TLS interoperability observations with a ticket-extension deviation.  
   **Why:** The manifest directly contradicts the documentation. A full handshake does not, by itself, demonstrate that a peer does not support resumption. The recorded deviation should not become a positive card-conformance expectation.

6. **doc — `g3_tls.json`, all 34 captures; G8 TLS references.**  
   **Spec:** SGP.11 Annex H says: “The other values need to be checked.”  
   **What you have:** A manifest of observations, but none of the 34 referenced pcaps is present in this directory.  
   **Recommended:** Supply the referenced captures, preferably with hashes, or label this delivery as manifest-only.  
   **Why:** The manifest can be checked for internal consistency, but its record bytes, alerts, extensions, hint handling and decryption claims cannot be independently checked here. This is an evidence-delivery gap, not evidence that the captures are wrong.

7. **doc — `PROVENANCE.md` §1, schema types and byte-string conventions.**  
   **Spec clause:** None; this is a schema-contract issue. The documentation says “Byte strings are uppercase hex without spaces” and “Integers are JSON numbers”.  
   **What you have:** Exceptions include spaced `spec_expected` patterns, spaced `alert_record_plaintext`, G3 strings such as `server_mfl_echo: "1"` and session-ID lengths `"0"`/`"32"`, hexadecimal observations such as `"0x00ae"`, and G6 `count: "all"`. Most G5 `card` objects are `{}`, without documented defaults for their omitted state fields.  
   **Recommended:** Document types and defaults per field, including pattern-string exceptions and number/string unions.  
   **Why:** A C# or Go consumer cannot safely derive strongly typed models from the current description alone.

8. **doc — `g8_negative.json`, `malformed_ae_missing_eoc` and `malformed_not_expanded`; schema for `either`.**  
   **Spec:** Amendment B §3.4.2 says the “administration session shall be closed” for its defined termination conditions; I found no passage specifying the malformed-template alternatives used here.  
   **What you have:** An `either` step permits immediate card closure, followed unconditionally by a RAS `204` response and another card-close step.  
   **Recommended:** Give each alternative its own continuation, or explicitly specify that selecting `close` terminates the scenario and skips remaining steps.  
   **Why:** The documented “steps[] in order” interpretation produces an impossible continuation after closure. The allowed card outcomes are openly acknowledged assumptions; their control-flow representation remains underspecified.

9. **risk — `g6_resume.json`, `drop_before_first_response`.**  
   **Spec:** Amendment B §3.5 requires resume mode “after valid requests have been exchanged between the Security Domain and the Remote Administration Server”.  
   **What you have:** Sending the initial POST, without receiving any response byte, is declared sufficient to establish that condition.  
   **Recommended:** State whether the server received and accepted the complete POST, and record the interpretation as an open question.  
   **Why:** “Exchanged” can reasonably be read as requiring more than local transmission. Repeating the initial POST with `X-Admin-Resume: true` is defensible, but the stated rationale does not eliminate the alternative reading. The current provenance does not flag this ambiguity.

10. **doc — `g1_trigger.json`, `learn_note_56_byte_trigger`; provenance source inventory.**  
    **Spec clause:** The vector cites an external `master_plan .../02-modern-ota-scp81-bip-psk.md` document, which is absent; I could not inspect that cited passage.  
    **What you have:** A structurally valid illustrative trigger using `card0001`, `ota.lab`, `/ras`, port 443 and `192.0.2.10`.  
    **Recommended:** Add the source or reproduce its relevant template in provenance, recording these illustrative substitutions and their purpose.  
    **Why:** This vector’s source cannot be audited from the supplied package. It also contradicts §1’s blanket claim that values outside labelled lab blocks are transport-neutral.

## Readings challenged

**a. Retry policy TLV — agree.**  
Table 3-7’s five-byte delay fits the complete Timer value TLV, including tag and length; it does not fit three value bytes alone. TS 102 223 §8.38 says the seconds byte is “coded exactly in the same way as the second field of the TP-Service-Centre-Time-Stamp”, supporting swapped decimal semi-octets and therefore one second for `10`. The referenced TS 23.040 coding passage itself is not included in these extracts; the suggestion that SGP.11 probably intended ten seconds remains speculation.

**b. Expanded count — agree for these vectors.**  
TS 102 226 §5.2.2 says the value “is coded as an integer according to ISO/IEC 8825-1 [21]”. SGP.11 Annex E Note 2 explicitly allows one byte as well as its illustrated two-byte count, so `800101` is justified. Do not generalize the generator’s unsigned minimal-byte algorithm to counts ≥128 without checking BER INTEGER sign encoding.

**c. Definite/indefinite inclusion — agree, with the EOC qualification in finding 4.**  
Tables 5.10/5.10a support the implemented AB selection and AF inclusion rules, and TS 103 481 TC2/TC4 confirm the different bad-format results. Immediate Action, Error Action and Script Chaining are Command TLVs; the test literals confirm that they count, including the faulty TLV and the early-response action. The `62F1` stop and unrestricted `Le=00` response length are explicit in §5.2.1.1.

**d. PUT KEY — agree, conditional on creating the target key set.**  
The `85 11 10` and `88 11 10` fields match SGP.11’s template; TS 102 226 §8.2.1.5.1 supports CBC with zero ICV, and Amendment B §3.8 permits no padding for an already complete block. The SCP80 DEK choice is correct for creation, while replacement/update has different DEK-selection wording in §8.2.1.5.0; make absence of target KVN `41` an explicit precondition. PSK SHA-1 KCV, AES DEK KCV, P1/P2 and the final **Le** `00` are correct; that final byte is outside Lc.

**e. PSK identity — ambiguous as an SGP.02 conformance claim.**  
The hexadecimal character string sent as UTF-8 is correct; sending the underlying 37 raw TLV bytes would be different. Uppercase agrees with the supplied examples, although I found no explicit uppercase-only requirement in the quoted SGP.02 passage. The eight-byte AID adaptation needs the profile qualification described in finding 1.

**f. HTTP — agree on the principal flows; disagree with mandatory tolerance claims.**  
The first POST, result POSTs, chunked SGP.02 bodies, intermediate `204`, final `200` without Next-URI, error-status closure and inconsistent-Content-Type closure follow the cited text. Header-order independence is appropriate for receiving HTTP; the canonical request order matches Amendment B. G6 follows the main resume rules, subject to findings 3 and 9; missing-protocol closure remains an acknowledged policy choice rather than an explicitly specified recovery action.

**g. SCP80 — agree.**  
The SMS-specific fixed-width CPL/CHL rules override the generic BER-length default, and the CC input correctly includes CPL/CHL while excluding the CC field itself. Ciphering begins at CNTR, includes CC and padding, and uses the selected KIc; UDH is outside both command-packet crypto inputs. Concatenation and ENVELOPE structure match the supplied clauses, and SGP.11 Annex D expressly permits adapting the informative TPDU values, supporting the documented PID substitution.

**h. BIP — agree for the supplied bytes.**  
The 16 copied vectors match their cited TS 31.124 encodings, including range expansion and the declared `XX=01` substitution. The lab OPEN CHANNEL correctly carries the tag-84 parameters, with `0578` meaning 1400 and `20FB` meaning port 8443. Amendment B §3.7.2 requires the needed OPEN CHANNEL objects after configuration merging; it does not itself require byte-for-byte copying in trigger order.

**i. G5 — agree for TC1–TC18; qualify Annex C coverage.**  
The supplied scripts, response counts, selected R-APDUs, proactive commands, early-response result and chained file contents agree with the test procedures. `6981` fits the specified `6X XX`, and choosing `02` with `03` as an alternative matches TC2/TC4 step 3. The Annex C corrections are justified by TS 102 226 and recorded in provenance, but these are resolved examples rather than verbatim copies of every Annex C template.

## Verified

- All ten G1 trigger lengths and decoded fields; the lab trigger is 208 bytes and the short trigger is 50 bytes.
- All 16 supplied SCP80 wrappers: CPL, CHL `15`, SPI/KIc/KID/header consistency, CC input coverage, plaintext ordering, padding alignment, SMS UDL, concatenation reassembly and ENVELOPE lengths.
- All 16 G2 byte lengths and cited encodings; derived lab OPEN CHANNEL parameters.
- G4/G6/G8 Content-Length values, chunk sizes, chunk terminators and reconstructed bodies.
- G5’s 64 steps, including TC1–TC18, against the response rules and supplied test literals.
- All four G7 APDUs: Lc `2F`, 47 data bytes, 53 total APDU bytes, expanded wrappers, SHA-1 digests and PSK KCVs.
- G2/G4/G5/G6/G8 JSON matches noncrypto generator output. No OpenSSL was executed; AES/CMAC outputs and unavailable TLS captures remain unverified.