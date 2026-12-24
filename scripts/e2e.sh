#!/bin/sh
# The helper against a real Taskonimo server, with a scripted `claude` (scripts/e2e.py): connect, ask,
# answer, result, stop, a killed helper, disconnect. Usage:
#   scripts/e2e.sh http://localhost:8094 ada@example.com PASSWORD
# The account must be able to create organizations; take a server whose data does not matter.
set -eu
[ $# -eq 3 ] || { sed -n '2,5p' "$0" | sed 's/^# \{0,1\}//'; exit 2; }
cd "$(dirname "$0")/.."
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
go build -o "$work/taskonimo-agent" .
python3 -I scripts/e2e.py "$work" "$@"
