#!/bin/sh
# scp81-healthcheck SOCKET_DIR HOST:PORT: the engine answers, and the terminator takes connections.
# The handshake has an identity no card has, so it must end with unknown_psk_identity (alert 115).
scp81-tlsd --socket-dir "$1" --check || exit 1
out=$(timeout 10 stdbuf -o0 openssl s_client -connect "$2" -tls1_2 -cipher PSK-AES128-CBC-SHA256 \
	-psk_identity health-check -psk 00 </dev/null 2>&1)
rc=$?
case "$out" in
*"alert number 115"*) exit 0 ;;
# Connected, but it got no turn: as many cards as --max-conns allows have theirs.
*CONNECTED*) [ "$rc" = 124 ] && echo "all connections are in use" && exit 0 ;;
esac
echo "$out" | tail -n 5
exit 1
