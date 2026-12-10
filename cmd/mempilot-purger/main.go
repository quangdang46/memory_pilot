// mempilot-purger is a tiny root LaunchDaemon that runs /usr/sbin/purge on
// request. `purge` reclaims the disk cache and inactive file-backed pages —
// the one memory-relief action that frees RAM without killing anything — but
// it requires root, which mempilotd (a user LaunchAgent) cannot have.
//
// The daemon cannot be abused into doing anything else: it accepts a
// connection, runs purge, and closes. There is no command channel, no path
// arguments, no shell. What it CAN do is run purge — which is real work with
// real IO cost — so two guards keep a random local process from spending the
// machine's time and IO on it:
//
//  1. Peer-uid allowlist. The socket is chmod 0666 so the user-scope
//     mempilotd can reach it, but world-connect is not world-trust: the
//     install script records the installing user's uid in
//     /var/db/mempilot-purger.owner (root-owned, 0644), and every connection
//     must present that same uid via LOCAL_PEERCRED. A missing or unreadable
//     owner file fails CLOSED — every request is refused — because "no owner
//     recorded" must never degrade into "everyone allowed".
//  2. Single-flight. Only one purge runs at a time; a concurrent connection
//     gets "err busy" instead of queueing. Purge is idempotent — a second
//     concurrent run buys nothing — and the client already rate-limits to
//     once per 15 minutes, so refusing is simpler and safer than a queue a
//     hostile local process could fill.
//
// The reply protocol stays one line, first field the result token, exactly
// what cmd/mempilotd/purge.go parses: "ok <ms> <tail>", "err <why> <tail>",
// "err forbidden", "err busy".
package main

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const (
	socketPath = "/var/tmp/mempilot-purger.sock"
	purgeBin   = "/usr/sbin/purge"
	ownerFile  = "/var/db/mempilot-purger.owner"
)

// purgeSem is the single-flight gate: capacity 1, held only while purge
// actually runs — never while waiting for the request line.
var purgeSem = make(chan struct{}, 1)

// handlerSem caps concurrent connections. Each handler can block in
// ReadString for up to the 90 s deadline; without a cap an owner-uid
// connection flood accumulates goroutines.
var handlerSem = make(chan struct{}, 32)

func main() {
	// Go does NOT unlink a stale socket file before binding (audit
	// 2026-12-09: a socket from a crashed 2026-12-01 instance blocked
	// every respawn with "address already in use" forever). Remove the
	// stale path first. This is our own socket path constant, not an
	// operator-supplied path — ST-13 bounds user-data deletes, not this.
	_ = os.Remove(socketPath)
	l, err := net.Listen("unix", socketPath)
	if err != nil {
		fatal("listen %s: %v", socketPath, err)
	}
	defer func() {
		l.Close()
		_ = os.Remove(socketPath)
	}()
	// 0666 stays: the socket must be reachable by the user-scope mempilotd,
	// and the uid allowlist above — not filesystem permissions — is what
	// decides who may actually spend a purge. Tightening the mode would buy
	// nothing (the owner uid is not root's group) and could silently break
	// the client.
	if err := os.Chmod(socketPath, 0o666); err != nil {
		fatal("chmod socket: %v", err)
	}

	for {
		conn, err := l.Accept()
		if err != nil {
			// A persistent listener failure must not busy-spin the daemon.
			time.Sleep(100 * time.Millisecond)
			continue
		}
		select {
		case handlerSem <- struct{}{}:
			go func() {
				defer func() { <-handlerSem }()
				handle(conn)
			}()
		default:
			// Saturated: refuse the connection rather than queue goroutines.
			conn.Close()
		}
	}
}

func handle(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(90 * time.Second))

	// Authenticate before reading a single byte of request: a peer that is
	// not the installing user gets refused regardless of what it would have
	// asked for.
	if _, _, ok := authorize(conn); !ok {
		fmt.Fprintln(conn, "err forbidden")
		return
	}

	// One line in, one answer out. Anything else is ignored — there is no
	// protocol beyond "please purge". The read happens BEFORE the
	// single-flight slot is taken: a peer that connects and sends nothing
	// must not be able to squat the only purge slot until the deadline.
	// A peer that disconnects without asking gets no purge at all.
	if _, err := bufio.NewReader(conn).ReadString('\n'); err != nil {
		return
	}

	// Single-flight: reject rather than queue, and hold the slot only for
	// the purge itself. See the package comment.
	select {
	case purgeSem <- struct{}{}:
		defer func() { <-purgeSem }()
	default:
		fmt.Fprintln(conn, "err busy")
		return
	}

	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, purgeBin).CombinedOutput()
	dur := time.Since(start)
	if err != nil {
		fmt.Fprintf(conn, "err %v %s\n", err, tailStr(string(out), 200))
		return
	}
	fmt.Fprintf(conn, "ok %dms %s\n", dur.Milliseconds(), tailStr(string(out), 200))
}

// authorize reads the owner file and the peer's uid and decides. It logs the
// reason for every refusal — a denied purge attempt is exactly the event an
// operator wants in the daemon log. The owner file is re-read on EVERY
// connection rather than cached at startup: it is a tiny root-owned file,
// and re-reading means reinstalling under a different user (or fixing a
// botched install) takes effect without a daemon restart.
func authorize(conn net.Conn) (ownerUID, peerUID int, ok bool) {
	ownerUID, err := readOwnerUID(ownerFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mempilot-purger: %s unusable (%v) — refusing all purge requests\n", ownerFile, err)
		return 0, 0, false
	}
	peerUID, err = peerUIDOf(conn)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mempilot-purger: peer credential check failed: %v — refusing\n", err)
		return 0, 0, false
	}
	if !allowPurge(peerUID, ownerUID) {
		fmt.Fprintf(os.Stderr, "mempilot-purger: refused peer uid %d (owner uid %d)\n", peerUID, ownerUID)
		return ownerUID, peerUID, false
	}
	return ownerUID, peerUID, true
}

// readOwnerUID parses the owner file: a single decimal uid, optionally
// surrounded by whitespace. Anything else — missing file, empty file,
// non-numeric content, a negative uid — is an error, and the caller fails
// closed on error.
func readOwnerUID(path string) (int, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	uid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		return 0, fmt.Errorf("owner file %s is not a uid: %q", path, strings.TrimSpace(string(b)))
	}
	if uid < 0 {
		return 0, fmt.Errorf("owner file %s has negative uid %d", path, uid)
	}
	return uid, nil
}

// allowPurge is the whole access-control decision, factored out so it can be
// tested without a socket: the peer may purge iff its uid IS the recorded
// owner uid. Equality only — no root bypass, no group check. If the installer
// ran under sudo the owner uid is the invoking user (see install-purger.sh),
// which is exactly the uid mempilotd runs as.
func allowPurge(peerUID, ownerUID int) bool {
	return peerUID == ownerUID
}

func tailStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "mempilot-purger: "+format+"\n", args...)
	os.Exit(1)
}
