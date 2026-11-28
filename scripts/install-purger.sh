#!/bin/sh
# Install mempilot-purger: the root LaunchDaemon that lets mempilotd reclaim
# disk caches (purge) without killing anything. One sudo, once.
#
#   scripts/install-purger.sh
#
# Uninstall:
#   sudo launchctl bootout system/io.memorypilot.purger
#   sudo rm /Library/LaunchDaemons/io.memorypilot.purger.plist
set -e

REPO="$(cd "$(dirname "$0")/.." && pwd)"
BIN="$REPO/bin/mempilot-purger"
PLIST="$REPO/launchd/io.memorypilot.purger.plist"
DEST_PLIST=/Library/LaunchDaemons/io.memorypilot.purger.plist

if [ ! -x "$BIN" ]; then
  echo "build first: make build" >&2
  exit 1
fi

echo "This installs a ROOT daemon that runs 'purge' on request from mempilotd."
echo "It listens on /var/tmp/mempilot-purger.sock and can do nothing else."
echo
sudo install -m 755 "$BIN" /usr/local/bin/mempilot-purger
sudo install -m 644 "$PLIST" "$DEST_PLIST"
sudo launchctl bootout system/io.memorypilot.purger 2>/dev/null || true
sudo launchctl bootstrap system "$DEST_PLIST"
sleep 1
ls -la /var/tmp/mempilot-purger.sock && echo "purger is live"
