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
// as RSS) for display, plus phys footprint for self-protection: under
// pressure the kernel compresses/swaps a leaking daemon's untouched
// pages out of ResidentSize while phys_footprint keeps the charge — the
// 400MB hard cap must key on max(resident, footprint) or the breach
// streak resets exactly when it matters (audit). ok=false means the
// measurement FAILED (symbols unresolved, syscall error) — it is NOT a
// zero reading, and callers must not treat it as one (SI-4).
func selfRSSBytes() (rssBytes, footprintBytes uint64, ok bool) {
	ensureLoaded()
	if addrProcPidRusage == 0 {
		return 0, 0, false
	}
	var ru rusageV4
	r, _, _ := purego.SyscallN(addrProcPidRusage, uintptr(ownPid()), 4, uintptr(unsafe.Pointer(&ru)), 0, 0, 0)
	if r != 0 {
		return 0, 0, false
	}
	return ru.ResidentSize, ru.PhysFootprint, true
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
