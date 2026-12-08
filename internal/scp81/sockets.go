package scp81

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
)

// listenUnix creates a Unix socket only the sidecar can use. Same uid as
// the engine (gid 0): directory 0700, socket 0600. A sidecar under its own
// uid: directory 0750 and socket 0660 with group gid, a group the engine and
// the sidecar share and nobody else should. Either way every connection's
// peer uid is checked as well (acceptPeer).
func listenUnix(dir, name string, gid int) (net.Listener, error) {
	dirMode, sockMode := os.FileMode(0o700), os.FileMode(0o600)
	if gid > 0 {
		dirMode, sockMode = 0o750, 0o660
	}
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return nil, err
	}
	if gid > 0 {
		if err := os.Chown(dir, -1, gid); err != nil {
			return nil, fmt.Errorf("give %s to group %d: %w", dir, gid, err)
		}
	}
	if err := os.Chmod(dir, dirMode); err != nil {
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
	if gid > 0 {
		if err := os.Chown(path, -1, gid); err != nil {
			_ = ln.Close()
			return nil, fmt.Errorf("give %s to group %d: %w", path, gid, err)
		}
	}
	if err := os.Chmod(path, sockMode); err != nil {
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
