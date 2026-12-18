#!/bin/sh
# Compare the API views this tree serves with the newest release's, for the
# test-released-schema check, and write the patch that accepts a difference.
#
# Usage: released-schema.sh compare
#        released-schema.sh patch TOPIC
#
# Reads: RELEASED_SCHEMA_VERSION, the newest release (the baseline)
#        RELEASED_SCHEMA_NEXT, the version this tree is moving to
#        /dump/released, the baseline's dump: version, views.txt, views/<view>.graphqls
#        /dump/current, this tree's dump, in the same layout
#        /dump/accepted, the accepted-difference patches
# Writes (patch): /out/<baseline>-TOPIC.patch
set -eu
export LC_ALL=C

mode=${1:?usage: released-schema.sh compare | patch TOPIC}
baseline=$RELEASED_SCHEMA_VERSION
next=${RELEASED_SCHEMA_NEXT:-the next release}
released=/dump/released
current=/dump/current
accepted=/dump/accepted
work=$(mktemp -d)

if ! cmp -s "$released/views.txt" "$current/views.txt"; then
  echo "This tree and $baseline do not serve the same list of API views:" >&2
  diff -u --label "$baseline" --label "this tree" "$released/views.txt" "$current/views.txt" >&2 || true
  exit 1
fi

# Apply the accepted patches to the baseline's views, in name order: each is a
# difference the release notes name, so what remains must match exactly.
last=
for patch in "$accepted/$baseline"-*.patch; do
  [ -e "$patch" ] || continue
  if ! (cd "$released/views" && git apply -p1 --whitespace=nowarn "$patch"); then
    echo "$(basename "$patch") no longer applies to the $baseline API. Patches apply in name order, each to the result of the one before." >&2
    echo "Remove it with git rm, then write the patch again with the test-split releasedSchemaPatch function: that is written against the $baseline API and the patches that remain, so it covers what this one did." >&2
    exit 1
  fi
  last=$(basename "$patch")
done

# Group the views that differ by the difference: the lines of the diff, without
# its labels and the positions of its hunks. Views that differ the same way share
# one report.
: > "$work/order"
differing=0
while read -r view; do
  if cmp -s "$released/views/$view.graphqls" "$current/views/$view.graphqls"; then
    continue
  fi
  differing=$((differing + 1))
  key=$(diff -u "$released/views/$view.graphqls" "$current/views/$view.graphqls" | tail -n +3 | grep -v '^@@' | sha256sum | cut -c1-16)
  if [ ! -e "$work/$key.views" ]; then
    echo "$key" >> "$work/order"
    echo "$view" > "$work/$key.first"
  fi
  echo "$view" >> "$work/$key.views"
done < "$released/views.txt"

if [ "$mode" = patch ]; then
  topic=${2:?usage: released-schema.sh patch TOPIC}
  case $topic in
    *[!a-z0-9-]* | -* | '') echo "TOPIC is lower-case words joined by hyphens, such as artifacts-matrices" >&2; exit 1 ;;
  esac
  name=$baseline-$topic.patch
  if [ "$differing" = 0 ]; then
    echo "This tree serves the same $baseline API in every view, after the patches already accepted: nothing to accept." >&2
    exit 1
  fi
  if [ -n "$last" ] && ! printf '%s\n%s\n' "$last" "$name" | sort -c -u 2>/dev/null; then
    echo "Patches apply in name order, and this one is written against the result of $last: name it so it sorts after $last." >&2
    exit 1
  fi
  mkdir -p /out
  while read -r view; do
    if ! cmp -s "$released/views/$view.graphqls" "$current/views/$view.graphqls"; then
      diff -u --label "a/$view.graphqls" --label "b/$view.graphqls" "$released/views/$view.graphqls" "$current/views/$view.graphqls" >> "/out/$name" || true
    fi
  done < "$released/views.txt"
  exit 0
fi

if [ "$differing" = 0 ]; then exit 0; fi

groups=$(wc -l < "$work/order")
echo "This tree serves a different API from the $baseline release in $differing of $(wc -l < "$released/views.txt") views, in $groups group(s) of views that differ the same way." >&2
echo "A module or client that asks for one of these views gets this API after the release that follows $baseline, so it must be the one it gets from $baseline." >&2
n=0
while read -r key; do
  n=$((n + 1))
  first=$(cat "$work/$key.first")
  echo >&2
  echo "== Group $n: $(wc -l < "$work/$key.views") view(s): $(tr '\n' ' ' < "$work/$key.views")" >&2
  echo "== Lines with - show the API $baseline serves; lines with + show this tree's. This is the diff at $first; the other views of the group differ in the same lines." >&2
  diff -u --label "$baseline at $first" --label "this tree at $first" "$released/views/$first.graphqls" "$current/views/$first.graphqls" >&2 || true
done < "$work/order"
cat >&2 <<EOF

If the new API is not meant for old views, gate it with View(AfterVersion("$next")).

If the difference is intended, accept it in a way that a reader of the release notes sees:
  1. Write the patch for every view, against the $baseline API:
       dagger api call test-split released-schema-patch --topic <topic> export --path .dagger/modules/test-split/accepted/$baseline-<topic>.patch
  2. Name it in the release-note entry for the change, in .changes/unreleased/*.yaml, under custom:
       Accepts: $baseline-<topic>.patch
     The entry's body must tell readers who it affects, such as which clients and SDK modules.
The patch is for the $baseline baseline only. The post-release pull request that moves internal/version/VERSION
deletes it: this check fails there until it does.
EOF
exit 1
