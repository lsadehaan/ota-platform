#!/bin/sh
# scp81-healthcheck SOCKET_DIR HOST:PORT: the engine answers, and the terminator takes connections.
# The handshake has an identity no card has, so it must end with unknown_psk_identity (alert 115).
scp81-tlsd --socket-dir "$1" --check || exit 1
out=$(timeout 10 openssl s_client -connect "$2" -tls1_2 -cipher PSK-AES128-CBC-SHA256 \
	-psk_identity health-check -psk 00 </dev/null 2>&1)
case "$out" in
*"alert number 115"*) exit 0 ;;
esac
echo "$out" | tail -n 5
exit 1
