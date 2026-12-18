#!/usr/bin/env bash
# Decides whether rebuilding the published image would clear a vulnerability.
#
# A scanner reports a finding as "fixed" as soon as some Alpine branch ships
# the fix, often days before the branch our base image uses does. Until then a
# rebuild produces the same packages, so a patch release would change nothing.
# This asks the package repository the image itself uses (`apk list -u`) which
# installed packages have a newer version, and reports the ones that also carry
# a finding. For the Go standard library it compares the Go the binary was
# built with to the newest patch release of the golang image the Dockerfile
# builds from.
#
# Usage: image-rebuild-check.sh <image> <go-minor, e.g. 1.27>
# Prints a markdown report. Exit 0: a rebuild clears something. Exit 1: it
# would not. Exit 2: the check itself failed.
set -euo pipefail

image=${1:?image}
go_minor=${2:?go minor}

docker pull -q "$image" >/dev/null || exit 2

report=$(docker run --rm aquasec/trivy:latest image --quiet --scanners vuln --format json "$image") || exit 2

# name<TAB>new-version for every installed package the image's own Alpine
# branch has an update for.
upgradable=$(docker run --rm --user root --entrypoint sh "$image" -c \
  'apk update >/dev/null 2>&1 && apk list -u 2>/dev/null' |
  sed -E 's/^([^ ]+) .*/\1/' |
  sed -E 's/^(.+)-([^-]+-r[0-9]+)$/\1\t\2/') || exit 2

alpine_rows=$(jq -r '.Results[]? | select(.Type != "gobinary") |
  (.Vulnerabilities // [])[] | [.PkgName, .InstalledVersion, (.FixedVersion // ""), .Severity, .VulnerabilityID] | @tsv' <<<"$report")

clearable=""
while IFS=$'\t' read -r pkg installed fixed severity id; do
  [ -n "$pkg" ] || continue
  available=$(awk -F'\t' -v p="$pkg" '$1 == p { print $2 }' <<<"$upgradable")
  [ -n "$available" ] || continue
  # The update has to reach the fixed version, not just be newer than what is
  # installed. A finding may list several fixed versions; the first is enough.
  first_fixed=${fixed%%,*}
  first_fixed=${first_fixed// /}
  [ -n "$first_fixed" ] || continue
  [ "$(printf '%s\n%s\n' "$first_fixed" "$available" | sort -V | head -1)" = "$first_fixed" ] || continue
  clearable+="| $severity | $pkg | $installed | $available | $fixed | $id |"$'\n'
done <<<"$alpine_rows"

stdlib=$(jq -r '.Results[]? | (.Vulnerabilities // [])[] | select(.PkgName == "stdlib") |
  [.Severity, .InstalledVersion, (.FixedVersion // ""), .VulnerabilityID] | @tsv' <<<"$report")
built_with=$(jq -r '[.Results[]? | (.Vulnerabilities // [])[] | select(.PkgName == "stdlib") | .InstalledVersion][0] // empty' <<<"$report")
newest_go=""
if [ -n "$stdlib" ]; then
  newest_go=$(docker run --rm --pull always "golang:${go_minor}-alpine" go version | awk '{print $3}' | sed 's/^go/v/') || exit 2
fi

found=1
echo "## Rebuild check for \`$image\`"
echo
if [ -n "$clearable" ]; then
  found=0
  echo "Alpine packages with an update in the image's own repository that clears a finding:"
  echo
  echo "| Severity | Package | Installed | Available now | Fixed in | ID |"
  echo "|---|---|---|---|---|---|"
  printf '%s' "$clearable"
  echo
fi
if [ -n "$stdlib" ] && [ -n "$newest_go" ] && [ "$newest_go" != "$built_with" ]; then
  found=0
  echo "The binary was built with Go \`$built_with\`; \`golang:${go_minor}-alpine\` now ships \`$newest_go\`. Standard library findings:"
  echo
  echo "| Severity | Installed | Fixed in | ID |"
  echo "|---|---|---|---|"
  while IFS=$'\t' read -r severity installed fixed id; do
    echo "| $severity | $installed | $fixed | $id |"
  done <<<"$stdlib"
  echo
fi
if [ "$found" -ne 0 ]; then
  echo "A rebuild would not clear anything: no finding has an update available to this image yet."
fi
exit "$found"
