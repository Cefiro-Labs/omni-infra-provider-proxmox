#!/usr/bin/env bash
# Prints the container image tags for a release version, one per line.
#
#   hack/ci/image-tags.sh <version> [all release tags...]
#
# A stable version vX.Y.Z always gets vX.Y.Z and X.Y.Z. It also gets the
# moving aliases X.Y, X and latest, but only when it is the highest stable
# version in that minor line, that major line or overall, so tagging or
# re-publishing an older patch never moves them backwards.
# A pre-release (vX.Y.Z-rc.1) only gets its own tag, with and without "v".
# Without a tag list, the tags of the git repository are used.
set -euo pipefail

version="$1"
shift

if [[ $# -gt 0 ]]; then
  all_tags=("$@")
else
  mapfile -t all_tags < <(git tag --list 'v*')
fi

semver='^v([0-9]+)\.([0-9]+)\.([0-9]+)(-[0-9A-Za-z.-]+)?$'

if [[ ! "${version}" =~ ${semver} ]]; then
  echo "not a release version: ${version}" >&2
  exit 1
fi

major="${BASH_REMATCH[1]}"
minor="${BASH_REMATCH[2]}"
prerelease="${BASH_REMATCH[4]}"

echo "${version}"
echo "${version#v}"

if [[ -n "${prerelease}" ]]; then
  exit 0
fi

stable=()
for tag in "${all_tags[@]}" "${version}"; do
  if [[ "${tag}" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    stable+=("${tag}")
  fi
done

highest() {
  printf '%s\n' "${stable[@]}" | grep -E "^v$1" | sort -V | tail -n 1
}

if [[ "$(highest "${major}\.${minor}\.")" == "${version}" ]]; then
  echo "${major}.${minor}"
fi

if [[ "$(highest "${major}\.")" == "${version}" ]]; then
  echo "${major}"
fi

if [[ "$(highest "")" == "${version}" ]]; then
  echo "latest"
fi
