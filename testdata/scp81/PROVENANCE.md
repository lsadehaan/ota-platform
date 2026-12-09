# SCP81 golden traces: provenance

These vectors let three independent things meet: the card side (onomondo-uicc), the server side
(ota-platform RAS) and anything else that wants to talk SCP81 (for example a PC/SC "phone" app
driving a real SIM). They come from **specification templates resolved with the telco-lab
values**, checked with **independent tools**. They were not produced by, and do not import,
pySim, onomondo-uicc or ota-platform code.

| File | Group | Produced by | Byte-reproducible |
|---|---|---|---|
| `g1_trigger.json` | G1 trigger TLVs, SCP80 packets, SMS-PP envelopes | `gen_vectors.py` | yes |
| `g2_bip.json` | G2 BIP proactive commands / events | `gen_vectors.py` | yes |
| `g3_tls.json` + `pcap/g3_*.pcapng` | G3 TLS 1.2 PSK captures | `tools/capture_tls.py` | manifest yes (deterministic fields only); pcaps no |
| `g4_http.json` | G4 HTTP message sequences | `gen_vectors.py` (`httpvec.py`) | yes |
| `g5_expanded.json` | G5 expanded remote format | `gen_vectors.py` (`expanded.py`) | yes |
| `g6_resume.json` | G6 breakdown / resume | `gen_vectors.py` (`httpvec.py`) | yes |
| `g7_putkey.json` | G7 PUT KEY for an SCP81 key set | `gen_vectors.py` | yes |
| `g8_negative.json` + `pcap/g8_*.pcapng` | G8 negative cases | `gen_vectors.py`, `tools/capture_tls.py` | JSON yes; pcaps no |
| `replay/` | replay RAS, replay client, self-test | hand-written from the vectors | n/a |

Regenerate and verify:

```
python3 gen_vectors.py                 # writes g1,g2,g4,g5,g6,g7,g8
python3 gen_vectors.py --check         # regenerates in memory, must print "identical" for every file
python3 gen_vectors.py --check-lab ~/telco-lab-wt/scp81/lab.yaml   # the embedded lab values still match lab.yaml
python3 tools/capture_tls.py           # recapture pcaps, rewrite g3_tls.json (needs dumpcap via `sg wireshark`)
python3 tools/crosscheck_pysim_scp80.py ../../pkg/gsm0348/testdata/vectors.json   # differential check only
python3 tools/esp32_euicc_check.py <esp32-euicc checkout>                          # independent card check
python3.13 replay/selftest.py          # replay_client against replay_ras for every scenario
```

Never hand-edit the JSON files: change the generator.

## 1. JSON conventions (for consumers in any language)

* UTF-8 JSON, one document per file. Top level: `group`, `title`, `generator`, `schema_version` (1),
  `sources` (list of spec clauses), group-specific blocks, and `vectors` or `scenarios` / `cases` / `captures`.
* **Byte strings are uppercase hex without spaces** (`"80C20000..."`). Text values (URIs, header values,
  PSK identities) are JSON strings.
* Integers are JSON numbers (lengths, ports, counts). Key version numbers and key identifiers are
  two-character hex strings (`"40"`, `"01"`).
* Exceptions, all documented per file below: `spec_expected` (G5) is a **pattern** copied from the spec, with
  spaces and `X` = any hex digit; G6 `net`/`refuse` `count` is the string `"all"`; G3 `observed` holds tshark
  observations (suites and versions as hex strings like `"00AE"`, `"0303"`; alerts as `{level, description}`
  numbers; null when absent).
* Optional fields are absent rather than null unless a file says otherwise; boolean flags (`receive_only`,
  `open_question`, `card_dependent_body`) are absent when false.
* Field names are stable from the first commit of each file; later commits only add fields.
* Lab values are labelled as such (`lab`, `lab_config`, `sd_defaults_for_missing_fields`); everything
  else is transport-neutral (no file paths, no addresses outside the labelled lab blocks), except the
  illustrative G1 `learn_note_56_byte_trigger` (documentation address 192.0.2.10, see G1) and the SGP.11
  templates' own example values (`127.0.0.1`, `localhost`).

### G1 `g1_trigger.json`

* `lab`: `scp81_keyset` (KVN, PSK KID + value, DEK KID + value), `psk_identity` (the string the card
  sends in ClientKeyExchange), `psk_identity_tlv` (the TLV before hex-string conversion), `agent_id`,
  `counter`, `sgp11_psk_id_resolved`.
* `vectors[]`: `name`, `source`, `note`, `trigger_tlv` (the `81 ...` TLV), `trigger_len`,
  `decoded` (what a parser must report: `connection_parameters` {`raw`, `bearer_description`,
  `buffer_size`, `network_access_name`, `transport` {`protocol`, `port`}, `data_destination_address`
  {`type`, `address`}}, `security_parameters` {`psk_identity`, `psk_identity_hex`, `kvn`, `kid`},
  `retry_policy` {`retry_counter`, `retry_waiting_delay_tlv`, `retry_waiting_delay_tag_cr`,
  `retry_waiting_delay_seconds`, `retry_report_failure`}, `http_post` {`admin_host`, `agent_id`,
  `admin_uri`}, `tlv_order`); absent groups are `null`.
* `scp80` (and `scp80_no_por`, `scp80_sgp11_pid96` where present): `spi`, `spi_decoded`, `kic`, `kid`
  (header bytes), `tar`, `counter`, `pcntr`, `cpl`, `chl`, `kic_key`, `kid_key`, `cc_input` (exact
  CMAC input), `cc`, `plaintext_from_cntr` (CNTR..end before ciphering), `command_packet` (CPL..end
  as carried after the UDH), `sms_tp_pid`, `sms_deliver_tpdus[]` (one or more SMS-DELIVER TPDUs;
  more than one = concatenated), `envelopes[]` (the matching ENVELOPE APDUs, in order).
* `sd_defaults_for_missing_fields` and `missing_field_cases[]` {`name`, `trigger_tlv`, `decoded`,
  `missing`, `expected_effective_parameters`}: fallback per Amendment B 3.7 (trigger, then the
  triggered SD, then the ISD).

### G2 `g2_bip.json`

* `vectors[]` {`name`, `source`, `bytes`, `len`, `note`?}: TS 31.124 coding, verbatim; `..` ranges in
  the spec are expanded.
* `derived[]`: what our card must send for the lab trigger (`lab_open_channel`, with `fields` and
  `must_match`), the lab TERMINAL RESPONSE, and the OPEN CHANNEL that SGP.11 checks.
* `templates`: proactive command shapes with `{L}` / `{n}` placeholders; `sgp11_annex_f_flow`.

### G3 `g3_tls.json`

* `tools` (versions), `lab` (address, identity, PSK, hint used when "set").
* `captures[]`: `name`, `pcap` (relative path), `server`, `client`, `address`, `suite_requested`,
  `mfl_requested` (512 / 1024 / null), `hint_state` (none / empty / set), `psk_hex`,
  `negative`? (G8 TLS cases), `observed` {`negotiated_suite`, `server_hello_version`,
  `server_mfl_echo` (RFC 6066 code: 1 = 512, 2 = 1024), `client_hellos`, session-id lengths,
  `client_hello_session_id_lengths`, `full_handshakes`, `resumed_handshakes`, `hint_sent`, `hint_value`,
  `psk_identity_sent_hex`, `psk_identity_sent_matches_client`, `alerts` (`level/description`), `decrypts_with_tls_psk`},
  `server_identity_hex` / `client_identity_hex` / `client_identity_length` / `client_identity_text` (null when not
  printable), `opaque_identity`? {`length`, `kind`},
  `client_hello_checks` (SGP.11 Annex H checks on the ClientHello of the client used), `verify_command`.

### G4 / G6 / G8 scenarios (`g4_http.json`, `g6_resume.json`, `g8_negative.json`)

`lab_config` {`host`, `agent_id`, `uri`, `isd_aid`} and `scenarios[]`. A scenario has `name`, `source`,
`profile` (`gp_amdB`: Content-Length or chunked; `sgp02`: chunked required), optional flags
(`card_dependent_body`: the card's R-APDU data is simulated; compare the shape: the TLV tags in order, every TLV but the R-APDU (23) exactly; `tests: "ras"`: a card
cannot produce the card side (only `replay_client` plays it, against a RAS; `replay_ras` exits 2 unless `--force`);
`receive_only`: the RAS bytes are a tolerated variant our RAS never sends, with `tolerance` `"required"` (HTTP or
Amendment B rule: a card must accept it) or `"optional"` (only an SGP.02 example form, which conflicts with
Amendment B 3.4.2; accepting it is recommended, rejecting it is not wrong); `open_question`;
`requires_card_setup`), and `steps[]` in order:

| `from` / `kind` | fields | meaning |
|---|---|---|
| `card` / `request` | `canonical` (hex, what our card sends), `canonical_text`, `expect` {`method`, `uri`, `headers` (lower-case name -> exact value), `forbidden_headers`, `body` (hex, de-framed), `body_framing`}, `partial_bytes`? | card POST. Receivers compare header names case-insensitively and ignore order; Content-Type compared case-insensitively with spaces around `;` removed |
| `ras` / `response` | `bytes` (hex, sent byte-exact), `text`, `body`, `body_framing`, `receive_only`?, `partial_bytes`? | RAS response |
| `card` / `close` | `note` | the card ends the session: TLS close_notify, then CLOSE CHANNEL; no further POST |
| `card` / `either` | `options[]`, `on_close` | any option is acceptable (open questions). `on_close: "end"`: if the card takes a `close` option the scenario ends there; the steps after the `either` apply only to the request options |
| `card` / `execute_script`, `card` / `reconnect` | | G6: script runs offline; new OPEN CHANNEL + TLS handshake |
| `card` / `tls_handshake` | `result` | G6: handshake expected to fail; no retry |
| `net` / `drop`, `net` / `refuse` | `when`, `count` | transport breakdown / refused connection |

`partial_bytes` on a request or response: only that many bytes are sent, then the link drops (G6 cuts in the
middle of the body; the `_in_headers` scenarios cut in the middle of the header block).
G6 scenarios add `expected_server_behaviour` / `expected_card_behaviour`; G8 adds `tls_cases[]`
(pointing at G3-format pcaps).

### G5 `g5_expanded.json`

`rules`, `simulated_card` (file model), and `cases[]` {`name`, `source`, `card` (simulated card state:
`proactive_session_ongoing`, `can_suspend`, `max_response_data`), `note`?, `steps[]` {`script`, `format`,
`expected_response`, `spec_expected` (the spec literal; `X` = any hex digit), `alternatives`?,
`card_trace[]` (each executed TLV: `capdu`, `case`, `rapdu`, or `tlv` + `result`), `proactive_commands[]`
(D0 ... the card issues), `eftaru_after`?, `note`?}}. Steps of one case run on the same simulated card,
in order (state carries over, as in TS 103 481). `card` lists only the state that differs from the defaults
`{"proactive_session_ongoing": false, "can_suspend": true, "max_response_data": null}` (null = no limit), so `{}`
means the default card.

### G7 `g7_putkey.json`

`vectors[]`: `kvn`, `psk`, `dek`, `encryption_key` (the DEK that ciphers the key values), `cipher`,
`apdu`, `data`, `psk_field`, `dek_field`, `enc_psk`, `enc_dek`, `sha1_psk`, `kcv_psk_sha1`, `kcv_dek_aes`,
`expanded_definite`, `expanded_indefinite`, `simulated_rapdu`, `precondition`, and for SCP80 delivery `scp80` (as G1).

## 2. Lab values (telco-lab branch scp81, lab.yaml commit d36832e)

All keys are public test values. Card 3: EID `89999010000000000000000000000999`, ISD AID `A000000151000000`.
Trigger: TAR `B20100`, SPI `1639` / `1600`, key set 1 AES (KIc `2B7E...4F3C`, KID `0001...0E0F`,
DEK `AE68...F39E`). SCP81 key set KVN 40 (PSK KID 01 `7E24...9163`, DEK KID 02 `7691...A0DC`); rotate
KVN 41 (PSK `1894...6116` = SGP.11 `NEW_SCP81_PSK`). HTTP host `ras.lab`, URI `/scp81/admin`.
BIP buffer 1400, bearer `03`. Services: scp81_ras 127.0.10.61:8443, replay RAS 127.0.10.62:8443,
TLS peers 127.0.10.64; the G3 captures use ports 18443 (OpenSSL / Python servers) and 18444 (GnuTLS), so they do not collide with the lab smoke tests on :8443 or with gnutls-serv binding every address.

Choices not in lab.yaml (ours, recorded here):

| Item | Value | Why |
|---|---|---|
| SCP80 counter | `0000000001` (G1), `0000000002` (G7) | any value above the card's stored counter |
| Agent ID | `//se-id/eid/<EID>;//aa-id/aid/A000000151/000000` | SGP.02 2.4.4.2 format with the lab ISD AID split RID/PIX |
| PSK identity | uppercase hex string of `80 01 02 | 81 10 <EID> | 4F 08 <ISD AID> | 82 01 01 | 83 01 40` (74 characters) | a **profile adaptation** of SGP.02 Table 4, not the literal table: Table 4 fixes a 16-byte SD AID (`4F 10`), the lab card's ISD AID is 8 bytes. The literal Table 4 form (ISD-R AID, `4F 10`) is `lab.sgp11_psk_id_resolved` in G1 |
| Trigger connection parameters | `35 01 03`, `39 02 05 78`, `3C 03 02 20 FB`, `3E 05 21 7F 00 0A 3D` | default bearer: no NAN (TS 102 223 6.6.27.4); port 8443, scp81_ras address |
| OPEN CHANNEL qualifier | `01` (immediate link establishment) | TS 31.124 seq 3.1 uses `03`; neither SGP.11 nor Amendment B fixes it |
| SMS concatenation reference | `01` | TS 23.040 8-bit reference; any value |
| TS 103 481 files | DFTEST `7F4A`, EFTARU `6F03`, EFTPRU `6F06` | the spec's suggested FIDs (Annex B.1) |
| EFBIG `6F04` (300 bytes) | lab-only | needed for the Le=00 > 255 bytes and 62F1 cases |
| Command scripts in G4/G6/G8 | GET STATUS (ISD) `80F28000024F0000` for every GP-content-type script; SELECT MF `00A4000C023F00` only in `rfm_content_types`, sent to an RFM application with the ETSI command-data content type | SGP.11 uses GET STATUS too. A GP ISD answers file-system commands with `6D00`/`6E00`, so a SELECT MF to the ISD (as in our first version) would not return `9000` (found by the card-side implementation). The GET STATUS R-APDU is simulated (`card_dependent_body`: compare the shape) |
| RFM application AID (G4 `rfm_content_types`) | `A000000087 1002FFFFFFFF89B00120` | placeholder: needs a card with an RFM application |
| PSK identity hint when "set" | `scp81-lab` | any string |

## 3. Sources and resolution per group

### G1 trigger (SGP.11 v4.2.2 Annex B/D/E; GP Amendment B v1.1.1 3.7; TS 102 225; TS 31.115)

* `OPEN_SCP81_SESSION`, `_MNO_SESSION`, `_WITH_RETRY`, `_WITH_NO_IP_ADDRESS` copied from SGP.11 Annex E.
  Placeholders: `#BEARER_DESCRIPTION 02 00 00 03 00 00 02`, `#BUFFER_SIZE 05 78`, `#NAN_VALUE` (9-character
  label `GSMAeUICC`), `#TCP_PORT 1F 41`, `#IP_VALUE 7F 00 00 01`, `#ADMIN_HOST localhost`,
  `#ADMIN_URI /gsma/adminagent` (Annex B); `#AGENT_ID` with `#EID` = lab EID; `#MNO_AGENT_ID` with
  `#MNO_SD_AID` = lab ISD AID (`A000000151/000000`); `#MNO_PSK_ID` = lab PSK identity, `#MNO_SCP81_KVN/KEY_ID` = 40/01.
* The SGP.11 MNO template puts `85` after `89`; Amendment B Table 3-3 lists 84, 85, 86, 89. Parsers must
  accept any order (`tlv_order`). Our own triggers use the Table 3-3 order.
* Retry policy (Amendment B Table 3-7): `86 L | counter(2) | delay(5) | report(var)`. The 5-byte delay is the
  whole TS 102 223 8.38 Timer value TLV (`25`/`A5 03 hh mm ss`). SGP.11 sends `A5` (CR set); we send `25`;
  both must parse. The hh mm ss bytes use the TS 23.040 semi-octet order, so SGP.11's `00 00 10` means
  **1 second**, not 10 (recorded in `retry_waiting_delay_seconds`).
* SCP80 (TS 102 225 5.1, TS 31.115 4.2): UDH `02 70 00`; CPL (2 bytes, TS 31.115) counts CHL..end;
  CHL `15`; KIc/KID = key set << 4 | `2` (AES, CBC / CMAC); CC = AES-CMAC truncated to 8 bytes over
  CPL, CHL, SPI, KIc, KID, TAR, CNTR, PCNTR and the secured data including padding; then CNTR..end is
  AES-CBC ciphered with a zero ICV; padding bytes are `00`. A KIc/KID that the SPI marks as unused is
  sent as `00` (TS 102 225 5.1).
* SMS: one SM when UDH + packet fits 140 octets, otherwise TS 31.115 4.3 concatenation: first SM
  UDH `07 00 03 ref n 1 70 00`, next SMs `05 00 03 ref n i` (the CPI only in the first SM).
* ENVELOPE (SGP.11 Annex D `ENVELOPE_SMS_PP`): `80 C2 00 00 Lc D1 L 82 02 83 81 86 02 80 01 8B L <TPDU>`
  with TPDU `40 05 81 12 50 F3 <PID> F6 22x7 UDL UDH packet`. Annex D says the 8B values are informative:
  the SGP.11 template's TP-PID byte is `96`; our envelopes use `7F` (SIM data download, which smpp2sim
  and TS 31.111 7.1.1 require), and `scp80_sgp11_pid96` keeps the literal form. TS 103 481 prints device
  identities `82 81`; SGP.11 `83 81` (network to UICC), which we use.
* `learn_note_56_byte_trigger` is illustrative (from our own learning notes, not a spec): CR-set tags, values
  `card0001`, `ota.lab`, `/ras`, port 443 and 192.0.2.10 (documentation range); it is a parser test only.
* Lab trigger with the PSK identity and Agent ID is 208 bytes: it needs two SMS. `lab_trigger_short`
  (host + URI only) fits one SMS and relies on the SD defaults.

### G2 BIP (3GPP TS 31.124 V19.0.0, TS 102 223 V17.0.0, SGP.11 Annex F)

Verbatim from TS 31.124: 27.22.4.27 seq 3.1 (OPEN CHANNEL default bearer + TR A/B), 27.22.4.28 seq 1.1
(CLOSE CHANNEL + TR), 27.22.4.29 seq 1.1 (SEND DATA immediate + TR, Data available, RECEIVE DATA + TRs),
27.22.4.30 seq 1.2 (SEND DATA store mode + TR), 27.22.7.10 seq 1.1 (Data available) and 27.22.7.11 seq 1.1
(Channel status, link dropped). `XX` command numbers resolved to `01`. The lab OPEN CHANNEL follows
TS 102 223 6.6.27.4, the comprehension TLVs of trigger tag 84 copied in order (Amendment B 3.7.2).

### G3 TLS (Amendment B 3.3.2, SGP.02 2.4.4.1, SGP.11 Annex H, RFC 4279/5487/6066)

See `g3_tls.json` (`tools` holds the exact versions). Each capture is verified by tshark with
`-o tls.psk:<hex>`: `decrypts_with_tls_psk` is true when the decrypted stream contains the first POST.
The ClientHello checks are SGP.11 Annex H's: record and hello version `03 03`, empty session id,
`00 AE`/`00 A8` offered, only null compression, MFL extension `00 01 00 01 01` for 512, no session ticket
extension (SGP.02 2.4.4.1 forbids resumption). The OpenSSL and Python clients send the ClientHello
record with version `03 01` (common practice, RFC 5246 Appendix E.1); Annex H prints `03 03`, so our card
should send `03 03` and a RAS must accept both. OpenSSL `s_server` accepts any identity (lab pitfall 21),
so identity checks use Python 3.13 (`replay_ras.py`) or GnuTLS `--pskpasswd`.

Observed (recorded per capture in `observed`): every positive capture decrypts with `tls.psk`; MFL 512/1024 is
echoed by OpenSSL, GnuTLS and Python servers (RFC 6066 codes 1/2); `gnutls-cli --recordsize 512` also sends the
MFL extension. Only GnuTLS sends an empty hint (ServerKeyExchange with hint length 0). Unknown identity: Python
server sends alert `02/115` (unknown_psk_identity). Wrong PSK: GnuTLS server sends `02/20` (bad_record_mac).
TLS 1.1 ServerHello (suite `00 8C`) to a TLS 1.2-only OpenSSL client: the client sends `02/70` (protocol_version,
the `02 46` of SGP.11). Resumption: the second ClientHello offers the previous 32-byte session id, the Python RAS
(fresh context per connection) answers with a new session id and a full handshake (`full_handshakes` 2,
`resumed_handshakes` 0). The reference clients are not cards: OpenSSL clients send the ClientHello record with
version `03 01`, so `annexH_record_version_0303` is false for them; all other Annex H checks pass
(`-no_ticket` on s_client, `%NO_TICKETS` in the GnuTLS priority string: gnutls-cli 3.8.3 `--noticket` still
sends an empty session_ticket extension; so no session ticket extension; a full handshake
alone does not show that a peer lacks resumption support, so the ticket check is on the ClientHello).

**Opaque PSK identities.** SGP.02 identities are hex strings, but operator cards use opaque operator-defined
identities. `g3_tls.json` `synthetic_opaque_identities` holds four fixed-seed values (74 and 128 octets, binary
and printable; rule in the file; no real data). Captures: binary identities with `gnutls-serv` (`#hex` user names
in the `--pskpasswd` file) and `openssl s_client` (raw octets via argv); printable identities with the Python RAS.
G8 adds an unknown binary identity (last octet changed) and a 74-octet identity against a 128-octet one.
Limits found: CPython 3.13's `ssl` module decodes the PSK identity as strict UTF-8 (a non-UTF-8 identity never
reaches the callback; the handshake fails with `unknown_psk_identity`), and OpenSSL's PSK callbacks take C strings,
so octet `00` cannot be carried by any OpenSSL-based peer. RFC 4279 5.1 asks for UTF-8 identities; a card that
sends arbitrary octets needs a GnuTLS-based (or other non-OpenSSL) RAS for those identities.

### G4 HTTP (Amendment B 3.4, 3.6, Annex A; SGP.02 2.4.4.2-4; SGP.11 4.2.1.5/4.2.1.7, Annex D; TS 102 226 Annex B)

* A.1-A.4 resolved with the lab host, URI and Agent ID. The `?cmd=n` URIs follow Annex A.
* A.3 (security error) needs an SD `A000000018 0001` with its own key set; a card without it answers
  `unknown-application`, so the step is an `either` of both. A.4 is a single resumed POST that a freshly
  triggered card never sends: `tests: "ras"`.
* We send `HTTP/1.1 200 OK` / `HTTP/1.1 204 No Content` (Amendment B 3.4.2 and RFC 9112). SGP.02 prints
  `HTTP/1.1 200` and `Content-Type :`; SGP.11 Annex B has `HTTP_CODE_200 = HTTP/1.1 200`. These are
  **receive-only** variants (`rx_*` scenarios): the card must accept them, our RAS never sends them.
* SGP.02 requires chunked bodies both ways; Amendment B allows Content-Length or chunked. The SGP.11
  Annex D `HTTPS_CONTENT` literal has neither (undelimited body): kept as `sgp11_https_content_literal`,
  informative only.
* After an intermediate `204` with Next-URI the card POSTs with no body, no Content-Type and no
  X-Admin-Script-Status (nothing was delivered). A `200` without Next-URI: run the script, do not reply, close.
* RFM content types `application/vnd.etsi.scp.command-data;version=1.0` / `...response-data;version=1.0`
  come from TS 102 226 Annex B (informative figure), which also prints `globalplaform-remote-admin/1.0`
  (typo, not copied).

### G5 expanded format (TS 102 226 5.2, TS 101 220 tables 7.18-7.20, TS 103 481 6.2.2 + Annex B/C)

* All 18 TS 103 481 6.2.2 test cases; every step's computed response is asserted against the spec literal
  at generation time (`spec_expected`, `X` wildcards for `6X XX` and `NN`).
* Definite (`AB`): count TLV `80`, R-APDUs of executed case 2/4 C-APDUs, then the R-APDU of the last
  executed C-APDU once (or the Bad format TLV, which replaces it). Indefinite (`AF`): every R-APDU, no count.
  The count includes Immediate/Error Action and Script Chaining TLVs and the bad TLV itself.
* Count length: TS 102 226 table 5.11 makes it a BER INTEGER of length Y (two's complement: from 128 on the
  count is `00 80`, 2 bytes). SGP.11 `R_AB_9000` prints
  `80 02 00 01` (Note 2: one or two bytes). We **send** the minimal form `80 01 01`; parsers accept both
  (`count_two_bytes_receive_only`).
* Immediate Action normal format carries the COMPREHENSION-TLVs **without** the `D0` wrapper (TS 102 226
  table 5.3; TS 103 481 Annex B.3.1 EFRMA records confirm it). TS 103 481 C.2.2.2 prints the referenced
  format as `81 01 81` followed by `22 LEN PRO_CMD1`; the test cases (6.2.2.6) use an Immediate Action
  normal-format TLV there, which we follow.
* TS 103 481 C.2.2.3 prints the indefinite "No Action" example as `AE 02 82 00 00 00`: a typo for
  `AE 80 82 00 ... 00 00`; not copied (`error_action_no_action_indefinite`).
* TC2/TC4 step 3 (`22 00 B0 00 00 00`): the spec allows `90 01 02` or `03`; we choose `02`
  (C-APDU length < 4 is "wrong length", TS 102 226 5.2.2), `03` listed in `alternatives`.
* UPDATE BINARY data in TC1 step 3 is not given by the spec: we write `FF` at offset 0.
* READ RECORD on transparent EFTPRU: our simulated card answers `69 81`; the spec accepts `6X XX`.
* Le=00 > 255 bytes: R-APDU length `82 01 2E` (TS 102 226 5.2.2 "more than two bytes").

### G6 resume (Amendment B 3.4.1, 3.5, 3.7.4, Annex A.4; SGP.02 2.4.4.5)

Step lists for: drop after a complete script (run it, then resume with the next request + `X-Admin-Resume: true`),
drop mid-script and before the first response (repeat the last request with the resume header), drop
mid-response (repeat the POST with its body and the resume header), TLS security failure (discard, no
retry) and refused connections with the retry policy. The server may continue from the given URI or restart.
Drops are cut in the middle of the body (and, in the `_in_headers` variants, of the header block); both count as
"any other point in time" in 3.5.

### G7 PUT KEY (Amendment B 3.3.2, 3.3.3.1, 3.8, 3.8.1; TS 102 226 8.2.1.5; SGP.11 PUTKEY_SCP81 + Notes 2-4; SGP.02 Annex F)

* Layout (SGP.11 `PUTKEY_SCP81`, Amendment B Table 3-11): `80 D8 00 81 Lc KVN | 85 11 10 <16 ciphered> 03 <KCV> |
  88 11 10 <16 ciphered> 03 <KCV> | 00`. Table 3-11 has two length fields: "length of PSK key data" (`11`, which
  covers the PSK length byte and the ciphered key) and "length of PSK key" (`10`, the unpadded PSK).
* Cipher: AES-128-CBC with a zero ICV (TS 102 226 8.2.1.5.1; Amendment B 3.3.3.1 "null ICV"). 16-byte keys
  need no padding (Amendment B 3.8: pad "with as few (if any) random bytes"), so the vectors are deterministic.
* Which DEK: over SCP80, the static DEK (KID 3) of the key set protecting the command (TS 102 226 8.2.1.5.0:
  creating a key set: the DEK of the KVN of KIc/KID), i.e. `lab.trigger.dek`. Over SCP81, the key set's DEK
  (same KVN, KID + 1: KVN 40 KID 02, Amendment B 3.3.2). SGP.11 Note 4 calls it the "session KEK"; for SCP80
  and SCP81 there is no session key derivation, so it is the static DEK.
* KCV: PSK = SHA-1[0..2] of the unpadded PSK (`openssl dgst -sha1`); AES DEK = first 3 bytes of
  AES-ECB(DEK, 16 x `01`) (SGP.02 Annex F, as SGP.11 Note 3 requires).
* `simulated_rapdu` (`KVN || KCVs || 9000`) is our simulated card's answer, not checked by any spec vector.
* Precondition: key set KVN 41 does not exist yet (PUT KEY creates it). For replacing an existing key set,
  TS 102 226 8.2.1.5.0 words the DEK choice differently; not covered.

### G8 negative

HTTP: inconsistent Content-Type (Amendment B 3.4.2: close), missing X-Admin-Protocol (our reading: close),
4xx/5xx mid-session (close; no retry), RAS rejecting an unexpected URI, malformed AE (unknown tag, a length
`0F` that runs past every remaining byte = `90 01 02`, a length that swallows the end-of-contents (open: `02`,
`03` or close), missing end-of-contents (sequential: commands before the defect run), not a template). TLS (pcaps): unknown identity, wrong PSK, TLS 1.1
ServerHello against a TLS 1.2-only client (alert `02 46`), and a session resumption offer.

## 4. Tools and versions

* OpenSSL 3.0.13 CLI (`enc -aes-128-cbc/-ecb -nopad`, `mac ... CMAC`, `dgst -sha1`) for every crypto value.
* System Python 3.12 runs the generator (stdlib only). Python 3.13 (bundled OpenSSL 3.5.5) runs the replay
  tools (TLS 1.2 PSK needs `SSLContext.set_psk_*_callback`, new in 3.13).
* TLS peers and capture: see `g3_tls.json` `tools` (OpenSSL 3.0.13, GnuTLS 3.8.3, tshark/dumpcap 4.2.2).
* Differential cross-check only: our SCP80 encoder reproduces 49/49 AES-CBC/AES-CMAC command packets of the
  pySim-generated `pkg/gsm0348/testdata/vectors.json` (`tools/crosscheck_pysim_scp80.py`). This found
  one real issue that was fixed: an unused KIc/KID is sent as `00`. pySim calls SPI counter mode `11`
  "counter_must_be_lower"; TS 102 225 says "one higher".
* esp32-euicc: see section 7.

## 5. Replay tools (`replay/`)

Python >= 3.13, stdlib only, written from the vector files (no implementation code). Both take the peer
address and the PSK/identity as arguments:

```
replay_ras.py    --listen HOST:PORT --scenario g4:amdB_a1_nominal --psk '<identity>=<hex>' [--hint X] [--body exact|shape|auto] [--transcript f.jsonl]
replay_client.py --connect HOST:PORT --scenario g4:amdB_a1_nominal --identity '<identity>' --psk <hex> [--exact] [--transcript f.jsonl]
replay_ras.py --list                     # all scenarios
python3.13 replay/selftest.py            # every scenario, plus negative controls
```

Identities: plain text, `hex:<octets>` for opaque identities (any length up to OpenSSL's 256-octet limit),
or `@file` (the file's bytes). The RAS table is keyed by identity octets. Python's `ssl` limits these to UTF-8
without `00` (see G3); the RAS warns at start for identities it cannot receive and the client refuses them.
`--lab` fills in the lab identity/PSK from `g1_trigger.json`. The RAS checks the PSK identity in its PSK
callback (unknown identity = handshake failure), uses a fresh TLS context per connection (no resumption),
serves RAS steps byte-exact, checks card requests against `expect` (header names case-insensitive, any
order; bodies exact, or by shape with `--body shape` / `card_dependent_body`: TLV tags in order, all but the R-APDU contents exact), and writes a JSON-lines
transcript. The client compares RAS responses semantically by default (status code, X-Admin headers,
Content-Type, de-framed body) or byte-exact with `--exact`. Exit status: 0 pass, 1 fail, 2 not applicable
(connection refusal cannot be replayed by a listening server). Python's `ssl` cannot request
max_fragment_length, so MFL is covered by the G3 pcaps, not by the replay tools.

## 6. Open questions and spec issues

0. **Resume before any response** (G6 `drop_before_first_response`): Amendment B 3.5 applies resume mode "after
   valid requests have been exchanged". We read a completely sent first POST as enough; another reading needs a
   RAS response first (then the card starts a new session without `X-Admin-Resume`). The card cannot know
   whether the RAS received the POST, so a RAS should accept both: a resumed POST for a request it never saw
   is handled as a new session.
1. **Retry attempts**: Amendment B 3.7.4 gives a "retry counter" without saying whether it counts the first
   attempt; G6 `connect_refused_retry_exhausted` reads it as 1 + counter.
2. **Malformed template** (resolved after the cross-test): TS 102 226 5.2.2 reports a bad format found "while
   processing the command script" and aborts "at that point", so processing is sequential, not a pre-check. Missing
   end-of-contents: the complete command TLVs before it run, then `90 01 03` (G8 `malformed_ae_missing_eoc`:
   `AF 80 <GET STATUS R-APDU> 90 01 03 00 00`). A body that is no template: the first byte is an unknown tag,
   `AF 80 90 01 01 00 00`, indefinite because SGP.02 2.4.4.4 requires that form over HTTPS and the body has no
   length form to mirror. Still open: `malformed_ae_length_into_eoc` (`22 09` swallowing the `00 00`): three readings are accepted (02; 03; the 9-byte C-APDU run sequentially, its R-APDU, then 03).
3. **Missing X-Admin-Protocol** in a RAS response: not stated; we close.
4. **SGP.11 retry timer** `A5 03 00 00 10` is 1 second under the TS 102 223 semi-octet coding; probably 10 s was meant.
5. **Spec errata seen** (not filed): TS 103 481 C.2.2.3 `AE 02` (should be `AE 80`); TS 103 481 C.2.2.2
   referenced format followed by `22 LEN PRO_CMD`; TS 102 226 Annex B `globalplaform`; SGP.02/SGP.11 status
   lines without reason phrase and `Content-Type :`; SGP.11 Annex D HTTPS_CONTENT without body framing;
   Amendment B A.4 missing CRLF after `X-Admin-Resume: true`; SGP.11 SMS template TP-PID `96`.
6. **PUT KEY response** format for type `85` keys (KCV order and lengths) is not given by Amendment B; G7's
   `simulated_rapdu` is our assumption.

## 7. Independent card check: esp32-euicc

esp32-euicc (MIT, github.com/cyyself/esp32-euicc, commit `9267e7e42ca471064bc34b35bd32eb49de1e31cb`) is an
independently written eUICC whose card core runs on the host under `cargo test` (Rust 1.100.1 installed with
rustup into `~/.rustup`/`~/.cargo`, no sudo). It has SMS-PP SCP80 (AES/DES) and RFM/RAM in compact and expanded
format, but no SCP81 trigger, BIP/TLS or HTTP admin, and its TS.48 test profile has its own key set (KVN 2,
AES, `000102...0F`), so it cannot run the lab trigger itself. `tools/esp32_euicc_check.py` therefore builds
SMS-PP envelopes **with our own encoder** (`scp81lib`, the code that produced G1/G7) for that key set and the
USIM RFM TAR `B00140`, feeds them to the esp32-euicc card via a probe test added to the local checkout (its
vector runner, answers printed instead of compared), then deciphers and CMAC-checks the Proof of Receipt with
the OpenSSL CLI.

Result (2026-12-08): all 10 envelopes (9 scripts, one of them concatenated over 2 SMS) were accepted
(PoR status `00`, so its CC check and deciphering of our command packets passed; PoR CC verified by us,
computed over UDH `02 71 00` .. data as TS 31.115 says). The expanded responses agree with our definite
(`AB`) rules for: two case-3 commands (`AB 07 80 01 02 23 02 90 00`), case 2 last, case 4 + case 2 + case 3
(R-APDUs of the case 2/4 commands, then the last one's status), an error SW stopping the script
(`AB 07 80 01 01 23 02 6A 82`), and 20 commands in a concatenated packet (count `80 01 14`).

Difference (an esp32-euicc gap, not a vector problem; not filed upstream): it implements no TS 102 226
5.2.2 Bad format TLV. For an unknown tag, a length overrun, a C-APDU shorter than 4 bytes or a missing length,
it stops quietly and reports the commands run so far (`AB 07 80 01 01 23 02 90 00`) where TS 102 226 and
TS 103 481 TC2/TC4 require `AB 06 80 01 02 90 01 xx` (count including the bad TLV). So G5's bad-format cases
are checked against the TS 103 481 literals only.
