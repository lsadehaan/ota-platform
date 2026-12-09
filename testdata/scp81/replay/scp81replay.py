"""Shared code for replay_ras.py / replay_client.py (Python >= 3.13, stdlib only).

Written from the G4/G6/G8 vector files and the rules they cite (GP Amendment B v1.1.1 3.4,
SGP.02 2.4.4, RFC 9112 framing).  Imports nothing from pySim, onomondo-uicc or ota-platform.
"""
import json
import os
import socket
import ssl
import struct
import sys
import time

SUITES = "PSK-AES128-CBC-SHA256:PSK-AES128-GCM-SHA256"
GROUP_FILES = {"g4": "g4_http.json", "g6": "g6_resume.json", "g8": "g8_negative.json"}


# --------------------------------------------------------------------------- vectors
def default_vectors_dir():
    return os.path.normpath(os.path.join(os.path.dirname(os.path.abspath(__file__)), ".."))


def load_scenario(vectors_dir, ref):
    """ref = 'g4:amdB_a1_nominal'."""
    group, name = ref.split(":", 1)
    with open(os.path.join(vectors_dir, GROUP_FILES[group])) as f:
        doc = json.load(f)
    for s in doc["scenarios"]:
        if s["name"] == name:
            return s
    raise SystemExit("scenario %s not found" % ref)


def list_scenarios(vectors_dir):
    out = []
    for g, fn in GROUP_FILES.items():
        with open(os.path.join(vectors_dir, fn)) as f:
            for s in json.load(f)["scenarios"]:
                out.append("%s:%s" % (g, s["name"]))
    return out


def identity_bytes(spec):
    """An identity argument -> the octets sent in ClientKeyExchange.
    'hex:<hex>' = opaque octets; '@file' = the file's bytes (trailing newline stripped); else the text in UTF-8."""
    if spec.startswith("hex:"):
        return bytes.fromhex(spec[4:])
    if spec.startswith("@"):
        return open(spec[1:], "rb").read().rstrip(b"\r\n")
    return spec.encode("utf-8")


def python_ssl_identity(ident):
    """CPython's ssl module passes PSK identities as str: it decodes them as strict UTF-8 and cannot
    carry octet 00 (OpenSSL C string).  Returns the str form, or raises ValueError for octets it cannot carry."""
    if b"\x00" in ident:
        raise ValueError("identity contains octet 00: not possible with OpenSSL-based TLS stacks")
    try:
        return ident.decode("utf-8")
    except UnicodeDecodeError:
        raise ValueError("identity is not valid UTF-8: Python's ssl module cannot send or receive it "
                         "(use gnutls-serv --pskpasswd with a '#hex' user name, or openssl s_client)")


def parse_psk_args(items):
    """['identity=hex', 'hex:<identity hex>=hex', '@file=hex', ...] -> {identity octets: key}."""
    table = {}
    for it in items or []:
        ident, _, key = it.rpartition("=")
        table[identity_bytes(ident)] = bytes.fromhex(key)
    return table


# --------------------------------------------------------------------------- TLS
def server_context(psk_table, hint=None, suites=SUITES, transcript=None):
    ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    ctx.minimum_version = ssl.TLSVersion.TLSv1_2
    ctx.maximum_version = ssl.TLSVersion.TLSv1_2
    ctx.set_ciphers(suites)
    ctx.options |= ssl.OP_NO_TICKET

    def cb(identity):
        raw = (identity or "").encode("utf-8")
        key = psk_table.get(raw)
        if transcript:
            transcript.log("tls", "psk_identity", identity_hex=raw.hex().upper(), length=len(raw), known=key is not None)
        return key if key is not None else b""      # empty -> handshake fails (unknown identity)
    ctx.set_psk_server_callback(cb, identity_hint=hint)
    return ctx


def client_context(identity, psk, suites=SUITES, transcript=None):
    """identity: octets (or str); must be UTF-8 without 00 for Python's ssl module."""
    if isinstance(identity, bytes):
        identity = python_ssl_identity(identity)
    ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
    ctx.check_hostname = False
    ctx.verify_mode = ssl.CERT_NONE
    ctx.minimum_version = ssl.TLSVersion.TLSv1_2
    ctx.maximum_version = ssl.TLSVersion.TLSv1_2
    ctx.set_ciphers(suites)
    ctx.options |= ssl.OP_NO_TICKET

    def cb(hint):
        if transcript:
            transcript.log("tls", "identity_hint", hint=hint)
        return (identity, psk)
    ctx.set_psk_client_callback(cb)
    return ctx


# --------------------------------------------------------------------------- transcript
class Transcript:
    def __init__(self, path=None, quiet=False):
        self.f = open(path, "w") if path else None
        self.quiet = quiet
        self.failures = []
        self.t0 = time.monotonic()

    def log(self, kind, msg, **kw):
        rec = {"t": round(time.monotonic() - self.t0, 3), "kind": kind, "msg": msg}
        rec.update(kw)
        line = json.dumps(rec)
        if self.f:
            self.f.write(line + "\n")
            self.f.flush()
        if not self.quiet:
            print(line, file=sys.stderr)

    def fail(self, msg, **kw):
        self.failures.append(msg)
        self.log("FAIL", msg, **kw)

    def ok(self, msg, **kw):
        self.log("ok", msg, **kw)


# --------------------------------------------------------------------------- HTTP framing
class Peer:
    """Buffered reader over an SSLSocket."""

    def __init__(self, sock, timeout=10.0):
        self.s = sock
        self.buf = b""
        self.s.settimeout(timeout)
        self.closed = False

    def _fill(self):
        try:
            d = self.s.recv(65536)
        except (ssl.SSLEOFError, ConnectionResetError, ssl.SSLZeroReturnError):
            d = b""
        if not d:
            self.closed = True
            return False
        self.buf += d
        return True

    def read_until(self, marker):
        while marker not in self.buf:
            if not self._fill():
                raise EOFError("peer closed before %r" % marker)
        i = self.buf.index(marker) + len(marker)
        out, self.buf = self.buf[:i], self.buf[i:]
        return out

    def read_n(self, n):
        while len(self.buf) < n:
            if not self._fill():
                raise EOFError("peer closed (wanted %d bytes)" % n)
        out, self.buf = self.buf[:n], self.buf[n:]
        return out

    def wait_close(self, timeout):
        """True if the peer closes (EOF / close_notify) without sending more data."""
        self.s.settimeout(timeout)
        if self.buf:
            return False
        try:
            return not self._fill()
        except (socket.timeout, TimeoutError):
            return False
        except OSError:
            return True


def parse_head(raw):
    """Return (start_line, [(name, value)], problems[]) — tolerant of the receive-only quirks
    documented in G4 (no reason phrase, 'Name : value')."""
    text = raw.decode("latin-1")
    lines = text.split("\r\n")
    start = lines[0]
    hdrs, problems = [], []
    for ln in lines[1:]:
        if not ln:
            continue
        if ":" not in ln:
            problems.append("header line without colon: %r" % ln)
            continue
        n, v = ln.split(":", 1)
        if n != n.rstrip():
            problems.append("whitespace before colon in %r" % n)
        hdrs.append((n.strip().lower(), v.strip()))
    return start, hdrs, problems


def read_message(peer):
    """Read one HTTP message; return dict(start, headers, body, framing, raw, problems)."""
    head = peer.read_until(b"\r\n\r\n")
    start, hdrs, problems = parse_head(head)
    h = {}
    for n, v in hdrs:
        h.setdefault(n, v)
    raw = head
    framing = "none"
    body = b""
    if "chunked" in h.get("transfer-encoding", "").lower():
        framing = "chunked"
        while True:
            line = peer.read_until(b"\r\n")
            raw += line
            size = int(line.split(b";")[0].strip(), 16)
            if size == 0:
                tail = peer.read_until(b"\r\n")      # no trailers expected
                raw += tail
                break
            chunk = peer.read_n(size + 2)
            raw += chunk
            body += chunk[:-2]
    elif "content-length" in h:
        framing = "content-length"
        n = int(h["content-length"])
        body = peer.read_n(n)
        raw += body
    return {"start": start, "headers": h, "body": body, "framing": framing, "raw": raw, "problems": problems}


def norm_ct(v):
    return ";".join(p.strip() for p in v.lower().split(";"))


def expanded_tlvs(body):
    """The TLVs of an AF 80 ... 00 00 response template: [(tag, value)], or an error string."""
    if len(body) < 4 or body[:2] != b"\xAF\x80" or body[-2:] != b"\x00\x00":
        return "not an AF 80 ... 00 00 response template"
    out, i, end = [], 2, len(body) - 2
    while i < end:
        tag = body[i]
        b = body[i + 1] if i + 1 < end else 0xFF
        if b < 0x80:
            ln, j = b, i + 2
        else:
            n = b & 0x7F
            ln, j = int.from_bytes(body[i + 2:i + 2 + n], "big"), i + 2 + n
        if tag not in (0x23, 0x90, 0x81, 0x83) or j + ln > end:
            return "bad TLV at offset %d" % i
        out.append((tag, body[j:j + ln]))
        i = j + ln
    return out


def check_expanded_indefinite(body, want=None):
    """Shape check for card-dependent bodies: AF 80 <R-APDU / bad-format TLVs> 00 00.

    With `want` (the expected body), the TLV tags must match in order, and every TLV other than an
    R-APDU (23) must match exactly: only the R-APDU contents are card-dependent."""
    got = expanded_tlvs(body)
    if isinstance(got, str):
        return got
    if want is None:
        return None
    exp = expanded_tlvs(want)
    if isinstance(exp, str):
        return "expected body: " + exp
    if [t for t, _ in got] != [t for t, _ in exp]:
        return "TLV tags %s, expected %s" % (" ".join("%02X" % t for t, _ in got),
                                             " ".join("%02X" % t for t, _ in exp))
    for (t, v), (_, w) in zip(got, exp):
        if t != 0x23 and v != w:
            return "TLV %02X %s, expected %s" % (t, v.hex().upper(), w.hex().upper())
    return None


def check_request(msg, expect, profile, tolerant_body=False):
    """Compare a card POST with a G4/G6/G8 'expect' block; return list of problems."""
    p = []
    parts = msg["start"].split(" ")
    if len(parts) != 3 or parts[0] != expect["method"] or parts[2] != "HTTP/1.1":
        p.append("request line %r" % msg["start"])
    elif parts[1] != expect["uri"]:
        p.append("URI %r, expected %r" % (parts[1], expect["uri"]))
    for n, v in expect["headers"].items():
        got = msg["headers"].get(n)
        if got is None:
            p.append("missing header %s" % n)
        elif n == "content-type":
            if norm_ct(got) != norm_ct(v):
                p.append("content-type %r" % got)
        elif n == "x-admin-resume" or n == "x-admin-script-status":
            if got.lower() != v.lower():
                p.append("%s %r, expected %r" % (n, got, v))
        elif got != v:
            p.append("%s %r, expected %r" % (n, got, v))
    for n in expect["forbidden_headers"]:
        if n in msg["headers"]:
            if n in ("content-length",) and msg["headers"][n] == "0" and not expect["body"]:
                continue            # 'Content-Length: 0' on an empty POST is harmless
            p.append("unexpected header %s" % n)
    want = bytes.fromhex(expect["body"])
    if want:
        if profile == "sgp02" and msg["framing"] != "chunked":
            p.append("SGP.02 2.4.4.2 requires chunked request bodies, got %s" % msg["framing"])
        if msg["framing"] == "none":
            p.append("body without framing")
        if tolerant_body:
            err = check_expanded_indefinite(msg["body"], want)
            if err:
                p.append("body: " + err)
        elif msg["body"] != want:
            p.append("body %s, expected %s" % (msg["body"].hex().upper(), expect["body"]))
    elif msg["body"]:
        p.append("unexpected body")
    return p


def check_response(msg, step, exact):
    """Compare a RAS response with a G4/G6/G8 'ras' step; return list of problems."""
    want_raw = bytes.fromhex(step["bytes"])
    if exact:
        return [] if msg["raw"] == want_raw else ["bytes differ: got %s" % msg["raw"].hex().upper()]
    p = []
    want = read_message(_BytesPeer(want_raw))
    ws, gs = want["start"].split(" "), msg["start"].split(" ")
    if len(gs) < 2 or gs[0] != "HTTP/1.1" or gs[1] != ws[1]:
        p.append("status line %r, expected %r" % (msg["start"], want["start"]))
    for n in ("x-admin-protocol", "x-admin-next-uri", "scws-next-uri", "x-admin-targeted-application"):
        if want["headers"].get(n) != msg["headers"].get(n):
            p.append("%s %r, expected %r" % (n, msg["headers"].get(n), want["headers"].get(n)))
    if "content-type" in want["headers"] or "content-type" in msg["headers"]:
        if norm_ct(want["headers"].get("content-type", "")) != norm_ct(msg["headers"].get("content-type", "")):
            p.append("content-type %r" % msg["headers"].get("content-type"))
    if msg["body"] != want["body"]:
        p.append("body %s, expected %s" % (msg["body"].hex().upper(), want["body"].hex().upper()))
    return p


class _BytesPeer(Peer):
    def __init__(self, data):
        self.buf = data
        self.closed = False

    def _fill(self):
        return False


def hostport(s, default_port=8443):
    host, _, port = s.rpartition(":")
    return (host or s, int(port) if port else default_port)


def lab_psk(vectors_dir):
    """Lab identity/PSK from g1_trigger.json 'lab' block (public lab test values)."""
    with open(os.path.join(vectors_dir, "g1_trigger.json")) as f:
        lab = json.load(f)["lab"]
    return lab["psk_identity"], bytes.fromhex(lab["scp81_keyset"]["psk"])


def tls_close(conn):
    """Orderly end: send close_notify (answering the peer's), then close the socket."""
    try:
        conn.settimeout(1.0)
        conn.unwrap()
    except (OSError, ssl.SSLError, ValueError):
        pass
    try:
        conn.close()
    except OSError:
        pass


def hard_close(sock):
    """Drop the transport without a TLS close_notify (RST), to simulate a breakdown."""
    try:
        raw = socket.socket(fileno=os.dup(sock.fileno()))
        raw.setsockopt(socket.SOL_SOCKET, socket.SO_LINGER, struct.pack("ii", 1, 0))
        raw.close()
    except OSError:
        pass
    try:
        sock.close()
    except OSError:
        pass
