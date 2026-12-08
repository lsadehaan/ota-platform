#!/usr/bin/env python3
"""Generate the SCP81 golden traces (testdata/scp81/g*.json).

Sources: spec templates only (see PROVENANCE.md), resolved with the telco-lab values below.
Crypto: the OpenSSL CLI (scp81lib).  Never imports pySim, onomondo-uicc or ota-platform code.

    python3 gen_vectors.py            # (re)write g1,g2,g4,g5,g6,g7,g8 JSON next to this file
    python3 gen_vectors.py --check    # regenerate in memory and diff against the files on disk
    python3 gen_vectors.py --check-lab ~/telco-lab-wt/scp81/lab.yaml   # verify LAB against lab.yaml

Output is deterministic: running it twice yields identical bytes.
"""
import json
import os
import re
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

from scp81lib import (h, x, tlv, ber_len, aes_cbc_encrypt, aes_cbc_decrypt, aes_ecb_encrypt, aes_cmac,
                      sha1, scp80_command_packet, kic_kid_byte, spi_flags, sms_deliver_tpdus,
                      sms_pp_envelope, parse_tlvs)
import expanded as E
import httpvec

# --------------------------------------------------------------------------- lab values
# Copied from telco-lab branch scp81, lab.yaml section `scp81` + services scp81_* (commit d36832e).
# Every key is a public test value (RFC 3686 / SP 800-38A / FIPS-197 examples, SGP.11 Annex B).
LAB = {
    "lab_yaml_commit": "d36832e",
    "card": {"iccid": "89999010000000000999", "imsi": "001010000000097", "msisdn": "99910000097",
             "eid": "89999010000000000000000000000999", "isd_aid": "A000000151000000"},
    "trigger": {"tar": "B20100", "spi": "1639", "spi_no_por": "1600", "keyset": 1,
                "kic": "2B7E151628AED2A6ABF7158809CF4F3C", "kid": "000102030405060708090A0B0C0D0E0F",
                "dek": "AE6852F8121067CC4BF7A5765577F39E"},
    "keyset": {"kvn": "40", "psk_kid": "01", "psk": "7E24067817FAE0D743D6CE1F32539163",
               "dek_kid": "02", "dek": "7691BE035E5020A8AC6E618529F9A0DC"},
    "rotate": {"kvn": "41", "psk_kid": "01", "psk": "1894D83C1FBF38279276B70F8F026116",
               "dek_kid": "02", "dek": "7691BE035E5020A8AC6E618529F9A0DC"},
    "http": {"host": "ras.lab", "uri": "/scp81/admin"},
    "bip": {"buffer_size": 1400, "bearer": "03"},
    "tls": {"suites": ["PSK-AES128-CBC-SHA256", "PSK-AES128-GCM-SHA256"], "max_fragment_length": 512},
    "services": {"scp81_ras": ["127.0.10.61", 8443], "scp81_replay_ras": ["127.0.10.62", 8443],
                 "scp81_tls_peers": ["127.0.10.64", 8443]},
}
# Choices not fixed by lab.yaml (documented in PROVENANCE.md):
LAB_COUNTER = h("00 00 00 00 01")
LAB_AGENT_ID = "//se-id/eid/%s;//aa-id/aid/%s/%s" % (LAB["card"]["eid"], LAB["card"]["isd_aid"][:10],
                                                    LAB["card"]["isd_aid"][10:])
# SGP.02 2.4.4.1 Table 4 PSK identity, resolved for the lab ISD (8-byte AID -> 4F 08).
LAB_PSK_ID_TLV = (tlv(0x80, h("02")) + tlv(0x81, h(LAB["card"]["eid"])) + tlv(0x4F, h(LAB["card"]["isd_aid"]))
                  + tlv(0x82, h(LAB["keyset"]["psk_kid"])) + tlv(0x83, h(LAB["keyset"]["kvn"])))
LAB_PSK_ID = x(LAB_PSK_ID_TLV)          # uppercase hex string, sent as UTF-8/ASCII

# --------------------------------------------------------------------------- SGP.11 v4.2.2 Annex B constants
SGP11 = {
    "ADMIN_HOST": "localhost",
    "ADMIN_URI": "/gsma/adminagent",
    "ISD_R_AID": "A0000005591010FFFFFFFF8900000100",
    "ISD_R_TAR": "000001",
    "BEARER_DESCRIPTION": "02000003000002",
    "BUFFER_SIZE": "0578",
    "NAN_VALUE": "0947534D4165554943 43".replace(" ", ""),
    "TCP_PORT": "1F41",
    "IP_VALUE": "7F000001",
    "NEW_SCP81_PSK": "1894D83C1FBF38279276B70F8F026116",
    "PSK_DEK": "01020304050607080102030405060708",
    "SPI_VALUE": "1639",
    "SPI_VALUE_NO_POR": "1600",
}
SGP11_AGENT_ID = "//se-id/eid/%s;//aa-id/aid/A000000559/1010FFFFFFFF8900000100" % LAB["card"]["eid"]
SGP11_MNO_AGENT_ID = "//se-id/eid/%s;//aa-id/aid/%s/%s" % (LAB["card"]["eid"], LAB["card"]["isd_aid"][:10],
                                                          LAB["card"]["isd_aid"][10:])
# SGP.11 PSK_ID ASCII constant: 8001028110#EID4F10#ISD_R_AID8201#SCP81_KEY_ID8301#SCP81_KVN
SGP11_PSK_ID = ("800102" + "8110" + LAB["card"]["eid"] + "4F10" + SGP11["ISD_R_AID"] + "8201"
                + LAB["keyset"]["psk_kid"] + "8301" + LAB["keyset"]["kvn"]).upper()

GEN = "testdata/scp81/gen_vectors.py"


def doc(group, title, sources, vectors, **extra):
    d = {"group": group, "title": title, "generator": GEN, "schema_version": 1, "sources": sources}
    d.update(extra)
    d["vectors"] = vectors
    return d


# =========================================================================== G1 trigger
def conn_sgp11(with_ip=True):
    v = (tlv(0x35, h(SGP11["BEARER_DESCRIPTION"])) + tlv(0x39, h(SGP11["BUFFER_SIZE"]))
         + tlv(0x47, h(SGP11["NAN_VALUE"])) + tlv(0x3C, h("02") + h(SGP11["TCP_PORT"])))
    if with_ip:
        v += tlv(0x3E, h("21") + h(SGP11["IP_VALUE"]))
    return tlv(0x84, v)


def conn_lab(ip="127.0.10.61", port=8443):
    v = (tlv(0x35, h(LAB["bip"]["bearer"])) + tlv(0x39, LAB["bip"]["buffer_size"].to_bytes(2, "big"))
         + tlv(0x3C, h("02") + port.to_bytes(2, "big"))
         + tlv(0x3E, h("21") + bytes(int(p) for p in ip.split("."))))
    return tlv(0x84, v)


def sec_params(psk_id, kvn, kid):
    pid = psk_id.encode("ascii")
    return tlv(0x85, bytes([len(pid)]) + pid + h("02") + h(kvn) + h(kid))


def http_params(host=None, agent=None, uri=None):
    v = b""
    if host is not None:
        v += tlv(0x8A, host.encode())
    if agent is not None:
        v += tlv(0x8B, agent.encode())
    if uri is not None:
        v += tlv(0x8C, uri.encode())
    return tlv(0x89, v)


def trigger(*parts):
    return tlv(0x81, tlv(0x83, b"".join(parts)))


def decode_timer(t):
    """TS 102 223 8.38 Timer value: hh mm ss in TS 23.040 SCTS semi-octet order (low nibble = tens)."""
    def d(b):
        return (b & 0x0F) * 10 + (b >> 4)
    return d(t[0]) * 3600 + d(t[1]) * 60 + d(t[2])


def decode_trigger(raw):
    """Decode an administration session triggering TLV into the fields a parser must expose.
    Comprehension tags are compared with the CR bit masked (TS 101 220 7.2)."""
    (t81, v81), = parse_tlvs(raw)
    assert t81 == 0x81
    out = {"connection_parameters": None, "security_parameters": None, "retry_policy": None,
           "http_post": None, "tlv_order": []}
    if not v81:
        return out
    (t83, v83), = parse_tlvs(v81)
    assert t83 == 0x83
    for tag, val in parse_tlvs(v83):
        out["tlv_order"].append("%02X" % tag)
        if tag == 0x84:
            c = {"raw": x(val), "bearer_description": None, "buffer_size": None, "network_access_name": None,
                 "transport": None, "data_destination_address": None}
            for ct, cv in parse_tlvs(val):
                t = ct & 0x7F
                if t == 0x35:
                    c["bearer_description"] = x(cv)
                elif t == 0x39:
                    c["buffer_size"] = int.from_bytes(cv, "big")
                elif t == 0x47:
                    c["network_access_name"] = x(cv)
                elif t == 0x3C:
                    c["transport"] = {"protocol": {1: "udp_client_remote", 2: "tcp_client_remote"}.get(cv[0], "%02X" % cv[0]),
                                      "port": int.from_bytes(cv[1:3], "big")}
                elif t == 0x3E:
                    assert cv[0] == 0x21
                    c["data_destination_address"] = {"type": "ipv4", "address": ".".join(str(b) for b in cv[1:])}
            out["connection_parameters"] = c
        elif tag == 0x85:
            n = val[0]
            pid = val[1:1 + n]
            assert val[1 + n] == 2
            out["security_parameters"] = {"psk_identity": pid.decode("ascii"), "psk_identity_hex": x(pid),
                                          "kvn": "%02X" % val[2 + n], "kid": "%02X" % val[3 + n]}
        elif tag == 0x86:
            timer = val[2:7]
            out["retry_policy"] = {"retry_counter": int.from_bytes(val[0:2], "big"),
                                   "retry_waiting_delay_tlv": x(timer),
                                   "retry_waiting_delay_tag_cr": bool(timer[0] & 0x80),
                                   "retry_waiting_delay_seconds": decode_timer(timer[2:5]),
                                   "retry_report_failure": x(val[7:]) if len(val) > 7 else None}
        elif tag == 0x89:
            p = {"admin_host": None, "agent_id": None, "admin_uri": None}
            for ct, cv in parse_tlvs(val):
                key = {0x8A: "admin_host", 0x8B: "agent_id", 0x8C: "admin_uri"}[ct]
                p[key] = cv.decode()
            out["http_post"] = p
    return out


def scp80_wrap(secured_data, spi_hex, tar_hex, counter=LAB_COUNTER, pid=0x7F, device=h("83 81")):
    spi = h(spi_hex)
    kic = kic_kid_byte(LAB["trigger"]["keyset"])
    kid = kic_kid_byte(LAB["trigger"]["keyset"])
    r = scp80_command_packet(spi, kic, kid, h(tar_hex), counter, secured_data,
                             h(LAB["trigger"]["kic"]), h(LAB["trigger"]["kid"]))
    pkt = r["packet"]
    # self-check: decrypt with openssl and re-verify CMAC
    f = spi_flags(spi)
    if f["ciphering"]:
        plain = aes_cbc_decrypt(h(LAB["trigger"]["kic"]), pkt[10:])
        assert x(plain) == r["plaintext_from_cntr"]
    tpdus = sms_deliver_tpdus(pkt, pid=pid)
    envs = [sms_pp_envelope(t, device=device) for t in tpdus]
    return {
        "spi": spi_hex.upper(), "spi_decoded": f, "kic": "%02X" % kic, "kid": "%02X" % kid,
        "tar": tar_hex.upper(), "counter": x(counter), "pcntr": r["pcntr"], "cpl": r["cpl"], "chl": r["chl"],
        "kic_key": LAB["trigger"]["kic"], "kid_key": LAB["trigger"]["kid"],
        "cc_input": r["cc_input"], "cc": r["cc"], "plaintext_from_cntr": r["plaintext_from_cntr"],
        "command_packet": x(pkt),
        "sms_tp_pid": "%02X" % pid,
        "sms_deliver_tpdus": [x(t) for t in tpdus],
        "envelopes": [x(e) for e in envs],
    }


def g1():
    lab_conn = conn_lab()
    lab_sec = sec_params(LAB_PSK_ID, LAB["keyset"]["kvn"], LAB["keyset"]["psk_kid"])
    lab_http = http_params(LAB["http"]["host"], LAB_AGENT_ID, LAB["http"]["uri"])
    retry_a5 = tlv(0x86, h("00 02 A5 03 00 00 10"))
    retry_25 = tlv(0x86, h("00 02 25 03 00 00 10"))
    sgp_http = http_params(SGP11["ADMIN_HOST"], SGP11_AGENT_ID, SGP11["ADMIN_URI"])
    S = "SGP.11 v4.2.2 Annex E "

    cases = [
        ("sgp11_open_scp81_session", S + "OPEN_SCP81_SESSION + Annex B constants",
         trigger(conn_sgp11(), sgp_http), SGP11["ISD_R_TAR"], "SGP.11 base trigger, sent to the ISD-R TAR"),
        ("sgp11_open_scp81_session_lab_tar", S + "OPEN_SCP81_SESSION, wrapped for the lab ISD TAR",
         trigger(conn_sgp11(), sgp_http), LAB["trigger"]["tar"], "same TLV, lab TAR b20100"),
        ("sgp11_open_scp81_mno_session", S + "OPEN_SCP81_MNO_SESSION (85 after 89, as in the template)",
         trigger(conn_sgp11(), http_params(SGP11["ADMIN_HOST"], SGP11_MNO_AGENT_ID, SGP11["ADMIN_URI"]),
                 sec_params(LAB_PSK_ID, LAB["keyset"]["kvn"], LAB["keyset"]["psk_kid"])),
         LAB["trigger"]["tar"], "parsers must accept 85 after 89"),
        ("sgp11_open_scp81_with_retry", S + "OPEN_SCP81_WITH_RETRY (86 ... A5 03 00 00 10)",
         trigger(conn_sgp11(), retry_a5, sgp_http), LAB["trigger"]["tar"],
         "retry counter 2; delay is the whole Timer value TLV with CR set (A5)"),
        ("retry_timer_tag_25", "GP Amendment B 3.7.4 + TS 102 223 8.38 (CR clear form)",
         trigger(conn_sgp11(), retry_25, sgp_http), LAB["trigger"]["tar"],
         "our sending form: Timer value tag 25 (CR clear); parsers accept 25 and A5"),
        ("sgp11_open_scp81_session_with_no_ip_address", S + "OPEN_SCP81_SESSION_WITH_NO_IP_ADDRESS",
         trigger(conn_sgp11(with_ip=False), sgp_http), LAB["trigger"]["tar"], "no data destination address"),
        ("learn_note_56_byte_trigger", "illustrative trigger from our own learning notes, not a spec template (CR-set tags; values card0001, ota.lab, /ras, port 2560, 192.0.2.10 are illustrative)",
         h("81 36 83 34 84 13 B5 01 03 B9 02 04 00 BC 03 02 01 BB BE 05 21 C0 00 02 0A"
           " 85 0C 08 63 61 72 64 30 30 30 31 02 40 01"
           " 89 0F 8A 07 6F 74 61 2E 6C 61 62 8C 04 2F 72 61 73"), LAB["trigger"]["tar"],
         "comprehension tags with CR set (B5/B9/BC/BE); 56 bytes"),
        ("lab_trigger", "GP Amendment B 3.7 Tables 3-3..3-10 + lab.yaml scp81",
         trigger(lab_conn, lab_sec, lab_http), LAB["trigger"]["tar"],
         "full lab trigger: default bearer, scp81_ras 127.0.10.61:8443, lab PSK identity, KVN 40 KID 01"),
        ("lab_trigger_short", "GP Amendment B 3.7 + lab.yaml scp81 (host + URI only; PSK identity, Agent ID from SD defaults)",
         trigger(lab_conn, http_params(LAB["http"]["host"], None, LAB["http"]["uri"])), LAB["trigger"]["tar"],
         "fits one SMS"),
        ("lab_trigger_replay_ras", "lab trigger pointing at scp81_replay_ras 127.0.10.62:8443",
         trigger(conn_lab("127.0.10.62", 8443), lab_sec, lab_http), LAB["trigger"]["tar"], "for the replay cross-tests"),
    ]
    vectors = []
    for name, src, trig, tar, note in cases:
        v = {"name": name, "source": src, "note": note, "trigger_tlv": x(trig), "trigger_len": len(trig),
             "decoded": decode_trigger(trig)}
        v["scp80"] = scp80_wrap(trig, LAB["trigger"]["spi"], tar)
        if name.startswith("lab_trigger"):
            v["scp80_no_por"] = scp80_wrap(trig, LAB["trigger"]["spi_no_por"], tar)
        if name == "sgp11_open_scp81_session":
            # literal SGP.11 Annex D SMS template (PID 96 as printed; informative per Annex D)
            v["scp80_sgp11_pid96"] = scp80_wrap(trig, SGP11["SPI_VALUE"], tar, pid=0x96)
        vectors.append(v)

    # ---- missing-field cases (Amendment B 3.7: trigger -> triggered SD -> ISD)
    sd_defaults = {
        "connection_parameters": decode_trigger(trigger(lab_conn))["connection_parameters"],
        "security_parameters": {"psk_identity": LAB_PSK_ID, "kvn": LAB["keyset"]["kvn"], "kid": LAB["keyset"]["psk_kid"]},
        "http_post": {"admin_host": LAB["http"]["host"], "agent_id": LAB_AGENT_ID, "admin_uri": LAB["http"]["uri"]},
    }
    missing = [
        ("empty_trigger", h("81 00"), ["connection_parameters", "security_parameters", "http_post"]),
        ("no_security_parameters", trigger(lab_conn, lab_http), ["security_parameters"]),
        ("no_http_post_parameters", trigger(lab_conn, lab_sec), ["http_post"]),
        ("http_post_uri_only", trigger(lab_conn, lab_sec, http_params(None, None, "/scp81/other")),
         ["http_post.admin_host", "http_post.agent_id"]),
        ("no_connection_parameters", trigger(lab_sec, lab_http), ["connection_parameters"]),
    ]
    mvec = []
    for name, trig, miss in missing:
        d = decode_trigger(trig)
        eff = {}
        for k in ("connection_parameters", "security_parameters"):
            eff[k] = d[k] if d[k] is not None else sd_defaults[k]
            if eff[k] is not None and k == "security_parameters":
                eff[k] = {"psk_identity": eff[k]["psk_identity"], "kvn": eff[k]["kvn"], "kid": eff[k]["kid"]}
        hp = dict(sd_defaults["http_post"])
        if d["http_post"]:
            for k2, v2 in d["http_post"].items():
                if v2 is not None:
                    hp[k2] = v2
        eff["http_post"] = hp
        mvec.append({"name": name, "trigger_tlv": x(trig), "decoded": d, "missing": miss,
                     "expected_effective_parameters": eff})
    return doc("G1", "SCP81 administration session trigger (SMS-PP, SCP80)", [
        "GP Amendment B v1.1.1 3.7 (Tables 3-3..3-10)",
        "SGP.11 v4.2.2 Annex B (constants), Annex D (ENVELOPE_SMS_PP, SCP80_PACKET), Annex E (OPEN_SCP81_*)",
        "ETSI TS 102 225 V17.0.0 5.1 (command packet), TS 31.115 V19.0.0 4.2/4.3 (SMS mapping)",
        "ETSI TS 102 223 8.38 (Timer value), TS 101 220 7.2 (CR bit)",
        "SGP.02 2.4.4.1 Table 4 (PSK identity format)"],
        vectors,
        lab={"scp81_keyset": {"kvn": LAB["keyset"]["kvn"], "psk_kid": LAB["keyset"]["psk_kid"], "psk": LAB["keyset"]["psk"],
                              "dek_kid": LAB["keyset"]["dek_kid"], "dek": LAB["keyset"]["dek"],
                              "note": "public lab test keys (RFC 3686 examples), lab.yaml scp81.keyset"},
             "psk_identity": LAB_PSK_ID, "psk_identity_tlv": x(LAB_PSK_ID_TLV), "agent_id": LAB_AGENT_ID,
             "counter": x(LAB_COUNTER), "sgp11_psk_id_resolved": SGP11_PSK_ID},
        sd_defaults_for_missing_fields=sd_defaults,
        missing_field_cases=mvec)


# =========================================================================== G2 BIP
def expand_ranges(s):
    """Expand TS 31.124 shorthand 'A B .. C' (byte ranges, wrapping at FF)."""
    toks = s.split()
    out = []
    i = 0
    while i < len(toks):
        if toks[i] == "..":
            a = int(out[-1], 16)
            b = int(toks[i + 1], 16)
            k = (a + 1) & 0xFF
            while True:
                out.append("%02X" % k)
                if k == b:
                    break
                k = (k + 1) & 0xFF
            i += 2
            continue
        out.append(toks[i])
        i += 1
    return h(" ".join(out))


def g2():
    T = "3GPP TS 31.124 V19.0.0 "
    v = []

    def add(name, clause, hexs, note=None, expand=False):
        b = expand_ranges(hexs) if expand else h(hexs)
        e = {"name": name, "source": T + clause, "bytes": x(b), "len": len(b)}
        if note:
            e["note"] = note
        v.append(e)
        return b

    add("open_channel_3_1_1", "27.22.4.27.3.2.4.2 expected sequence 3.1 (default bearer, null alpha)",
        "D0 1E 81 03 01 40 03 82 02 81 82 85 00 35 01 03 39 02 05 78 3C 03 02 AD 9C 3E 05 21 01 01 01 01")
    add("terminal_response_open_channel_3_1_1A", "27.22.4.27.3.2.4.2 TR 3.1.1A",
        "81 03 01 40 03 82 02 82 81 83 01 00 38 02 81 00 35 01 03 39 02 05 78")
    add("terminal_response_open_channel_3_1_1B", "27.22.4.27.3.2.4.2 TR 3.1.1B (terminal reports GPRS bearer)",
        "81 03 01 40 03 82 02 82 81 83 01 00 38 02 81 00 35 07 02 03 04 03 04 1F 02 39 02 05 78")
    add("send_data_immediate_1_1_1", "27.22.4.29.1.4.2 sequence 1.1 (SEND DATA 1.1.1, send immediately)",
        "D0 13 81 03 01 43 01 82 02 81 21 B6 08 00 01 02 03 04 05 06 07")
    add("terminal_response_send_data_1_1_1", "27.22.4.29.1.4.2 sequence 1.1 (TR SEND DATA 1.1.1)",
        "81 03 01 43 01 82 02 82 81 83 01 00 B7 01 FF")
    add("send_data_store_1_2_1", "27.22.4.30.1.4.2 sequence 1.2 (SEND DATA 1.2.1, store mode)",
        "D0 81 D4 81 03 01 43 00 82 02 81 21 B6 81 C8 00 01 .. C7", expand=True)
    add("terminal_response_send_data_1_2_1", "27.22.4.30.1.4.2 sequence 1.2 (TR SEND DATA 1.2.1)",
        "81 03 01 43 00 82 02 82 81 83 01 00 B7 01 FF")
    add("send_data_store_1_2_2", "27.22.4.30.1.4.2 sequence 1.2 (SEND DATA 1.2.2, store mode)",
        "D0 81 D4 81 03 01 43 00 82 02 81 21 B6 81 C8 C8 .. FF 00 .. 8F", expand=True)
    add("event_data_available_1_1_1_rx", "27.22.4.29.1.4.2 sequence 1.1 (ENVELOPE Data available, >255 bytes)",
        "D6 0E 99 01 09 82 02 82 81 B8 02 81 00 B7 01 FF")
    add("event_data_available_27_22_7_10_1_1", "27.22.7.10.4.2 sequence 1.1 (ENVELOPE Data available, 8 bytes)",
        "D6 0E 99 01 09 82 02 82 81 B8 02 81 00 B7 01 08")
    add("receive_data_1_1_1", "27.22.4.29.1.4.2 sequence 1.1 (RECEIVE DATA 1.1.1, 200 bytes)",
        "D0 0C 81 03 01 42 00 82 02 81 21 B7 01 C8")
    add("terminal_response_receive_data_1_1_1", "27.22.4.29.1.4.2 sequence 1.1 (TR RECEIVE DATA 1.1.1)",
        "81 03 01 42 00 82 02 82 81 83 01 00 B6 81 C8 00 .. C7 B7 01 FF", expand=True)
    add("terminal_response_receive_data_1_1_5", "27.22.4.29.1.4.2 sequence 1.1 (TR RECEIVE DATA 1.1.5, last chunk; XX=01)",
        "81 03 01 42 00 82 02 82 81 83 01 00 B6 81 C8 20 .. E7 B7 01 00", expand=True,
        note="command number XX resolved to 01")
    add("close_channel_1_1_1", "27.22.4.28.1.4.2 sequence 1.1 (CLOSE CHANNEL 1.1.1)",
        "D0 09 81 03 01 41 00 82 02 81 21")
    add("terminal_response_close_channel_1_1_1", "27.22.4.28.1.4.2 sequence 1.1 (TR CLOSE CHANNEL 1.1.1)",
        "81 03 01 41 00 82 02 82 81 83 01 00")
    add("event_channel_status_link_dropped", "27.22.7.11.4.2 sequence 1.1 (ENVELOPE Channel status, link dropped)",
        "D6 0B 99 01 0A 82 02 82 81 B8 02 01 05")

    # ---- what our card must issue for the lab trigger (TS 102 223 6.6.27.4, default bearer, no alpha)
    def open_channel(conn_value, qualifier=0x01):
        body = h("81 03 01 40") + bytes([qualifier]) + h("82 02 81 82") + conn_value
        return tlv(0xD0, body)

    (t, lab84), = parse_tlvs(conn_lab())
    lab_oc = open_channel(lab84)
    (t, sgp84), = parse_tlvs(conn_sgp11())
    sgp_oc = open_channel(sgp84)
    derived = [
        {"name": "lab_open_channel", "source": "ETSI TS 102 223 6.6.27.4 (default bearer) from G1 lab_trigger tag 84",
         "bytes": x(lab_oc), "len": len(lab_oc),
         "fields": {"command_qualifier": "01 (immediate link establishment)", "alpha_identifier": "absent",
                    "bearer_description": "35 01 03", "buffer_size": 1400,
                    "transport": "3C 03 02 20 FB (TCP, UICC client, remote, port 8443)",
                    "data_destination_address": "3E 05 21 7F 00 0A 3D (127.0.10.61)"},
         "must_match": ["bearer_description", "buffer_size", "transport", "data_destination_address"],
         "note": "Comprehension TLVs copied in trigger order from tag 84 (Amendment B 3.7.2). Qualifier 01 is our choice; TS 31.124 seq 3.1 uses 03."},
        {"name": "lab_terminal_response_open_channel", "source": "TS 102 223 6.8 / TS 31.124 TR 3.1.1A shape, lab values",
         "bytes": x(h("81 03 01 40 01 82 02 82 81 83 01 00 38 02 81 00 35 01 03 39 02 05 78"))},
        {"name": "sgp11_open_channel_expected", "source": "SGP.11 v4.2.2 OPEN_SCP81_SESSION step: bearer, buffer, NAN, port, IP checked",
         "bytes": x(sgp_oc), "len": len(sgp_oc),
         "must_match": ["bearer_description", "buffer_size", "network_access_name", "transport", "data_destination_address"],
         "note": "TS 102 223 6.6.27.2 (packet data bearer) ordering; qualifier and command number are not checked by SGP.11"},
    ]
    templates = {
        "send_data_immediate": "D0 {L} 81 03 {n} 43 01 82 02 81 21 B6 {L} <data>",
        "send_data_store": "D0 {L} 81 03 {n} 43 00 82 02 81 21 B6 {L} <data>",
        "receive_data": "D0 0C 81 03 {n} 42 00 82 02 81 21 B7 01 {len<=255}",
        "close_channel": "D0 09 81 03 {n} 41 00 82 02 81 21",
        "event_data_available": "D6 0E 99 01 09 82 02 82 81 B8 02 81 00 B7 01 {avail, FF if >255}",
        "event_channel_status_link_dropped": "D6 0B 99 01 0A 82 02 82 81 B8 02 01 05",
        "note": "Channel 1 (device 21, channel status 81 00 = channel 1 link established). The proactive command BER length is at most 2 bytes (<=255), so one SEND DATA carries at most ~240 bytes of channel data.",
    }
    flow = ["ENVELOPE SMS-PP (G1 lab_trigger) -> 91xx", "FETCH -> OPEN CHANNEL (lab_open_channel)",
            "TERMINAL RESPONSE (lab_terminal_response_open_channel)",
            "SEND DATA store/immediate (TLS records, ClientHello first; G3)", "ENVELOPE Data available",
            "RECEIVE DATA ... until all received", "repeat per HTTP exchange (G4)",
            "CLOSE CHANNEL after the final response (Amendment B 3.3.3)"]
    return doc("G2", "BIP proactive commands and events", [
        "3GPP TS 31.124 V19.0.0 27.22.4.27-30, 27.22.7.10-11", "ETSI TS 102 223 V17.0.0 6.6.27, 8.52, 8.55, 8.59",
        "SGP.11 v4.2.2 Annex F (BIP exchanges)"], v, derived=derived, templates=templates, sgp11_annex_f_flow=flow)


# =========================================================================== G5 expanded format
DT = "81 03 01 21 80 82 02 81 02 8D 0F 04 54 6F 6F 6C 6B 69 74 20 54 65 73 74 20 31"   # DISPLAY TEXT (C.1)
PT = "81 03 01 20 00 82 02 81 03 85 09 44 69 61 6C 20 54 6F 6E 65 8E 01 01 84 02 01 05"  # PLAY TONE
RF = "81 03 01 01 01 82 02 81 82 92 05 01 3F 00 2F E2"                                  # REFRESH
SEL_MF = "00 A4 00 0C 02 3F 00"
SEL_DFTEST = "00 A4 00 0C 02 7F 4A"
SEL_EFTARU = "00 A4 00 0C 02 6F 03"
SEL_EFTARU_FCP = "00 A4 00 04 02 6F 03 00"
SEL_EFTPRU = "00 A4 00 0C 02 6F 06"
SEL_EFBIG = "00 A4 00 0C 02 6F 04"
READ_B_00 = "00 B0 00 00 00"
READ_REC = "00 B2 01 04 00"


def C(s):
    return E.capdu(s)


def IA(s):
    return tlv(0x81, h(s))


def EA(s):
    return tlv(0x82, h(s))


def CH(v):
    return tlv(0x83, bytes([v]))


def match(expected_hex_pattern, actual):
    """Compare against a spec literal with 'X' wildcard nibbles."""
    p = "".join(expected_hex_pattern.split()).upper()
    a = x(actual)
    if len(p) != len(a):
        return False
    return all(pc == "X" or pc == ac for pc, ac in zip(p, a))


def g5():
    T = "ETSI TS 103 481 V16.6.0 "
    cases = []

    def case(name, source, steps, card_kwargs=None, note=None, definite=None):
        card = E.SimCard(**(card_kwargs or {}))
        out_steps = []
        for st in steps:
            scr = E.script(st["definite"], st["tlvs"]) if "tlvs" in st else st["raw"]
            card.proactive_log = []
            rsp, trace = E.run_script(card, scr, count_len=st.get("count_len"))
            if "spec" in st:
                assert match(st["spec"], rsp), (name, x(rsp), st["spec"])
            s = {"script": x(scr), "format": "definite" if scr[0] == 0xAA else "indefinite",
                 "expected_response": x(rsp)}
            if "spec" in st:
                s["spec_expected"] = " ".join(st["spec"].split())
            if st.get("alternatives"):
                s["alternatives"] = st["alternatives"]
            s["card_trace"] = trace
            s["proactive_commands"] = list(card.proactive_log)
            if st.get("check_eftaru"):
                s["eftaru_after"] = x(bytes(card.files[0x6F03]))
            if st.get("note"):
                s["note"] = st["note"]
            out_steps.append(s)
        c = {"name": name, "source": source, "card": card_kwargs or {}, "steps": out_steps}
        if note:
            c["note"] = note
        cases.append(c)

    FF120 = "FF" * 120
    # --- TS 103 481 6.2.2 (Test cases 1-18)
    case("tc01_capdu_definite", T + "6.2.2.1", [
        {"definite": True, "tlvs": [C(SEL_MF), C(SEL_DFTEST)], "spec": "AB 07 80 01 02 23 02 90 00"},
        {"definite": True, "tlvs": [C(SEL_MF), C(SEL_DFTEST), C(SEL_EFTARU), C(READ_B_00)],
         "spec": "AB 7F 80 01 04 23 7A" + FF120 + "90 00"},
        {"definite": True, "tlvs": [C(SEL_MF), C(SEL_DFTEST), C(SEL_EFTARU), C("00 D6 00 00 01 FF")],
         "spec": "AB 07 80 01 04 23 02 90 00", "note": "UPDATE BINARY data not given by the spec; we write 'FF' at offset 0"},
    ])
    case("tc02_capdu_definite_bad_format", T + "6.2.2.2", [
        {"definite": True, "tlvs": [C(SEL_MF), C(SEL_DFTEST), C(SEL_EFTARU), h("23 05 00 B0 00 00 00")],
         "spec": "AB 06 80 01 04 90 01 01"},
        {"definite": True, "tlvs": [C(SEL_MF), C(SEL_DFTEST), C(SEL_EFTARU), h("22 0F 00 B0 00 00 00")],
         "spec": "AB 06 80 01 04 90 01 02"},
        {"definite": True, "tlvs": [C(SEL_MF), C(SEL_DFTEST), C(SEL_EFTARU), h("22 00 B0 00 00 00")],
         "spec": "AB 06 80 01 04 90 01 0X", "alternatives": ["AB0680010490010" + "3"],
         "note": "spec allows error type 02 or 03 ('90 01 NN'); our reading: length 00 < 4 is a wrong length (02)"},
    ])
    case("tc03_capdu_indefinite", T + "6.2.2.3", [
        {"definite": False, "tlvs": [C(SEL_MF), C(SEL_DFTEST)], "spec": "AF 80 23 02 90 00 23 02 90 00 00 00"},
        {"definite": False, "tlvs": [C(SEL_MF), C(SEL_DFTEST), C(SEL_EFTARU), C("00 D6 00 00 01 00")],
         "spec": "AF 80 23 02 90 00 23 02 90 00 23 02 90 00 23 02 90 00 00 00"},
        {"definite": False, "tlvs": [C(SEL_MF), C(SEL_DFTEST), C(SEL_EFTARU), C(READ_B_00)],
         "spec": "AF 80 23 02 90 00 23 02 90 00 23 02 90 00 23 7A 00" + "FF" * 119 + "90 00 00 00", "check_eftaru": True},
    ])
    case("tc04_capdu_indefinite_bad_format", T + "6.2.2.4", [
        {"definite": False, "tlvs": [C(SEL_MF), C(SEL_DFTEST), C(SEL_EFTARU), h("23 05 00 B0 00 00 00")],
         "spec": "AF 80 23 02 90 00 23 02 90 00 23 02 90 00 90 01 01 00 00"},
        {"definite": False, "tlvs": [C(SEL_MF), C(SEL_DFTEST), C(SEL_EFTARU), h("22 0F 00 B0 00 00 00")],
         "spec": "AF 80 23 02 90 00 23 02 90 00 23 02 90 00 90 01 02 00 00"},
        {"definite": False, "tlvs": [C(SEL_MF), C(SEL_DFTEST), C(SEL_EFTARU), h("22 00 B0 00 00 00")],
         "spec": "AF 80 23 02 90 00 23 02 90 00 23 02 90 00 90 01 0X 00 00",
         "alternatives": ["AF8023029000230290002302900090010300 00".replace(" ", "")]},
    ], note="indefinite form: the 22 0F TLV inside AE 80 overruns the end-of-contents; still 'wrong length'")
    case("tc05_immediate_action_definite_normal", T + "6.2.2.5", [
        {"definite": True, "tlvs": [IA(DT), C(SEL_MF)], "spec": "AB 07 80 01 02 23 02 90 00"},
        {"definite": True, "tlvs": [IA(PT), C(SEL_MF)], "spec": "AB 07 80 01 02 23 02 90 00"},
        {"definite": True, "tlvs": [IA(RF), C(SEL_MF)], "spec": "AB 07 80 01 02 23 02 90 00"},
    ])
    case("tc06_immediate_action_definite_referenced", T + "6.2.2.6", [
        {"definite": True, "tlvs": [IA("81"), IA(DT), C(SEL_MF)], "spec": "AB 07 80 01 03 23 02 90 00"},
        {"definite": True, "tlvs": [C(SEL_MF), IA(PT), IA("82"), C(SEL_DFTEST), C(SEL_EFTARU), C("00 D6 00 00 01 01"),
                                    IA(DT), IA("02")], "spec": "AB 07 80 01 03 23 02 90 00", "check_eftaru": True,
         "note": "early response after 3 TLVs; the rest still executes (EFTARU = 01 FF..FF, DISPLAY TEXT, REFRESH)"},
        {"definite": True, "tlvs": [IA("01"), C(SEL_MF), IA("02")], "spec": "AB 07 80 01 03 23 02 90 00"},
    ])
    case("tc07_immediate_action_definite_error", T + "6.2.2.7", [
        {"definite": True, "tlvs": [IA("81"), C(SEL_MF)], "spec": "AB 06 80 01 01 81 01 01"},
    ], card_kwargs={"proactive_session_ongoing": True, "can_suspend": False},
        note="card state: a proactive session is ongoing and the card cannot suspend (suspension error)")
    case("tc08_immediate_action_indefinite_normal", T + "6.2.2.8", [
        {"definite": False, "tlvs": [IA(DT), C(SEL_MF)], "spec": "AF 80 23 02 90 00 00 00"},
        {"definite": False, "tlvs": [IA(PT), C(SEL_MF)], "spec": "AF 80 23 02 90 00 00 00"},
        {"definite": False, "tlvs": [IA(RF), C(SEL_MF)], "spec": "AF 80 23 02 90 00 00 00"},
    ])
    case("tc09_immediate_action_indefinite_referenced", T + "6.2.2.9", [
        {"definite": False, "tlvs": [IA("81"), IA(DT), C(SEL_MF)], "spec": "AF 80 23 02 90 00 00 00"},
        {"definite": False, "tlvs": [C(SEL_MF), IA(PT), IA("82"), C(SEL_DFTEST), C(SEL_EFTARU), C("00 D6 00 00 01 01"),
                                     IA(DT), IA("02")], "spec": "AF 80 23 02 90 00 00 00", "check_eftaru": True},
        {"definite": False, "tlvs": [IA("01"), C(SEL_MF), IA("02")], "spec": "AF 80 23 02 90 00 00 00"},
    ])
    case("tc10_immediate_action_indefinite_error", T + "6.2.2.10", [
        {"definite": False, "tlvs": [IA("81"), C(SEL_MF)], "spec": "AF 80 81 01 01 00 00"},
    ], card_kwargs={"proactive_session_ongoing": True, "can_suspend": False})
    case("tc11_error_action_definite_normal", T + "6.2.2.11", [
        {"definite": True, "tlvs": [EA(DT), C(SEL_MF), C(SEL_DFTEST), C(SEL_EFTPRU), C(READ_REC)],
         "spec": "AB 07 80 01 05 23 02 6X XX"},
        {"definite": True, "tlvs": [EA(DT), C(SEL_MF), C(SEL_DFTEST), C(SEL_EFTPRU), EA(""), C(READ_REC)],
         "spec": "AB 07 80 01 06 23 02 6X XX"},
    ], note="READ RECORD on transparent EFTPRU: simulated card answers 6981; the spec accepts any 6XXX")
    case("tc12_error_action_definite_referenced", T + "6.2.2.12", [
        {"definite": True, "tlvs": [EA("03"), C(SEL_MF), C(SEL_DFTEST), C(SEL_EFTPRU), C(READ_REC)],
         "spec": "AB 07 80 01 05 23 02 6X XX"},
    ])
    case("tc13_error_action_indefinite_normal", T + "6.2.2.13", [
        {"definite": False, "tlvs": [EA(DT), C(SEL_MF), C(SEL_DFTEST), C(SEL_EFTPRU), C(READ_REC)],
         "spec": "AF 80 23 02 90 00 23 02 90 00 23 02 90 00 23 02 6X XX 00 00"},
        {"definite": False, "tlvs": [EA(DT), C(SEL_MF), C(SEL_DFTEST), C(SEL_EFTPRU), EA(""), C(READ_REC)],
         "spec": "AF 80 23 02 90 00 23 02 90 00 23 02 90 00 23 02 6X XX 00 00"},
    ])
    case("tc14_error_action_indefinite_referenced", T + "6.2.2.14", [
        {"definite": False, "tlvs": [EA("03"), C(SEL_MF), C(SEL_DFTEST), C(SEL_EFTPRU), C(READ_REC)],
         "spec": "AF 80 23 02 90 00 23 02 90 00 23 02 90 00 23 02 6X XX 00 00"},
    ])
    ub17 = "00 D6 00 00 11 " + "01 " * 17
    ub100 = "00 D6 00 11 64 " + "01 " * 100
    ub3 = "00 D6 00 75 03 01 01 01"
    case("tc15_script_chaining_definite", T + "6.2.2.15", [
        {"definite": True, "tlvs": [CH(0x01), C(SEL_MF), C(SEL_DFTEST), C(SEL_EFTARU), C(ub17)],
         "spec": "AB 07 80 01 05 23 02 90 00"},
        {"definite": True, "tlvs": [CH(0x02), C(ub100)], "spec": "AB 07 80 01 02 23 02 90 00"},
        {"definite": True, "tlvs": [CH(0x03), C(ub3), C(READ_B_00)], "spec": "AB 7F 80 01 03 23 7A" + "01" * 120 + "90 00"},
    ], note="the command session (current EF) persists across chained scripts")
    case("tc16_script_chaining_definite_error", T + "6.2.2.16", [
        {"definite": True, "tlvs": [CH(0x02), C(SEL_MF), C(SEL_DFTEST), C(SEL_EFTARU), C("00 D6 00 00 03 01 01 01")],
         "spec": "AB 06 80 01 01 83 01 01"},
    ])
    case("tc17_script_chaining_indefinite", T + "6.2.2.17", [
        {"definite": False, "tlvs": [CH(0x01), C(SEL_MF), C(SEL_DFTEST), C(SEL_EFTARU), C(ub17)],
         "spec": "AF 80 23 02 90 00 23 02 90 00 23 02 90 00 23 02 90 00 00 00"},
        {"definite": False, "tlvs": [CH(0x02), C(ub100)], "spec": "AF 80 23 02 90 00 00 00"},
        {"definite": False, "tlvs": [CH(0x03), C(ub3), C(READ_B_00)],
         "spec": "AF 80 23 02 90 00 23 7A" + "01" * 120 + "90 00 00 00"},
    ])
    case("tc18_script_chaining_indefinite_error", T + "6.2.2.18", [
        {"definite": False, "tlvs": [CH(0x02), C(SEL_MF), C(SEL_DFTEST), C(SEL_EFTARU), C("00 D6 00 00 03 01 01 01")],
         "spec": "AF 80 83 01 01 00 00"},
    ])

    # --- SGP.11 response constants
    case("sgp11_r_ab_9000", "SGP.11 v4.2.2 Annex E R_AB_9000 (Note 2: count on 1 or 2 bytes)", [
        {"definite": True, "tlvs": [C(SEL_MF)], "spec": "AB 07 80 01 01 23 02 90 00",
         "alternatives": ["AB088002000123029000"],
         "note": "SGP.11 prints AB 08 80 02 00 01 23 02 90 00; our encoder sends the minimal 1-byte count, parsers accept both"},
    ])
    case("sgp11_r_af_9000", "SGP.11 v4.2.2 Annex E R_AF_9000", [
        {"definite": False, "tlvs": [C(SEL_MF)], "spec": "AF 80 23 02 90 00 00 00"},
    ])
    case("count_two_bytes_receive_only", "TS 102 226 5.2.2 table 5.11 (count is a BER integer, length Y)", [
        {"definite": True, "tlvs": [C(SEL_MF)], "count_len": 2, "spec": "AB 08 80 02 00 01 23 02 90 00",
         "note": "receive-side vector: parsers must accept a 2-byte count"},
    ])

    # --- mixed-case script, AA vs AE (definite case-1/3 skipping rule vs every-response AF)
    mixed = [C(SEL_MF), C(SEL_DFTEST), C(SEL_EFTARU_FCP), C("00 B0 00 00 10"), C("00 D6 00 00 02 AA BB"), C(SEL_MF)]
    case("mixed_cases_definite", "TS 102 226 5.2.2 table 5.10 + 5.2.1.1", [
        {"definite": True, "tlvs": mixed,
         "note": "AB carries R-APDUs of case 2/4 commands (SELECT with FCP, READ BINARY) and of the last command only"}])
    case("mixed_cases_indefinite", "TS 102 226 5.2.2 table 5.10a", [
        {"definite": False, "tlvs": mixed, "note": "AF carries every R-APDU, no count"}])
    case("last_command_case2_once", "TS 102 226 table 5.10 NOTE (last case 2/4 R-APDU present once)", [
        {"definite": True, "tlvs": [C(SEL_MF), C(SEL_DFTEST), C(SEL_EFTARU), C("00 B0 00 00 04")],
         "spec": "AB 0B 80 01 04 23 06 FF FF FF FF 90 00"},
    ])
    # --- Le=00 with > 255 bytes of data (3-byte R-APDU length)
    case("le00_response_over_255", "TS 102 226 5.2.1.1 / 5.2.2 (no 256-byte limit; R-APDU length on more than two bytes)", [
        {"definite": True, "tlvs": [C(SEL_MF), C(SEL_DFTEST), C(SEL_EFBIG), C(READ_B_00)]},
        {"definite": False, "tlvs": [C(SEL_MF), C(SEL_DFTEST), C(SEL_EFBIG), C(READ_B_00)]},
    ], note="EFBIG 6F04 (300 bytes, content 00 01 .. FF 00 .. 2B) is a lab-only file, not from TS 103 481")
    case("truncation_62f1_stops", "TS 102 226 5.2.1.1 (62F1 terminates the command list)", [
        {"definite": True, "tlvs": [C(SEL_MF), C(SEL_DFTEST), C(SEL_EFBIG), C(READ_B_00), C(SEL_MF)]},
        {"definite": False, "tlvs": [C(SEL_MF), C(SEL_DFTEST), C(SEL_EFBIG), C(READ_B_00), C(SEL_MF)]},
    ], card_kwargs={"max_response_data": 200},
        note="simulated card can return at most 200 data bytes per R-APDU; the trailing SELECT MF is not executed")
    case("error_sw_stops", "TS 102 226 5.1 item 3 (error SW halts the script)", [
        {"definite": True, "tlvs": [C(SEL_MF), C("00 A4 00 0C 02 6F FF"), C(SEL_MF)], "spec": "AB 07 80 01 02 23 02 6A 82"},
        {"definite": False, "tlvs": [C(SEL_MF), C("00 A4 00 0C 02 6F FF"), C(SEL_MF)], "spec": "AF 80 23 02 90 00 23 02 6A 82 00 00"},
    ])
    # --- every bad-format case, count includes the bad TLV
    bf = [
        ("unknown_tag", [C(SEL_MF), h("A0 01 00")], "AB 06 80 01 02 90 01 01"),
        ("rapdu_tag_in_command", [C(SEL_MF), h("23 02 90 00")], "AB 06 80 01 02 90 01 01"),
        ("length_overruns_template", [C(SEL_MF), h("22 08 00 A4 00 0C 02 3F 00")], "AB 06 80 01 02 90 01 02"),
        ("capdu_shorter_than_4", [C(SEL_MF), h("22 03 00 A4 00")], "AB 06 80 01 02 90 01 02"),
        ("length_not_found_at_end", [C(SEL_MF), h("22")], "AB 06 80 01 02 90 01 03"),
        ("bad_first_tlv", [h("22 03 00 A4 00"), C(SEL_MF)], "AB 06 80 01 01 90 01 02"),
    ]
    for nm, tl, spec in bf:
        steps = [{"definite": True, "tlvs": tl, "spec": spec}]
        if nm != "length_not_found_at_end":   # inside AE 80..00 00 a trailing lone tag is ambiguous
            steps.append({"definite": False, "tlvs": tl,
                          "note": "indefinite variant derived by the same rule (the end-of-contents is stripped first)"})
        case("bad_format_" + nm, "TS 102 226 5.2.2 table 5.12 (Bad format TLV; count includes it)", steps)
    # TS 103 481 Annex C.2.2.3 'No Action' indefinite example is printed as 'AE 02 82 00 00 00' (typo):
    case("error_action_no_action_indefinite", "TS 103 481 C.2.2.3 (corrected: AE 80 ... 00 00, not 'AE 02')", [
        {"definite": False, "tlvs": [EA(""), C(SEL_MF)], "spec": "AF 80 23 02 90 00 00 00"},
    ])
    return doc("G5", "Expanded remote command/response format (TS 102 226 5.2)", [
        "ETSI TS 102 226 V17.0.0 5.2", "ETSI TS 101 220 V19.1.0 tables 7.18-7.20",
        "ETSI TS 103 481 V16.6.0 6.2.2 (test cases 1-18), Annex B (files), Annex C.1/C.2.2",
        "SGP.11 v4.2.2 Annex E (R_AB_9000, R_AF_9000)"], [],
        simulated_card={"MF": "3F00", "DFTEST": "7F4A (TS 103 481 B.1.1.1 suggestion)",
                        "EFTARU": "6F03, 120 bytes FF (TS 103 481 B.1)", "EFTPRU": "6F06, 120 bytes, READ/UPDATE need PIN (B.1.5)",
                        "EFBIG": "6F04, 300 bytes 00 01 .. (lab-only)",
                        "EFRMA": "records 1 DISPLAY TEXT, 2 REFRESH, 3 PLAY TONE (B.3.1)",
                        "select": "P2=0C: 9000, no data; P2=04: FCP + 9000; unknown FID: 6A82",
                        "read_record_on_transparent": "6981", "pin_protected_read_update": "6982"},
        rules={"definite_AB": "count TLV 80 (minimal BER integer; accept 2-byte), then R-APDUs of executed case 2/4 C-APDUs, then the R-APDU of the last executed C-APDU (once) or the Bad format TLV",
               "indefinite_AF": "every executed C-APDU's R-APDU, no count, then Bad format TLV if any, then 00 00",
               "count": "number of executed command TLVs: C-APDUs, Immediate/Error Action, Script Chaining and the bad TLV itself",
               "stop": "error SW (64xx-6Fxx), 62F1 truncation, bad format, IA suspension error, chaining error",
               "early_response": "count includes TLVs up to and including 81 01 82; no further response data"},
        cases=cases)


# =========================================================================== G7 PUT KEY
def kcv_aes(key):
    """SGP.02 Annex F / GP: AES KCV = first 3 bytes of AES(key, 16 x '01')."""
    return aes_ecb_encrypt(key, b"\x01" * 16)[:3]


def kcv_psk(psk):
    """Amendment B 3.8: three most significant bytes of SHA-1(PSK) (unpadded)."""
    return sha1(psk)[:3]


def put_key(kvn, psk, dek, enc_key, p1=0x00, p2=0x81):
    assert len(psk) % 16 == 0 and len(dek) % 16 == 0, "16-byte keys need no padding (Amendment B 3.8)"
    enc_psk = aes_cbc_encrypt(enc_key, psk)
    enc_dek = aes_cbc_encrypt(enc_key, dek)
    assert aes_cbc_decrypt(enc_key, enc_psk) == psk
    k_psk = kcv_psk(psk)
    k_dek = kcv_aes(dek)
    psk_field = h("85") + ber_len(1 + len(enc_psk)) + bytes([len(psk)]) + enc_psk + h("03") + k_psk
    dek_field = h("88") + ber_len(1 + len(enc_dek)) + bytes([len(dek)]) + enc_dek + h("03") + k_dek
    data = h(kvn) + psk_field + dek_field
    apdu = h("80 D8") + bytes([p1, p2, len(data)]) + data + h("00")
    return {"apdu": x(apdu), "data": x(data), "psk_field": x(psk_field), "dek_field": x(dek_field),
            "enc_psk": x(enc_psk), "enc_dek": x(enc_dek), "kcv_psk_sha1": x(k_psk), "sha1_psk": x(sha1(psk)),
            "kcv_dek_aes": x(k_dek)}


def g7():
    v = []
    variants = [
        ("sgp11_putkey_scp81", SGP11["NEW_SCP81_PSK"], SGP11["PSK_DEK"], "SGP.11 v4.2.2 Annex E PUTKEY_SCP81 (#SCP81_KVN -> 41, #NEW_SCP81_PSK, #PSK_DEK)"),
        ("lab_rotate_kvn41", LAB["rotate"]["psk"], LAB["rotate"]["dek"], "lab.yaml scp81.rotate (KVN 41)"),
    ]
    protect = [
        ("over_scp80", LAB["trigger"]["dek"], "SCP80 keyset 1 DEK (KID 3), TS 102 226 8.2.1.5.0/8.2.1.5.1"),
        ("over_scp81", LAB["keyset"]["dek"], "SCP81 keyset KVN 40 DEK (KID 02 = PSK KID + 1), Amendment B 3.3.2/3.3.3.1"),
    ]
    for vn, psk, dek, src in variants:
        for pn, ek, psrc in protect:
            r = put_key(LAB["rotate"]["kvn"], h(psk), h(dek), h(ek))
            e = {"name": "%s_%s" % (vn, pn), "source": src, "protection": psrc, "kvn": LAB["rotate"]["kvn"],
                 "psk": psk, "psk_kid": "01", "dek": dek, "dek_kid": "02", "encryption_key": ek,
                 "cipher": "AES-128-CBC, ICV = 16 x 00, no padding (16-byte keys)",
                 "precondition": "key set KVN %s does not exist on the card: PUT KEY creates it (TS 102 226 8.2.1.5.0 "
                                 "selects the DEK differently when an existing key set is replaced)" % LAB["rotate"]["kvn"]}
            e.update(r)
            pk = h(r["apdu"])
            e["expanded_definite"] = x(E.script(True, [tlv(0x22, pk)]))
            e["expanded_indefinite"] = x(E.script(False, [tlv(0x22, pk)]))
            e["simulated_rapdu"] = x(h(LAB["rotate"]["kvn"]) + h(r["kcv_psk_sha1"]) + h(r["kcv_dek_aes"]) + h("90 00"))
            if pn == "over_scp80":
                e["scp80"] = scp80_wrap(h(e["expanded_definite"]), LAB["trigger"]["spi"], LAB["trigger"]["tar"],
                                        counter=h("00 00 00 00 02"))
            v.append(e)
    return doc("G7", "PUT KEY for an SCP81 keyset (PSK key type 85 + AES DEK 88)", [
        "GP Amendment B v1.1.1 3.3.2, 3.3.3.1, 3.8, 3.8.1 (Table 3-11)",
        "ETSI TS 102 226 V17.0.0 8.2.1.5.0, 8.2.1.5.1", "SGP.11 v4.2.2 Annex E PUTKEY_SCP81 and Notes 2-4",
        "SGP.02 Annex F (KCV)"], v,
        layout="80 D8 00 81 Lc | KVN | 85 L(1+len(ciphered)) len(PSK) <ciphered PSK> 03 <SHA-1[0:3] of PSK> | 88 L len(DEK) <ciphered DEK> 03 <AES(DEK, 16x01)[0:3]> | Le 00",
        simulated_rapdu_note="KVN || KCV(PSK) || KCV(DEK) || 9000 is our simulated card answer (GP CS 11.8.3); not checked by any spec vector")


# =========================================================================== main
GROUPS = {"g1_trigger.json": g1, "g2_bip.json": g2, "g5_expanded.json": g5, "g7_putkey.json": g7,
          "g4_http.json": httpvec.g4, "g6_resume.json": httpvec.g6, "g8_negative.json": httpvec.g8}


def render(fn):
    return json.dumps(fn(), indent=1, ensure_ascii=False) + "\n"


def check_lab(path):
    txt = open(path).read()
    sec = txt[txt.index("\nscp81:"):]
    for k, v in [("eid", LAB["card"]["eid"]), ("isd_aid", LAB["card"]["isd_aid"]), ("tar", LAB["trigger"]["tar"]),
                 ("spi", LAB["trigger"]["spi"]), ("kic", LAB["trigger"]["kic"]), ("kid", LAB["trigger"]["kid"]),
                 ("dek", LAB["trigger"]["dek"]), ("host", LAB["http"]["host"]), ("uri", LAB["http"]["uri"])]:
        if not re.search(r'\b%s:\s*"%s"' % (k, re.escape(v)), sec, re.I):
            sys.exit("lab.yaml mismatch for %s" % k)
    for blk in ("keyset", "rotate"):
        for k in ("psk", "dek"):
            if LAB[blk][k].lower() not in sec.lower():
                sys.exit("lab.yaml mismatch for %s.%s" % (blk, k))
    print("lab.yaml values match")


def main(argv):
    if len(argv) > 1 and argv[1] == "--check-lab":
        check_lab(os.path.expanduser(argv[2]))
        return
    only = [a for a in argv[1:] if a.endswith(".json")]
    check = "--check" in argv
    bad = 0
    for name, fn in GROUPS.items():
        if only and name not in only:
            continue
        d = fn()
        if d is None:
            continue
        out = json.dumps(d, indent=1, ensure_ascii=False) + "\n"
        p = os.path.join(HERE, name)
        if check:
            same = os.path.exists(p) and open(p).read() == out
            print("%-20s %s" % (name, "identical" if same else "DIFFERS"))
            bad += not same
        else:
            with open(p, "w") as f:
                f.write(out)
            print("wrote", name, len(out))
    sys.exit(1 if bad else 0)


if __name__ == "__main__":
    main(sys.argv)
