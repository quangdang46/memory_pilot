// mpreplay replays a trace (or all traces with -all) through the estimator +
// forecaster and verifies manifest hashes. Deterministic; no wall clock.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"memory_pilot/internal/replay"
)

func main() {
	dir := flag.String("traces", "traces", "trace directory")
	all := flag.Bool("all", false, "replay every trace and verify manifest hashes")
	name := flag.String("trace", "", "single trace name")
	flag.Parse()
	if *all {
		man, err := os.ReadFile(filepath.Join(*dir, "manifest.json"))
		if err != nil {
			panic(err)
		}
		var m struct {
			Hashes map[string]string `json:"hashes"`
		}
		json.Unmarshal(man, &m)
		fail := 0
		for n, want := range m.Hashes {
			_, got := replayTrace(filepath.Join(*dir, n+".json"))
			if got != want {
				fmt.Printf("MISMATCH %s: got %s want %s\n", n, got, want)
				fail++
			}
		}
		if fail > 0 {
			os.Exit(1)
		}
		fmt.Printf("ALL %d TRACES BIT-IDENTICAL\n", len(m.Hashes))
		return
	}
	p := *name
	if p != "" && filepath.Ext(p) != ".json" {
		p += ".json"
	}
	// Guard: replayTrace panics on any read error, which turned a wrong
	// argument (a directory, a missing name) into a stack trace. Fail with
	// a usage line and a non-zero exit instead (found by dogfood 2026-12-20:
	// `mpreplay traces/manifest.json` → panic: read ...: is a directory).
	full := filepath.Join(*dir, p)
	if st, err := os.Stat(full); err != nil || st.IsDir() {
		if p == "" {
			fmt.Fprintln(os.Stderr, "usage: mpreplay -all | -trace <name> | -traces <dir>")
			os.Exit(2)
		}
		fmt.Fprintf(os.Stderr, "mpreplay: no trace %q (looked in %s)\n", p, *dir)
		os.Exit(1)
	}
	rows, hash := replayTrace(full)
	for _, r := range rows {
		b, _ := json.Marshal(r)
		fmt.Println(string(b))
	}
	fmt.Println(hash)
}

func replayTrace(path string) ([]replay.ReplayRow, string) {
	b, err := os.ReadFile(path)
	if err != nil {
		panic(err)
	}
	var t replay.Trace
	if err := json.Unmarshal(b, &t); err != nil {
		panic(err)
	}
	return replay.Run(t)
}
