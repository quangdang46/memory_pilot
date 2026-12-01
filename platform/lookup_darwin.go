//go:build darwin

package platform

import (
	"memory_pilot/internal/model"
	"memory_pilot/internal/platform/macos"
	"memory_pilot/platform/contract"
)

func NewPlatform() (contract.Platform, error) { return macos.New() }

// LookupProcessIdentity re-reads a single pid's identity tuple for
// signal-time revalidation (pid reuse). ok=false means the pid is gone or
// unreadable — callers must treat that as "do not signal".
func LookupProcessIdentity(pid int32) (model.ProcessIdentity, bool) {
	return macos.LookupIdentity(pid)
}
