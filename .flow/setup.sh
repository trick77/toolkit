#!/usr/bin/env bash
# Flow runs this once per version of this script, on retry and after a sandbox rebuild. Git does not clone
# hooks: without this a session's push has no gate.
set -euo pipefail

# The checkout outlives a rebuild and ship's hook updates itself on push: one that is there needs no
# reinstall, so a rebuild while GitHub is down does not fail the setup.
hook="$(git rev-parse --git-path hooks/pre-push)"
if [ -f "$hook" ] && grep -q "Installed by ship hooks" "$hook"; then
  exit 0
fi

# No Makefile here: ship at master's sha, as the hook itself runs it (a proxy may lag on @master).
sha="$(git ls-remote https://github.com/trick77/ship refs/heads/master | awk '$2 == "refs/heads/master" { print $1 }')"
go run "github.com/trick77/ship@$sha" hooks
