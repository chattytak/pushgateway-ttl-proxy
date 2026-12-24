#!/usr/bin/env bash
# Decides whether an automatic patch release is due, as described under
# "Automatic patch releases" in docs/design.md.
#
# Runs in a full clone with main checked out, with Go, govulncheck, gh, jq and
# retry, from .github/actions/retry, on the PATH and GH_TOKEN set. When a
# release is due, it writes tag, ref, baseline and notes to $GITHUB_OUTPUT,
# unless DRY_RUN is true. When the last release stopped halfway, it writes only
# resume=true and its tag. Once it has looked at the last release, it also
# writes overdue and stalled, error annotations for the overdue fixes and
# stalled dependency updates described under "Overdue fixes" and "Stalled
# dependency updates" in docs/design.md, one in a line, even in a dry run.
# Either way it explains the decision in the step summary.

set -euo pipefail

dependabot='49699333+dependabot[bot]@users.noreply.github.com'
distributed=(go.mod go.sum Dockerfile)
# Paths that are known not to be released. Every other path is.
unreleased=(
  ':(exclude)docs/'
  ':(exclude).github/'
  ':(exclude)integration/'
  ':(exclude,glob)**/*_test.go'
  ':(exclude).golangci.yml'
  ':(exclude)CONTRIBUTING.md'
  ':(exclude)SECURITY.md'
)
output="${GITHUB_OUTPUT:-/dev/null}"
summary="${GITHUB_STEP_SUMMARY:-/dev/stdout}"

repository="https://github.com/${GITHUB_REPOSITORY:-chattytak/pushgateway-ttl-proxy}"
run="${repository}/actions/runs/${GITHUB_RUN_ID:-}"

# Prints an error annotation on one line, with the title $1 and the remaining
# arguments as its lines.
annotation() {
  local title="$1" body
  shift
  body="$(printf '%s\n' "$@")"
  title="${title//'%'/%25}"
  title="${title//:/%3A}"
  title="${title//,/%2C}"
  title="${title//$'\n'/ }"
  title="${title//$'\r'/}"
  body="${body//'%'/%25}"
  body="${body//$'\r'/}"
  printf '::error title=%s::%s\n' "$title" "${body//$'\n'/%0A}"
}

# Writes the annotations after $1 to $output, as the output $1.
write_annotations() {
  local name="$1" delimiter
  shift
  [ "$#" -gt 0 ] || return 0
  delimiter="annotations_$(openssl rand -hex 16)"
  {
    echo "${name}<<${delimiter}"
    printf '%s\n' "$@"
    echo "$delimiter"
  } >> "$output"
}

work="$(mktemp -d)"
doing="finding the last release"
cleanup() {
  status=$?
  if [ "$status" -ne 0 ]; then
    annotation "auto-release stopped while ${doing}" \
      "Cause: a command failed with status ${status}. The other annotation, or the log, shows its message." \
      "Next: rerun the job if the cause was temporary. Tomorrow's run also tries again." \
      "$run"
  fi
  git worktree remove --force "$work/src" 2>/dev/null || true
  rm -rf "$work"
}
trap cleanup EXIT

say() {
  printf '%s\n' "$*" >> "$summary"
}

# A fix is overdue, and an update has stalled, once it has been available
# for longer than this.
overdue_after=$((7 * 24 * 60 * 60))

# Writes govulncheck's JSON output for the binary $1 to $2.
scan() {
  retry govulncheck -mode=binary -format json "$1" > "$2"
}

# Vulnerabilities in code that the binary actually calls, from scan's output,
# one per line as id, module and fixed version, separated by tabs. The fixed
# version is empty when there is no fix.
called() {
  jq -r 'select(.finding) | .finding | select(.trace[0].function != null) |
    [.osv, .trace[0].module, (.fixed_version // "")] | @tsv' "$1" |
    sort -u
}

# The ids of the vulnerabilities that called lists.
affected() {
  called "$1" | cut -f 1 | sort -u
}

latest="$(git -c versionsort.suffix=- tag --list 'v*' --sort=-v:refname | head -n 1)"
if [ -z "$latest" ]; then
  say "No release yet. The first release is published by hand."
  exit 0
fi

doing="checking whether the release of ${latest} is complete"
# A release that stopped halfway is completed before anything else. Until it
# is, there is nothing to compare with. A recent tag may still be released by
# another run.
state="$("$(dirname "$0")/../actions/release-state/release-state" "$latest")"
if ! grep -qx 'state=complete' <<< "$state"; then
  tagged="$(git for-each-ref --format='%(creatordate:unix)' "refs/tags/${latest}")"
  if [ $(($(date -u +%s) - tagged)) -le $((3 * 60 * 60)) ]; then
    say "${latest} was tagged less than three hours ago and is not fully released yet. Nothing is decided until it is."
    exit 0
  fi
  say "The release of ${latest} stopped halfway ($(head -n 1 <<< "$state")) and is resumed."
  if [ "${DRY_RUN:-false}" = true ]; then
    say "Dry run: nothing is released."
    exit 0
  fi
  {
    echo "resume=true"
    echo "tag=${latest}"
  } >> "$output"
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
doing="looking for vulnerabilities in ${latest}"
retry gh release download "$latest" --clobber --pattern '*_linux_amd64.tar.gz' --dir "$work/released"
tar -xzf "$work"/released/*_linux_amd64.tar.gz -C "$work/released" pushgateway-ttl-proxy
scan "$work/released/pushgateway-ttl-proxy" "$work/released.json"
affected "$work/released.json" > "$work/released.txt"

# Changes on main since the release are released from main when Dependabot
# made all the changes to what is released, and some of them change what is
# distributed. Human changes to what is released are released only by a
# human, so a rebuild starts from the released commit then.
authors="$(git log --format=%ae "${latest}..HEAD" -- . "${unreleased[@]}" | sort -u)"
dependencies=false
if [ "$authors" = "$dependabot" ] && ! git diff --quiet "$latest" HEAD -- "${distributed[@]}"; then
  dependencies=true
  ref="$(git rev-parse HEAD)"
else
  ref="$(git rev-parse "${latest}^{commit}")"
fi

doing="building with the latest Go and looking for vulnerabilities in the result"
# Vulnerabilities in the same code built with this Go release.
git worktree add --quiet --detach "$work/src" "$ref"
(cd "$work/src" && retry go mod download && CGO_ENABLED=0 go build -trimpath -o "$work/candidate" .)
scan "$work/candidate" "$work/candidate.json"
affected "$work/candidate.json" > "$work/candidate.txt"
fixed="$(comm -23 "$work/released.txt" "$work/candidate.txt")"
goversion="$(go env GOVERSION)"

# Fixes for vulnerabilities in the last release that have been available for
# too long without being released. A release that is due removes the ones in
# $fixed, which are therefore not overdue.
now="$(date -u +%s)"
# Bash ignores the status of a process substitution, so the data that a loop
# reads is written to a file first, here and below.
called "$work/released.json" > "$work/called.tsv"
doing="looking up since when the fixes have been available"
overdue=()
overdue_annotations=()
unfixable=()
while IFS=$'\t' read -r id module version; do
  if grep -qxF "$id" <<< "$fixed"; then
    continue
  fi
  if [ -z "$version" ]; then
    unfixable+=("${id} in ${module}")
    continue
  fi
  case "$module" in
    stdlib | toolchain)
      # When the entry was published, which can be later than the fix.
      since="$(jq -rn --arg id "$id" 'first(inputs | select(.osv) | .osv | select(.id == $id) | .published)' "$work/released.json")"
      ;;
    *)
      # When the fixed version was published, as the module proxy records it.
      since="$(retry go list -m -json "${module}@${version}" | jq -r .Time)"
      ;;
  esac
  if [ $((now - $(date -u -d "$since" +%s))) -gt "$overdue_after" ]; then
    overdue+=("[${id}](https://pkg.go.dev/vuln/${id}) in ${module}, fixed in ${version} since ${since}")
    overdue_annotations+=("$(annotation "${id} is not fixed in ${latest}" \
      "${module} has the fix since ${version}, available since ${since}, and no release with it is due." \
      "Next: update ${module} on main if it is older, then publish a release if changes by humans wait on main." \
      "https://pkg.go.dev/vuln/${id}")")
  fi
done < "$work/called.tsv"
write_annotations overdue "${overdue_annotations[@]}"
if [ "${#overdue[@]}" -gt 0 ]; then
  say "Overdue fixes in ${latest}, available for more than seven days:"
  say ""
  for line in "${overdue[@]}"; do
    say "- ${line}"
  done
  say ""
fi
if [ "${#unfixable[@]}" -gt 0 ]; then
  say "Vulnerabilities in ${latest} without a fix:"
  say ""
  for line in "${unfixable[@]}"; do
    say "- ${line}"
  done
  say ""
fi

# Dependency updates that should have arrived by now: newer versions of the
# modules in go.mod, which Dependabot updates, and open Dependabot pull
# requests with a failed check.
doing="looking for newer versions of the modules in go.mod"
stalled=()
stalled_annotations=()
go mod edit -json | jq -r '.Require[]?.Path' > "$work/required.txt"
mapfile -t required < "$work/required.txt"
if [ "${#required[@]}" -gt 0 ]; then
  GOFLAGS=-mod=readonly retry go list -m -u -json "${required[@]}" |
    jq -r 'select(.Update) | [.Path, .Version, .Update.Version, .Update.Time] | @tsv' > "$work/updates.tsv"
  while IFS=$'\t' read -r module version newer since; do
    if [ $((now - $(date -u -d "$since" +%s))) -gt "$overdue_after" ]; then
      stalled+=("${module} ${version} has ${newer}, published ${since}")
      stalled_annotations+=("$(annotation "${module} is not updated to ${newer}" \
        "main uses ${version}. ${newer} was published ${since}, and Dependabot has not brought it to main." \
        "Next: see whether its pull request is open, and otherwise what Dependabot logged." \
        "${repository}/pulls/app%2Fdependabot" "${repository}/network/updates")")
    fi
  done < "$work/updates.tsv"
fi
# Prints the first message of a failed job that says more than that a command
# failed, or nothing when there is none. $1 is the link to the job.
cause() {
  local job="${1##*/job/}"
  [[ "$job" =~ ^[0-9]+$ ]] || return 0
  retry gh api "repos/{owner}/{repo}/check-runs/${job}/annotations" --jq '
    [.[] | select(.annotation_level == "failure")
      | ((.title // "") | if . == "" then . else . + ": " end) + .message
      | select(startswith("Process completed with exit code") | not)][0] // ""
    | gsub("\\s+"; " ") | .[:500]'
}

doing="looking for pull requests by Dependabot with a failed check"
# shellcheck disable=SC2016 # $pull is a variable of jq.
retry gh pr list --author app/dependabot --state open --limit 100 \
  --json number,title,statusCheckRollup \
  --jq '.[] | . as $pull | [.statusCheckRollup[] | select(
      (.conclusion // "" | IN("FAILURE", "TIMED_OUT", "STARTUP_FAILURE", "ACTION_REQUIRED")) or
      (.state // "" | IN("FAILURE", "ERROR")))][0] // empty |
    [$pull.number, $pull.title, .name // .context, .detailsUrl // .targetUrl // "-"] | @tsv' > "$work/pulls.tsv"
while IFS=$'\t' read -r number title check link; do
  stalled+=("#${number} ${title} has a failed check: ${check}")
  why="$(cause "$link")"
  stalled_annotations+=("$(annotation "PR #${number} cannot be merged" \
    "${title}" \
    "Cause: ${check} failed. ${why:-The job and its log show why.}" \
    "Next: rerun the failed job if the cause was temporary. Otherwise fix it, or close the pull request." \
    "$link" "${repository}/pull/${number}")")
done < "$work/pulls.tsv"
write_annotations stalled "${stalled_annotations[@]}"
doing="writing the release notes"
if [ "${#stalled[@]}" -gt 0 ]; then
  say "Stalled dependency updates:"
  say ""
  for line in "${stalled[@]}"; do
    say "- ${line}"
  done
  say ""
fi

if [ "$dependencies" = false ] && [ -z "$fixed" ]; then
  if [ -n "$authors" ] && [ "$authors" != "$dependabot" ]; then
    say "No automatic release: main has changes to what is released since ${latest} by authors other than Dependabot, and rebuilding ${latest} with ${goversion} fixes no vulnerability."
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
    git log --reverse --format='%ae%x09- %s' "${latest}..HEAD" |
      awk -F '\t' -v author="$dependabot" '$1 == author { print $2 }'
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
