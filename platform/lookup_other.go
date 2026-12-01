//go:build !darwin

package platform

import (
	"memory_pilot/internal/model"
	"memory_pilot/platform/contract"
)

func NewPlatform() (contract.Platform, error) { return nil, ErrNoPlatform }

// LookupProcessIdentity has no implementation off macOS: ok=false tells the
// caller the identity cannot be confirmed, which must read as "do not
// signal" rather than "safe to signal".
func LookupProcessIdentity(pid int32) (model.ProcessIdentity, bool) {
	return model.ProcessIdentity{}, false
}
