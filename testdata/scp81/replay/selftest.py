#!/usr/bin/env python3
"""Self-test: run replay_client against replay_ras for every G4/G6/G8 scenario on 127.0.0.1.

  python3.13 selftest.py [--port 18443] [--only g4:amdB_a1_nominal ...]
Exit status 0 when every applicable scenario passes on both sides.
"""
import argparse
import os
import subprocess
import sys

import scp81replay as R

HERE = os.path.dirname(os.path.abspath(__file__))


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--port", type=int, default=18443)
    ap.add_argument("--only", nargs="*")
    ap.add_argument("--vectors", default=R.default_vectors_dir())
    a = ap.parse_args()
    py = sys.executable
    ident, key = R.lab_psk(a.vectors)
    names = a.only or R.list_scenarios(a.vectors)
    results = []
    for i, ref in enumerate(names):
        sc = R.load_scenario(a.vectors, ref)
        port = a.port + (i % 50)
        addr = "127.0.0.1:%d" % port
        cl_psk = key.hex()
        if any(s["kind"] == "tls_handshake" for s in sc["steps"]):
            cl_psk = "00" * 16                      # wrong PSK: the handshake must fail
        ras = subprocess.Popen([py, os.path.join(HERE, "replay_ras.py"), "--listen", addr, "--scenario", ref,
                                "--psk", "%s=%s" % (ident, key.hex()), "--quiet", "--timeout", "5",
                                "--no-retry-window", "1.5", "--vectors", a.vectors]
                               + (["--force"] if sc.get("tests") == "ras" else []),
                               stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        cl = subprocess.run([py, os.path.join(HERE, "replay_client.py"), "--connect", addr, "--scenario", ref,
                             "--identity", ident, "--psk", cl_psk, "--quiet", "--timeout", "5", "--exact",
                             "--vectors", a.vectors], capture_output=True)
        try:
            ras.wait(30)
        except subprocess.TimeoutExpired:
            ras.kill()
        rc = (ras.returncode, cl.returncode)
        ok = rc == (0, 0) or rc == (2, 2)
        results.append((ref, rc, ok))
        print("%-55s ras=%s client=%s %s" % (ref, rc[0], rc[1], "PASS" if rc == (0, 0) else ("N/A" if rc == (2, 2) else "FAIL")))
        if not ok:
            sys.stdout.write(ras.stderr.read().decode()[-2000:] if ras.stderr else "")
            sys.stdout.write(cl.stderr.decode()[-2000:])
    # opaque operator-style identities (synthetic printable octets, 74 and 128 long) given as hex:
    if not a.only:
        for i, n in enumerate((74, 128)):
            oid = "hex:" + bytes(0x21 + (k * 37 + n) % 94 for k in range(n)).hex()
            addr = "127.0.0.1:%d" % (a.port + 70 + i)
            ras = subprocess.Popen([py, os.path.join(HERE, "replay_ras.py"), "--listen", addr, "--scenario", "g4:amdB_a1_nominal",
                                    "--psk", "%s=%s" % (oid, key.hex()), "--quiet", "--timeout", "5",
                                    "--vectors", a.vectors], stdout=subprocess.PIPE, stderr=subprocess.PIPE)
            cl = subprocess.run([py, os.path.join(HERE, "replay_client.py"), "--connect", addr, "--scenario", "g4:amdB_a1_nominal",
                                 "--identity", oid, "--psk", key.hex(), "--quiet", "--timeout", "5", "--exact",
                                 "--vectors", a.vectors], capture_output=True)
            try:
                ras.wait(30)
            except subprocess.TimeoutExpired:
                ras.kill()
            ok = ras.returncode == 0 and cl.returncode == 0
            results.append(("opaque %d-octet identity" % n, (ras.returncode, cl.returncode), ok))
            print("%-55s ras=%s client=%s %s" % ("opaque %d-octet identity (g4:amdB_a1_nominal)" % n, ras.returncode,
                                                 cl.returncode, "PASS" if ok else "FAIL"))
    # negative controls: the tools must detect a mismatching peer
    neg = [("wrong scenario on the card side", "g4:amdB_a1_nominal", "g4:intermediate_204_next_uri", ident, key.hex()),
           ("unknown PSK identity", "g4:amdB_a1_nominal", "g4:amdB_a1_nominal", "unknown-identity", key.hex()),
           ("wrong PSK", "g4:amdB_a1_nominal", "g4:amdB_a1_nominal", ident, "11" * 16)]
    if not a.only:
        for i, (what, ras_ref, cl_ref, cid, ckey) in enumerate(neg):
            addr = "127.0.0.1:%d" % (a.port + 60 + i)
            ras = subprocess.Popen([py, os.path.join(HERE, "replay_ras.py"), "--listen", addr, "--scenario", ras_ref,
                                    "--psk", "%s=%s" % (ident, key.hex()), "--quiet", "--timeout", "3",
                                    "--vectors", a.vectors], stdout=subprocess.PIPE, stderr=subprocess.PIPE)
            cl = subprocess.run([py, os.path.join(HERE, "replay_client.py"), "--connect", addr, "--scenario", cl_ref,
                                 "--identity", cid, "--psk", ckey, "--quiet", "--timeout", "3", "--exact",
                                 "--vectors", a.vectors], capture_output=True)
            try:
                ras.wait(30)
            except subprocess.TimeoutExpired:
                ras.kill()
            ok = ras.returncode == 1 and cl.returncode == 1
            results.append(("negative: " + what, (ras.returncode, cl.returncode), ok))
            print("%-55s ras=%s client=%s %s" % ("negative: " + what, ras.returncode, cl.returncode,
                                                 "DETECTED" if ok else "MISSED"))
    bad = [r for r in results if not r[2]]
    print("%d scenarios, %d failed" % (len(results), len(bad)))
    return 1 if bad else 0


if __name__ == "__main__":
    sys.exit(main())
