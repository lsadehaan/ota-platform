#!/usr/bin/env python3
"""Generate the gsm0348 golden vectors (pkg/gsm0348/testdata/vectors.json).

Expected values come from pySim (osmocom), an implementation independent of
ota-platform, never from the Go code under test:

  * Command packets (TS 102 225 5.1, TS 31.115 4.2) are built by pySim's
    OtaDialectSms.encode_cmd and checked back with pySim's decode_cmd where
    pySim can decode them (ciphered packets).
  * Response packets / PoRs (TS 102 225 5.2, TS 31.115 4.4): pySim has no SMS
    PoR encoder, so build_por() below assembles them from the spec with
    pySim's cipher and MAC classes (pycryptodome underneath) and every PoR
    pySim can decode (no RC) is checked with pySim's OtaDialectSms.decode_resp.
    SMS-DELIVER-REPORT TPDUs are assembled per TS 23.040 9.2.2.1a.

Workarounds for pySim gaps, all recorded in the output's "reference" notes:
  * encode_cmd drops the CPL on the unciphered path (it is in the CC input but
    not in the packet); the CPL is prepended here (TS 31.115 4.2 table 1).
  * pySim has no 3DES with three keys; OtaAlgoCryptDES3K / OtaAlgoAuthDES3K
    below register it with pySim using pycryptodome DES3 and a 24-byte key.
  * pySim encodes the KID from the CC algorithm table even for an RC; the RC
    vectors pass algo 'triple_des_cbc2' (nibble 5), which is the CRC-32 coding
    of TS 102 225 5.1.3.2 (b4b3=01 CRC 32, b2b1=01 CRC).
  * Unused KIc/KID (no ciphering / no RC/CC/DS) are passed as algorithm
    'implicit', key index 0, so they are '00' as TS 102 225 5.1 requires
    ("the Sending Entity shall set the contents of this field to zero").

All keys are well-known TEST values (counting patterns and the onomondo-uicc
default lab keys). Never put real card keys here.

Regenerate (see docs/testing/README.md):

  git clone https://gitea.osmocom.org/sim-card/pysim && cd pysim
  git checkout <commit recorded in vectors.json>
  python3 -m venv .venv && .venv/bin/pip install -r requirements.txt
  PYTHONPATH=$PWD .venv/bin/python <ota-platform>/tools/gen_gsm0348_vectors.py \
      > <ota-platform>/pkg/gsm0348/testdata/vectors.json

The output is deterministic; a regenerated file must equal the checked-in one
unless pySim or this script changed.
"""
import hashlib
import json
import os
import subprocess
import sys
import zlib
from importlib import metadata

from Cryptodome.Cipher import DES3
import pySim
from pySim.ota import OtaAlgoAuth, OtaAlgoCrypt, OtaDialectSms, OtaKeyset
from pySim.utils import b2h, h2b


class OtaAlgoCryptDES3K(OtaAlgoCrypt):
    """3DES outer CBC with three keys (TS 102 225 5.1.2 b4b3=10); not in pySim."""
    name = '3DES-3K'
    enum_name = 'triple_des_cbc3'
    blocksize = 8

    def _encrypt(self, data):
        assert len(self.otak.kic) == 24
        return DES3.new(self.otak.kic, DES3.MODE_CBC, self.iv).encrypt(data)

    def _decrypt(self, data):
        return DES3.new(self.otak.kic, DES3.MODE_CBC, self.iv).decrypt(data)


class OtaAlgoAuthDES3K(OtaAlgoAuth):
    """3DES outer CBC-MAC with three keys (TS 102 225 5.1.3.1 b4b3=10); not in pySim."""
    name = '3DES-3K'
    enum_name = 'triple_des_cbc3'
    blocksize = 8

    def _sign(self, data):
        assert len(self.otak.kid) == 24
        return DES3.new(self.otak.kid, DES3.MODE_CBC, self.iv).encrypt(data)[-8:]


def pattern(start, n):
    return bytes((start + i) & 0xff for i in range(n))


# Cipher suites: (name, KIc algo, KID algo, KIc key, KID key, cipher block size).
SUITES = [
    ('des', 'single_des', 'single_des', pattern(0x30, 8), pattern(0x38, 8), 8),
    ('3des2k', 'triple_des_cbc2', 'triple_des_cbc2', pattern(0x10, 16), pattern(0x20, 16), 8),
    ('3des3k', 'triple_des_cbc3', 'triple_des_cbc3', pattern(0x40, 24), pattern(0x60, 24), 8),
    # onomondo-uicc default lab card keys (public test keys)
    ('aes128', 'aes_cbc', 'aes_cmac', h2b('00112233445566778899aabbccddeeff'),
     h2b('0123456789abcdef0123456701234567'), 16),
    ('aes192', 'aes_cbc', 'aes_cmac', pattern(0x80, 24), pattern(0xa0, 24), 16),
    ('aes256', 'aes_cbc', 'aes_cmac', pattern(0xc0, 32), pattern(0xe0, 32), 16),
]


def spi(counter, ciphering, rc_cc_ds, por='por_required', por_rc_cc_ds=None,
        por_ciphered=None, por_in_submit=False):
    """SPI in pySim's vocabulary. By default the PoR asks for the command's
    RC/CC (TS 102 225 5.1.1 rule 1) and is ciphered when allowed (rule 2:
    only for a ciphered command authenticated with a CC)."""
    if por_rc_cc_ds is None:
        por_rc_cc_ds = rc_cc_ds
    if por_ciphered is None:
        por_ciphered = ciphering and rc_cc_ds == 'cc'
    return dict(counter=counter, ciphering=ciphering, rc_cc_ds=rc_cc_ds,
                por_in_submit=por_in_submit, por_shall_be_ciphered=por_ciphered,
                por_rc_cc_ds=por_rc_cc_ds, por=por)


# SPI combinations, per suite. AES only with counter 10 or 11 (TS 102 225
# 5.1.2: "AES shall be used together with counter settings 10 or 11").
# pySim calls counter 11 'counter_must_be_lower'; the spec: "process if and
# only if counter value is one higher than the value in the RE".
def spi_matrix(aes):
    m = [
        ('cc_ciph_ctr10_por_cc_ciph_dr', spi('counter_must_be_higher', True, 'cc')),
        ('cc_ciph_ctr11_por_cc_ciph_submit', spi('counter_must_be_lower', True, 'cc', por_in_submit=True)),
        ('cc_ciph_ctr10_por_cc_plain_dr', spi('counter_must_be_higher', True, 'cc', por_ciphered=False)),
        ('cc_ciph_ctr10_por_on_error', spi('counter_must_be_higher', True, 'cc', por='por_only_when_error')),
        ('cc_ciph_ctr10_no_por', spi('counter_must_be_higher', True, 'cc', por='no_por', por_rc_cc_ds='no_rc_cc_ds', por_ciphered=False)),
        ('cc_ctr10_por_cc_submit', spi('counter_must_be_higher', False, 'cc', por_in_submit=True)),
        ('cc_ciph_ctr10_por_none_submit', spi('counter_must_be_higher', True, 'cc', por_rc_cc_ds='no_rc_cc_ds', por_ciphered=False, por_in_submit=True)),
        ('rc_ciph_ctr10_por_rc_dr', spi('counter_must_be_higher', True, 'rc')),
        ('ciph_ctr10_por_plain_dr', spi('counter_must_be_higher', True, 'no_rc_cc_ds')),
    ]
    if not aes:
        m += [
            ('cc_ciph_ctr00_por_cc_ciph_dr', spi('no_counter', True, 'cc')),
            ('cc_ciph_ctr01_por_cc_ciph_dr', spi('counter_no_replay_or_seq', True, 'cc')),
            ('cc_ctr00_por_cc_dr', spi('no_counter', False, 'cc')),
            ('rc_ctr01_por_rc_submit', spi('counter_no_replay_or_seq', False, 'rc', por_in_submit=True)),
        ]
    return m


TARS = ['b00010', 'b00011', '000001']
COUNTERS = [1, 0x0102030405, 0xfffffffffe, 0x2a]


def userdata(n, seed):
    """A compact remote command string (TS 102 226 5.1): SELECT 6F7B, then
    UPDATE BINARY with filler, cut or grown to n octets."""
    base = h2b('00a4000c026f7b') + h2b('00d60000') + bytes([max(n - 12, 0) & 0xff])
    filler = pattern(seed, max(n - len(base), 0))
    return (base + filler)[:n]


def sig_len(rc_cc_ds):
    return {'no_rc_cc_ds': 0, 'rc': 4, 'cc': 8}[rc_cc_ds]


def keyset(suite, s, idx):
    """OtaKeyset for pySim, with unused KIc/KID coded as '00'."""
    name, crypt, auth, kic, kid, _ = suite
    kic_algo, kic_idx = (crypt, idx) if s['ciphering'] else ('implicit', 0)
    if s['rc_cc_ds'] == 'cc':
        kid_algo, kid_idx = auth, idx
    elif s['rc_cc_ds'] == 'rc':
        kid_algo, kid_idx = 'triple_des_cbc2', idx   # nibble 5 = CRC 32, see header
    else:
        kid_algo, kid_idx = 'implicit', 0
    return OtaKeyset(algo_crypt=kic_algo, kic_idx=kic_idx, kic=kic,
                     algo_auth=kid_algo, kid_idx=kid_idx, kid=kid)


def key_json(algo, idx, key):
    return dict(algo=algo, keyset=idx, key=b2h(key))


def profile_keys(suite, s, idx):
    """KIc/KID as a profile configures them, also where the SPI leaves them
    unused (the packet must then carry '00'); keys only where used."""
    _, crypt, auth, kic, kid, _ = suite
    kid_algo = 'crc32' if s['rc_cc_ds'] == 'rc' else auth
    return dict(kic=key_json(crypt, idx, kic if s['ciphering'] else b''),
                kid=key_json(kid_algo, idx, kid if s['rc_cc_ds'] == 'cc' else b''))


def command_vectors():
    dialect = OtaDialectSms()
    out = []
    n = 0
    for suite in SUITES:
        name, crypt, auth, kic, kid, bs = suite
        aes = crypt == 'aes_cbc'
        for sname, s in spi_matrix(aes):
            # Two lengths per combination: no cipher padding, and some.
            base = 6 + sig_len(s['rc_cc_ds'])
            zero_pad = next(L for L in range(12, 12 + bs) if (base + L) % bs == 0)
            for L in (zero_pad, zero_pad + 3):
                n += 1
                idx = 1 + n % 15
                tar = TARS[n % len(TARS)]
                cntr = COUNTERS[n % len(COUNTERS)] if s['counter'] != 'no_counter' else 0
                otak = keyset(suite, s, idx)
                otak.cntr = cntr
                ud = userdata(L, n)
                pkt = dialect.encode_cmd(otak, h2b(tar), s, apdu=ud)
                if not s['ciphering']:
                    pkt = len(pkt).to_bytes(2, 'big') + pkt   # pySim drops the CPL here
                elif s['rc_cc_ds'] != 'rc':   # pySim's decode_cmd cannot check an RC
                    # pySim's own decoder must accept what its encoder built.
                    d_tar, _, d_ud = dialect.decode_cmd(otak, pkt)
                    assert d_tar == h2b(tar) and d_ud == ud, (name, sname)
                check_command_layout(pkt, s, ud, bs)
                out.append(dict(
                    name='%s_%s_len%d' % (name, sname, L),
                    spi=s,
                    **profile_keys(suite, s, idx),
                    tar=tar, counter='%010x' % cntr, userData=b2h(ud),
                    expected=b2h(pkt)))
    # One long command near the single-SMS limit (140 octets of TP-UD, of
    # which the UDH 02 70 00 takes 3).
    suite = SUITES[3]
    s = spi('counter_must_be_higher', True, 'cc')
    otak = keyset(suite, s, 3)
    otak.cntr = 0x10
    ud = userdata(96, 7)
    pkt = dialect.encode_cmd(otak, h2b('b00011'), s, apdu=ud)
    assert len(pkt) <= 137, len(pkt)
    out.append(dict(name='aes128_cc_ciph_long', spi=s,
                    kic=key_json('aes_cbc', 3, suite[3]), kid=key_json('aes_cmac', 3, suite[4]),
                    tar='b00011', counter='%010x' % 0x10, userData=b2h(ud), expected=b2h(pkt)))
    return out


def check_command_layout(pkt, s, ud, bs):
    """Sanity checks of pySim's output against TS 102 225 / TS 31.115."""
    cpl = int.from_bytes(pkt[:2], 'big')
    assert cpl == len(pkt) - 2, 'CPL'
    assert pkt[2] == 13 + sig_len(s['rc_cc_ds']), 'CHL'
    if s['ciphering']:
        assert (len(pkt) - 10) % bs == 0, 'cipher blocks'
    else:
        assert pkt.endswith(ud), 'plain user data'


# ---------------------------------------------------------------------------
# Response packets (PoR)
# ---------------------------------------------------------------------------

UDH_RPI = bytes([0x02, 0x71, 0x00])   # UDHL, IEIa = RPI '71', IEIDLa = 0 (TS 31.115 4.4)


def build_por(otak, s, tar, cntr, status, data, bs, secured=True):
    """Response packet in SMS user data (TS 31.115 4.4 table 3, TS 102 225
    5.2): UDH | RPL(2) RHL(1) TAR | CNTR PCNTR RSC RC/CC/DS data padding.
    The RC/CC covers UDHL IEIa IEIDLa RPL RHL TAR CNTR PCNTR RSC and the data
    with its padding; then CNTR..padding is ciphered if requested."""
    rc_cc_ds = s['por_rc_cc_ds'] if secured else 'no_rc_cc_ds'
    ciphered = s['por_shall_be_ciphered'] and secured
    slen = sig_len(rc_cc_ds)
    pad = b''
    if ciphered:
        pad = bytes((-(5 + 1 + 1 + slen + len(data))) % bs)
    rhl = 10 + slen                       # TAR(3) CNTR(5) PCNTR(1) RSC(1) RC/CC/DS
    rpl = 1 + rhl + len(data) + len(pad)  # RHL octet + header + data (RHI null)
    head = rpl.to_bytes(2, 'big') + bytes([rhl]) + tar
    hdr = cntr.to_bytes(5, 'big') + bytes([len(pad), status])
    sig_in = UDH_RPI + head + hdr + data + pad
    if rc_cc_ds == 'cc':
        sig = otak.auth.sign(sig_in)
    elif rc_cc_ds == 'rc':
        sig = (zlib.crc32(sig_in) & 0xffffffff).to_bytes(4, 'big')   # TS 102 225 5.1.3.2
    else:
        sig = b''
    assert len(sig) == slen
    body = hdr + sig + data + pad
    if ciphered:
        body = otak.crypt.encrypt(body)
    return UDH_RPI + head + body


def deliver_report(ud, udhi=True, fcs=None):
    """SMS-DELIVER-REPORT TPDU (TS 23.040 9.2.2.1a): RP-ACK form, or RP-ERROR
    form with TP-FCS. TP-PI announces PID, DCS and UDL; PID 7F (SIM data
    download), DCS F6 (8-bit, class 2)."""
    first = 0x40 if udhi else 0x00          # TP-MTI 00, TP-UDHI b7
    tpdu = bytes([first])
    if fcs is not None:
        tpdu += bytes([fcs])
    return tpdu + bytes([0x07, 0x7f, 0xf6, len(ud)]) + ud


def pysim_check_por(otak, s, ud, want_status, want_data):
    """Decode with pySim's OtaDialectSms.decode_resp, the reference decoder."""
    if s['por_rc_cc_ds'] == 'rc':
        return False   # pySim's SMS decode_resp does not verify RCs
    res, _ = OtaDialectSms().decode_resp(otak, s, ud)
    assert res['response_status'] == want_status, (res['response_status'], want_status)
    sd = res['secured_data']
    if not s['por_shall_be_ciphered'] and res['pcntr']:
        sd = sd[:-res['pcntr']]
    assert bytes(sd) == want_data, (b2h(sd), b2h(want_data))
    return True


STATUS = {0x00: 'por_ok', 0x01: 'rc_cc_ds_failed', 0x02: 'cntr_low', 0x06: 'undefined_security_error',
          0x08: 'more_time_needed', 0x09: 'tar_unknown', 0x0a: 'insufficient_security_level',
          0x0b: 'actual_response_sms_submit'}


def response_vectors():
    out = []
    n = 0
    # PoR data: TS 102 226 5.1.2 compact remote response (number of commands,
    # last SW, last response data).
    datas = [h2b('029000'), h2b('01612f'), h2b('029000') + pattern(0xf0, 9), h2b('016a82'), b'']
    for suite in SUITES:
        name, crypt, auth, kic, kid, bs = suite
        for sname, s in spi_matrix(crypt == 'aes_cbc'):
            if s['por'] == 'no_por':
                continue
            n += 1
            idx = 1 + n % 15
            otak = keyset(suite, s, idx)
            tar = h2b(TARS[n % len(TARS)])
            cntr = COUNTERS[n % len(COUNTERS)] if s['counter'] != 'no_counter' else 0
            transport = 'submit' if s['por_in_submit'] else 'deliver_report'
            common = dict(spi=s, transport=transport, **profile_keys(suite, s, idx))
            authenticated = s['por_rc_cc_ds'] == 'cc'

            def add(vname, ud, expect, pysim_ok, tpdu=None):
                v = dict(name='%s_%s_%s' % (name, sname, vname), **common, ud=b2h(ud), expect=expect,
                         pysimVerified=pysim_ok)
                if tpdu is not None:
                    # RP-ERROR form when the TPDU carries a TP-FCS
                    v['deliverReport'] = dict(tpdu=b2h(tpdu), rpError=len(tpdu) == len(ud) + 6)
                out.append(v)

            # PoR OK with response data.
            for i, data in enumerate(datas[:3] if s['por'] == 'por_required' else []):
                ud = build_por(otak, s, tar, cntr, 0x00, data, bs)
                ok = pysim_check_por(otak, s, ud, 'por_ok', data)
                expect = dict(ok=True, tar=b2h(tar), counter='%010x' % cntr, status=0, data=b2h(data),
                              authenticated=authenticated,
                              remote=dict(executed=data[0], lastSW=b2h(data[1:3]), lastData=b2h(data[3:])))
                add('ok%d' % i, ud, expect, ok,
                    deliver_report(ud) if transport == 'deliver_report' else None)

            # Secured error PoR: the card authenticated the command (TS 102 225
            # 4.1 rule 3), e.g. counter too low; no additional data.
            ud = build_por(otak, s, tar, cntr, 0x02, b'', bs)
            ok = pysim_check_por(otak, s, ud, 'cntr_low', b'')
            add('cntr_low', ud, dict(ok=True, tar=b2h(tar), counter='%010x' % cntr, status=2, data='',
                                     authenticated=authenticated), ok,
                deliver_report(ud, fcs=0xd5) if transport == 'deliver_report' else None)

            if s['por_rc_cc_ds'] != 'no_rc_cc_ds' or s['por_shall_be_ciphered']:
                # Unsecured error PoR (rule 4: no security, CNTR zero): parsed,
                # never authenticated.
                ud = build_por(otak, s, tar, 0, 0x01, b'', bs, secured=False)
                add('unsecured_rc_cc_ds_failed', ud, dict(ok=True, tar=b2h(tar), counter='0000000000', status=1,
                                                          data='', authenticated=False), False)
                # An unsecured PoR claiming success must be rejected.
                ud = build_por(otak, s, tar, cntr, 0x00, datas[0], bs, secured=False)
                add('unsecured_ok_rejected', ud, dict(ok=False, why='unsecured PoR OK where security was requested'), False)

            if s['por_rc_cc_ds'] in ('cc', 'rc'):
                good = build_por(otak, s, tar, cntr, 0x00, datas[0], bs)
                bad = bytearray(good)
                bad[-1] ^= 0x80   # last data (or, ciphered, last block) octet
                add('tampered_data_rejected', bytes(bad), dict(ok=False, why='RC/CC mismatch'), False)
                if not s['por_shall_be_ciphered']:
                    bad = bytearray(good)
                    bad[len(UDH_RPI) + 6 + 7] ^= 0x01   # first RC/CC octet
                    add('tampered_cc_rejected', bytes(bad), dict(ok=False, why='RC/CC mismatch'), False)
            if s['por_rc_cc_ds'] == 'cc':
                # Wrong KID: same PoR signed with another key.
                other = OtaKeyset(algo_crypt=otak.algo_crypt, kic_idx=otak.kic_idx, kic=otak.kic,
                                  algo_auth=otak.algo_auth, kid_idx=otak.kid_idx, kid=bytes(b ^ 0x5a for b in otak.kid))
                ud = build_por(other, s, tar, cntr, 0x00, datas[0], bs)
                add('wrong_kid_rejected', ud, dict(ok=False, why='CC with another key'), False)

            if transport == 'deliver_report' and s['por_rc_cc_ds'] == 'cc':
                # TS 31.115 4.1: the PoR does not fit the DELIVER-REPORT; status
                # 0B (secured, no data), the full PoR follows in an SMS-SUBMIT.
                ud = build_por(otak, s, tar, cntr, 0x0b, b'', bs)
                ok = pysim_check_por(otak, s, ud, 'actual_response_sms_submit', b'')
                add('interim_0b', ud, dict(ok=True, tar=b2h(tar), counter='%010x' % cntr, status=0x0b,
                                           data='', authenticated=True), ok, deliver_report(ud))
                # TS 31.115 4.1: a response from the UICC may come without
                # TP-UDHI; it is treated as if the bit were set.
                ud = build_por(otak, s, tar, cntr, 0x00, datas[0], bs)
                add('dr_without_udhi', ud, dict(ok=True, tar=b2h(tar), counter='%010x' % cntr, status=0,
                                                data=b2h(datas[0]), authenticated=True,
                                                remote=dict(executed=2, lastSW='9000', lastData='')),
                    pysim_check_por(otak, s, ud, 'por_ok', datas[0]), deliver_report(ud, udhi=False))

    # A CC shortened to one octet must not authenticate (the CC length is fixed
    # by the key, TS 102 225 5.1.3.1).
    suite = SUITES[3]
    s = spi('counter_must_be_higher', False, 'cc')
    otak = keyset(suite, s, 3)
    tar, cntr = h2b('b00011'), 5
    data = h2b('029000')
    rhl = 11
    head = (1 + rhl + len(data)).to_bytes(2, 'big') + bytes([rhl]) + tar
    hdr = cntr.to_bytes(5, 'big') + bytes([0, 0])
    cc1 = otak.auth.sign(UDH_RPI + head + hdr + data)[:1]
    ud = UDH_RPI + head + hdr + cc1 + data
    out.append(dict(name='aes128_cc_one_octet_rejected', spi=s, transport='deliver_report',
                    kic=key_json('aes_cbc', 3, b''), kid=key_json('aes_cmac', 3, suite[4]),
                    ud=b2h(ud), expect=dict(ok=False, why='CC shorter than 8 octets'), pysimVerified=False))
    return out


def git(*args, cwd):
    return subprocess.run(['git', *args], cwd=cwd, capture_output=True, text=True, check=True).stdout.strip()


def main():
    pysim_dir = os.path.dirname(os.path.dirname(os.path.abspath(pySim.__file__)))
    commit = git('rev-parse', 'HEAD', cwd=pysim_dir)
    dirty = git('status', '--porcelain', '--untracked-files=no', '--', 'pySim', cwd=pysim_dir) != ''
    if dirty and os.environ.get('ALLOW_DIRTY_PYSIM') != '1':
        sys.exit('pySim checkout %s has local changes under pySim/; use a clean checkout' % pysim_dir)
    with open(__file__, 'rb') as f:
        script_sha = hashlib.sha256(f.read()).hexdigest()
    cmds = command_vectors()
    resps = response_vectors()
    doc = {
        'generator': {'script': 'tools/gen_gsm0348_vectors.py', 'sha256': script_sha},
        'reference': {
            'name': 'pySim',
            'repository': 'https://gitea.osmocom.org/sim-card/pysim',
            'commit': commit,
            'pycryptodomex': metadata.version('pycryptodomex'),
            'notes': [
                'command packets: pySim OtaDialectSms.encode_cmd (CPL prepended on the unciphered path)',
                '3DES 3-key: pycryptodome DES3 registered with pySim by the generator',
                'response packets: assembled by the generator from TS 31.115 4.4 with pySim cipher/MAC classes; '
                'pysimVerified=true where pySim OtaDialectSms.decode_resp accepted the PoR',
                'SMS-DELIVER-REPORT TPDUs: TS 23.040 9.2.2.1a, assembled by the generator',
            ],
        },
        'note': 'TEST KEYS ONLY: counting patterns and the public onomondo-uicc default keys, not secrets.',
        'commandPackets': cmds,
        'responsePackets': resps,
    }
    # One vector per line: readable diffs when pySim or the matrix changes.
    out = sys.stdout
    head = {k: v for k, v in doc.items() if k not in ('commandPackets', 'responsePackets')}
    out.write(json.dumps(head, indent=1)[:-2] + ',\n')
    for key in ('commandPackets', 'responsePackets'):
        out.write(' "%s": [\n' % key)
        out.write(',\n'.join('  ' + json.dumps(v) for v in doc[key]))
        out.write('\n ]%s\n' % (',' if key == 'commandPackets' else ''))
    out.write('}\n')
    print('%d command packets, %d response packets' % (len(cmds), len(resps)), file=sys.stderr)


if __name__ == '__main__':
    main()
