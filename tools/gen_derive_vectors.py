#!/usr/bin/env python3
"""Test vectors for internal/derive, computed with Python cryptography (OpenSSL).

Nothing here uses the Go code. All keys and card numbers are made up.

    python3 tools/gen_derive_vectors.py   # rewrites internal/derive/examples/*.json
                                          # and internal/derive/testdata/primitives.json
"""
import json
import pathlib

import cryptography
from cryptography.hazmat.primitives import cmac, hashes, hmac
from cryptography.hazmat.primitives.ciphers import Cipher, algorithms, modes
from cryptography.hazmat.primitives.kdf.hkdf import HKDF, HKDFExpand
from cryptography.hazmat.primitives.kdf.kbkdf import KBKDFCMAC, KBKDFHMAC, CounterLocation, Mode

try:
    from cryptography.hazmat.decrepit.ciphers.algorithms import TripleDES
except ImportError:
    from cryptography.hazmat.primitives.ciphers.algorithms import TripleDES

ROOT = pathlib.Path(__file__).resolve().parent.parent / "internal" / "derive"


def key(tag, n):
    """A made-up key: a hash of its name, so nobody takes it for a real one."""
    h = hashes.Hash(hashes.SHA512())
    h.update(b"ota-platform test key, not secret: " + tag.encode())
    return h.finalize()[:n]


def enc(alg, mode, data):
    e = Cipher(alg, mode).encryptor()
    return e.update(data) + e.finalize()


def mac_hmac(h, k, data):
    m = hmac.HMAC(k, h)
    m.update(data)
    return m.finalize()


def bcd(digits):
    if len(digits) % 2:
        digits += "f"
    return bytes.fromhex(digits)


def kdf_cmac(k, label, context, n, rlen=4):
    return KBKDFCMAC(algorithms.AES, Mode.CounterMode, n, rlen, 4, CounterLocation.BeforeFixed,
                     label, context, None).derive(k)


def kdf_hmac(h, k, label, context, n, rlen=4):
    return KBKDFHMAC(h, Mode.CounterMode, n, rlen, 4, CounterLocation.BeforeFixed,
                     label, context, None).derive(k)


def tlv(tag, v):
    return bytes([tag, len(v)]) + v


def des3(k):
    return TripleDES(k + k[:8] if len(k) == 16 else k)


def label_tlv_cmac():
    out = []
    for name, label, size, iccid, kvn, kid in [
        ("AES-128, 20 digits", "TEST-AES-1", 16, "89999012345678901234", 0x40, 1),
        ("AES-256, another card and key set", "TEST-AES-2", 32, "89999098765432109876", 0x41, 3),
        ("19 digits with a filler", "TEST-AES-1", 16, "8999901234567890123F", 0x40, 1),
    ]:
        k = key(label, size)
        number = bcd(iccid.rstrip("F"))
        out.append({
            "name": name,
            "identity": (tlv(0x80, label.encode()) + tlv(0x81, number)).hex(),
            "iccid": iccid, "kvn": kvn, "kid": kid,
            "keys": {label: {"algorithm": "aes", "value": k.hex()}},
            "psk": kdf_cmac(k, b"PSK", number + bytes([kvn, kid]), 16).hex(),
        })
    bad = dict(out[0], name="identity of another card", iccid="89999000000000000000", error="not the card's ICCID")
    del bad["psk"]
    cut = dict(out[0], name="truncated identity", identity=out[0]["identity"][:-2], error="TLV")
    del cut["psk"]
    return out + [bad, cut]


def text_des3():
    out = []
    for name, label, size, imsi in [
        ("two keys", "TEST-DES-2", 16, "001010000000001"),
        ("three keys", "TEST-DES-3", 24, "999990123456789"),
    ]:
        k = key(label, size)
        block = bcd(imsi).ljust(8, b"\xff")
        inv = bytes(x ^ 0xFF for x in block)
        out.append({
            "name": name, "identity": f"{label}/{imsi}".encode().hex(), "imsi": imsi, "kvn": 64, "kid": 1,
            "keys": {label: {"algorithm": "des", "value": k.hex()}},
            "psk": enc(des3(k), modes.ECB(), block + inv).hex(),
        })
    bad = dict(out[0], name="no label", identity=b"001010000000001".hex(), error="not <label>/<IMSI>")
    del bad["psk"]
    return out + [bad]


def eid_hkdf():
    label, eid, kvn = "TEST-HMAC-1", "89999012345678901234567890123456", 0x40
    k = key(label, 32)
    okm = HKDF(hashes.SHA256(), 64, b"example", bcd(eid) + bytes([kvn])).derive(k)
    check = mac_hmac(hashes.SHA256(), okm[32:], label.encode() + bcd(eid))[:8]
    good = {
        "name": "32-byte PSK", "identity": (bytes([len(label)]) + label.encode() + bcd(eid) + check).hex(),
        "eid": eid, "kvn": kvn, "kid": 1,
        "keys": {label: {"algorithm": "hmac", "value": k.hex()}}, "psk": okm[:32].hex(),
    }
    bad = dict(good, name="wrong check value", error="check value",
               identity=good["identity"][:-2] + f"{check[-1] ^ 1:02x}")
    del bad["psk"]
    return [good, bad]


def primitives():
    """One call per primitive: script expression over m (master key) -> output."""
    out = []
    data = bytes(range(64))
    hx = 'bytes.fromHex("%s")'

    def add(name, alg, k, expr, want):
        out.append({"name": name, "algorithm": alg, "key": k.hex(), "expr": expr, "out": want.hex()})

    for n in (16, 24, 32):
        k, iv = key(f"prim-aes-{n}", n), key("iv", 16)
        add(f"aes-{n*8}-ecb", "aes", k, f"crypto.aesEcb(m, {hx % data[:32].hex()})", enc(algorithms.AES(k), modes.ECB(), data[:32]))
        add(f"aes-{n*8}-cbc", "aes", k, f"crypto.aesCbc(m, {hx % iv.hex()}, {hx % data[:48].hex()})",
            enc(algorithms.AES(k), modes.CBC(iv), data[:48]))
        for size in (0, 1, 15, 16, 17, 32, 40, 64):
            c = cmac.CMAC(algorithms.AES(k))
            c.update(data[:size])
            add(f"aes-{n*8}-cmac-{size}", "aes", k, f"crypto.aesCmac(m, {hx % data[:size].hex()})", c.finalize())
        for rlen in (1, 2, 4):
            add(f"kdf-cmac-{n*8}-r{rlen*8}", "aes", k,
                f'crypto.kdfCounter("aes-cmac", m, {hx % "6c62"}, {hx % "0102030405"}, 48, {rlen*8})',
                kdf_cmac(k, b"lb", bytes([1, 2, 3, 4, 5]), 48, rlen))
    for n in (16, 24):
        k, iv = key(f"prim-des-{n}", n), key("iv", 8)
        add(f"3des-{n}-ecb", "des", k, f"crypto.des3Ecb(m, {hx % data[:24].hex()})", enc(des3(k), modes.ECB(), data[:24]))
        add(f"3des-{n}-cbc", "des", k, f"crypto.des3Cbc(m, {hx % iv.hex()}, {hx % data[:24].hex()})", enc(des3(k), modes.CBC(iv), data[:24]))
    for name, h in (("sha256", hashes.SHA256()), ("sha384", hashes.SHA384())):
        k = key(f"prim-hmac-{name}", 48)
        add(f"hmac-{name}", "hmac", k, f'crypto.hmac("{name}", m, {hx % data.hex()})', mac_hmac(h, k, data))
        add(f"kdf-hmac-{name}", "hmac", k, f'crypto.kdfCounter("hmac-{name}", m, {hx % "6c62"}, {hx % "0a0b"}, 64)',
            kdf_hmac(h, k, b"lb", b"\x0a\x0b", 64))
        add(f"hkdf-{name}", "hmac", k, f'crypto.hkdf("{name}", m, {hx % "5a5a"}, {hx % "0102"}, 64)',
            HKDF(h, 64, b"\x5a\x5a", b"\x01\x02").derive(k))
        add(f"hkdf-nosalt-{name}", "hmac", k, f'crypto.hkdf("{name}", m, {hx % ""}, {hx % ""}, 42)', HKDF(h, 42, None, b"").derive(k))
        add(f"hkdf-expand-{name}", "hmac", k, f'crypto.hkdfExpand("{name}", m, {hx % "0102"}, 64)', HKDFExpand(h, 64, b"\x01\x02").derive(k))
        d = hashes.Hash(h)
        d.update(mac_hmac(h, k, data))
        add(f"hash-of-handle-{name}", "hmac", k, f'crypto.hash("{name}", crypto.hmac("{name}", m, {hx % data.hex()}))', d.finalize())
    return out


def write(path, obj):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(obj, indent=2) + "\n", encoding="utf-8", newline="\n")


if __name__ == "__main__":
    write(ROOT / "examples" / "label-tlv-cmac.json", label_tlv_cmac())
    write(ROOT / "examples" / "text-des3.json", text_des3())
    write(ROOT / "examples" / "eid-hkdf.json", eid_hkdf())
    write(ROOT / "testdata" / "primitives.json", primitives())
    print("written with cryptography", cryptography.__version__)
