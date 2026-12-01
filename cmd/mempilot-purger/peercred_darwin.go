//go:build darwin

package main

import (
	"fmt"
	"net"

	"golang.org/x/sys/unix"
)

// peerUIDOf returns the uid of the process on the other end of the unix
// socket, via LOCAL_PEERCRED — the same mechanism internal/ipc uses for the
// user-scope socket. The kernel fills in the credentials at connect() time,
// so a peer cannot forge them. Any error is returned to the caller, which
// fails closed.
func peerUIDOf(conn net.Conn) (int, error) {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return -1, fmt.Errorf("peercred: not a unix connection (%T)", conn)
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return -1, err
	}
	var uid int
	var ctlErr error
	err = raw.Control(func(fd uintptr) {
		cred, err := unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
		if err != nil {
			ctlErr = err
			return
		}
		uid = int(cred.Uid)
	})
	if err != nil {
		return -1, err
	}
	if ctlErr != nil {
		return -1, ctlErr
	}
	return uid, nil
}
