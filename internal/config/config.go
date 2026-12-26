// Package config: load + validate, defaults single-sourced here
// (docs/appendix/constants.md is generated against this file).
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Defaults — single source; MP-REQ values cite these.
type Defaults struct {
	SystemSampleEvery  time.Duration `json:"system_sample_every"`  // 5s
	ProcessSampleEvery time.Duration `json:"process_sample_every"` // 15s
	RotateBytes        int64         `json:"rotate_bytes"`
	LedgerKeep         int           `json:"ledger_keep"`
	IDLEMaxRSSMB       float64       `json:"idle_max_rss_mb"`  // 60 (budget)
	IDLEMaxCPUPct      float64       `json:"idle_max_cpu_pct"` // 0.3
}

var defaults = Defaults{
	SystemSampleEvery:  5 * time.Second,
	ProcessSampleEvery: 15 * time.Second,
	RotateBytes:        64 << 20,
	LedgerKeep:         8,
	IDLEMaxRSSMB:       60,
	IDLEMaxCPUPct:      0.3,
}

func DefaultsForTests() Defaults { return defaults }

type Config struct {
	DataRoot   string      `json:"data_root"`
	Mode       string      `json:"mode"` // observe | enforce
	Overrides  Defaults    `json:"overrides"`
	AutoRelief *AutoRelief `json:"autorelief"`
}

// AutoRelief configures the daemon's automatic invocation of mpguard
// (ADR-015). Keep lists process names, executable-path fragments, and
// "port:N" entries — each protects that process and its whole subtree from
// termination. nil AutoRelief means enabled with no keeps.
type AutoRelief struct {
	Enabled *bool    `json:"enabled"` // nil = enabled
	Keep    []string `json:"keep"`
	// OrphansAtWarn lets the daemon invoke mpguard --orphans-only at Warn
	// pressure, before Critical. nil = enabled. The orphans tier only touches
	// processes whose parent is gone.
	OrphansAtWarn *bool `json:"orphans_at_warn"`
	// Anomalies enables restart-churn and memory-spike detection. Only a
	// Critical memory spike can authorize an automatic mpguard --pid kill.
	// nil = enabled.
	Anomalies *bool `json:"anomalies"`
	// Purge lets the daemon ask mempilot-purger (root helper) to reclaim
	// disk caches at Warn+. nil = enabled; a missing helper is recorded,
	// not an error.
	Purge *bool `json:"purge"`
}

func DefaultConfig(dataRoot string) Config {
	return Config{DataRoot: dataRoot, Mode: "observe", Overrides: defaults}
}

// Load reads a JSON file and validates; failure exits before goroutines start
// (module-contracts §7 rule 2).
func Load(path string) (Config, error) {
	var c Config
	b, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, err
	}
	if c.Overrides.SystemSampleEvery == 0 {
		c.Overrides = defaults
	}
	return c, c.Validate()
}

func (c Config) Validate() error {
	if c.DataRoot == "" {
		return fmt.Errorf("data_root required")
	}
	if c.Mode != "observe" && c.Mode != "canary" && c.Mode != "enforce" {
		return fmt.Errorf("mode must be observe|canary|enforce, got %q", c.Mode)
	}
	if c.Overrides.SystemSampleEvery < time.Second {
		return fmt.Errorf("system_sample_every below 1s floor (hard floor, ADR-004)")
	}
	if c.Overrides.ProcessSampleEvery < 5*time.Second {
		return fmt.Errorf("process_sample_every below 5s floor (hard floor, ADR-004)")
	}
	if c.Overrides.RotateBytes < 1<<20 {
		return fmt.Errorf("rotate_bytes too small")
	}
	if c.Overrides.LedgerKeep < 2 {
		return fmt.Errorf("ledger_keep must be >= 2")
	}
	if c.AutoRelief != nil {
		for _, k := range c.AutoRelief.Keep {
			if err := ValidateKeepEntry(k); err != nil {
				return fmt.Errorf("autorelief.keep: %w", err)
			}
		}
	}
	return nil
}

// ValidateKeepEntry rejects keep entries that cannot protect anything. A
// silently-ignored keep is a safety hole — the operator believes a process
// is protected while mpguard's matcher never sees the entry — so Validate
// fails closed (the daemon refuses to start) rather than warn. mpguard
// applies the same rule to its --keep flag.
func ValidateKeepEntry(entry string) error {
	e := strings.TrimSpace(entry)
	if e == "" {
		return fmt.Errorf("empty keep entry")
	}
	if len(e) > 256 {
		return fmt.Errorf("keep entry %q exceeds 256 characters", e)
	}
	lower := strings.ToLower(e)
	if strings.HasPrefix(lower, "port:") {
		// mpguard only recognises the lowercase form; "PORT:80" would be
		// stored as a name fragment that matches nothing.
		if !strings.HasPrefix(e, "port:") {
			return fmt.Errorf("keep entry %q must use lowercase 'port:'", e)
		}
		ps := strings.TrimSpace(e[len("port:"):])
		// Digits only: "+80" or " 80x" parse oddly downstream and would
		// silently protect nothing.
		for _, r := range ps {
			if r < '0' || r > '9' {
				return fmt.Errorf("keep entry %q has invalid TCP port (want 1-65535)", e)
			}
		}
		n, err := strconv.Atoi(ps)
		if err != nil || n < 1 || n > 65535 {
			return fmt.Errorf("keep entry %q has invalid TCP port (want 1-65535)", e)
		}
		return nil
	}
	// An entry made only of path punctuation (".", "..", "/", "../..")
	// either matches nearly every path or is meaningless — both are config
	// bugs, not keeps.
	if strings.Trim(e, `/\.`) == "" {
		return fmt.Errorf("keep entry %q is pure path traversal", e)
	}
	// mpguard splits --keep on commas, so a comma inside a config entry
	// would silently become two keeps; control characters are never a
	// meaningful matcher.
	if strings.ContainsRune(e, ',') {
		return fmt.Errorf("keep entry %q contains ',' — mpguard splits keeps on commas", e)
	}
	for _, r := range e {
		if unicode.IsControl(r) {
			return fmt.Errorf("keep entry %q contains a control character", e)
		}
	}
	// An entry with no letter or digit can only match punctuation — ","
	// (post-split it cannot occur), "()", "---" — which either matches
	// nothing or, worse, nearly everything.
	if strings.IndexFunc(e, func(r rune) bool {
		return unicode.IsLetter(r) || unicode.IsDigit(r)
	}) < 0 {
		return fmt.Errorf("keep entry %q has no letters or digits — it cannot name a process", e)
	}
	return nil
}
