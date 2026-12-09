#!/usr/bin/env python3
"""Replay RAS: a TLS-PSK server that serves one G4/G6/G8 scenario byte-exact and checks the
card's requests against the expected templates.  Python >= 3.13, stdlib only.

  replay_ras.py --listen 127.0.10.62:8443 --scenario g4:amdB_a1_nominal --psk <identity>=<hex> [...]
  replay_ras.py --listen 127.0.10.62:8443 --scenario g4:amdB_a1_nominal --lab     # lab identity + PSK
  replay_ras.py --list

Exit status: 0 = scenario passed, 1 = failed, 2 = not applicable to a replay server.
"""
import argparse
import socket
import ssl
import sys
import time

import scp81replay as R


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--listen", default="127.0.10.62:8443", help="host:port to listen on")
    ap.add_argument("--scenario", help="group:name, e.g. g4:amdB_a1_nominal")
    ap.add_argument("--psk", action="append", default=[], help="identity=hexkey (repeatable). identity: text, hex:<octets> for opaque identities, or @file")
    ap.add_argument("--lab", action="store_true", help="add the lab identity/PSK from g1_trigger.json")
    ap.add_argument("--hint", default=None, help="PSK identity hint to send (default: none)")
    ap.add_argument("--suites", default=R.SUITES)
    ap.add_argument("--vectors", default=R.default_vectors_dir())
    ap.add_argument("--transcript", help="write a JSON-lines transcript here")
    ap.add_argument("--timeout", type=float, default=15.0, help="per-step timeout (s)")
    ap.add_argument("--accept-timeout", type=float, default=60.0, help="wait for the card to connect (s)")
    ap.add_argument("--no-retry-window", type=float, default=3.0, help="tls_failure: seconds with no reconnect")
    ap.add_argument("--body", choices=["exact", "shape", "auto"], default="auto",
                    help="card bodies: exact bytes; shape (AF 80..00 00, TLV tags in order, all but R-APDU contents exact); auto = shape for card_dependent_body scenarios")
    ap.add_argument("--quiet", action="store_true")
    ap.add_argument("--force", action="store_true",
                    help="serve a scenario marked tests=ras (a card cannot produce it) anyway, without checking requests")
    ap.add_argument("--list", action="store_true")
    a = ap.parse_args()
    if a.list:
        print("\n".join(R.list_scenarios(a.vectors)))
        return 0
    if not a.scenario:
        ap.error("--scenario is required")
    sc = R.load_scenario(a.vectors, a.scenario)
    T = R.Transcript(a.transcript, a.quiet)
    table = R.parse_psk_args(a.psk)
    if a.lab:
        i, k = R.lab_psk(a.vectors)
        table[i.encode("utf-8")] = k
    if not table:
        ap.error("give --psk identity=hex or --lab")
    for ident in table:
        try:
            R.python_ssl_identity(ident)
        except ValueError as e:
            T.log("warn", "identity %s... unreachable: %s" % (ident[:8].hex().upper(), e))
    host, port = R.hostport(a.listen)
    ls = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    ls.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    ls.bind((host, port))
    ls.listen(4)
    T.log("info", "listening", addr="%s:%d" % (host, port), scenario=a.scenario, identities=[i.hex().upper() for i in sorted(table)])
    shape = a.body == "shape" or (a.body == "auto" and sc.get("card_dependent_body"))
    tests_ras_only = sc.get("tests") == "ras"
    if tests_ras_only and not a.force:
        T.log("skip", "scenario tests a RAS (play it with replay_client); a card cannot produce it")
        return 2
    conn = None
    peer = None

    def accept(expect_fail=False):
        ls.settimeout(a.accept_timeout)
        s, addr = ls.accept()
        T.log("tcp", "accepted", peer="%s:%d" % addr)
        # a fresh context per connection: no session cache, so no TLS session resumption (SGP.02 2.4.4.1)
        ctx = R.server_context(table, a.hint, a.suites, T)
        try:
            c = ctx.wrap_socket(s, server_side=True)
        except (ssl.SSLError, OSError) as e:
            T.log("tls", "handshake failed", error=str(e))
            s.close()
            if not expect_fail:
                T.fail("TLS handshake failed")
            return None, None
        T.log("tls", "handshake ok", version=c.version(), cipher=c.cipher()[0])
        if expect_fail:
            T.fail("TLS handshake unexpectedly succeeded")
        return c, R.Peer(c, a.timeout)

    try:
        for n, st in enumerate(sc["steps"]):
            who, kind = st["from"], st["kind"]
            if who == "card" and kind == "request":
                if conn is None:
                    conn, peer = accept()
                    if conn is None:
                        break
                if "partial_bytes" in st:
                    # card is expected to drop mid-request
                    got = b""
                    try:
                        while True:
                            got += peer.read_n(1)
                    except (EOFError, OSError, ssl.SSLError):
                        pass
                    T.ok("step %d: card dropped mid-request after %d bytes" % (n, len(got)))
                    conn = peer = None
                    continue
                msg = R.read_message(peer)
                T.log("rx", "card request", step=n, raw=msg["raw"].hex().upper())
                probs = R.check_request(msg, st["expect"], sc["profile"], tolerant_body=shape)
                if tests_ras_only:
                    probs = []
                for p in probs:
                    T.fail("step %d: %s" % (n, p))
                if not probs:
                    T.ok("step %d: request matches %s" % (n, st["expect"]["uri"]))
            elif who == "ras" and kind == "response":
                data = bytes.fromhex(st["bytes"])
                if "partial_bytes" in st:
                    conn.sendall(data[: st["partial_bytes"]])
                    time.sleep(0.2)
                    R.hard_close(conn)
                    T.log("tx", "partial response then drop", step=n, sent=st["partial_bytes"])
                    conn = peer = None
                else:
                    conn.sendall(data)
                    T.log("tx", "response", step=n, raw=st["bytes"])
            elif who == "net" and kind == "drop":
                if conn is not None:
                    time.sleep(0.2)
                    R.hard_close(conn)
                    conn = peer = None
                    T.log("net", "dropped connection", step=n)
            elif who == "net" and kind == "refuse":
                T.log("skip", "connection refusal cannot be replayed by a listening server")
                return 2
            elif who == "card" and kind == "reconnect":
                conn = peer = None
            elif who == "card" and kind == "execute_script":
                pass
            elif who == "card" and kind == "tls_handshake":
                accept(expect_fail=True)
                ls.settimeout(a.no_retry_window)
                try:
                    s, addr = ls.accept()
                    s.close()
                    T.fail("card reconnected after a TLS security failure")
                except (socket.timeout, TimeoutError):
                    T.ok("no reconnect within %.1fs" % a.no_retry_window)
                return finish(T)
            elif who == "card" and kind == "close":
                if peer is None:
                    T.ok("step %d: session already closed" % n)
                elif peer.wait_close(a.timeout):
                    T.ok("step %d: card closed the session" % n)
                else:
                    T.fail("step %d: card did not close the session (sent %s)" % (n, peer.buf.hex().upper()))
                if conn is not None:
                    R.tls_close(conn)
                conn = peer = None
            elif who == "card" and kind == "either":
                closed = peer.wait_close(a.timeout)
                if closed and not any(o["kind"] == "close" for o in st["options"]):
                    T.fail("step %d: card closed, but closing is not one of the options" % n)
                    conn = peer = None
                    return finish(T)
                if closed:
                    T.ok("step %d: card chose to close" % n)
                    conn = peer = None
                    return finish(T)
                msg = R.read_message(peer)
                reqs = [o for o in st["options"] if o["kind"] == "request"]
                results = [R.check_request(msg, o["expect"], sc["profile"], tolerant_body=shape) for o in reqs]
                hit = [i for i, p in enumerate(results) if not p]
                if hit:
                    T.ok("step %d: card answered (option %d)" % (n, hit[0] + 1))
                else:
                    for p in results[0]:
                        T.fail("step %d: %s" % (n, p))
            else:
                T.fail("unknown step %r" % st)
    except (EOFError, OSError, ssl.SSLError, ValueError) as e:
        T.fail("aborted: %s" % e)
    finally:
        if conn is not None:
            R.tls_close(conn)
        ls.close()
    return finish(T)


def finish(T):
    T.log("result", "PASS" if not T.failures else "FAIL", failures=T.failures)
    return 1 if T.failures else 0


if __name__ == "__main__":
    sys.exit(main())
