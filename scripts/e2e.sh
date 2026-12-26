#!/bin/sh
# A test for developers of this program, NOT the way to connect a computer: connecting never asks for a
# password (see "Connecting a computer" in README.md). Never enter the password of a real account here.
#
# The helper against a real Taskonimo server, with a scripted `claude` and `codex` (scripts/e2e.py): connect, ask,
# answer, result, stop, a killed helper, disconnect. Usage:
#   scripts/e2e.sh http://localhost:8094 ada@example.com PASSWORD
# PASSWORD is the one of a throwaway account on a local test server: there is no person with a browser in
# this test, so the script signs in and approves the connection itself. The account must be able to
# create organizations; take a server whose data does not matter.
set -eu
[ $# -eq 3 ] || { sed -n '2,10p' "$0" | sed 's/^# \{0,1\}//'; exit 2; }
cd "$(dirname "$0")/.."
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
go build -o "$work/taskonimo-agent" .
python3 -I scripts/e2e.py "$work" "$@"
