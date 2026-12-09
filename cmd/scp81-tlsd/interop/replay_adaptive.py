#!/usr/bin/env python3
"""Plays the card side of a G4/G6/G8 scenario (testdata/scp81) against the ota-platform RAS.

Same steps and checks as testdata/scp81/replay/replay_client.py, with two differences that
follow from what the vectors leave to the RAS:

* X-Admin-Next-URI values are the RAS's choice (Amendment B 3.4: the card POSTs to whatever
  the RAS names). The vectors use '/scp81/admin?cmd=N'; ours are per-session and unguessable.
  The card's requests follow the URIs the RAS actually sent (mapped from the vector's), and the
  check is that a Next-URI is present exactly where the vector has one.
* A 'ras' step with partial_bytes simulates a link drop in the middle of a RAS response. A real
  RAS sends the whole response; the client reads it and then drops the link itself.

Python >= 3.13 (ssl PSK callbacks). Exit status: 0 pass, 1 fail.
"""
import argparse
import os
import socket
import ssl
import sys
import time

HERE = os.path.dirname(os.path.abspath(__file__))
VECTORS = os.path.normpath(os.path.join(HERE, "..", "..", "..", "testdata", "scp81"))
sys.path.insert(0, os.path.join(VECTORS, "replay"))
import scp81replay as R  # noqa: E402


def rewrite_uri(raw, uri_map):
    """Maps a vector URI to the RAS's. A vector Next-URI this RAS never sent
    ('/scp81/admin?cmd=N' of a session it does not hold, e.g. A.4's resume)
    becomes a continuation URI in this RAS's form that it did not hand out:
    what a card resuming a session the RAS lost would send."""
    line, _, rest = raw.partition(b"\r\n")
    parts = line.split(b" ")
    if len(parts) == 3:
        uri = parts[1].decode()
        if uri in uri_map:
            parts[1] = uri_map[uri].encode()
        elif "?cmd=" in uri:
            base, _, n = uri.partition("?cmd=")
            parts[1] = ("%s/00000000/%s-000000000000" % (base, n)).encode()
    return b" ".join(parts) + b"\r\n" + rest


def check(msg, st, uri_map):
    want = R.read_message(R._BytesPeer(bytes.fromhex(st["bytes"])))
    got_next = msg["headers"].get("x-admin-next-uri")
    want_next = want["headers"].get("x-admin-next-uri")
    p = []
    if (got_next is None) != (want_next is None):
        p.append("x-admin-next-uri %r, expected one like %r" % (got_next, want_next))
    elif got_next is not None:
        uri_map[want_next] = got_next
        msg = dict(msg, headers=dict(msg["headers"], **{"x-admin-next-uri": want_next}))
    return p + R.check_response(msg, st, False)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--connect", required=True)
    ap.add_argument("--scenario", required=True, help="group:name")
    ap.add_argument("--identity")
    ap.add_argument("--psk")
    ap.add_argument("--timeout", type=float, default=10.0)
    ap.add_argument("--quiet", action="store_true")
    a = ap.parse_args()
    ident, key = R.lab_psk(VECTORS)
    ident = R.identity_bytes(a.identity) if a.identity else ident.encode()
    key = bytes.fromhex(a.psk) if a.psk else key
    sc = R.load_scenario(VECTORS, a.scenario)
    T = R.Transcript(None, a.quiet)
    ctx = R.client_context(ident, key, R.SUITES, T)
    host, port = R.hostport(a.connect)
    uri_map = {}
    conn = peer = None

    def connect(expect_fail=False):
        s = socket.create_connection((host, port), timeout=a.timeout)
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
                st = st["options"][0]          # the card's answer: the first option, as replay_client.py
                who, kind = st["from"], st["kind"]
            if who == "card" and kind == "request":
                if conn is None:
                    conn, peer = connect()
                    if conn is None:
                        break
                data = rewrite_uri(bytes.fromhex(st["canonical"]), uri_map)
                if "partial_bytes" in st:
                    conn.sendall(data[: st["partial_bytes"]])
                    time.sleep(0.2)
                    R.hard_close(conn)
                    conn = peer = None
                    T.log("tx", "partial request then drop", step=n)
                else:
                    conn.sendall(data)
                    T.log("tx", "request", step=n, start=data.split(b"\r\n")[0].decode())
            elif who == "ras" and kind == "response":
                msg = R.read_message(peer)
                T.log("rx", "RAS response", step=n, start=msg["start"])
                probs = check(msg, st, uri_map)
                for p in probs:
                    T.fail("step %d: %s" % (n, p))
                if not probs:
                    T.ok("step %d: response matches" % n)
                if "partial_bytes" in st:
                    R.hard_close(conn)
                    conn = peer = None
                    T.log("net", "link dropped after the response", step=n)
            elif who == "net" and kind == "drop":
                if conn is not None:
                    R.hard_close(conn)
                    conn = peer = None
            elif who == "card" and kind == "reconnect":
                conn = peer = None
            elif who == "card" and kind == "execute_script":
                pass
            elif who == "card" and kind == "tls_handshake":
                connect(expect_fail=True)
            elif who == "card" and kind == "close":
                if conn is not None:
                    R.tls_close(conn)
                    T.ok("step %d: closed the session" % n)
                conn = peer = None
            else:
                T.fail("step %d: %s/%s is not a RAS-side step" % (n, who, kind))
    except (EOFError, OSError, ssl.SSLError, ValueError) as e:
        T.fail("aborted: %s" % e)
    T.log("result", "PASS" if not T.failures else "FAIL", failures=T.failures)
    return 1 if T.failures else 0


if __name__ == "__main__":
    sys.exit(main())
