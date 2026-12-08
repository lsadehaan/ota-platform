#!/usr/bin/env python3
"""TLS failure after an authenticated exchange (Amendment B 3.3.1, 3.3.4).

Runs the first exchange of an admin session over TLS-PSK, then sends one
application data record with a corrupted authentication tag. The server
must answer with a fatal bad_record_mac alert; the engine side then ends the
session as a TLS failure instead of waiting for a resume (checked by the Go
interop test). Python >= 3.13 (ssl PSK callbacks). Exit status: 0 pass.

    corrupt_record.py --connect HOST:PORT --identity ID --psk HEX
"""
import argparse
import socket
import ssl
import sys


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--connect", required=True)
    ap.add_argument("--identity", required=True)
    ap.add_argument("--psk", required=True)
    a = ap.parse_args()
    ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
    ctx.check_hostname = False
    ctx.verify_mode = ssl.CERT_NONE
    ctx.minimum_version = ctx.maximum_version = ssl.TLSVersion.TLSv1_2
    ctx.set_ciphers("PSK-AES128-GCM-SHA256")
    ctx.options |= ssl.OP_NO_TICKET
    ctx.set_psk_client_callback(lambda hint: (a.identity, bytes.fromhex(a.psk)))

    host, port = a.connect.rsplit(":", 1)
    sock = socket.create_connection((host, int(port)), timeout=10)
    inc, out = ssl.MemoryBIO(), ssl.MemoryBIO()
    tls = ctx.wrap_bio(inc, out, server_side=False)

    def flush():
        data = out.read()
        if data:
            sock.sendall(data)

    def pump():
        data = sock.recv(16384)
        if not data:
            raise EOFError("server closed")
        inc.write(data)

    while True:
        try:
            tls.do_handshake()
            flush()
            break
        except ssl.SSLWantReadError:
            flush()
            pump()
    tls.write(b"POST /scp81/admin HTTP/1.1\r\nHost: ras.lab\r\n"
              b"X-Admin-Protocol: globalplatform-remote-admin/1.0\r\nContent-Length: 0\r\n\r\n")
    flush()
    buf = b""
    while b"\r\n\r\n" not in buf:
        try:
            buf += tls.read(16384)
        except ssl.SSLWantReadError:
            pump()
    status = buf.split(b"\r\n", 1)[0].decode()
    print("first response:", status)
    if " 200 " not in status:
        return 1

    # One record, its GCM tag (last byte) flipped.
    tls.write(b"POST /scp81/admin/x HTTP/1.1\r\n\r\n")
    rec = bytearray(out.read())
    rec[-1] ^= 0x01
    sock.sendall(bytes(rec))
    try:
        while True:
            try:
                tls.read(16384)  # the rest of the first response, then the alert
            except ssl.SSLWantReadError:
                pump()
    except ssl.SSLError as e:
        print("server alert:", e.reason)
        return 0 if e.reason and "BAD_RECORD_MAC" in e.reason.upper() else 1
    except (EOFError, OSError) as e:
        print("no alert:", e)
        return 1


if __name__ == "__main__":
    sys.exit(main())
