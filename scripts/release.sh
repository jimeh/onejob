#!/usr/bin/env bash
# The parts of the workflow "release" that are more than one command.
#
#   scripts/release.sh commit <tag>
#       prints the commit of a version, and fails unless it is certain
#   scripts/release.sh test <folder> [tag]
#       tries the program for this system from the archives in the folder
#   scripts/release.sh publish <folder> <tag> <commit>
#       adds the files to the draft of the release and publishes it
#
# Only the workflow publishes. "test" also runs on macOS, which has Bash 3.2.
set -euo pipefail

readonly version_tag='^v[0-9]+\.[0-9]+\.[0-9]+$'

fail() {
  echo "$*" >&2
  exit 1
}

check_tag_name() {
  [[ $1 =~ $version_tag ]] || fail "The tag has to be like v1.2.3."
}

# Fails unless checksums.txt is right and has every archive in this folder. The
# attestations are for the files in it.
check_sums() {
  local listed found
  listed=$(awk '{ print $2 }' checksums.txt | sort)
  found=$(printf '%s\n' onejob_*.tar.gz | sort)
  [[ $listed == "$found" && $(wc -l <<<"$found") -eq 4 ]] ||
    fail "checksums.txt does not have exactly the four archives: $listed"
  if [[ $(uname -s) == Darwin ]]; then
    shasum -a 256 --check --strict checksums.txt
  else
    sha256sum --check --strict checksums.txt
  fi
}

version_at() { git show "$1:.github/.release-please-manifest.json" | jq -er '."."'; }

# Every change of main came through a pull request, and only one commit of it made
# this version. The tag alone does not prove that, because others can make tags.
find_commit() {
  local tag=$1 commit after before
  # The checkout has main as it was when the workflow started, and release-please
  # can make a version of a newer commit.
  git fetch --quiet origin +refs/heads/main:refs/remotes/origin/main "+refs/tags/$tag:refs/tags/$tag" ||
    fail "The tag $tag cannot be read."
  commit=$(git rev-parse --verify "refs/tags/$tag")
  [[ $(git cat-file -t "$commit") == commit ]] ||
    fail "The tag $tag is annotated, so release-please did not make it."
  git merge-base --is-ancestor "$commit" refs/remotes/origin/main ||
    fail "The tag $tag is at $commit, which is not on main."
  after=$(version_at "$commit")
  before=$(version_at "$commit^")
  [[ v$after == "$tag" && $before != "$after" ]] ||
    fail "The tag $tag is at $commit, which changed the version from $before to $after."
  echo "$commit"
}

try_program() {
  local folder=$1 tag=$2 system archives archive output
  case $(uname -sm) in
    "Linux x86_64") system=linux_amd64 ;;
    "Linux aarch64") system=linux_arm64 ;;
    "Darwin x86_64") system=darwin_amd64 ;;
    "Darwin arm64") system=darwin_arm64 ;;
    *) fail "There is no program for $(uname -sm)." ;;
  esac
  cd "$folder"
  check_sums
  archives=(onejob_*_"$system".tar.gz)
  archive=${archives[0]}
  # Only the version of a snapshot can be any.
  if [[ $tag ]]; then archive=onejob_${tag#v}_$system.tar.gz; fi
  [[ ${#archives[@]} == 1 && -f $archive ]] ||
    fail "The archive for $system is not there, or not the only one: ${archives[*]}"
  tar -xzf "$archive" -C "$work" --strip-components=1
  cd "$work"

  output=$(bin/onejob version)
  echo "$output"
  [[ $output == "onejob ${tag:+$tag }"* ]] || fail "That is not the version $tag."
  # The last word is the version of Go, whose license is always one of them.
  grep -qx "Go ${output##* }" THIRD_PARTY_LICENSES.txt ||
    fail "THIRD_PARTY_LICENSES.txt is not for this program."
  # The examples must fit the program. They need keys, which can be any.
  cd docs/examples
  ssh-keygen -q -t ed25519 -N '' -f ssh_key
  openssl genrsa -out github.pem 2048 2>/dev/null
  echo token >krystal_token
  chmod 600 github.pem krystal_token
  ../../bin/onejob check --config onejob.yaml
  ../../bin/onejob check --config onejob.toml
}

publish() {
  local folder=$1 tag=$2 commit=$3 repo=$GITHUB_REPOSITORY found releases id want got
  cd "$folder"
  check_sums
  want=$(sha256sum -- * | awk '{ print $2, "sha256:" $1, "uploaded" }' | sort)
  [[ $(wc -l <<<"$want") == 5 ]] || fail "These are not four archives and their checksums: $want"

  found=$(gh api "repos/$repo/git/ref/tags/$tag" --jq .object.sha)
  [[ $found == "$commit" ]] || fail "The tag $tag is now at $found and not at $commit."
  # Also counts a published one, because the upload could replace its files. Only
  # looks at the newest, so that this does not grow with every release.
  releases=$(gh api "repos/$repo/releases?per_page=100" \
    --jq '.[] | "\(.tag_name) \(.draft) \(.id)"')
  found=$(awk -v tag="$tag" '$1 == tag { print $2, $3 }' <<<"$releases")
  [[ $found =~ ^true\ [0-9]+$ ]] ||
    fail "There is not exactly one release $tag that is a draft: ${found:-none}"
  id=${found#true }

  # It replaces what an earlier run left.
  gh release upload "$tag" --repo "$repo" --clobber -- *
  # What GitHub has now, and not what was sent.
  got=$(gh api --paginate "repos/$repo/releases/$id/assets?per_page=100" \
    --jq '.[] | "\(.name) \(.digest) \(.state)"' | sort)
  diff <(echo "$want") <(echo "$got") >&2 ||
    fail "The files of the draft are not those that were built. Nothing was published."

  # "legacy" lets GitHub compare the versions, in case this repairs an older one.
  # The draft has the commit as its target. GitHub does not let the token of a
  # workflow publish a target whose workflows differ from those of main. The tag
  # is there already, so the target has no other use.
  gh api --method PATCH "repos/$repo/releases/$id" -F draft=false \
    -f make_latest=legacy -f target_commitish=main --jq .html_url
}

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

case ${1:-}:$# in
  commit:2)
    check_tag_name "$2"
    find_commit "$2"
    ;;
  test:2 | test:3)
    if [[ ${3:-} ]]; then check_tag_name "$3"; fi
    try_program "$2" "${3:-}"
    ;;
  publish:4)
    check_tag_name "$3"
    publish "$2" "$3" "$4"
    ;;
  *)
    sed -n '/^#   /,/^#$/s/^# \{0,1\}//p' "$0" >&2
    exit 2
    ;;
esac
