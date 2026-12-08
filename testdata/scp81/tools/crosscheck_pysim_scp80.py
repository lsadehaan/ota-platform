#!/usr/bin/env python3
"""Differential cross-check ONLY: run our spec-written SCP80 encoder (scp81lib.scp80_command_packet)
over the pySim-generated AES vectors already in ota-platform (pkg/gsm0348/testdata/vectors.json).
pySim is not imported; we only compare bytes.  Usage: crosscheck_pysim_scp80.py <vectors.json>"""
import json, os, sys
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), ".."))
from scp81lib import h, x, scp80_command_packet

# pySim names SPI1 b5b4=11 "counter_must_be_lower"; TS 102 225 5.1.1 says "one higher than the value in the RE".
CNT = {"no_counter": 0, "counter_no_replay_or_seq": 1, "counter_must_be_higher": 2, "counter_must_be_lower": 3}
RC = {"no_rc_cc_ds": 0, "rc": 1, "cc": 2, "ds": 3}
POR = {"no_por": 0, "por_required": 1, "por_only_when_error": 2}


def spi_bytes(s):
    s1 = RC[s["rc_cc_ds"]] | (4 if s["ciphering"] else 0) | (CNT[s["counter"]] << 3)
    s2 = POR[s["por"]] | (RC[s["por_rc_cc_ds"]] << 2) | (0x10 if s["por_shall_be_ciphered"] else 0) | (0x20 if s["por_in_submit"] else 0)
    return bytes([s1, s2])


d = json.load(open(sys.argv[1]))
ok = n = 0
for c in d["commandPackets"]:
    if c["kic"]["algo"] != "aes_cbc" or c["kid"]["algo"] != "aes_cmac" or c["spi"]["rc_cc_ds"] not in ("cc", "no_rc_cc_ds"):
        continue
    n += 1
    spi = spi_bytes(c["spi"])
    kic = (c["kic"]["keyset"] << 4) | 0x02
    kid = (c["kid"]["keyset"] << 4) | 0x02
    r = scp80_command_packet(spi, kic, kid, h(c["tar"]), h(c["counter"]), h(c["userData"]), h(c["kic"]["key"]), h(c["kid"]["key"]))
    got = x(r["packet"])
    if got == c["expected"].upper():
        ok += 1
    else:
        print("MISMATCH", c["name"], "\n ours ", got, "\n pySim", c["expected"].upper())
print("%d/%d AES-CBC + AES-CMAC command packets identical" % (ok, n))
sys.exit(0 if ok == n and n else 1)
