// mempilot-purger is a tiny root LaunchDaemon that runs /usr/sbin/purge on
// request. `purge` reclaims the disk cache and inactive file-backed pages —
// the one memory-relief action that frees RAM without killing anything — but
// it requires root, which mempilotd (a user LaunchAgent) cannot have.
//
// The daemon cannot be abused into doing anything else: it accepts a
// connection, runs purge, and closes. There is no command channel, no path
// arguments, no shell. The socket lives in /var/tmp with 0666 so the user-
// scope mempilotd can reach it; the worst a local process can do is make the
// machine purge its caches, which is what the owner wants anyway.
package main

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"time"
)

const (
	socketPath = "/var/tmp/mempilot-purger.sock"
	purgeBin   = "/usr/sbin/purge"
)

func main() {
	// Go's unix listener unlinks a stale socket file before binding, so no
	// explicit remove is needed — and ST-13 keeps removals out of the tree.
	l, err := net.Listen("unix", socketPath)
	if err != nil {
		fatal("listen %s: %v", socketPath, err)
	}
	// The client is the user-scope mempilotd; world-connect is the point.
	if err := os.Chmod(socketPath, 0o666); err != nil {
		fatal("chmod socket: %v", err)
	}

	for {
		conn, err := l.Accept()
		if err != nil {
			continue
		}
		go handle(conn)
	}
}

func handle(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(90 * time.Second))
	// One line in, one answer out. Anything else is ignored — there is no
	// protocol beyond "please purge".
	_, _ = bufio.NewReader(conn).ReadString('\n')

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
