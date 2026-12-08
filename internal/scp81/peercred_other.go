//go:build !linux

package scp81

import (
	"errors"
	"net"
)

// peerUID is Linux-only (SO_PEERCRED); elsewhere every peer is refused.
func peerUID(*net.UnixConn) (int, error) {
	return -1, errors.New("scp81: peer credentials need Linux")
}
