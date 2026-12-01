//go:build !darwin

package main

import (
	"errors"
	"net"
)

// peerUIDOf has no unix-socket peer credentials off darwin. Returning an
// error (rather than a uid) keeps authorize() failing closed: on a platform
// without LOCAL_PEERCRED, no peer is ever allowed to spend a purge.
func peerUIDOf(net.Conn) (int, error) {
	return -1, errors.New("peer credentials unsupported on this platform")
}
