#!/bin/sh
set -eu

git clone --quiet --bare "$DEST_REMOTE" /dest
cd /dest

# --force: the tree is published whole, whatever .gitignore it holds.
git --work-tree=/tree add --all --force
tree="$(git write-tree)"

if [ "$DEST_TAG" = main ]; then
	dest=refs/heads/main
else
	dest="refs/tags/$DEST_TAG"
	if tagged="$(git rev-parse --quiet --verify "$dest^{tree}")"; then
		if [ "$tagged" != "$tree" ]; then
			echo "$DEST_REMOTE already has $DEST_TAG, with other content" >&2
			exit 1
		fi
		exit 0
	fi
fi

main="$(git rev-parse --quiet --verify refs/heads/main || true)"
commit="$main"
if [ -z "$main" ] || [ "$(git rev-parse "$main^{tree}")" != "$tree" ]; then
	commit="$(git -c user.name=Dagger -c user.email=hello@dagger.io commit-tree "$tree" ${main:+-p "$main"} -m "$MESSAGE")"
fi

if [ -z "${DRY_RUN:-}" ]; then
	git push "$DEST_REMOTE" "$commit:$dest"
fi
