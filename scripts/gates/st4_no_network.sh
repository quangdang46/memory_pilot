#!/bin/sh
# ST-4 — No network. Unix sockets for local IPC are allowed; TCP/UDP/DNS/HTTP
# are not (SI boundary, MP-REQ security).
set -e
viol=0

check_pat() {
  desc="$1"; shift
  hits=$(grep -rn --include='*.go' -E "$@" cmd internal platform 2>/dev/null | grep -v '_test.go' || true)
  if [ -n "$hits" ]; then
    echo "ST-4 VIOLATION ($desc):"; echo "$hits"; viol=1
  fi
}

check_pat 'net/http' 'net/http'
check_pat 'tcp/udp dial+listen+packet' 'Dial(("(tcp|udp|tcp4|udp4)|DialTimeout|DialTCP|DialUDP|Listen(("(tcp|tcp4)|ListenPacket|ListenTCP|ListenUDP'
check_pat 'DNS' 'LookupHost|LookupIP|LookupAddr|LookupNS|LookupTXT|net\.Resolver'
check_pat 'HTTP client' 'http\.(Get|Post|Head|Client|Do)\b'
check_pat 'raw IP' 'DialIP|ListenIP'

[ "$viol" = 0 ] && echo "ST-4 pass: no network capability" || exit 1
