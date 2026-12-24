#!/usr/bin/env bash
# Fails if a dependency is at a version its author has withdrawn ("retract" in
# its go.mod). Go says so only when somebody happens to run "go get", and
# govulncheck knows advisories, not retractions: one that corrupts data, say, is
# often never reported as a vulnerability.
set -euo pipefail

modules=$(go list -m -u -retracted -f '{{if not .Main}}{{.Path}} {{.Version}}{{range .Retracted}} withdrawn: {{.}}{{end}}{{end}}' all)
count=$(grep -c . <<<"$modules" || true)
if [ "$count" = 0 ]; then
  echo "No dependencies were listed, so nothing was checked." >&2
  exit 1
fi
if grep " withdrawn: " <<<"$modules"; then
  echo "Move each to a version that is not withdrawn: go get <module>@latest" >&2
  exit 1
fi
echo "None of $count dependencies is withdrawn."
