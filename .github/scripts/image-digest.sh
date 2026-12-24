#!/bin/sh
# Prints the digest of the image that GoReleaser built, from
# dist/artifacts.json. dockers_v2 records its images with the type
# "Docker Image". The release workflow checks the published image against
# this digest, and the release-snapshot CI job runs this script so that a
# change in the format is caught before a release.
set -eu
digest="$(jq -r '[.[] | select(.type == "Docker Image") | .extra.Digest][0]' dist/artifacts.json)"
if [ -z "$digest" ] || [ "$digest" = null ]; then
  echo "::error::No image digest in dist/artifacts.json" >&2
  exit 1
fi
echo "$digest"
