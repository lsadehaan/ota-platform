#!/usr/bin/env python3
"""Times TLS 1.2 PSK handshakes against scp81-tlsd, one after the other.

Each one is a new TCP connection and a full handshake; the key lookup in the
engine is part of it. Prints the median and the 95th percentile in ms.
Python >= 3.13 (ssl PSK callbacks).

    handshake_time.py --connect HOST:PORT --identity ID --psk HEX [--count N]
"""
import argparse
import socket
import ssl
import time


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--connect", required=True)
    ap.add_argument("--identity", required=True)
    ap.add_argument("--psk", required=True)
    ap.add_argument("--count", type=int, default=300)
    a = ap.parse_args()
    ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
    ctx.check_hostname = False
    ctx.verify_mode = ssl.CERT_NONE
    ctx.minimum_version = ctx.maximum_version = ssl.TLSVersion.TLSv1_2
    ctx.set_ciphers("PSK-AES128-GCM-SHA256")
    ctx.set_psk_client_callback(lambda hint: (a.identity, bytes.fromhex(a.psk)))
    host, port = a.connect.rsplit(":", 1)
    times = []
    for i in range(a.count + 10):
        start = time.perf_counter()
        with socket.create_connection((host, int(port)), timeout=10) as sock:
            with ctx.wrap_socket(sock):
                took = time.perf_counter() - start
        if i >= 10:  # the first ones load the script
            times.append(took * 1000)
    times.sort()
    print(f"{len(times)} handshakes, median {times[len(times) // 2]:.2f} ms, 95th percentile {times[len(times) * 95 // 100]:.2f} ms")


if __name__ == "__main__":
    main()
