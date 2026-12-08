#!/usr/bin/env python3
"""Replay client: plays the card side of a G4/G6/G8 scenario against any RAS (TLS-PSK) and
checks the RAS responses.  Python >= 3.13, stdlib only.

  replay_client.py --connect 127.0.10.61:8443 --scenario g4:amdB_a1_nominal --identity <id> --psk <hex>
  replay_client.py --connect 127.0.10.62:8443 --scenario g4:amdB_a1_nominal --lab

Responses are compared semantically by default (status code, X-Admin-* headers, Content-Type,
de-framed body); --exact compares the raw bytes.  Exit status: 0 pass, 1 fail, 2 not applicable.
"""
import argparse
import socket
import ssl
import sys
import time

import scp81replay as R


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--connect", default="127.0.10.62:8443", help="RAS host:port")
    ap.add_argument("--scenario", help="group:name")
    ap.add_argument("--identity", help="PSK identity sent in ClientKeyExchange: text, hex:<octets> (opaque) or @file")
    ap.add_argument("--psk", help="PSK in hex")
    ap.add_argument("--lab", action="store_true", help="use the lab identity/PSK from g1_trigger.json")
    ap.add_argument("--suites", default=R.SUITES)
    ap.add_argument("--vectors", default=R.default_vectors_dir())
    ap.add_argument("--transcript")
    ap.add_argument("--timeout", type=float, default=15.0)
    ap.add_argument("--connect-retries", type=float, default=10.0, help="seconds to keep retrying the first connect")
    ap.add_argument("--retry-delay", type=float, default=0.5, help="delay before a reconnect (G6)")
    ap.add_argument("--exact", action="store_true", help="byte-exact response comparison")
    ap.add_argument("--quiet", action="store_true")
    a = ap.parse_args()
    if not a.scenario:
        ap.error("--scenario is required")
    if a.lab:
        a.identity, key = R.lab_psk(a.vectors)
        a.psk = a.psk or key.hex()
    if not (a.identity and a.psk):
        ap.error("give --identity and --psk, or --lab")
    sc = R.load_scenario(a.vectors, a.scenario)
    T = R.Transcript(a.transcript, a.quiet)
    try:
        ident = R.identity_bytes(a.identity)
        R.python_ssl_identity(ident)
    except ValueError as e:
        ap.error(str(e))
    ctx = R.client_context(ident, bytes.fromhex(a.psk), a.suites, T)
    host, port = R.hostport(a.connect)
    T.log("info", "start", ras="%s:%d" % (host, port), scenario=a.scenario, identity_hex=ident.hex().upper())
    conn = peer = None
    first = [True]

    def connect(expect_fail=False):
        deadline = time.monotonic() + (a.connect_retries if first[0] else a.timeout)
        first[0] = False
        while True:
            try:
                s = socket.create_connection((host, port), timeout=a.timeout)
                break
            except OSError:
                if time.monotonic() > deadline:
                    raise
                time.sleep(0.2)
        try:
            c = ctx.wrap_socket(s, server_hostname=None)
        except (ssl.SSLError, OSError) as e:
            T.log("tls", "handshake failed", error=str(e))
            if not expect_fail:
                T.fail("TLS handshake failed: %s" % e)
            return None, None
        T.log("tls", "handshake ok", version=c.version(), cipher=c.cipher()[0])
        if expect_fail:
            T.fail("TLS handshake unexpectedly succeeded")
        return c, R.Peer(c, a.timeout)

    try:
        for n, st in enumerate(sc["steps"]):
            who, kind = st["from"], st["kind"]
            if who == "card" and kind == "either":
                st = st["options"][0]          # our card answers (first option)
                who, kind = st["from"], st["kind"]
            if who == "card" and kind == "request":
                if conn is None:
                    conn, peer = connect()
                    if conn is None:
                        break
                data = bytes.fromhex(st["canonical"])
                if "partial_bytes" in st:
                    conn.sendall(data[: st["partial_bytes"]])
                    time.sleep(0.2)
                    R.hard_close(conn)
                    conn = peer = None
                    T.log("tx", "partial request then drop", step=n, sent=st["partial_bytes"])
                else:
                    conn.sendall(data)
                    T.log("tx", "request", step=n, raw=st["canonical"])
            elif who == "ras" and kind == "response":
                if "partial_bytes" in st:
                    got = b""
                    try:
                        while True:
                            got += peer.read_n(1)
                    except (EOFError, OSError, ssl.SSLError):
                        pass
                    want = bytes.fromhex(st["bytes"])[: st["partial_bytes"]]
                    if a.exact and got != want:
                        T.fail("step %d: partial response differs" % n)
                    else:
                        T.ok("step %d: link dropped after %d response bytes" % (n, len(got)))
                    conn = peer = None
                    continue
                msg = R.read_message(peer)
                T.log("rx", "RAS response", step=n, raw=msg["raw"].hex().upper())
                probs = R.check_response(msg, st, a.exact)
                for p in probs:
                    T.fail("step %d: %s" % (n, p))
                if not probs:
                    T.ok("step %d: response matches" % n)
            elif who == "net" and kind == "drop":
                if conn is not None:
                    # the RAS drops; wait for it
                    if peer.wait_close(a.timeout):
                        T.ok("step %d: RAS dropped the link" % n)
                    else:
                        T.fail("step %d: RAS did not drop the link" % n)
                    conn.close()
                    conn = peer = None
            elif who == "net" and kind == "refuse":
                T.log("skip", "connection refusal is not a client-side scenario")
                return 2
            elif who == "card" and kind == "reconnect":
                time.sleep(a.retry_delay)
                conn = peer = None
            elif who == "card" and kind == "execute_script":
                pass
            elif who == "card" and kind == "tls_handshake":
                connect(expect_fail=True)
                return finish(T)
            elif who == "card" and kind == "close":
                if conn is not None:
                    try:
                        conn.unwrap()          # TLS close_notify
                    except (ssl.SSLError, OSError):
                        pass
                    conn.close()
                    T.ok("step %d: closed the session" % n)
                conn = peer = None
            else:
                T.fail("unknown step %r" % st)
    except (EOFError, OSError, ssl.SSLError, ValueError) as e:
        T.fail("aborted: %s" % e)
    return finish(T)


def finish(T):
    T.log("result", "PASS" if not T.failures else "FAIL", failures=T.failures)
    return 1 if T.failures else 0


if __name__ == "__main__":
    sys.exit(main())
