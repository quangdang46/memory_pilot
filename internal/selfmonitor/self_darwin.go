//go:build darwin

package selfmonitor

import (
	"unsafe"

	"github.com/ebitengine/purego"
)

var (
	addrProcPidRusage uintptr
	loaded            = false
)

func ensureLoaded() {
	if loaded {
		return
	}
	libc, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
	if err != nil {
		return
	}
	if a, err := purego.Dlsym(libc, "proc_pid_rusage"); err == nil {
		addrProcPidRusage = a
	}
	loaded = true
}

type rusageV4 struct {
	UUID                        [16]byte
	UserTime, SystemTime        uint64
	PkgIdleWkups, IntWkups      uint64
	Pageins, WiredSize          uint64
	ResidentSize, PhysFootprint uint64
	_                           [21]uint64
}

// selfRSSBytes returns the daemon's own resident size (what `ps` reports
// as RSS). PhysFootprint was used before bead wpp: it counts compressed
// and swapped pages the kernel charges to the process, so status showed
// ~83MB for a daemon occupying 22MB resident — the budget thresholds in
// monitor.go are RSS budgets, so the measurement must be resident bytes.
// ok=false means the measurement FAILED (symbols unresolved, syscall
// error) — it is NOT a zero reading, and callers must not treat it as
// one (SI-4).
func selfRSSBytes() (uint64, bool) {
	ensureLoaded()
	if addrProcPidRusage == 0 {
		return 0, false
	}
	var ru rusageV4
	r, _, _ := purego.SyscallN(addrProcPidRusage, uintptr(ownPid()), 4, uintptr(unsafe.Pointer(&ru)), 0, 0, 0)
	if r != 0 {
		return 0, false
	}
	return ru.ResidentSize, true
}

func selfCPURusage() (user, sys float64) {
	ensureLoaded()
	if addrProcPidRusage == 0 {
		return 0, 0
	}
	var ru rusageV4
	r, _, _ := purego.SyscallN(addrProcPidRusage, uintptr(ownPid()), 4, uintptr(unsafe.Pointer(&ru)), 0, 0, 0)
	if r != 0 {
		return 0, 0
	}
	return float64(ru.UserTime) / 1e9, float64(ru.SystemTime) / 1e9
}

func ownPid() int32 { return int32(pidSelf()) }
