package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAllowPurge(t *testing.T) {
	cases := []struct {
		name             string
		peerUID, ownerID int
		want             bool
	}{
		{"owner allowed", 501, 501, true},
		{"other user denied", 502, 501, false},
		{"root denied when owner is user", 0, 501, false},
		{"user denied when owner is root", 501, 0, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := allowPurge(c.peerUID, c.ownerID); got != c.want {
				t.Errorf("allowPurge(%d, %d) = %v, want %v", c.peerUID, c.ownerID, got, c.want)
			}
		})
	}
}

func TestReadOwnerUID(t *testing.T) {
	write := func(t *testing.T, content string) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "owner")
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}

	t.Run("plain uid", func(t *testing.T) {
		uid, err := readOwnerUID(write(t, "501\n"))
		if err != nil || uid != 501 {
			t.Errorf("readOwnerUID = %d, %v; want 501, nil", uid, err)
		}
	})

	t.Run("surrounding whitespace", func(t *testing.T) {
		uid, err := readOwnerUID(write(t, "  502  \n"))
		if err != nil || uid != 502 {
			t.Errorf("readOwnerUID = %d, %v; want 502, nil", uid, err)
		}
	})

	t.Run("missing file fails closed", func(t *testing.T) {
		if _, err := readOwnerUID(filepath.Join(t.TempDir(), "nope")); err == nil {
			t.Error("readOwnerUID on missing file: want error, got nil")
		}
	})

	t.Run("non-numeric fails closed", func(t *testing.T) {
		if _, err := readOwnerUID(write(t, "not-a-uid\n")); err == nil {
			t.Error("readOwnerUID on garbage: want error, got nil")
		}
	})

	t.Run("empty fails closed", func(t *testing.T) {
		if _, err := readOwnerUID(write(t, "")); err == nil {
			t.Error("readOwnerUID on empty file: want error, got nil")
		}
	})

	t.Run("negative uid fails closed", func(t *testing.T) {
		if _, err := readOwnerUID(write(t, "-1\n")); err == nil {
			t.Error("readOwnerUID on negative uid: want error, got nil")
		}
	})
}
