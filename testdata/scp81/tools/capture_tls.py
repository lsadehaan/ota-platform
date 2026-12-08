#!/usr/bin/env python3
"""Capture the G3 TLS-PSK pcaps (and the G8 TLS negative pcaps) between independent TLS
stacks on 127.0.10.64 (lab service scp81_tls_peers), then verify each with tshark
(`-o tls.psk:<hex>`) and write g3_tls.json.

  python3 tools/capture_tls.py            # capture everything into pcap/, write g3_tls.json
  python3 tools/capture_tls.py --analyse  # re-run only the tshark checks on existing pcaps
  python3 tools/capture_tls.py --only=opaque   # recapture the matching captures, re-analyse the rest

Peers: OpenSSL s_server/s_client (3.0.13), GnuTLS gnutls-serv/gnutls-cli (3.8.3) and
Python 3.13 ssl (OpenSSL 3.5.5) via replay/replay_ras.py + replay/replay_client.py.
The pcaps differ on every run (random values); g3_tls.json records only deterministic
facts (parameters, observed negotiated values, check results).
"""
import hashlib
import json
import os
import signal
import subprocess
import sys
import tempfile
import time

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.normpath(os.path.join(HERE, ".."))
PCAP = os.path.join(ROOT, "pcap")
PY313 = os.environ.get("PY313", "/home/ubuntu/.local/share/uv/python/cpython-3.13-linux-aarch64-gnu/bin/python3.13")
IP = "127.0.10.64"
# ports of our own on the lab peer address: the lab's scp81 smoke tests use 127.0.10.64:8443 and the scp81 RAS
# 127.0.10.61:8444, and gnutls-serv binds every address, so 8443/8444 collide while those run
P_OPENSSL, P_GNUTLS = 18443, 18444
HINT = "scp81-lab"

sys.path.insert(0, ROOT)
lab = json.load(open(os.path.join(ROOT, "g1_trigger.json")))["lab"]
IDENT = lab["psk_identity"]
PSK = lab["scp81_keyset"]["psk"].lower()
G4 = json.load(open(os.path.join(ROOT, "g4_http.json")))
_a1 = [s for s in G4["scenarios"] if s["name"] == "amdB_a1_nominal_chunked"][0]
POST1 = bytes.fromhex(_a1["steps"][0]["canonical"])
RESP_204 = bytes.fromhex([s for s in _a1["steps"] if s["kind"] == "response"][-1]["bytes"])

OSSL = {"cbc": "PSK-AES128-CBC-SHA256", "gcm": "PSK-AES128-GCM-SHA256"}
GTLS = {"cbc": "NORMAL:-VERS-ALL:+VERS-TLS1.2:-KX-ALL:+PSK:-CIPHER-ALL:+AES-128-CBC:-MAC-ALL:+SHA256:%NO_TICKETS",
        "gcm": "NORMAL:-VERS-ALL:+VERS-TLS1.2:-KX-ALL:+PSK:-CIPHER-ALL:+AES-128-GCM:-MAC-ALL:+AEAD:%NO_TICKETS"}
# %NO_TICKETS: gnutls-cli 3.8.3 --noticket still sends an empty session_ticket extension (type 35); the priority keyword removes it
SUITE_ID = {"cbc": "0x00ae", "gcm": "0x00a8"}
MFL_CODE = {512: "1", 1024: "2"}


def opaque_identity(n, kind):
    """Synthetic operator-style opaque PSK identity, fixed seed (no real data): SHA-256 in counter mode over
    'scp81-opaque-identity|<n>|<i>', cut to n octets. kind 'binary': octet 00 replaced by 01 (OpenSSL-based
    stacks cannot carry 00); kind 'text': each octet mapped to printable ASCII 0x21 + (b mod 94)."""
    out, i = b"", 0
    while len(out) < n:
        out += hashlib.sha256(b"scp81-opaque-identity|%d|%d" % (n, i)).digest()
        i += 1
    out = out[:n]
    if kind == "binary":
        return bytes(b if b else 1 for b in out)
    return bytes(0x21 + b % 94 for b in out)


OPAQUE = {(n, k): opaque_identity(n, k) for n in (74, 128) for k in ("binary", "text")}


def tool_versions():
    v = {}
    v["openssl"] = subprocess.run(["openssl", "version"], capture_output=True, text=True).stdout.strip()
    v["gnutls"] = subprocess.run(["gnutls-cli", "--version"], capture_output=True, text=True).stdout.splitlines()[0]
    v["python"] = subprocess.run([PY313, "-c", "import ssl,sys;print(sys.version.split()[0], ssl.OPENSSL_VERSION)"],
                                 capture_output=True, text=True).stdout.strip()
    v["tshark"] = subprocess.run(["tshark", "--version"], capture_output=True, text=True).stdout.splitlines()[0]
    v["dumpcap"] = subprocess.run(["dumpcap", "--version"], capture_output=True, text=True).stdout.splitlines()[0]
    return v


def start_capture(path):
    p = subprocess.Popen(["sg", "wireshark", "-c", "exec dumpcap -q -i lo -f 'host %s and tcp port (%d or %d)' -w %s" % (IP, P_OPENSSL, P_GNUTLS, path)],
                         start_new_session=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    time.sleep(1.5)
    return p


def stop(p, sig=signal.SIGTERM):
    try:
        os.killpg(p.pid, sig)
    except ProcessLookupError:
        pass
    try:
        p.wait(5)
    except subprocess.TimeoutExpired:
        os.killpg(p.pid, signal.SIGKILL)


def feeder(data, delay):
    """A shell fragment that writes `data` after `delay` seconds and then stays open."""
    f = tempfile.NamedTemporaryFile(delete=False)
    f.write(data)
    f.close()
    return "(sleep %s; cat %s; sleep 4)" % (delay, f.name)


# --------------------------------------------------------------------------- servers
def srv_openssl(suite, hint=None, tls11=False):
    cmd = "openssl s_server -accept %s:%d -naccept 1 -nocert -psk %s -psk_identity %s -no_ticket" % (IP, P_OPENSSL, PSK, IDENT)
    if tls11:
        cmd += " -tls1_1 -cipher 'PSK-AES128-CBC-SHA@SECLEVEL=0'"
    else:
        cmd += " -tls1_2 -cipher %s" % OSSL[suite]
    if hint is not None:
        cmd += " -psk_hint '%s'" % hint
    return subprocess.Popen(["bash", "-c", "%s | timeout 12 %s -quiet" % (feeder(RESP_204, 2), cmd)],
                            start_new_session=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)


def srv_gnutls(suite, hint=None, passwd_psk=None, identity=None):
    pw = tempfile.NamedTemporaryFile("w", delete=False)
    user = "#" + identity.hex() if identity is not None else IDENT      # '#hex': GnuTLS opaque user name
    pw.write("%s:%s\n" % (user, passwd_psk or PSK))
    pw.close()
    cmd = ["timeout", "14", "gnutls-serv", "-p", str(P_GNUTLS), "--pskpasswd", pw.name, "--priority", GTLS[suite],
           "--echo", "--disable-client-cert", "--noticket"]
    if hint is not None:
        cmd += ["--pskhint", hint]
    return subprocess.Popen(cmd, start_new_session=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)


def srv_python(scenario, suites=None, hint=None, port=P_OPENSSL, identity=None):
    ident = "hex:" + identity.hex() if identity is not None else IDENT
    cmd = [PY313, os.path.join(ROOT, "replay", "replay_ras.py"), "--listen", "%s:%d" % (IP, port), "--scenario", scenario,
           "--psk", "%s=%s" % (ident, PSK), "--quiet", "--timeout", "5", "--no-retry-window", "1"]
    if suites:
        cmd += ["--suites", suites]
    if hint is not None:
        cmd += ["--hint", hint]
    return subprocess.Popen(cmd, start_new_session=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)


# --------------------------------------------------------------------------- clients
def cli_openssl(port, suite, mfl=None, identity=IDENT, psk=PSK, extra=""):
    cmd = 'openssl s_client -connect %s:%d -tls1_2 -cipher %s -psk_identity "$PSKID" -psk %s -noservername -quiet -no_ticket %s' % (
        IP, port, OSSL[suite] if suite in OSSL else suite, psk, extra)
    if mfl:
        cmd += " -maxfraglen %d" % mfl
    env = dict(os.environb)
    env[b"PSKID"] = identity if isinstance(identity, bytes) else identity.encode()
    return subprocess.run(["bash", "-c", "%s | timeout 8 %s" % (feeder(POST1, 0.5), cmd)], capture_output=True, env=env)


def cli_gnutls(port, suite, recordsize=None):
    cmd = "gnutls-cli %s -p %d --pskusername %s --pskkey %s --priority '%s' --noticket" % (IP, port, IDENT, PSK, GTLS[suite])
    if recordsize:
        cmd += " --recordsize %d" % recordsize
    return subprocess.run(["bash", "-c", "%s | timeout 8 %s" % (feeder(POST1, 0.5), cmd)], capture_output=True)


def cli_python(scenario, suites=None, identity=IDENT, psk=PSK, port=P_OPENSSL):
    cmd = [PY313, os.path.join(ROOT, "replay", "replay_client.py"), "--connect", "%s:%d" % (IP, port), "--scenario", scenario,
           "--identity", identity, "--psk", psk, "--quiet", "--timeout", "5", "--exact"]
    if suites:
        cmd += ["--suites", suites]
    return subprocess.run(cmd, capture_output=True)


# --------------------------------------------------------------------------- tshark analysis
def tshark_fields(path, psk, filt, fields):
    cmd = ["tshark", "-r", path, "-o", "tls.psk:%s" % psk, "-d", "tcp.port==%d,tls" % P_OPENSSL,
           "-d", "tcp.port==%d,tls" % P_GNUTLS, "-Y", filt, "-T", "fields", "-E", "separator=|", "-E", "occurrence=a",
           "-E", "aggregator=,"]
    for f in fields:
        cmd += ["-e", f]
    out = subprocess.run(cmd, capture_output=True, text=True).stdout.strip().splitlines()
    return [dict(zip(fields, ln.split("|"))) for ln in out]


def decrypted_stream(path, psk):
    out = subprocess.run(["tshark", "-r", path, "-o", "tls.psk:%s" % psk, "-d", "tcp.port==%d,tls" % P_OPENSSL,
                          "-d", "tcp.port==%d,tls" % P_GNUTLS, "-q", "-z", "follow,tls,ascii,0"],
                         capture_output=True, text=True).stdout
    return out


def text_field(v):
    """tshark prints string fields either as text or as colon-separated hex."""
    if v is None:
        return None
    if v in ("", "<MISSING>"):
        return ""
    try:
        return bytes.fromhex(v.replace(":", "")).decode()
    except ValueError:
        return v


def analyse(path, psk, mfl):
    ch = tshark_fields(path, psk, "tls.handshake.type==1",
                       ["tls.record.version", "tls.handshake.version", "tls.handshake.session_id_length",
                        "tls.handshake.ciphersuite", "tls.handshake.comp_method", "tls.handshake.extension.type",
                        "tls.handshake.max_fragment_length", "tls.handshake.extensions.session_ticket"])
    sh = tshark_fields(path, psk, "tls.handshake.type==2",
                       ["tls.handshake.version", "tls.handshake.ciphersuite", "tls.handshake.max_fragment_length",
                        "tls.handshake.session_id_length"])
    ske = tshark_fields(path, psk, "tls.handshake.type==12", ["tls.handshake.hint_len", "tls.handshake.hint"])
    cke = tshark_fields(path, psk, "tls.handshake.type==16", ["tls.handshake.identity"])
    sids = [c["tls.handshake.session_id_length"] for c in tshark_fields(path, psk, "tls.handshake.type==1", ["tls.handshake.session_id_length"])]
    al = tshark_fields(path, psk, "tls.alert_message", ["tls.alert_message.level", "tls.alert_message.desc"])
    rec = tshark_fields(path, psk, "tls.record", ["tls.record.length"])
    stream = decrypted_stream(path, psk)
    obs = {
        "client_hello_count": len(ch),
        "client_hello_session_id_lengths": [int(v) for v in sids if v],
        "client_key_exchanges": len(cke),
        "client_hello": ch[0] if ch else None,
        "server_hello": sh[0] if sh else None,
        "server_key_exchange": ske[0] if ske else None,
        "psk_identity_sent_hex": cke[0]["tls.handshake.identity"].replace(":", "").upper() if cke else None,
        "alerts": [{"level": int(a["tls.alert_message.level"]), "description": int(a["tls.alert_message.desc"])} for a in al],
        "max_record_length": max([int(r["tls.record.length"].split(",")[0]) for r in rec if r["tls.record.length"]] or [0]),
        "decrypted_post": "POST /scp81/admin" in stream,
    }
    checks = {}
    if ch:
        c = ch[0]
        checks["annexH_record_version_0303"] = c["tls.record.version"].split(",")[0] == "0x0303"
        checks["annexH_client_hello_version_0303"] = c["tls.handshake.version"] == "0x0303"
        checks["annexH_session_id_empty"] = c["tls.handshake.session_id_length"] == "0"
        checks["annexH_psk_suite_offered"] = any(s in c["tls.handshake.ciphersuite"].split(",") for s in ("0x00ae", "0x00a8"))
        checks["annexH_null_compression_only"] = c["tls.handshake.comp_method"] == "0"
        if mfl:
            checks["annexH_mfl_requested"] = c["tls.handshake.max_fragment_length"] == MFL_CODE[mfl]
        checks["no_session_ticket_ext"] = "35" not in c["tls.handshake.extension.type"].split(",")
    obs["tls_psk_decrypts"] = obs["decrypted_post"]
    return obs, checks


# --------------------------------------------------------------------------- matrix
def matrix():
    M = []
    for srv, port in (("openssl", P_OPENSSL), ("gnutls", P_GNUTLS)):
        for suite in ("cbc", "gcm"):
            for mfl in (512, 1024, None):
                for hint in ("none", "empty", "set"):
                    if srv == "openssl" and hint == "empty":
                        continue          # s_server cannot send an empty hint ("" == no hint)
                    if (mfl, hint) not in ((512, "none"), (1024, "set"), (None, "empty"), (None, "set"), (512, "set")):
                        continue
                    M.append({"name": "g3_%s_srv_openssl_cli_%s_mfl%s_hint_%s" % (srv, suite, mfl or "none", hint),
                              "server": srv, "client": "openssl", "port": port, "suite": suite, "mfl": mfl, "hint": hint})
    for suite in ("cbc", "gcm"):
        M.append({"name": "g3_openssl_srv_gnutls_cli_%s" % suite, "server": "openssl", "client": "gnutls", "port": P_OPENSSL,
                  "suite": suite, "mfl": None, "hint": "set", "recordsize": 512})
        M.append({"name": "g3_python_srv_python_cli_%s_full_session" % suite, "server": "python", "client": "python",
                  "port": P_OPENSSL, "suite": suite, "mfl": None, "hint": "none"})
        M.append({"name": "g3_python_srv_openssl_cli_%s_mfl512" % suite, "server": "python", "client": "openssl",
                  "port": P_OPENSSL, "suite": suite, "mfl": 512, "hint": "set"})
    # opaque operator-style identities (synthetic, fixed seed)
    for n in (74, 128):
        M.append({"name": "g3_opaque%d_binary_gnutls_srv_openssl_cli" % n, "server": "gnutls", "client": "openssl",
                  "port": P_GNUTLS, "suite": "cbc", "mfl": 512, "hint": "none", "opaque": (n, "binary")})
        M.append({"name": "g3_opaque%d_text_python_srv_openssl_cli" % n, "server": "python", "client": "openssl",
                  "port": P_OPENSSL, "suite": "gcm", "mfl": None, "hint": "none", "opaque": (n, "text")})
    # G8 negatives
    M.append({"name": "g8_unknown_identity_py313", "server": "python", "client": "openssl", "port": P_OPENSSL, "suite": "cbc",
              "mfl": 512, "hint": "none", "identity": "unknown-identity", "negative": "unknown identity"})
    M.append({"name": "g8_opaque74_binary_unknown_gnutls", "server": "gnutls", "client": "openssl", "port": P_GNUTLS,
              "suite": "cbc", "mfl": None, "hint": "none", "opaque": (74, "binary"), "client_identity_flip_last": True,
              "negative": "opaque identity unknown to the server (last octet differs)"})
    M.append({"name": "g8_opaque128_text_unknown_py313", "server": "python", "client": "openssl", "port": P_OPENSSL,
              "suite": "gcm", "mfl": None, "hint": "none", "opaque": (128, "text"), "client_prefix": 74,
              "negative": "server holds a 128-octet opaque identity, client sends its first 74 octets (prefix)"})
    M.append({"name": "g8_wrong_psk_gnutls", "server": "gnutls", "client": "openssl", "port": P_GNUTLS, "suite": "gcm",
              "mfl": None, "hint": "none", "server_psk": "00" * 16, "negative": "wrong PSK (server holds another key)"})
    M.append({"name": "g8_tls11_server_hello", "server": "openssl-tls11", "client": "openssl", "port": P_OPENSSL,
              "suite": "PSK-AES128-CBC-SHA256:PSK-AES128-CBC-SHA@SECLEVEL=0", "mfl": None, "hint": "none",
              "negative": "server answers TLS 1.1; a TLS 1.2-only client must send alert 02/46"})
    M.append({"name": "g8_resumption_attempt", "server": "python-twice", "client": "openssl-resume", "port": P_OPENSSL,
              "suite": "cbc", "mfl": None, "hint": "none",
              "negative": "client offers the session of a previous connection; the RAS must do a full handshake (SGP.02 2.4.4.1)"})
    return M


def server_identity(m):
    return OPAQUE[m["opaque"]] if m.get("opaque") else None


def client_identity(m):
    if m.get("client_prefix"):
        return OPAQUE[m["opaque"]][:m["client_prefix"]]
    if m.get("opaque"):
        i = OPAQUE[m["opaque"]]
        return i[:-1] + bytes([i[-1] ^ 0x01]) if m.get("client_identity_flip_last") else i
    return m.get("identity", IDENT).encode()


def run_one(m):
    path = os.path.join(PCAP, m["name"] + ".pcapng")
    if os.path.exists(path):
        os.unlink(path)
    cap = start_capture(path)
    hint = {"none": None, "empty": "", "set": HINT}[m["hint"]]
    srv = None
    notes = []
    try:
        if m["server"] == "openssl":
            srv = srv_openssl(m["suite"], hint)
        elif m["server"] == "openssl-tls11":
            srv = srv_openssl("cbc", None, tls11=True)
        elif m["server"] == "gnutls":
            srv = srv_gnutls(m["suite"], hint, m.get("server_psk"), server_identity(m))
        elif m["server"] == "python":
            sc = "g4:amdB_a1_nominal_chunked" if m["client"] == "python" else "g4:amdB_a4_resume_request"  # a4: first answer is 204
            srv = srv_python(sc, OSSL[m["suite"]], hint, identity=server_identity(m))
        elif m["server"] == "python-twice":
            srv = None
        time.sleep(1.0)
        if m["client"] == "openssl":
            r = cli_openssl(m["port"], m["suite"], m["mfl"], client_identity(m))
        elif m["client"] == "gnutls":
            r = cli_gnutls(m["port"], m["suite"], m.get("recordsize"))
        elif m["client"] == "python":
            r = cli_python("g4:amdB_a1_nominal_chunked", OSSL[m["suite"]])
            notes.append("replay_client exit %d" % r.returncode)
        elif m["client"] == "openssl-resume":
            sess = tempfile.NamedTemporaryFile(delete=False).name
            for k in (1, 2):
                srv = srv_python("g4:amdB_a4_resume_request", OSSL["cbc"], None)
                time.sleep(1.0)
                extra = "-sess_out %s" % sess if k == 1 else "-sess_in %s" % sess
                cli_openssl(m["port"], "cbc", None, extra=extra)
                stop(srv)
                time.sleep(0.5)
            srv = None
        time.sleep(1.0)
    finally:
        if srv:
            stop(srv)
        time.sleep(0.5)
        stop(cap, signal.SIGINT)
    return path, notes


def hexval(v):
    """tshark '0x00ae' -> '00AE' (byte-string convention); None stays None."""
    return v[2:].upper() if v else None


def intval(v):
    return int(v) if v not in (None, "") else None


def manifest_entry(m, path, notes):
    psk = PSK
    obs, checks = analyse(path, psk, m["mfl"])
    e = {"name": m["name"], "pcap": "pcap/" + os.path.basename(path), "server": m["server"], "client": m["client"],
         "address": "%s:%d" % (IP, m["port"]),
         "suite_requested": OSSL.get(m["suite"], m["suite"]), "mfl_requested": m["mfl"], "hint_state": m["hint"],
         "psk_hex": PSK.upper()}
    sid = server_identity(m) or IDENT.encode()
    cid = client_identity(m)
    e["server_identity_hex"] = sid.hex().upper()
    e["client_identity_hex"] = cid.hex().upper()
    e["client_identity_length"] = len(cid)
    e["client_identity_text"] = cid.decode() if all(0x20 < b < 0x7F for b in cid) else None
    if m.get("opaque"):
        e["opaque_identity"] = {"length": m["opaque"][0], "kind": m["opaque"][1]}
    if m.get("negative"):
        e["negative"] = m["negative"]
    if m.get("server_psk"):
        e["server_psk_hex"] = m["server_psk"].upper()
    if m.get("recordsize"):
        e["gnutls_recordsize"] = m["recordsize"]
    e["observed"] = {
        "negotiated_suite": hexval((obs["server_hello"] or {}).get("tls.handshake.ciphersuite")),
        "server_hello_version": hexval((obs["server_hello"] or {}).get("tls.handshake.version")),
        "server_mfl_echo": intval((obs["server_hello"] or {}).get("tls.handshake.max_fragment_length")),
        "client_hellos": obs["client_hello_count"],
        "client_hello_session_id_lengths": obs["client_hello_session_id_lengths"],
        "full_handshakes": obs["client_key_exchanges"],
        "resumed_handshakes": max(0, obs["client_hello_count"] - obs["client_key_exchanges"]) if obs["client_key_exchanges"] else 0,
        "client_hello_session_id_length": intval((obs["client_hello"] or {}).get("tls.handshake.session_id_length")),
        "server_hello_session_id_length": intval((obs["server_hello"] or {}).get("tls.handshake.session_id_length")),
        "hint_sent": obs["server_key_exchange"] is not None,
        "hint_value": text_field(obs["server_key_exchange"]["tls.handshake.hint"]) if obs["server_key_exchange"] else None,
        "psk_identity_sent_hex": obs["psk_identity_sent_hex"],
        "psk_identity_sent_matches_client": obs["psk_identity_sent_hex"] == cid.hex().upper(),
        "alerts": obs["alerts"],
        "decrypts_with_tls_psk": obs["tls_psk_decrypts"],
    }
    e["client_hello_checks"] = checks
    e["pcap_sha256"] = hashlib.sha256(open(path, "rb").read()).hexdigest().upper()
    e["verify_command"] = "tshark -r %s -o tls.psk:%s -d tcp.port==%d,tls -q -z follow,tls,ascii,0" % (e["pcap"], PSK.upper(), m["port"])
    if notes:
        e["notes"] = notes
    return e


def main():
    os.makedirs(PCAP, exist_ok=True)
    analyse_only = "--analyse" in sys.argv
    only = [a.split("=", 1)[1] for a in sys.argv if a.startswith("--only=")]   # recapture only names containing these
    entries = []
    for m in matrix():
        path = os.path.join(PCAP, m["name"] + ".pcapng")
        notes = []
        if not analyse_only and (not only or any(o in m["name"] for o in only)):
            path, notes = run_one(m)
        e = manifest_entry(m, path, notes)
        entries.append(e)
        print("%-58s suite=%s mfl=%s hint=%s decrypt=%s alerts=%s" % (
            m["name"], e["observed"]["negotiated_suite"], e["observed"]["server_mfl_echo"], e["observed"]["hint_sent"],
            e["observed"]["decrypts_with_tls_psk"], ["%d/%d" % (a["level"], a["description"]) for a in e["observed"]["alerts"]]))
    doc = {"group": "G3", "title": "TLS 1.2 PSK captures between independent stacks", "generator": "testdata/scp81/tools/capture_tls.py",
           "schema_version": 1,
           "sources": ["GP Amendment B v1.1.1 3.3.2 (PSK TLS, MFL)", "SGP.02 v4.2 2.4.4.1", "SGP.11 v4.2.2 Annex H (TLS records)",
                       "RFC 4279, RFC 5487, RFC 6066 4 (max_fragment_length)"],
           "tools": tool_versions(),
           "lab": {"address": IP, "psk_identity": IDENT, "psk_hex": PSK.upper(), "hint_when_set": HINT},
           "synthetic_opaque_identities": {
               "rule": "SHA-256 counter mode over 'scp81-opaque-identity|<length>|<i>' (i = 0, 1, ...), cut to <length>; "
                       "binary: octet 00 -> 01; text: octet b -> 0x21 + (b mod 94)",
               "note": "RFC 4279 5.1 asks for UTF-8 identities; operator cards may use opaque octets. Python's ssl module "
                       "only carries UTF-8 without 00, so binary identities are served by gnutls-serv ('#hex' user names) "
                       "and sent by openssl s_client.",
               "identities": [{"length": n, "kind": k, "hex": v.hex().upper()} for (n, k), v in sorted(OPAQUE.items())]},
           "note": "pcaps are not byte-reproducible; this manifest records only deterministic facts. "
                   "'empty' hint: only GnuTLS can send it (ServerKeyExchange with a zero-length hint); OpenSSL s_server and "
                   "Python ssl treat an empty hint as no hint. gnutls-serv runs with --echo, so it echoes the POST and ends "
                   "with an alert when the s_client feeder stops; the openssl/gnutls clients only send the first POST (TLS-level "
                   "captures), the python/python captures run a whole G4 scenario. OpenSSL clients send the ClientHello record "
                   "with version 03 01 (annexH_record_version_0303 false): the card must send 03 03, a RAS must accept both. "
                   "The 'decrypts_with_tls_psk' check: tshark with -o tls.psk decrypts the stream and finds the first POST.",
           "captures": entries}
    if not analyse_only:
        doc["tools"] = tool_versions()
    with open(os.path.join(ROOT, "g3_tls.json"), "w") as f:
        f.write(json.dumps(doc, indent=1) + "\n")


if __name__ == "__main__":
    main()
