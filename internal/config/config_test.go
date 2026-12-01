package config

import (
	"strings"
	"testing"
)

// validConfig is a baseline that passes Validate; each test mutates only the
// field under test.
func validConfig(t *testing.T) Config {
	t.Helper()
	return DefaultConfig(t.TempDir())
}

func withKeep(entries ...string) Config {
	c := DefaultConfig("/tmp/mp-test")
	c.AutoRelief = &AutoRelief{Keep: entries}
	return c
}

// A keep entry that protects nothing is a safety hole: the operator believes
// the process is safe while mpguard's matcher never sees the entry. Validate
// must fail closed on every malformed shape.
func TestValidateKeepEntries(t *testing.T) {
	valid := [][]string{
		nil,
		{},
		{"node"},
		{"metatrader", "port:20128", "/usr/local/bin/mytool", "My App"},
		{"port:1", "port:65535"},
	}
	for _, keep := range valid {
		if err := withKeep(keep...).Validate(); err != nil {
			t.Errorf("keep %q: unexpected rejection: %v", keep, err)
		}
	}

	invalid := map[string][]string{
		"empty string":       {""},
		"whitespace only":    {"   "},
		"pure dot":           {"."},
		"pure dotdot":        {".."},
		"pure slashes":       {"/"},
		"traversal":          {"../.."},
		"overlong":           {strings.Repeat("a", 257)},
		"port empty":         {"port:"},
		"port zero":          {"port:0"},
		"port too high":      {"port:65536"},
		"port non-numeric":   {"port:abc"},
		"port signed":        {"port:+80"},
		"port trailing junk": {"port:80x"},
		"port uppercase":     {"PORT:80"},
		"comma splits keeps": {"foo,bar"},
		"punctuation only":   {"()"},
		"dashes only":        {"---"},
		"control char":       {"no\tde"},
		"one bad spoils all": {"node", "..", "port:9"},
	}
	for name, keep := range invalid {
		if err := withKeep(keep...).Validate(); err == nil {
			t.Errorf("%s: keep %q was accepted", name, keep)
		}
	}
}

// Surrounding whitespace is trimmed before matching downstream, so a padded
// entry is the same keep — not an error.
func TestValidateKeepTrimsWhitespace(t *testing.T) {
	if err := withKeep("  node  ", "port: 8080 ").Validate(); err != nil {
		t.Fatalf("padded keep entries rejected: %v", err)
	}
}

// nil AutoRelief (enabled, no keeps) and a config without the section at all
// must keep validating.
func TestValidateKeepAbsent(t *testing.T) {
	if err := validConfig(t).Validate(); err != nil {
		t.Fatalf("baseline config rejected: %v", err)
	}
	c := validConfig(t)
	c.AutoRelief = &AutoRelief{}
	if err := c.Validate(); err != nil {
		t.Fatalf("empty autorelief rejected: %v", err)
	}
}
