#!/bin/sh
# scp81-healthcheck SOCKET_DIR HOST:PORT MAX_CONNS: the engine answers, and the terminator takes connections.
# The handshake has an identity no card has, so it must end with unknown_psk_identity (alert 115).
scp81-tlsd --socket-dir "$1" --check || exit 1
out=$(timeout 10 openssl s_client -connect "$2" -tls1_2 -cipher PSK-AES128-CBC-SHA256 \
	-psk_identity health-check -psk 00 </dev/null 2>&1)
rc=$?
case "$out" in
*"alert number 115"*) exit 0 ;;
esac
# Without a turn for the check it is healthy only if MAX_CONNS connections are taken. Those that
# still wait to be accepted have inode 0.
taken=$(cat /proc/net/tcp /proc/net/tcp6 2>/dev/null |
	awk -v port=":$(printf %04X "${2##*:}")\$" '$2 ~ port && $4 != "0A" && $10 != 0 { n++ } END { print n + 0 }')
if [ "$rc" = 124 ] && [ "$taken" -ge "$3" ]; then
	echo "all $3 connections are in use"
	exit 0
fi
echo "$out" | tail -n 5
exit 1
