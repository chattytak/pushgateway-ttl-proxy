#!/usr/bin/env bash
# Decides whether an automatic patch release is due, as described under
# "Automatic patch releases" in docs/design.md.
#
# Runs in a full clone with main checked out, with Go, govulncheck, gh and jq
# on the PATH and GH_TOKEN set. When a release is due, it writes tag, ref,
# baseline and notes to $GITHUB_OUTPUT, unless DRY_RUN is true. Otherwise it
# writes nothing there. Either way it explains the decision in the step
# summary.

set -euo pipefail

dependabot='49699333+dependabot[bot]@users.noreply.github.com'
distributed=(go.mod go.sum Dockerfile)
output="${GITHUB_OUTPUT:-/dev/null}"
summary="${GITHUB_STEP_SUMMARY:-/dev/stdout}"

work="$(mktemp -d)"
cleanup() {
  git worktree remove --force "$work/src" 2>/dev/null || true
  rm -rf "$work"
}
trap cleanup EXIT

say() {
  printf '%s\n' "$*" >> "$summary"
}

# Vulnerabilities that govulncheck finds in code the binary actually calls.
affected() {
  govulncheck -mode=binary -format json "$1" |
    jq -r 'select(.finding) | .finding | select(.trace[0].function != null) | .osv' |
    sort -u
}

latest="$(git -c versionsort.suffix=- tag --list 'v*' --sort=-v:refname | head -n 1)"
if [ -z "$latest" ]; then
  say "No release yet. The first release is published by hand."
  exit 0
fi
if [[ "$latest" == *-* ]]; then
  say "The newest tag, ${latest}, is a pre-release. Automatic releases wait until the release it leads to is published."
  exit 0
fi
if ! [[ "$latest" =~ ^v([0-9]+)\.([0-9]+)\.([0-9]+)$ ]]; then
  echo "::error::Cannot parse the newest tag ${latest}"
  exit 1
fi
next="v${BASH_REMATCH[1]}.${BASH_REMATCH[2]}.$((BASH_REMATCH[3] + 1))"
if git rev-parse -q --verify "refs/tags/${next}" > /dev/null; then
  echo "::error::The tag ${next} already exists"
  exit 1
fi
if ! git merge-base --is-ancestor "$latest" HEAD; then
  echo "::error::${latest} is not on the checked-out branch"
  exit 1
fi

# Vulnerabilities in the binary that was released.
gh release download "$latest" --pattern '*_linux_amd64.tar.gz' --dir "$work/released"
tar -xzf "$work"/released/*_linux_amd64.tar.gz -C "$work/released" pushgateway-ttl-proxy
affected "$work/released/pushgateway-ttl-proxy" > "$work/released.txt"

# Changes on main since the release that only Dependabot made and that
# change what is distributed are released from main. Anything else is
# released only by a human, so a rebuild starts from the released commit.
authors="$(git log --format=%ae "${latest}..HEAD" | sort -u)"
dependencies=false
if [ "$authors" = "$dependabot" ] && ! git diff --quiet "$latest" HEAD -- "${distributed[@]}"; then
  dependencies=true
  ref="$(git rev-parse HEAD)"
else
  ref="$(git rev-parse "${latest}^{commit}")"
fi

# Vulnerabilities in the same code built with this Go release.
git worktree add --quiet --detach "$work/src" "$ref"
(cd "$work/src" && CGO_ENABLED=0 go build -trimpath -o "$work/candidate" .)
affected "$work/candidate" > "$work/candidate.txt"
fixed="$(comm -23 "$work/released.txt" "$work/candidate.txt")"
goversion="$(go env GOVERSION)"

if [ "$dependencies" = false ] && [ -z "$fixed" ]; then
  if [ -n "$authors" ] && [ "$authors" != "$dependabot" ]; then
    say "No automatic release: main has changes since ${latest} by authors other than Dependabot, and rebuilding ${latest} with ${goversion} fixes no vulnerability."
  else
    say "No automatic release: no dependency update since ${latest} changes what is distributed, and rebuilding ${latest} with ${goversion} fixes no vulnerability."
  fi
  exit 0
fi

pushgateway="$(sed -n 's/^const referenceImage = "prom\/pushgateway:\(.*\)"$/\1/p' "$work/src/integration/helpers_test.go")"
notes="$work/notes.md"
{
  echo "Automatic patch release. The proxy's own code is unchanged from ${latest}; only what it is built with changed."
  echo
  if [ "$dependencies" = true ]; then
    echo "Dependency updates:"
    echo
    git log --reverse --format='- %s' "${latest}..HEAD"
    echo
  fi
  echo "Built with Go ${goversion#go}."
  if [ -n "$fixed" ]; then
    echo "It fixes these vulnerabilities, which govulncheck reports in ${latest}:"
    echo
    while read -r id; do
      echo "- [${id}](https://pkg.go.dev/vuln/${id})"
    done <<< "$fixed"
  fi
  echo
  echo "Tested against Pushgateway ${pushgateway}."
} > "$notes"

say "Release ${next} is due, from $(git rev-parse --short "$ref"). Release notes:"
say ""
cat "$notes" >> "$summary"

if [ "${DRY_RUN:-false}" = true ]; then
  say ""
  say "Dry run: nothing is released."
  exit 0
fi

delimiter="notes_$(openssl rand -hex 16)"
{
  echo "tag=${next}"
  echo "ref=${ref}"
  echo "baseline=${latest}"
  echo "notes<<${delimiter}"
  cat "$notes"
  echo "${delimiter}"
} >> "$output"
