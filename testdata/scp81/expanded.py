"""TS 102 226 5.2 expanded remote command/response reference model (for vector generation).

Written from TS 102 226 V17.0.0 clauses 5.2.1 / 5.2.2 and TS 101 220 tables 7.18-7.20 only.
It drives a tiny simulated card (SimCard) whose behaviour is declared in the vectors, so a
consumer can replay the same R-APDUs against its own implementation.
"""
from scp81lib import ber_len, tlv, h, x

# TS 101 220 table 7.18-7.20 (expanded remote command / response)
T_CMD_DEF, T_CMD_INDEF = 0xAA, 0xAE
T_RSP_DEF, T_RSP_INDEF = 0xAB, 0xAF
T_CAPDU, T_RAPDU = 0x22, 0x23
T_IMMEDIATE, T_ERROR_ACTION, T_CHAINING = 0x81, 0x82, 0x83
T_COUNT, T_BAD_FORMAT = 0x80, 0x90
T_IA_RESPONSE, T_CHAIN_RESPONSE = 0x81, 0x83


def apdu_case(capdu):
    """ISO 7816-3 short-APDU case of a C-APDU (1..4)."""
    n = len(capdu)
    if n == 4:
        return 1
    if n == 5:
        return 2
    lc = capdu[4]
    if n == 5 + lc:
        return 3
    if n == 6 + lc:
        return 4
    raise ValueError("not a short APDU")


def sw_is_error(sw):
    """TS 102 226 5.2 item 3: 'an error (i.e. SW1 of the command indicates an error condition)'
    halts; warnings (62xx/63xx) and procedure bytes (61xx/9Fxx/91xx) do not.  62F1 is handled
    separately (truncation, 5.2.1.1)."""
    sw1 = sw >> 8
    return sw1 in (0x64, 0x65, 0x66, 0x67, 0x68, 0x69, 0x6A, 0x6B, 0x6C, 0x6D, 0x6E, 0x6F)


class SimCard:
    """Minimal UICC file model: MF 3F00 / DFTEST 7F4A / EFTARU 6F03 (120 B) / EFTPRU 6F06 (120 B,
    PIN-protected) / EFBIG 6F04 (300 B, lab-only addition) and EFRMA records (TS 103 481 B.3.1)."""

    FCP = {  # simulated FCP templates returned for SELECT with P2=04 (values are illustrative)
        0x6F03: h("62 0F 82 02 41 21 83 02 6F 03 8A 01 05 80 02 00 78"),
        0x6F04: h("62 10 82 02 41 21 83 02 6F 04 8A 01 05 80 02 01 2C"),
    }

    def __init__(self, max_response_data=None, proactive_session_ongoing=False, can_suspend=True):
        self.files = {
            0x6F03: bytearray(b"\xFF" * 120),
            0x6F06: bytearray(b"\xFF" * 120),
            0x6F04: bytearray(bytes((i & 0xFF) for i in range(300))),
        }
        self.dirs = {0x3F00, 0x7F4A}
        self.current_ef = None
        self.max_response_data = max_response_data
        self.proactive_session_ongoing = proactive_session_ongoing
        self.can_suspend = can_suspend
        self.chain_open = False          # script chaining context (TS 102 226 5.2.1.4)
        self.proactive_log = []          # proactive commands issued (D0 ... form)
        self.rma = {
            1: h("81 03 01 21 80 82 02 81 02 8D 0F 04 54 6F 6F 6C 6B 69 74 20 54 65 73 74 20 31"),
            2: h("81 03 01 01 01 82 02 81 82 92 05 01 3F 00 2F E2"),
            3: h("81 03 01 20 00 82 02 81 03 85 09 44 69 61 6C 20 54 6F 6E 65 8E 01 01 84 02 01 05"),
        }

    def proactive(self, ctlvs):
        self.proactive_log.append(x(tlv(0xD0, ctlvs)))

    def execute(self, capdu):
        cla, ins, p1, p2 = capdu[:4]
        case = apdu_case(capdu)
        if ins == 0xA4:
            fid = int.from_bytes(capdu[5:7], "big")
            if fid in self.dirs:
                self.current_ef = None
                return b"\x90\x00"
            if fid in self.files:
                self.current_ef = fid
                if p2 == 0x04:
                    return self.FCP[fid] + b"\x90\x00"
                return b"\x90\x00"
            return b"\x6A\x82"
        if self.current_ef is None:
            return b"\x69\x86"
        if self.current_ef == 0x6F06 and ins in (0xB0, 0xD6):
            return b"\x69\x82"
        if ins == 0xB2:                     # READ RECORD on a transparent EF
            return b"\x69\x81"
        data = self.files[self.current_ef]
        off = (p1 << 8) | p2
        if ins == 0xB0:
            le = capdu[4] if case == 2 else 0
            out = bytes(data[off:]) if le == 0 else bytes(data[off:off + le])
            if self.max_response_data is not None and len(out) > self.max_response_data:
                return out[: self.max_response_data] + b"\x62\xF1"
            return out + b"\x90\x00"
        if ins == 0xD6:
            lc = capdu[4]
            data[off:off + lc] = capdu[5:5 + lc]
            return b"\x90\x00"
        return b"\x6D\x00"


def parse_script(script):
    """Return (definite: bool, body bytes, framing_error or None)."""
    if script[0] == T_CMD_DEF:
        from scp81lib import parse_len
        ln, i = parse_len(script, 1)
        return True, script[i:i + ln], None
    if script[0] == T_CMD_INDEF and script[1] == 0x80:
        if script[-2:] != b"\x00\x00":
            raise ValueError("missing end-of-contents")
        return False, script[2:-2], None
    raise ValueError("not an expanded command script")


def run_script(card, script, count_len=None):
    """Execute an expanded remote command script on `card`; return (response bytes, trace).

    count_len: force the byte length of the count value (default: minimal BER integer)."""
    definite, body, _ = parse_script(script)
    executed = 0
    rapdus = []          # (tlv bytes, case) in execution order
    trace = []
    bad = None
    ia_error = None
    chain_error = None
    i = 0
    first = True
    early = None
    error_action = None   # last Error Action TLV value seen (None = none, b"" = no action)
    while i < len(body):
        tag = body[i]
        # length
        if i + 1 >= len(body):
            executed += 1
            bad = 0x03
            trace.append({"tlv_offset": i, "result": "bad format 03 (length not found)"})
            break
        b = body[i + 1]
        if b < 0x80:
            ln, j = b, i + 2
        elif b in (0x81, 0x82) and i + 1 + (b & 0x7F) < len(body):
            n = b & 0x7F
            ln = int.from_bytes(body[i + 2:i + 2 + n], "big")
            j = i + 2 + n
        else:
            executed += 1
            bad = 0x03
            trace.append({"tlv_offset": i, "result": "bad format 03 (length not found)"})
            break
        if tag not in (T_CAPDU, T_IMMEDIATE, T_ERROR_ACTION, T_CHAINING):
            executed += 1
            bad = 0x01
            trace.append({"tlv_offset": i, "result": "bad format 01 (unknown tag %02X)" % tag})
            break
        if j + ln > len(body) or (tag == T_CAPDU and ln < 4):
            executed += 1
            bad = 0x02
            trace.append({"tlv_offset": i, "result": "bad format 02 (wrong length)"})
            break
        val = body[j:j + ln]
        i = j + ln
        if tag == T_CHAINING:
            executed += 1
            v = val[0]
            if v in (0x02, 0x03) and not card.chain_open:
                chain_error = 0x01
                trace.append({"tlv": x(tlv(tag, val)), "result": "script chaining error 01 (no previous script)"})
                break
            card.chain_open = v in (0x01, 0x11, 0x02)
            trace.append({"tlv": x(tlv(tag, val)), "result": "script chaining %02X" % v})
            first = False
            continue
        if tag == T_IMMEDIATE:
            executed += 1
            if ln == 1 and val[0] == 0x81:
                if card.proactive_session_ongoing and not card.can_suspend:
                    ia_error = 0x01
                    trace.append({"tlv": x(tlv(tag, val)), "result": "suspension error"})
                    break
                trace.append({"tlv": x(tlv(tag, val)), "result": "proactive session indication"})
            elif ln == 1 and val[0] == 0x82:
                trace.append({"tlv": x(tlv(tag, val)), "result": "early response"})
                early = executed
                # TS 102 226 5.2.1.2: response is sent now; remaining TLVs are processed but
                # no further response data is sent.
            elif ln == 1 and 0x01 <= val[0] <= 0x7F:
                card.proactive(card.rma[val[0]])
                trace.append({"tlv": x(tlv(tag, val)), "result": "proactive command from EFRMA record %d" % val[0]})
            else:
                card.proactive(val)
                trace.append({"tlv": x(tlv(tag, val)), "result": "proactive command"})
            continue
        if tag == T_ERROR_ACTION:
            executed += 1
            error_action = val
            trace.append({"tlv": x(tlv(tag, val)), "result": "error action registered"})
            continue
        # C-APDU
        executed += 1
        rsp = card.execute(val)
        case = apdu_case(val)
        rtlv = tlv(T_RAPDU, rsp)
        if early is None:
            rapdus.append((rtlv, case))
        sw = int.from_bytes(rsp[-2:], "big")
        trace.append({"capdu": x(val), "case": case, "rapdu": x(rsp)})
        if sw == 0x62F1:
            trace.append({"result": "62F1 truncation: processing stops"})
            break
        if sw_is_error(sw):
            if error_action:
                if len(error_action) == 1:
                    card.proactive(card.rma[error_action[0]])
                else:
                    card.proactive(error_action)
            trace.append({"result": "error SW: processing stops"})
            break
    if early is not None:
        executed_reported = early
    else:
        executed_reported = executed
    # ---- build response
    if definite:
        if count_len:
            cnt = executed_reported.to_bytes(count_len, "big")
        else:
            # ISO/IEC 8825-1 INTEGER, minimal two's complement: 7F -> 7F, 128 -> 00 80
            cnt = executed_reported.to_bytes(executed_reported.bit_length() // 8 + 1, "big")
        if ia_error is not None:
            inner = tlv(T_COUNT, cnt) + tlv(T_IA_RESPONSE, bytes([ia_error]))
        elif chain_error is not None:
            inner = tlv(T_COUNT, cnt) + tlv(T_CHAIN_RESPONSE, bytes([chain_error]))
        else:
            inner = tlv(T_COUNT, cnt)
            sel = []
            for k, (rt, case) in enumerate(rapdus):
                last = k == len(rapdus) - 1
                if case in (2, 4) or (last and bad is None):
                    sel.append(rt)
            inner += b"".join(sel)
            if bad is not None:
                inner += tlv(T_BAD_FORMAT, bytes([bad]))
        return tlv(T_RSP_DEF, inner), trace
    inner = b""
    if ia_error is not None:
        inner = tlv(T_IA_RESPONSE, bytes([ia_error]))
    elif chain_error is not None:
        inner = tlv(T_CHAIN_RESPONSE, bytes([chain_error]))
    else:
        inner = b"".join(rt for rt, _ in rapdus)
        if bad is not None:
            inner += tlv(T_BAD_FORMAT, bytes([bad]))
    return bytes([T_RSP_INDEF, 0x80]) + inner + b"\x00\x00", trace


def script(definite, tlvs):
    body = b"".join(tlvs)
    if definite:
        return tlv(T_CMD_DEF, body)
    return bytes([T_CMD_INDEF, 0x80]) + body + b"\x00\x00"


def capdu(hexstr):
    return tlv(T_CAPDU, h(hexstr))
