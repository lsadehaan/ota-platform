"""Helpers for the SCP81 golden-trace generator.

Written from the specifications only (TS 101 220, TS 102 223, TS 102 225, TS 102 226,
TS 31.115, TS 23.040, GP Amendment B v1.1.1, SGP.11 v4.2.2).  Stdlib only; every
cryptographic primitive is delegated to the OpenSSL command-line tool so that no
cryptography in this file is home-grown.  Nothing here imports pySim, onomondo-uicc or
ota-platform code.
"""
import os
import subprocess
import tempfile

OPENSSL = os.environ.get("OPENSSL", "openssl")


# --------------------------------------------------------------------------- hex utils
def h(s):
    """Hex string (spaces allowed) -> bytes."""
    return bytes.fromhex("".join(str(s).split()))


def x(b):
    """bytes -> uppercase hex string, no spaces."""
    return b.hex().upper()


# --------------------------------------------------------------------------- openssl
def _run(args, data):
    p = subprocess.run([OPENSSL] + args, input=data, capture_output=True, check=False)
    if p.returncode != 0:
        raise RuntimeError("openssl %s failed: %s" % (" ".join(args), p.stderr.decode()))
    return p.stdout


def openssl_version():
    return _run(["version"], b"").decode().strip()


def aes_cbc_encrypt(key, data, iv=bytes(16)):
    assert len(data) % 16 == 0, "caller pads"
    cipher = "aes-%d-cbc" % (len(key) * 8)
    return _run(["enc", "-" + cipher, "-K", key.hex(), "-iv", iv.hex(), "-nopad"], data)


def aes_cbc_decrypt(key, data, iv=bytes(16)):
    cipher = "aes-%d-cbc" % (len(key) * 8)
    return _run(["enc", "-d", "-" + cipher, "-K", key.hex(), "-iv", iv.hex(), "-nopad"], data)


def aes_ecb_encrypt(key, data):
    cipher = "aes-%d-ecb" % (len(key) * 8)
    return _run(["enc", "-" + cipher, "-K", key.hex(), "-nopad"], data)


def aes_cmac(key, data):
    """AES-CMAC (NIST SP 800-38B) via `openssl mac`. Returns the full 16-byte tag."""
    cipher = "AES-%d-CBC" % (len(key) * 8)
    with tempfile.NamedTemporaryFile(delete=False) as f:
        f.write(data)
        name = f.name
    try:
        out = _run(["mac", "-cipher", cipher, "-macopt", "hexkey:" + key.hex(), "-in", name, "CMAC"], b"")
    finally:
        os.unlink(name)
    return bytes.fromhex(out.decode().strip())


def sha1(data):
    return _run(["dgst", "-sha1", "-binary"], data)


# --------------------------------------------------------------------------- TLV coding
def ber_len(n):
    """BER / TS 101 220 length coding (also COMPREHENSION-TLV length coding, TS 102 223 8.1 / annex C)."""
    if n < 0x80:
        return bytes([n])
    if n < 0x100:
        return bytes([0x81, n])
    if n < 0x10000:
        return bytes([0x82, n >> 8, n & 0xFF])
    return bytes([0x83, n >> 16, (n >> 8) & 0xFF, n & 0xFF])


def tlv(tag, value):
    if isinstance(tag, int):
        tag = bytes([tag])
    return tag + ber_len(len(value)) + value


def parse_len(buf, i):
    """Parse a BER length at buf[i]; return (length, next_index) or raise ValueError."""
    if i >= len(buf):
        raise ValueError("length not found")
    b = buf[i]
    if b < 0x80:
        return b, i + 1
    if b == 0x80:
        raise ValueError("indefinite length")
    n = b & 0x7F
    if n > 3 or i + 1 + n > len(buf):
        raise ValueError("length not found")
    v = 0
    for k in range(n):
        v = (v << 8) | buf[i + 1 + k]
    return v, i + 1 + n


def parse_tlvs(buf):
    """Flat list of (tag, value) for single-byte-tag BER-TLVs."""
    out, i = [], 0
    while i < len(buf):
        tag = buf[i]
        ln, j = parse_len(buf, i + 1)
        if j + ln > len(buf):
            raise ValueError("TLV overruns buffer")
        out.append((tag, buf[j:j + ln]))
        i = j + ln
    return out


# --------------------------------------------------------------------------- TS 102 225 / TS 31.115
def spi_flags(spi):
    s1, s2 = spi[0], spi[1]
    return {
        "rc_cc_ds": {0: "none", 1: "rc", 2: "cc", 3: "ds"}[s1 & 3],
        "ciphering": bool(s1 & 4),
        "counter": {0: "none", 1: "available_no_check", 2: "higher", 3: "one_higher"}[(s1 >> 3) & 3],
        "por": {0: "none", 1: "required", 2: "on_error", 3: "reserved"}[s2 & 3],
        "por_rc_cc_ds": {0: "none", 1: "rc", 2: "cc", 3: "ds"}[(s2 >> 2) & 3],
        "por_ciphered": bool(s2 & 0x10),
        "por_via_sms_submit": bool(s2 & 0x20),
    }


def kic_kid_byte(keyset, algo_nibble=0x2):
    """TS 102 225 5.1.2/5.1.3.1: b8..b5 key indication (KVN for GP cards), b2b1=10 AES, b4b3=00 CBC/CMAC."""
    return ((keyset & 0x0F) << 4) | algo_nibble


def scp80_command_packet(spi, kic, kid, tar, cntr, data, kic_key, kid_key, cc_len=8):
    """Command packet as carried in a single SM (TS 31.115 table 1): CPL(2) CHL(1) SPI KIc KID TAR
    CNTR PCNTR CC data.  UDH (02 70 00) is NOT part of the result.

    TS 102 225 5.1: CC is computed first (over CPL, CHL, SPI..PCNTR and the secured data including
    any ciphering padding; TS 31.115 4.2 includes CPL and CHL), then CNTR..end is ciphered.
    AES-CBC zero ICV (5.1.2); AES-CMAC truncated to cc_len (5.1.3.1).  Padding octets are '00'.
    """
    f = spi_flags(spi)
    assert f["rc_cc_ds"] in ("cc", "none")
    cc_n = cc_len if f["rc_cc_ds"] == "cc" else 0
    chl = 2 + 1 + 1 + 3 + 5 + 1 + cc_n
    pad = 0
    if f["ciphering"]:
        pad = (-(5 + 1 + cc_n + len(data))) % 16
    padded = data + bytes(pad)
    cpl = 1 + chl + len(padded)
    if not cc_n:
        kid = 0x00          # TS 102 225 5.1: an unused field is set to zero by the Sending Entity
    if not f["ciphering"]:
        kic = 0x00
    hdr = cpl.to_bytes(2, "big") + bytes([chl]) + spi + bytes([kic, kid]) + tar
    cc = b""
    if cc_n:
        cc = aes_cmac(kid_key, hdr + cntr + bytes([pad]) + padded)[:cc_n]
    plain_tail = cntr + bytes([pad]) + cc + padded
    tail = aes_cbc_encrypt(kic_key, plain_tail) if f["ciphering"] else plain_tail
    return {
        "chl": chl,
        "cpl": cpl,
        "pcntr": pad,
        "cc_input": x(hdr + cntr + bytes([pad]) + padded),
        "cc": x(cc),
        "plaintext_from_cntr": x(plain_tail),
        "packet": hdr + tail,
    }


# --------------------------------------------------------------------------- TS 23.040 SMS-DELIVER
def sms_deliver_tpdus(packet, pid=0x7F, dcs=0xF6, oa=h("05 81 12 50 F3"), scts=h("22" * 7), concat_ref=0x01):
    """SMS-DELIVER TPDU(s) carrying a TS 31.115 command packet (UDH IEI '70', IEDL '00').

    Single SM if UDH(3)+packet <= 140 octets, else concatenated per TS 31.115 4.3 / TS 23.040
    9.2.3.24.1 (8-bit reference): first SM UDH = 07 | 00 03 ref n 1 | 70 00, following SMs
    UDH = 05 | 00 03 ref n i.  TP-MTI=00 (deliver), TP-MMS set? no: first octet '40' (UDHI) as in
    the SGP.11 Annex D template.
    """
    first_octet = 0x40
    single_udh = h("02 70 00")
    if len(single_udh) + len(packet) <= 140:
        ud = single_udh + packet
        return [bytes([first_octet]) + oa + bytes([pid, dcs]) + scts + bytes([len(ud)]) + ud]
    # concatenated
    first_cap = 140 - 8
    next_cap = 140 - 6
    parts = [packet[:first_cap]]
    rest = packet[first_cap:]
    while rest:
        parts.append(rest[:next_cap])
        rest = rest[next_cap:]
    n = len(parts)
    out = []
    for i, p in enumerate(parts, 1):
        if i == 1:
            udh = h("07 00 03") + bytes([concat_ref, n, i]) + h("70 00")
        else:
            udh = h("05 00 03") + bytes([concat_ref, n, i])
        ud = udh + p
        out.append(bytes([first_octet]) + oa + bytes([pid, dcs]) + scts + bytes([len(ud)]) + ud)
    return out


def sms_pp_envelope(tpdu, device=h("83 81"), address=h("80 01")):
    """ENVELOPE (SMS-PP DOWNLOAD) per SGP.11 Annex D ENVELOPE_SMS_PP / TS 102 223 7.1.1:
    80 C2 00 00 Lc D1 L 82 02 <src dst> 86 02 <address> 8B L <TPDU>."""
    body = tlv(0x82, device) + tlv(0x86, address) + tlv(0x8B, tpdu)
    d1 = tlv(0xD1, body)
    return h("80 C2 00 00") + bytes([len(d1)]) + d1
