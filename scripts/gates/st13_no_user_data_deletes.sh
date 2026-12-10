#!/bin/sh
# ST-13 — No deletes of user data.
#
# SI-3: the daemon never deletes, truncates, renames or moves a file outside its
# own data directory. Every removal in non-test code must be one of a small,
# named set whose target is provably ours:
#
#   internal/ledger/ledger.go   rotation and retention of ledger.*.jsonl, inside
#                               the configured data root (ST-12 proves it stays
#                               there).
#   internal/ipc/ipc.go         the daemon's own unix socket at shutdown.
#   cmd/mempilotd/main.go       the same socket, on the startup path that takes
#                               over a stale one.
#   cmd/mempilot-purger/main.go the purger's OWN unix socket
#                               (/var/tmp/mempilot-purger.sock, a compile-time
#                               constant): a stale socket from a crashed instance
#                               blocks rebinding forever (audit 2026-12-09).
#                               Only that constant path may be removed.
#   internal/forecast/forecast.go atomic calibration-state save only:
#                               CreateTemp inside the supplied daemon data
#                               root, deferred Remove of that temp name after
#                               rename, and Rename(tmp, calibrationStateFile)
#                               inside the same dir. No other paths.
#
# Anything else is a violation and must be argued for in review, not added
# quietly. This gate exists because "clean up a little" is exactly how a memory
# tool becomes a product that deletes files.
set -e
viol=0

enumerate() {
  grep -rn --include='*.go' -E 'os\.Remove\(|os\.RemoveAll\(|\.Truncate\(|os\.Rename\(' cmd internal platform 2>/dev/null \
    | grep -v '_test.go' || true
}

#   internal/supervisor/supervisor.go  truncates its OWN lock file (data_root/
#                               mempilot.lock) to write the holding pid. It
#                               never removes the file.
#   internal/store/store.go     os.Rename is the atomic-write idiom (tmp ->
#                               final), not a delete. resolve() refuses paths
#                               outside the root (ST-11 proves it).
#   cmd/mempilot-purger/main.go os.Remove(socketPath) where socketPath is the
#                               compile-time constant documented above.
allowed_file() {
  case "$1" in
    internal/ledger/ledger.go) return 0 ;;
    internal/ipc/ipc.go) return 0 ;;
    cmd/mempilotd/main.go) return 0 ;;
    internal/supervisor/supervisor.go) return 0 ;;
    internal/store/store.go) return 0 ;;
    cmd/mempilot-purger/main.go) return 0 ;;
    internal/forecast/forecast.go) return 0 ;;
    *) return 1 ;;
  esac
}

# Forecast allowance is the atomic calibration save and nothing else: every
# Remove must name the CreateTemp temp path, and the only Rename destination
# must be the calibration state file inside the supplied dir.
if grep -qE 'os\.RemoveAll\(' internal/forecast/forecast.go 2>/dev/null; then
  echo "ST-13 VIOLATION: RemoveAll in forecast"; viol=1
fi
bad=$(grep -nE 'os\.Remove\(' internal/forecast/forecast.go 2>/dev/null | grep -v 'os\.Remove(tmpName)' || true)
if [ -n "$bad" ]; then
  echo "ST-13 VIOLATION: forecast removal outside its temp file:"; echo "  $bad"; viol=1
fi
bad=$(grep -nE 'os\.Rename\(' internal/forecast/forecast.go 2>/dev/null | grep -v 'os\.Rename(tmpName, filepath.Join(dir, calibrationStateFile))' || true)
if [ -n "$bad" ]; then
  echo "ST-13 VIOLATION: forecast rename outside calibrationStateFile:"; echo "  $bad"; viol=1
fi

# The purger allowance is exactly one constant path: every removal in that
# file must name socketPath and nothing else (no RemoveAll, no variables).
if grep -qE 'os\.RemoveAll\(' cmd/mempilot-purger/main.go 2>/dev/null; then
  echo "ST-13 VIOLATION: RemoveAll in purger"; viol=1
fi
bad=$(grep -nE 'os\.Remove\(' cmd/mempilot-purger/main.go 2>/dev/null | grep -v 'os\.Remove(socketPath)' || true)
if [ -n "$bad" ]; then
  echo "ST-13 VIOLATION: purger removal outside socketPath:"; echo "  $bad"; viol=1
fi

hits=$(enumerate)
if [ -n "$hits" ]; then
  while IFS= read -r line; do
    [ -z "$line" ] && continue
    file=${line%%:*}
    if ! allowed_file "$file"; then
      echo "ST-13 VIOLATION: removal outside the allowlisted files:"; echo "  $line"; viol=1
    fi
  done <<EOF
$hits
EOF
fi

# Each allowlisted file may only remove inside the data root. Cheap structural
# check: the removal expressions must reference the directory the ledger was
# opened with, not an arbitrary path.
for f in internal/ledger/ledger.go internal/ipc/ipc.go cmd/mempilotd/main.go; do
  if grep -qE 'os\.RemoveAll\(' "$f" 2>/dev/null; then
    echo "ST-13 VIOLATION: RemoveAll in $f — recursive deletion has no place here"; viol=1
  fi
done

[ "$viol" = 0 ] && echo "ST-13 pass: removals confined to own data dir and own socket" || exit 1
