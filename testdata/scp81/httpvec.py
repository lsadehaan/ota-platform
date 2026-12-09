"""G4 (HTTP), G6 (resume) and G8 (negative) scenario vectors.

Sources: GP Amendment B v1.1.1 3.3.4, 3.4.1, 3.4.2, 3.5, 3.6, Annex A.1-A.4; SGP.02 v4.2 2.4.4.2-2.4.4.4;
SGP.11 v4.2.2 4.2.1.5/4.2.1.7 and Annex D HTTPS_CONTENT; ETSI TS 102 226 Annex B; RFC 9112 (framing).

Scenario format (consumed by replay/replay_ras.py and replay/replay_client.py, documented in PROVENANCE.md):
  steps[] in order, each one of
    {"from": "card", "kind": "request", "canonical": hex, "canonical_text": str, "expect": {...}}
    {"from": "ras",  "kind": "response", "bytes": hex, "text": str}
    {"from": "card", "kind": "close"}            card ends the session (TLS close_notify, then CLOSE CHANNEL)
    {"from": "net",  "kind": "drop", ...}        transport breakdown (G6)
    {"from": "card", "kind": "reconnect"}        new TCP + TLS handshake (G6)
"""
import expanded as E
from scp81lib import h, x, tlv

PROTO = "globalplatform-remote-admin/1.0"
CT_CMD = "application/vnd.globalplatform.card-content-mgt;version=1.0"
CT_RSP = "application/vnd.globalplatform.card-content-mgt-response;version=1.0"
CT_RFM_CMD = "application/vnd.etsi.scp.command-data;version=1.0"
CT_RFM_RSP = "application/vnd.etsi.scp.response-data;version=1.0"
CRLF = "\r\n"


def lab():
    from gen_vectors import LAB, LAB_AGENT_ID
    return {"host": LAB["http"]["host"], "agent_id": LAB_AGENT_ID, "uri": LAB["http"]["uri"],
            "isd_aid": LAB["card"]["isd_aid"]}


# --------------------------------------------------------------------------- framing
def chunked(body):
    """One data chunk + last-chunk (RFC 9112 7.1); chunk-size in lowercase hex."""
    if not body:
        return b"0\r\n\r\n"
    return ("%x" % len(body)).encode() + b"\r\n" + body + b"\r\n0\r\n\r\n"


def request(cfg, uri, body=None, status=None, resume=False, framing="chunked", content_type=CT_RSP):
    """Card POST per Amendment B 3.4.1 header order."""
    hd = ["POST %s HTTP/1.1" % uri, "Host: %s" % cfg["host"], "X-Admin-Protocol: %s" % PROTO,
          "X-Admin-From: %s" % cfg["agent_id"]]
    if body is not None:
        hd.append("Content-Type: %s" % content_type)
        if framing == "chunked":
            hd.append("Transfer-Encoding: chunked")
        else:
            hd.append("Content-Length: %d" % len(body))
    if status:
        hd.append("X-Admin-Script-Status: %s" % status)
    if resume:
        hd.append("X-Admin-Resume: true")
    head = (CRLF.join(hd) + CRLF + CRLF).encode()
    if body is None:
        payload = b""
    elif framing == "chunked":
        payload = chunked(body)
    else:
        payload = body
    expect = {
        "method": "POST", "uri": uri,
        "headers": {"host": cfg["host"], "x-admin-protocol": PROTO, "x-admin-from": cfg["agent_id"]},
        "forbidden_headers": [],
        "body": x(body) if body is not None else "",
        "body_framing": framing if body is not None else "none",
    }
    if body is not None:
        expect["headers"]["content-type"] = content_type
    else:
        expect["forbidden_headers"] += ["content-type", "content-length", "transfer-encoding"]
    if status:
        expect["headers"]["x-admin-script-status"] = status
    else:
        expect["forbidden_headers"].append("x-admin-script-status")
    if resume:
        expect["headers"]["x-admin-resume"] = "true"
    else:
        expect["forbidden_headers"].append("x-admin-resume")
    return {"from": "card", "kind": "request", "canonical": x(head + payload),
            "canonical_text": (head + payload).decode("latin-1") if body is None else head.decode() + "<body>",
            "expect": expect}


def response(status_line, headers, body=b"", framing="chunked", receive_only=False, note=None):
    hd = [status_line] + headers
    if body:
        if framing == "chunked":
            hd.append("Transfer-Encoding: chunked")
        elif framing == "content-length":
            hd.append("Content-Length: %d" % len(body))
    raw = (CRLF.join(hd) + CRLF + CRLF).encode()
    if body:
        raw += chunked(body) if framing == "chunked" else body
    st = {"from": "ras", "kind": "response", "bytes": x(raw), "text": (CRLF.join(hd) + CRLF + CRLF),
          "body": x(body), "body_framing": framing if body else "none"}
    if receive_only:
        st["receive_only"] = True
    if note:
        st["note"] = note
    return st


def r200(next_uri, body, ct=CT_CMD, target=None, framing="chunked", status_line="HTTP/1.1 200 OK",
         next_name="X-Admin-Next-URI", ct_sep=": ", **kw):
    hd = ["X-Admin-Protocol: %s" % PROTO]
    if next_uri:
        hd.append("%s: %s" % (next_name, next_uri))
    hd.append("Content-Type%s%s" % (ct_sep, ct))
    if target:
        hd.append("X-Admin-Targeted-Application: %s" % target)
    return response(status_line, hd, body, framing, **kw)


def r204(next_uri=None, status_line="HTTP/1.1 204 No Content"):
    hd = ["X-Admin-Protocol: %s" % PROTO]
    if next_uri:
        hd.append("X-Admin-Next-URI: %s" % next_uri)
    return response(status_line, hd)


# --------------------------------------------------------------------------- scripts (simulated card answers)
GET_STATUS_ISD = "80 F2 80 00 02 4F 00 00"          # GP CS 11.4: ISD, legacy response format


def get_status_script():
    return E.script(False, [E.capdu(GET_STATUS_ISD)])


def get_status_response(isd_aid):
    aid = h(isd_aid)
    rapdu = bytes([len(aid)]) + aid + h("0F 9E") + h("90 00")       # simulated: SECURED, privileges 9E
    return bytes([0xAF, 0x80]) + tlv(0x23, rapdu) + b"\x00\x00"


# File-system commands only go to an RFM application (ETSI command-data content type, TS 102 226 Annex B);
# a GP ISD (GP content type) answers 6D00/6E00 to them. Scripts for the ISD therefore use GET STATUS.
RFM_SELECT_MF_SCRIPT = E.script(False, [E.capdu("00 A4 00 0C 02 3F 00")])
RFM_SELECT_MF_RESPONSE = h("AF 80 23 02 90 00 00 00")
ISD_SCRIPT = get_status_script()


def isd_response():
    """The card's answer to ISD_SCRIPT, simulated (card_dependent_body)."""
    return get_status_response(lab()["isd_aid"])


def card_close(note="no further POST; TLS close_notify then CLOSE CHANNEL (Amendment B 3.3.3/3.3.4)"):
    return {"from": "card", "kind": "close", "note": note}


def scenario(name, source, steps, profile="gp_amdB", note=None, card_dependent_body=False, **extra):
    # a card POST carrying the simulated GET STATUS answer: its R-APDU data depends on the card
    sim = x(isd_response())
    for st in steps:
        for o in [st] + st.get("options", []):
            if o.get("kind") == "request" and o["expect"].get("body") == sim:
                card_dependent_body = True
    s = {"name": name, "source": source, "profile": profile}
    if note:
        s["note"] = note
    if card_dependent_body:
        s["card_dependent_body"] = True
    s.update(extra)
    s["steps"] = steps
    return s


# =========================================================================== G4
def g4():
    from gen_vectors import doc
    c = lab()
    U = c["uri"]
    U2 = U + "?cmd=2"
    U3 = U + "?cmd=3"
    gs = get_status_script()
    gsr = get_status_response(c["isd_aid"])
    isd_target = "//aid/%s/%s" % (c["isd_aid"][:10], c["isd_aid"][10:])
    sc = []
    A = "GP Amendment B v1.1.1 "
    sc.append(scenario("amdB_a1_nominal", A + "Annex A.1 (Content-Length framing) resolved with lab host/URI/agent ID", [
        request(c, U),
        r200(U2, gs, framing="content-length"),
        request(c, U2, gsr, status="ok", framing="content-length"),
        r204(),
        card_close(),
    ], card_dependent_body=True, note="command: GET STATUS (ISD); the card's R-APDU is simulated"))
    sc.append(scenario("amdB_a1_nominal_chunked", A + "3.4.1/3.4.2 + SGP.02 2.4.4.2-3 (chunked both ways)", [
        request(c, U),
        r200(U2, gs),
        request(c, U2, gsr, status="ok"),
        r204(),
        card_close(),
    ], card_dependent_body=True))
    sc.append(scenario("amdB_a2_targeted_application", A + "Annex A.2 / 3.6 (X-Admin-Targeted-Application = lab ISD)", [
        request(c, U),
        r200(U2, ISD_SCRIPT, target=isd_target),
        request(c, U2, isd_response(), status="ok"),
        r204(),
        card_close(),
    ], note="targets the lab ISD explicitly: starts a new command session (3.6) but the same SD handles it"))
    sc.append(scenario("amdB_a3_security_error", A + "Annex A.3 (targeted SD cannot verify the secured script)", [
        request(c, U),
        r200(U2, ISD_SCRIPT, target="//aid/A000000018/0001"),
        {"from": "card", "kind": "either", "options": [
            request(c, U2, None, status="security-error"),
            request(c, U2, None, status="unknown-application")],
         "note": "security-error needs an SD with AID A000000018 0001 and its own key set that rejects the script; "
                 "a card without that SD answers unknown-application (Amendment B 3.4.1), which is also correct"},
        r204(),
        card_close(),
    ], requires_card_setup="security-error only with an SD A000000018 0001 that has its own key set; otherwise unknown-application"))
    sc.append(scenario("unknown_application", A + "3.4.1 (X-Admin-Script-Status: unknown-application, no response string)", [
        request(c, U),
        r200(U2, ISD_SCRIPT, target="//aid/A000000018/0001"),
        request(c, U2, None, status="unknown-application"),
        r204(),
        card_close(),
    ]))
    sc.append(scenario("amdB_a4_resume_request", A + "Annex A.4 (first POST of a resumed session)", [
        request(c, U3, None, resume=True),
        r204(),
        card_close(),
    ], tests="ras",
        note="A.4 prints 'X-Admin-Resume: true' without CRLF; we send the CRLF. This is a single-message fragment a freshly "
             "triggered card never produces (it tests a RAS via replay_client); full resume flows are in G6."))
    sc.append(scenario("sgp11_https_session_chunked", "SGP.11 v4.2.2 4.2.1.5 + TC.TP.HTTPS.3 + 4.2.1.7 (lab values; chunked both ways)", [
        request(c, U),
        r200(U, E.script(False, [E.capdu(GET_STATUS_ISD)])),
        request(c, U, gsr, status="ok"),
        r204(),
        card_close(),
    ], profile="sgp02", card_dependent_body=True,
        note="SGP.11 reuses the same URI (#X_ADMIN_NEXT_URI = /gsma/adminagent); here the lab URI"))
    sc.append(scenario("intermediate_204_next_uri", "SGP.02 2.4.4.3 (204 + X-Admin-Next-URI: POST again with no body)", [
        request(c, U),
        r204(U2),
        request(c, U2),
        r200(U3, ISD_SCRIPT),
        request(c, U3, isd_response(), status="ok"),
        r204(),
        card_close(),
    ], profile="sgp02", note="the POST after an intermediate 204 has no Content-Type, no X-Admin-Script-Status and no body"))
    sc.append(scenario("final_200_without_next_uri", A + "3.4.2 (200 with body but no Next-URI: run it, do not reply, close)", [
        request(c, U),
        r200(None, ISD_SCRIPT),
        card_close("card executes the script, sends no response string, closes the session"),
    ]))
    sc.append(scenario("two_command_sessions", A + "3.6 (Content-Type / targeted application change starts a new command session)", [
        request(c, U),
        r200(U2, ISD_SCRIPT),
        request(c, U2, isd_response(), status="ok"),
        r200(U3, ISD_SCRIPT, target=isd_target),
        request(c, U3, isd_response(), status="ok"),
        r204(),
        card_close(),
    ]))
    sc.append(scenario("rfm_content_types", "ETSI TS 102 226 Annex B (informative) RFM content types", [
        request(c, U),
        r200(U2, RFM_SELECT_MF_SCRIPT, ct=CT_RFM_CMD, target="//aid/A000000087/1002FFFFFFFF89B00120"),
        request(c, U2, RFM_SELECT_MF_RESPONSE, status="ok", content_type=CT_RFM_RSP),
        r204(),
        card_close(),
    ], requires_card_setup="an RFM application; the AID A000000087 1002FFFFFFFF89B00120 is a lab placeholder",
        note="TS 102 226 Annex B prints 'globalplaform-remote-admin/1.0' (typo) in one POST; we use the GP value"))
    # ---- tolerant-receive variants (card must accept; never sent by our RAS)
    tol = [
        ("rx_status_line_without_reason", "SGP.02 2.4.4.3 literal 'HTTP/1.1 200' (no SP, no reason phrase)",
         r200(U2, ISD_SCRIPT, status_line="HTTP/1.1 200", receive_only=True)),
        ("rx_status_line_trailing_space", "RFC 9112 4: status-line with empty reason phrase keeps the SP",
         r200(U2, ISD_SCRIPT, status_line="HTTP/1.1 200 ", receive_only=True)),
        ("rx_content_type_space_before_colon", "SGP.02 2.4.4.3 literal 'Content-Type :'",
         r200(U2, ISD_SCRIPT, ct_sep=" : ", receive_only=True)),
        ("rx_scws_next_uri", A + "3.4.2 (SCWS-Next-URI replaces X-Admin-Next-URI)",
         r200(U2, ISD_SCRIPT, next_name="SCWS-Next-URI", receive_only=True)),
        ("rx_lowercase_header_names", "RFC 9110 5.1 (field names are case-insensitive)",
         response("HTTP/1.1 200 OK", ["x-admin-protocol: " + PROTO, "x-admin-next-uri: " + U2,
                                      "content-type: " + CT_CMD], ISD_SCRIPT, receive_only=True)),
        ("rx_canonicalised_header_names", "Go net/http canonical form (X-Admin-Next-Uri)",
         response("HTTP/1.1 200 OK", ["X-Admin-Protocol: " + PROTO, "X-Admin-Next-Uri: " + U2,
                                      "Content-Type: " + CT_CMD], ISD_SCRIPT, receive_only=True)),
        ("rx_content_length_framing", A + "3.4.2 (Content-Length instead of chunked)",
         r200(U2, ISD_SCRIPT, framing="content-length", receive_only=True)),
        ("rx_multi_chunk", "RFC 9112 7.1 (body split over several chunks with a chunk extension)",
         dict(r200(U2, ISD_SCRIPT, receive_only=True),
              bytes=x(("HTTP/1.1 200 OK\r\nX-Admin-Protocol: %s\r\nX-Admin-Next-URI: %s\r\nContent-Type: %s\r\n"
                       "Transfer-Encoding: chunked\r\n\r\n" % (PROTO, U2, CT_CMD)).encode()
                      + b"3;ext=1\r\n" + ISD_SCRIPT[:3] + b"\r\n" + ("%x" % (len(ISD_SCRIPT) - 3)).encode()
                      + b"\r\n" + ISD_SCRIPT[3:] + b"\r\n0\r\n\r\n"))),
    ]
    optional = {"rx_status_line_without_reason", "rx_content_type_space_before_colon"}
    for nm, src, st in tol:
        if nm in optional:
            extra = dict(tolerance="optional",
                         note="receive-only, optional: SGP.02 2.4.4.3 prints this form, but also says the response SHALL "
                              "strictly follow Amendment B, whose 3.4.2 prints 'HTTP/1.1 200 OK' / 'Content-Type:'. A card "
                              "that rejects it is not wrong; ours accepts it. Our RAS never sends it")
        else:
            extra = dict(tolerance="required",
                         note="receive-only: the card must accept this RAS response (HTTP or Amendment B rule); our RAS never sends it")
        sc.append(scenario(nm, src, [request(c, U), st, request(c, U2, isd_response(), status="ok"), r204(), card_close()],
                           receive_only=True, **extra))
    sgp11_literal = ("HTTP/1.1 200\r\nX-Admin-Protocol: %s\r\nContent-Type: %s\r\nX-Admin-Next-URI: /gsma/adminagent\r\n\r\n"
                     % (PROTO, CT_CMD)).encode() + gs
    return doc("G4", "Plaintext HTTP message sequences (inside TLS)", [
        "GP Amendment B v1.1.1 3.3.4, 3.4.1, 3.4.2, 3.6, Annex A.1-A.4", "SGP.02 v4.2 2.4.4.2-2.4.4.4",
        "SGP.11 v4.2.2 4.2.1.5, 4.2.1.7, TC.TP.HTTPS.3, Annex B (ASCII constants), Annex D HTTPS_CONTENT",
        "ETSI TS 102 226 V17.0.0 Annex B", "RFC 9110 / RFC 9112"], [],
        lab_config=c,
        header_order_note="canonical requests follow the Amendment B 3.4.1 order; receivers must not depend on order or name case",
        sgp11_https_content_literal={"bytes": x(sgp11_literal), "note": "SGP.11 Annex D HTTPS_CONTENT as printed: no Content-Length and no chunked framing (undelimited body); informative only, not replayable"},
        scenarios=sc)


# =========================================================================== G6
def g6():
    from gen_vectors import doc
    c = lab()
    U, U2, U3 = c["uri"], c["uri"] + "?cmd=2", c["uri"] + "?cmd=3"
    sc = []
    B = "GP Amendment B v1.1.1 3.5"
    s1 = r200(U2, ISD_SCRIPT)
    sc.append(scenario("drop_after_complete_script", B + " (complete script received before the breakdown)", [
        request(c, U), s1,
        {"from": "net", "kind": "drop", "when": "after the RAS response was completely received"},
        {"from": "card", "kind": "execute_script", "note": "card executes the script it already has"},
        {"from": "card", "kind": "reconnect", "note": "new OPEN CHANNEL + TLS handshake after the retry delay"},
        request(c, U2, isd_response(), status="ok", resume=True),
        r204(), card_close(),
    ], expected_server_behaviour="accept the resumed POST on the Next-URI and continue (or restart from the beginning)"))
    def cut(msg_hex, where):
        """partial_bytes: in the middle of the body ('body') or of the header block ('headers')."""
        m = h(msg_hex)
        body_at = m.find(b"\r\n\r\n") + 4
        return body_at + (len(m) - body_at) // 2 if where == "body" else body_at // 2

    req2 = request(c, U2, isd_response(), status="ok")
    for where, suffix in (("body", ""), ("headers", "_in_headers")):
        sc.append(scenario("drop_mid_script" + suffix, B + " (breakdown while the script was being received: %s)" % where, [
            request(c, U),
            dict(s1, partial_bytes=cut(s1["bytes"], where),
                 note="RAS sends the response up to the middle of its %s, then the link drops" % where),
            {"from": "net", "kind": "drop", "when": "after partial_bytes of the RAS response"},
            {"from": "card", "kind": "reconnect"},
            request(c, U, None, resume=True),
            r200(U2, ISD_SCRIPT),
            request(c, U2, isd_response(), status="ok"),
            r204(), card_close(),
        ], expected_server_behaviour="the repeated first request carries X-Admin-Resume: true; the RAS resends the script",
            note="the card repeats its last request (the initial POST) with X-Admin-Resume: true; the header is not used in later POSTs"))
        sc.append(scenario("drop_mid_response" + suffix, B + " (breakdown while the card was sending its response string: %s)" % where, [
            request(c, U), s1,
            dict(req2, partial_bytes=cut(req2["canonical"], where)),
            {"from": "net", "kind": "drop", "when": "after partial_bytes of the card request"},
            {"from": "card", "kind": "reconnect"},
            request(c, U2, isd_response(), status="ok", resume=True),
            r204(), card_close(),
        ], expected_server_behaviour="treat the resumed POST as the response to the script it sent; do not resend the script"))
    sc.append(scenario("drop_before_first_response", B + " (breakdown after the first POST, nothing received)", [
        request(c, U),
        {"from": "net", "kind": "drop", "when": "before any RAS response byte"},
        {"from": "card", "kind": "reconnect"},
        request(c, U, None, resume=True),
        r204(), card_close(),
    ], open_question=True,
        note="our reading: the first POST was sent completely, so 'valid requests have been exchanged' (Amendment B 3.5) "
             "and the resume mode applies. Another reading requires a RAS response first; then the card would start a "
             "new session (first POST without X-Admin-Resume). A RAS should accept both"))
    sc.append(scenario("tls_failure_no_retry", B + " (PSK TLS establishment fails for security reasons: discard immediately)", [
        {"from": "card", "kind": "tls_handshake", "result": "fatal alert from the RAS (unknown_psk_identity / decrypt_error / bad_record_mac)"},
        card_close("no retry, no resume: the administration session is discarded"),
    ], expected_card_behaviour={"tls_attempts": 1}, see_also="G8 tls_unknown_identity / tls_wrong_psk pcaps"))
    sc.append(scenario("connect_refused_retry_exhausted", B + " + 3.7.4 (retry counter from the trigger, here 2, delay 1 s)", [
        {"from": "net", "kind": "refuse", "count": "all"},
        card_close("session abandoned after the retries are exhausted"),
    ], expected_card_behaviour={"connection_attempts": 3, "reading": "1 initial attempt + retry counter (2); open question, see PROVENANCE.md",
                                "min_delay_between_attempts_s": 1}, trigger="G1 sgp11_open_scp81_with_retry"))
    return doc("G6", "Communication breakdown and resume", [
        "GP Amendment B v1.1.1 3.4.1 (X-Admin-Resume), 3.5, 3.7.4, Annex A.4", "SGP.02 v4.2 2.4.4.5"], [],
        lab_config=c, scenarios=sc)


# =========================================================================== G8
def g8():
    from gen_vectors import doc
    c = lab()
    U, U2 = c["uri"], c["uri"] + "?cmd=2"
    sc = []
    A = "GP Amendment B v1.1.1 "
    sc.append(scenario("inconsistent_content_type", A + "3.4.2 (Content-Type inconsistent with X-Admin-Protocol: close)", [
        request(c, U),
        r200(U2, ISD_SCRIPT, ct="text/html"),
        card_close("card closes the session without executing the body or posting again"),
    ]))
    sc.append(scenario("missing_x_admin_protocol", A + "3.4.2 (X-Admin-Protocol is mandatory in every response)", [
        request(c, U),
        response("HTTP/1.1 200 OK", ["X-Admin-Next-URI: " + U2, "Content-Type: " + CT_CMD], ISD_SCRIPT),
        card_close("our reading: a response without X-Admin-Protocol is not an admin response; close"),
    ], open_question=True))
    for code, reason in ((400, "Bad Request"), (404, "Not Found"), (500, "Internal Server Error"), (503, "Service Unavailable")):
        sc.append(scenario("http_%d_mid_session" % code, A + "3.4.2 (error status: the SD closes the administration session)", [
            request(c, U),
            r200(U2, ISD_SCRIPT),
            request(c, U2, isd_response(), status="ok"),
            response("HTTP/1.1 %d %s" % (code, reason), ["X-Admin-Protocol: " + PROTO, "Content-Length: 0"], b"", framing="none"),
            card_close("no retry and no resume: an HTTP error is not a communication breakdown"),
        ]))
    sc.append(scenario("ras_rejects_unexpected_uri", A + "3.4.2 (server could not process the POST: error status)", [
        dict(request(c, "/unexpected"), note="card side of this scenario is synthetic: used to test the RAS"),
        response("HTTP/1.1 400 Bad Request", ["X-Admin-Protocol: " + PROTO, "Content-Length: 0"], b"", framing="none"),
        card_close(),
    ], tests="ras"))
    bad_tag = bytes([0xAE, 0x80]) + h("A0 01 00") + b"\x00\x00"
    sc.append(scenario("malformed_ae_unknown_tag", "TS 102 226 5.2.2 (Bad format TLV inside AE)", [
        request(c, U),
        r200(U2, bad_tag),
        request(c, U2, h("AF 80 90 01 01 00 00"), status="ok"),
        r204(), card_close(),
    ]))
    bad_len = bytes([0xAE, 0x80]) + h("22 0F 00 A4 00 0C 02 3F 00") + b"\x00\x00"
    sc.append(scenario("malformed_ae_length_overrun", "TS 102 226 5.2.2 (length of Command TLV exceeding end of the template)", [
        request(c, U),
        r200(U2, bad_len),
        request(c, U2, h("AF 80 90 01 02 00 00"), status="ok"),
        r204(), card_close(),
    ], note="C-APDU length 0F exceeds every remaining byte (including the end-of-contents), as in TS 103 481 TC4"))
    into_eoc = bytes([0xAE, 0x80]) + h("22 09 00 A4 00 0C 02 3F 00") + b"\x00\x00"
    sc.append(scenario("malformed_ae_length_into_eoc", "TS 102 226 5.2.1.0 table 5.2a + 5.2.2", [
        request(c, U),
        r200(U2, into_eoc),
        {"from": "card", "kind": "either", "on_close": "end", "options": [
            request(c, U2, h("AF 80 90 01 02 00 00"), status="ok"),
            request(c, U2, h("AF 80 90 01 03 00 00"), status="ok"),
            request(c, U2, h("AF 80 23 02 67 00 90 01 03 00 00"), status="ok"),
            card_close("closing the session is also acceptable")],
         "note": "open question: length 09 covers the final 00 00. Stripping the end-of-contents first gives a "
                 "length overrun (02). A BER parser finds no end-of-contents (03); processed sequentially as in "
                 "malformed_ae_missing_eoc (TS 102 226 5.2.2), the 9-byte C-APDU (Lc 02 and 2 more bytes) runs "
                 "first and is refused by the card (6700 on the telco-lab card; the SW is card-dependent), then 03"},
        r204(), card_close(),
    ], open_question=True, card_dependent_body=True))
    no_eoc = bytes([0xAE, 0x80]) + tlv(0x22, h(GET_STATUS_ISD))
    gs_rapdu = isd_response()[2:-2]                                  # 23 L <GET STATUS R-APDU>
    sc.append(scenario("malformed_ae_missing_eoc", "TS 102 226 5.2.1.0 table 5.2a + 5.2.2 (end-of-contents missing)", [
        request(c, U),
        r200(U2, no_eoc),
        request(c, U2, bytes([0xAF, 0x80]) + gs_rapdu + h("90 01 03 00 00"), status="ok"),
        r204(), card_close(),
    ], card_dependent_body=True,
        note="TS 102 226 5.2.2: a bad format is found 'while processing the command script' and processing is "
             "'aborted at that point', so it is sequential: the complete GET STATUS TLV before the defect runs, then "
             "the missing end-of-contents gives Bad format 03 (the count, in AB, would include it)"))
    sc.append(scenario("malformed_not_expanded", "Amendment B 3.4.2 / TS 102 226 5.2 (body is not an AE/AA template)", [
        request(c, U),
        r200(U2, h("00 A4 00 0C 02 3F 00")),
        request(c, U2, h("AF 80 90 01 01 00 00"), status="ok"),
        r204(), card_close(),
    ], note="the first byte 00 is an unknown tag: Bad format 01, nothing executed. A body that is no template has no "
            "length form to mirror, so the answer uses the indefinite form SGP.02 2.4.4.4 requires over HTTPS"))
    tls = [
        {"name": "tls_unknown_identity", "source": "RFC 4279 2 + Amendment B 3.5",
         "expect": "RAS aborts with alert unknown_psk_identity (115) or decrypt_error/handshake_failure; card does not retry",
         "pcap": "pcap/g8_unknown_identity_py313.pcapng"},
        {"name": "tls_wrong_psk", "source": "RFC 4279 + RFC 5246 7.4.9",
         "expect": "Finished verification fails: decrypt_error (51) or bad_record_mac (20); card does not retry",
         "pcap": "pcap/g8_wrong_psk_gnutls.pcapng"},
        {"name": "tls11_server_hello", "source": "SGP.11 v4.2.2 (TLS_1_1_SERVER_HELLO -> TLS_ALERT_PROTOCOL_VERSION) + SGP.02 2.4.4.1",
         "expect": "card (client) answers a TLS 1.1 ServerHello with alert level 02 description 46 (protocol_version)",
         "alert_record_plaintext": "15030300020246", "pcap": "pcap/g8_tls11_server_hello.pcapng"},
        {"name": "tls_session_resumption_offer", "source": "SGP.11 Annex H (ClientHello session id length 00) / RFC 5246 7.4.1.2",
         "expect": "the card's ClientHello carries an empty session_id and no session_ticket; if a client offers a session the RAS performs a full handshake",
         "pcap": "pcap/g8_resumption_attempt.pcapng"},
        {"name": "tls_unknown_opaque_identity_binary", "source": "RFC 4279 2 (identity is opaque<0..2^16-1>)",
         "expect": "server holding a 74-octet binary identity rejects the same identity with its last octet changed; "
                   "GnuTLS answers bad_record_mac (20) rather than unknown_psk_identity (it hides which identities exist)",
         "pcap": "pcap/g8_opaque74_binary_unknown_gnutls.pcapng"},
        {"name": "tls_unknown_opaque_identity_length", "source": "RFC 4279 2",
         "expect": "server holding a 128-octet identity rejects its first 74 octets (no prefix matching): alert unknown_psk_identity (115)",
         "pcap": "pcap/g8_opaque128_text_unknown_py313.pcapng"},
    ]
    return doc("G8", "Negative cases", [
        "GP Amendment B v1.1.1 3.4.2, 3.5", "ETSI TS 102 226 V17.0.0 5.2", "SGP.11 v4.2.2 Annex H",
        "SGP.02 v4.2 2.4.4.1", "RFC 4279, RFC 5246"], [],
        lab_config=c, scenarios=sc, tls_cases=tls)
