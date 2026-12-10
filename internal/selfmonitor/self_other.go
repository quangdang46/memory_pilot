//go:build !darwin

package selfmonitor

func selfRSSBytes() (uint64, uint64, bool) { return 0, 0, false }
func selfCPURusage() (float64, float64)    { return 0, 0 }
