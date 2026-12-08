#!/usr/bin/env python3
"""Independent check of our SCP80 command packets, SMS concatenation and the definite
expanded-format rules (G1/G5) against esp32-euicc (MIT, github.com/cyyself/esp32-euicc),
an independently written card.  Its card core runs on the host in `cargo test`.

  python3 tools/esp32_euicc_check.py <esp32-euicc checkout>

What it does:
 1. builds SMS-PP ENVELOPEs with scp81lib (our spec-written encoder) for the key set the
    esp32-euicc TS.48 test profile carries (KVN 2, AES, KIc = KID = 00 01 .. 0F, RFM TAR
    B0 01 40, i.e. the USIM ADF RFM in expanded format);
 2. writes them as testdata/ota/scp81_probe.txt with the esp32-euicc profile set-up lines;
 3. runs a one-line probe test added to the checkout (prints each answer instead of comparing);
 4. decrypts and CMAC-checks each Proof of Receipt with the OpenSSL CLI and compares the
    expanded response with the expectation from the TS 102 226 rules.
Nothing from esp32-euicc is imported here; it is only executed.
"""
import os
import re
import subprocess
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.join(HERE, ".."))
from scp81lib import h, x, tlv, scp80_command_packet, sms_deliver_tpdus, sms_pp_envelope, aes_cbc_decrypt, aes_cmac

KEY = bytes(range(16))
TAR = h("B0 01 40")
SPI = h("16 19")                     # CC, ciphered, counter higher; PoR CC + ciphered, via DELIVER-REPORT
KIC = KID = 0x22                     # key set 2, AES

SEL = "00 A4 00 0C 02 6F 07"
SEL_FCP = "00 A4 00 04 02 6F 07 00"
SEL_BAD = "00 A4 00 0C 02 6F FF"
C = lambda s: tlv(0x22, h(s))

CASES = [
    ("two_case3", [C(SEL), C(SEL)], "AB0780010223029000"),
    ("case2_last", [C(SEL), C("00 B0 00 00 09")], r"AB1080010223 0B .{18} 9000"),
    ("mixed_case4_case2_case3", [C(SEL_FCP), C("00 B0 00 00 02"), C(SEL)],
     r"AB.. 800103 23.. 62.* 9000 2304 .{4} 9000 23029000"),
    ("error_sw_stops", [C(SEL_BAD), C(SEL)], "AB07800101 23026A82"),
    # TS 102 226 5.2.2 Bad format TLV: esp32-euicc does not implement it (it skips unknown tags and
    # stops quietly), so these are reported, not counted: KNOWN_GAP.
    ("bad_format_unknown_tag", [C(SEL), h("23 02 90 00")], "AB06800102900101"),
    ("bad_format_overrun", [C(SEL), h("22 08 00 A4 00 0C 02 6F 07")], "AB06800102900102"),
    ("bad_format_capdu_lt4", [C(SEL), h("22 03 00 A4 00")], "AB06800102900102"),
    ("bad_format_length_not_found", [C(SEL), h("22")], "AB06800102900103"),
    ("concatenated_sms_20_commands", [C(SEL)] * 20, "AB0780011423029000"),
]


KNOWN_GAP = {"bad_format_unknown_tag", "bad_format_overrun", "bad_format_capdu_lt4", "bad_format_length_not_found"}


def build():
    lines = []
    meta = []
    for i, (name, tlvs, want) in enumerate(CASES):
        script = tlv(0xAA, b"".join(tlvs))
        cntr = (0x100 + i).to_bytes(5, "big")
        r = scp80_command_packet(SPI, KIC, KID, TAR, cntr, script, KEY, KEY)
        tpdus = sms_deliver_tpdus(r["packet"], pid=0x7F, concat_ref=0x30 + i)
        envs = [sms_pp_envelope(t) for t in tpdus]
        for e in envs:
            lines.append("%s => ?" % x(e))
        meta.append((name, len(envs), want, script))
    return lines, meta


def parse_por(rsp):
    """Response packet in the envelope answer: 02 71 00 | RPL(2) RHL TAR | {CNTR PCNTR status CC data} 90 00."""
    b = h(rsp)
    assert b[-2:] == b"\x90\x00", rsp
    b = b[:-2]
    assert b[:3] == h("02 71 00"), rsp
    rpl = int.from_bytes(b[3:5], "big")
    rhl = b[5]
    tar = b[6:9]
    enc = b[9:]
    plain = aes_cbc_decrypt(KEY, enc)
    cntr, pcntr, status, cc = plain[:5], plain[5], plain[6], plain[7:15]
    data = plain[15:]
    mac = aes_cmac(KEY, b[0:9] + plain[:7] + data)[:8]   # UDH 02 71 00 included (TS 31.115 4.4)
    body = data[: len(data) - pcntr] if pcntr else data
    return {"rpl": rpl, "rhl": rhl, "tar": x(tar), "status": status, "cc_ok": mac == cc, "data": x(body)}


def main():
    root = sys.argv[1]
    crate = os.path.join(root, "crates", "euicc")
    lines, meta = build()
    rfm = open(os.path.join(crate, "testdata", "ota", "rfm.txt")).read().splitlines()
    header = [ln for ln in rfm[:8] if not ln.startswith("#")]
    with open(os.path.join(crate, "testdata", "ota", "scp81_probe.txt"), "w") as f:
        f.write("# SCP81 golden traces: our envelopes (testdata/scp81/tools/esp32_euicc_check.py)\n")
        f.write("\n".join(header + lines) + "\n")
    tests = os.path.join(crate, "src", "uicc", "ota", "tests.rs")
    src = open(tests).read()
    if "PROBE" not in src:
        src = src.replace('            _ => assert_eq!(got, want, "{name}:{ln}: {line}"),',
                          '            _ if want == "?" => println!("PROBE {cmd} => {got}"),\n'
                          '            _ => assert_eq!(got, want, "{name}:{ln}: {line}"),')
        src += '\n#[test]\nfn scp81_probe() {\n    run("ota", "scp81_probe");\n}\n'
        open(tests, "w").write(src)
    cargo = os.path.expanduser("~/.cargo/bin/cargo")
    p = subprocess.run([cargo, "test", "-q", "-p", "euicc", "--lib", "scp81_probe", "--", "--nocapture"],
                       cwd=root, capture_output=True, text=True)
    out = p.stdout + p.stderr
    answers = re.findall(r"PROBE (\S+) => (\S*)", out)
    if not answers:
        print(out[-3000:])
        sys.exit("no probe output")
    ai = 0
    ok_all = True
    for name, n_env, want, script in meta:
        got = answers[ai:ai + n_env]
        ai += n_env
        last = got[-1][1]
        for _, a in got[:-1]:
            if a != "9000":
                print("  intermediate envelope answer", a)
        por = parse_por(last)
        pat = want.replace(" ", "")
        match = re.fullmatch(pat, por["data"]) is not None
        accepted = por["status"] == 0 and por["cc_ok"]
        ok = match and accepted
        if name in KNOWN_GAP:
            verdict = "packet accepted; esp32-euicc gap: no Bad format TLV (want %s)" % want if accepted else "PACKET REJECTED"
            ok_all &= accepted
        else:
            verdict = "OK" if ok else "MISMATCH (want %s)" % want
            ok_all &= ok
        print("%-30s envelopes=%d PoR status=%02X cc_ok=%s data=%s %s" % (
            name, n_env, por["status"], por["cc_ok"], por["data"], verdict))
    sys.exit(0 if ok_all else 1)


if __name__ == "__main__":
    main()
