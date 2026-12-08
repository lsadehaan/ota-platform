package scp81

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
)

// listenUnix creates a Unix socket only the sidecar's user can use: the
// directory is 0700 and the socket 0600, and every connection's peer uid is
// checked (acceptPeer).
func listenUnix(dir, name string) (net.Listener, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, name)
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = ln.Close()
		return nil, err
	}
	return ln, nil
}

// acceptPeer reports whether a Unix connection comes from the allowed uid
// (-1: the engine's own).
func acceptPeer(c net.Conn, allowedUID int) error {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return errors.New("not a unix socket connection")
	}
	uid, err := peerUID(uc)
	if err != nil {
		return err
	}
	want := allowedUID
	if want < 0 {
		want = os.Getuid()
	}
	if uid != want {
		return fmt.Errorf("peer uid %d, want %d", uid, want)
	}
	return nil
}
