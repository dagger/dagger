# Releasing ![shields.io](https://img.shields.io/badge/Last%20updated%20on-December%2030,%202026-success?style=flat-square)

This document describes the process for releasing Dagger.

## Let the team know

Before you go ahead and produce a new release, remember that it's a team
effort. The first step is to let the team know what is going to happen,
preferably a few days in advance so that they can react. We do our release
threads in public wherever possible, to give the community more visibility, and
to help external contributors to more easily keep in sync with the release
cadence.

To let the team know:

- [ ] Create a new milestone in [GitHub](https://github.com/dagger/dagger/milestones),
      e.g. [`v0.20.0 Milestone`](https://github.com/dagger/dagger/milestone/47)
- [ ] Create a new post in [Discord #team](https://discord.com/channels/707636530424053791/783828171153866782),
      e.g. [`v0.20.0 release`](https://discord.com/channels/707636530424053791/1430934913984499876/1430934919403671583)

This allows others to weigh in whether:

- we should go for a patch / minor bump
- there are any PRs that people are waiting to get merged
- any big features which need to remain experimental?
- etc.

Maybe there are breaking changes which we should be aware of and message
accordingly. Giving other team members a day or two to react - because
timezones! - will make this entire process smoother.

- [ ] If doing a minor release, determine if there are any deprecations that
      can be removed.

### Backwards compatibility

Where possible, we try to ensure backwards compatibility between mismatched cli
and engine versions. However, for technical reasons, this isn't always possible:
sometime the communication protocol changes, or a bug fix or new feature
requires changes on both the CLI and the engine.

Before releasing, make sure to sanity check the backwards compatibility of a
release. If you encounter issues, then:

- [ ] Add a release note using `changie new` (or add it later manually).
- [ ] Bump the minimum version numbers in [engine/version.go](https://github.com/dagger/dagger/blob/main/engine/version.go).

If unsure, bump both the client and engine minimum version numbers, but if
the backwards compatibility is only an issue in one direction, you only need
to bump that one.

### Improve this doc while releasing 改善

In order to keep this relevant & accurate, we improve this doc during the
release process. It's the best time to pause, observe how it all fits together,
and improve it. We want small, constant improvements which compound. Therefore:

- [ ] Save a copy of this doc outside of this repository (e.g.
      `~/RELEASING.editing.md`). Now open that copy in your editor and start
      ticking items off it as you make progress. Remember to add / remove / edit
      any parts which could be improved.

  If need be, modify the path of RELEASING_DOC to wherever you saved it.

  ```console
  RELEASING_DOC=~/RELEASING.editing.md
  ```

- [ ] Update the date in the shields.io badge, first line in this file.

  ```console
  badge_url=$(echo "https://img.shields.io/badge/Last updated on-$(env LC_TIME=en_US.UTF-8 date +'%B %-d, %Y')-success?style=flat-square" | sed -E 's/ /%20/g')
  sed "1s#https://.*#${badge_url})#" RELEASING.md > "$RELEASING_DOC"
  ```

## Workflow for releases off non-main branch

Patch releases may be cut from a release branch, such as `backport-0.21`,
instead of `main`. In that case, set `RELEASE_BRANCH` to the release branch and
follow the release flow against that branch so the tagged commit contains the
release prep and post-release changes.

Because the prep and post-release PRs target the release branch, their changes
will not automatically reach `main`. After the release branch post-release PR is
ready, open a separate catch-up PR targeting `main`.

- [ ] Start the catch-up PR from the latest `main`.
- [ ] Bring over release prep outputs for every release cut from the release
      branch since the last main catch-up. This includes release note files,
      changelogs, SDK/Helm version files, docs version files,
      and any generated release metadata.
- [ ] Bring over post-release outputs for the latest release, including internal
      tooling `dagger-module.toml`/generated updates and GitHub workflow/action version
      bumps.
- [ ] Include any `RELEASING.md` improvements in both the release branch
      post-release PR and the main catch-up PR.
- [ ] Do not merge or cherry-pick the release branch wholesale into `main`.
      Backported product fixes should already have landed on `main`, and `main`
      may have newer release workflow changes that should not be overwritten by
      older release-branch files.
- [ ] Review the catch-up PR carefully against the release branch PRs and merge
      it into `main` before the next main release.

## Required tooling

Before starting the releasing process, make sure you have your local
environment setup and ready to go. You'll need (at least) the following tools -
though you probably already have most of them if you're regularly contributing
to dagger.

- A UNIX environment and shell
- [git](https://git-scm.com/)
- [dagger](https://github.com/dagger/dagger) (the most recent release)
- [changie](https://changie.dev)
- [gh](https://cli.github.com/) github cli tool

## 📝 Preparation

- [ ] Setup some variables used throughout the release process:

  ```console
  export RELEASE_BRANCH=main
  export DAGGER_REPO_REMOTE=$(git remote -v | grep -E "(github.com.dagger/dagger)" | head -n 1 | awk '{print $1}')
  # Replace '-' with '~' before sort -V so prereleases (e.g. v1.0.0-beta.34) sort below their stable release (v1.0.0).
  # Set OLD_ENGINE_VERSION explicitly if you run this after pushing the new tag.
  export OLD_ENGINE_VERSION=$(git log --oneline --decorate --decorate-refs=refs/tags $RELEASE_BRANCH | grep -E '^[0-9a-f]+ \(tag: v[0-9]+' | sed -E 's/^[0-9a-f]+ \(tag: (v[0-9]+\.[0-9]+\.[0-9]+[^\),]*).*/\1/' | tr - '~' | sort -V | tail -1 | tr '~' -)
  ```

> [!NOTE]
>
> This process involves direct pushes to the github.com/dagger/dagger repository. Recently there have been permission issues here that result in errors like
>
> `refusing to allow an OAuth App to create or update workflow` when pushing.
>
> If you encounter this, you may need to change your git remote from https to ssh, e.g.
>
> `git remote set-url $DAGGER_REPO_REMOTE git@github.com:dagger/dagger.git`
>
> It's advisable to go back to https after the release is complete to not retain excessive permissions longer than necessary, e.g. to go back run
>
> `git remote set-url $DAGGER_REPO_REMOTE https://github.com/dagger/dagger.git`

- [ ] Setup the local branch to align with the remote branch being released

  ```console
  git checkout "$RELEASE_BRANCH"

  git pull $DAGGER_REPO_REMOTE "$RELEASE_BRANCH"
  ```

- [ ] Confirm the release version. It is decided at merge time and stored in
      `internal/version/VERSION` as a plain `vX.Y.Z`. Verify it is the version
      you intend to release before continuing.

  ```console
  export ENGINE_VERSION="$(tr -d '[:space:]' < internal/version/VERSION)"
  ```

- [ ] CHANGELOG (required for stable releases before tagging)

  For a stable release, `release publish` reads `.changes/$ENGINE_VERSION.md`
  from the repository root, `sdk/{go,python,typescript,elixir,rust,php}`, and
  `helm/dagger` to create the GitHub releases. Missing any of those files fails
  mid-publish (after the engine image and CLI have already been uploaded).

  Open and merge a prep PR adding `.changes/$ENGINE_VERSION.md` and updating
  `CHANGELOG.md` across all 8 directories before tagging:

  - Batch with `CHANGIE_ENGINE_VERSION="$ENGINE_VERSION"` and
    `CHANGIE_MAINTAINERS` set so external contributors are listed accurately.
  - `dagger generate changie:generate -y` merges only the root `CHANGELOG.md`;
    merge the 7 SDK/Helm changelogs as well.
  - Keep the root `.changes/$ENGINE_VERSION.md` under GitHub's 125,000-character
    release-body limit and avoid mid-sentence line wraps (GitHub Releases
    renders single newlines as hard breaks).
  - Leave `.changes/unreleased/` untouched in the prep PR if accepted schema or
    upgrade patches exist (`Accepts:` checks require their matching unreleased
    fragment until `internal/version/VERSION` advances in the post-release PR).

- [ ] Confirm that all checks on `$RELEASE_BRANCH` are green, and that
      `$RELEASE_BRANCH`'s `Publish` workflow run for the prep commit has
      finished. Do not push tags until both are finished (overlapping `Publish`
      runs are much more likely to hit `slot scheduler timeout`).

  ```console
  gh api repos/{owner}/{repo}/commits/$RELEASE_BRANCH/status --jq '"\(.state)"'
  ```

> [!NOTE]
>
> The macOS SDK provisioning test that runs after the publish job is flaky: it
> failed after the `v1.0.0-beta.28` publish while passing on `main`.

## 🚀 Release

- [ ] Before pushing the tag, create the winget branch the publish will use,
      from a microsoft/winget-pkgs commit a few minutes old. The publish
      otherwise creates it from microsoft's newest commit, and GitHub refused
      that with `422 Reference update failed` during `v1.0.0-beta.29`, which
      stopped the publish before the SDKs. The publish skips creating a branch
      that exists.

  ```console
  # GNU date; on macOS use: date -u -v-5M +%Y-%m-%dT%H:%M:%SZ
  WINGET_BASE=$(gh api "repos/microsoft/winget-pkgs/commits?sha=master&until=$(date -u -d '-5 minutes' +%Y-%m-%dT%H:%M:%SZ)&per_page=1" --jq '.[0].sha')
  gh api -X POST repos/dagger/winget-pkgs/git/refs -f ref="refs/heads/dagger-${ENGINE_VERSION#v}" -f sha="$WINGET_BASE"
  ```

- [ ] When you have confirmed that all checks on `$RELEASE_BRANCH` are green, pull the latest changes, and push the tag to trigger the release workflow by running:

  ```console
  git checkout "$RELEASE_BRANCH"
  git pull "$DAGGER_REPO_REMOTE" "$RELEASE_BRANCH"

  export ENGINE_GIT_SHA="$(git rev-parse --verify HEAD)"
  git tag "$ENGINE_VERSION" "$ENGINE_GIT_SHA"
  git push "$DAGGER_REPO_REMOTE" "$ENGINE_VERSION"
  ```

> [!NOTE]
>
> We should probably sign the git tag before pushing.

This will kick off [`.github/workflows/publish.yml`](https://github.com/dagger/dagger/actions/workflows/publish.yml) which publishes:

- A new image to [ghcr.io/dagger/engine](https://github.com/dagger/dagger/pkgs/container/engine) (mirrored to registry.dagger.io/engine using https://github.com/dagger/registry-redirect).
- Go packages to [🐙 dagger.io/dagger](https://pkg.go.dev/dagger.io/dagger) via [github.com/dagger/dagger-go-sdk](https://github.com/dagger/dagger-go-sdk/tags).
- Python packages to [🐍 dagger-io](https://pypi.org/project/dagger-io) and [🐍 dagger-clients-core](https://pypi.org/project/dagger-clients-core).
- Typescript packages to [⬢ npmjs.com/package/@dagger.io/core](https://www.npmjs.com/package/@dagger.io/core).
- Elixir packages to [🧪 hex.pm/packages/dagger](https://hex.pm/packages/dagger).
- Rust crates to [⚙️ crates.io/crate/dagger-sdk](https://crates.io/crates/dagger-sdk).
- PHP packages to [🐘 packagist.org/packages/dagger/dagger](https://packagist.org/packages/dagger/dagger) via [github.com/dagger/dagger-php-sdk](https://github.com/dagger/dagger-php-sdk/tags), and [🐘 packagist.org/packages/dagger/clients-core](https://packagist.org/packages/dagger/clients-core) via [github.com/dagger/dagger-php-clients-core](https://github.com/dagger/dagger-php-clients-core/tags).
- Java libraries to [☕ io.dagger:dagger-java-sdk](https://central.sonatype.com/artifact/io.dagger/dagger-java-sdk), [☕ io.dagger:dagger-clients-core](https://central.sonatype.com/artifact/io.dagger/dagger-clients-core), [☕ io.dagger:dagger-java-annotation-processor](https://central.sonatype.com/artifact/io.dagger/dagger-java-annotation-processor) and [☕ io.dagger:dagger-clojure](https://central.sonatype.com/artifact/io.dagger/dagger-clojure), through the Central Portal for a version tag, and on each push to `main` as `<internal/version/VERSION without v>-SNAPSHOT` to the [snapshot repository](https://central.sonatype.com/repository/maven-snapshots/).
- Ruby gems to [💎 rubygems.org/gems/dagger-sdk](https://rubygems.org/gems/dagger-sdk) and [💎 rubygems.org/gems/dagger-clients-core](https://rubygems.org/gems/dagger-clients-core), for a version tag only; `v1.0.0-beta.N` is published as `1.0.0.beta.N`.
- Helm charts to [☸️ registry.dagger.io/dagger-helm](https://github.com/dagger/dagger/pkgs/container/dagger-helm).

For a prerelease (a version with a suffix, such as `v1.0.0-beta.N`), the
workflow publishes the engine, the CLI and every package above, but creates no
GitHub releases or per-SDK tags, deploys no docs, sends no Discord announcement
and opens no dagger.io PR.

### If the publish workflow fails partway

The job summary holds the release report, which lists what was published.
`release publish` publishes the engine first and the CLI second, and stops
before the SDKs and the Helm chart if either fails.

Once the CLI has been uploaded, don't rerun the workflow. A rerun rebuilds the
CLI and uploads it again to the same paths on dl.dagger.io, but the CDN is
invalidated only for the install scripts: it can keep serving the first upload
while the Homebrew and Nix formulas get the rebuild's checksums. A rerun also
pushes the engine image again under the same tag.

Instead, publish what is missing from a checkout of the tag, with the most
recent release's CLI and the registry credentials, calling the same functions
`release publish` calls:

```console
git checkout "$ENGINE_VERSION"
W="github.com/dagger/dagger@$ENGINE_VERSION"

dagger -W "$W" call go-client release --source-repo https://github.com/dagger/dagger --source-tag "$ENGINE_VERSION" --callback .dagger/modules/go-client-dev/git-filter-callback.py --github-token env://GITHUB_TOKEN
dagger -W "$W" call php-client release --source-tag "$ENGINE_VERSION" --github-token env://GITHUB_TOKEN
dagger -W "$W" call java-client release --source-tag "$ENGINE_VERSION" --token env://MAVEN_CENTRAL_TOKEN --signing-key env://MAVEN_SIGNING_KEY --signing-passphrase env://MAVEN_SIGNING_PASSPHRASE
dagger -W "$W" call ruby-client release --source-tag "$ENGINE_VERSION" --api-key env://RUBYGEMS_API_KEY
dagger -W "$W" call python-client release --source-tag "$ENGINE_VERSION" --pypi-token env://PYPI_TOKEN --pypi-clients-core-token env://PYPI_CLIENTS_CORE_TOKEN
dagger -W "$W" call typescript-client release --source-tag "$ENGINE_VERSION" --npm-token env://NPM_TOKEN
dagger -W "$W" call elixir-client publish --tag "$ENGINE_VERSION" --hex-api-key env://HEX_API_KEY
dagger -W "$W" -c "rust-client | release $ENGINE_VERSION env://CARGO_REGISTRY_TOKEN"
```

- Never publish the Java libraries again while their deployment is
  `PUBLISHING`: a second upload makes a second deployment of the same version.
  The report checks `☕ Java SDK` once the Central Portal has validated the
  deployment, and the Java release log then prints
  `deployment <id> passed validation: the Portal finishes it on its own`. Check
  the deployment's state on
  `https://central.sonatype.com/publishing/deployments`, or with
  `POST https://central.sonatype.com/api/v1/publisher/status?id=<id>`.
  Publish the Java libraries again only when no deployment of the version is
  `PUBLISHING` and
  `https://repo1.maven.org/maven2/io/dagger/dagger-clients-core/<version>/`
  does not exist an hour after the tag push. Maven Central lists a version some
  minutes after the report checks `☕ Java SDK`, and the Central Portal refuses
  a version it already has. A Publish run that never started, or whose report
  has no `☕ Java SDK` line, published no Java library.
- Pass `--callback` to the Go SDK: from the CLI, its default resolves against
  the workspace root instead of the module's directory.
- Call the Rust SDK through `dagger -c`: `dagger call` rejects it, because its
  constructor's `workspace` argument collides with the `--workspace` flag.
- The Helm chart's publish step is private to the `release` module. Run its
  steps in a container:

  ```console
  dagger -c "github.com/dagger/wolfi@fdec349f9aad840f2853bc2e6534f2555788da04 | container --packages=helm-3~3.19.2 | with-directory /dagger-helm \$(git https://github.com/dagger/dagger | tag $ENGINE_VERSION | tree | directory helm/dagger) | with-workdir /dagger-helm | with-secret-variable GITHUB_TOKEN env://GITHUB_TOKEN | with-exec -- sh -c 'helm registry login ghcr.io/dagger --username dagger --password \$GITHUB_TOKEN && helm package . && helm push dagger-helm-${ENGINE_VERSION#v}.tgz oci://ghcr.io/dagger && helm registry logout ghcr.io/dagger' | stdout"
  ```

These commands publish only the SDKs and the Helm chart. Check separately what
else the failed run skipped. In the CLI step, the package managers (Homebrew,
Nix, winget) are written after the upload, and the install scripts and version
pointers after that. For a stable release, the run also skips the docs, the
GitHub releases and the Discord announcement, and the dagger.io PR job runs only
after a successful publish job.

- [ ] Double-check the engine+cli release (use a temporary `BIN_DIR` if you do
      not want to replace `$HOME/.local/bin/dagger`):

  ```console
  # install the cli to dagger-<version>, and symlink dagger to it
  export BIN_DIR=$HOME/.local/bin
  curl -fsSL https://dl.dagger.io/dagger/install.sh | DAGGER_VERSION=$ENGINE_VERSION sh
  mv $BIN_DIR/dagger{,-$ENGINE_VERSION}
  ln -s $BIN_DIR/dagger{-$ENGINE_VERSION,}

  dagger version
  dagger core version
  ```

> [!NOTE]
>
> Checks in workflow should already handle verifying the new versions.

- [ ] Double-check that all the above packages have been correctly published
      and updated to their latest versions.
      _Note_: the [Go package](https://pkg.go.dev/dagger.io/dagger) may not be instantly updated due to caching.
      _Note_: the publish workflow does not wait for Maven Central. Don't tick
      Java off until
      `https://repo1.maven.org/maven2/io/dagger/dagger-clients-core/<version>/`
      (the version without its `v`) exists. If it is still missing after an
      hour, check the deployment on
      `https://central.sonatype.com/publishing/deployments`.

- [ ] For a stable release, double-check that git tags + github releases have been made for each component.

## 🌌 Daggerverse && Dagger Cloud

- [ ] For a stable release, ask @marcosnils @matipan @sipsma on the release thread to review and merge the newly opened dagger.io PR (this is created by the publish workflow; it is not opened for prereleases). This PR updates both the Daggerverse and Dagger Cloud. If anything fails, cc @kpenfound @matipan.

- [ ] Make sure the new engine image is available to Dagger Cloud's engines.  A "Publish Namespace Engine" workflow is triggered as part of the tagged pipelines which publishes the image to namespace. Verify this workflow ended successfully.

- [ ] Check that the new version works on Dagger Cloud. Publishing the image to namespace in the previous step also loads a module on each built-in SDK (Go, Python and TypeScript) on a Cloud engine of `$ENGINE_VERSION`, and fails if one doesn't load. Don't go on until it has passed. `dagger --cloud core version` is not enough on its own: it loads no module, and it passed on the `v1.0.0-beta.29` and `v1.0.0-beta.30` Cloud engines, which could load none.

## Post release steps

- [ ] Start a post-release branch:

  ```console
  git checkout -b post-release-$ENGINE_VERSION
  ```

- [ ] Delete the accepted differences, if any: the patches in
  `.dagger/modules/test-split/accepted/` and in `.dagger/accepted/` (see
  `.dagger/modules/test-split/accepted/README.md`). They record differences
  from the release just cut, which the checks now compare against the next one.
  The checks `test-released-schema` and `all-sdks-upgrade` fail for them until
  you delete them, once the PR moves `internal/version/VERSION`.

  ```console
  git rm --ignore-unmatch '.dagger/modules/test-split/accepted/*.patch' '.dagger/accepted/*.patch'
  ```

- [ ] Delete the `.changes/unreleased/*.yaml` fragments included in
      `$ENGINE_VERSION` (keeping `.gitkeep`). List them from the tag so any
      fragments merged after the tag survive a rebase:

  ```console
  git ls-tree -r --name-only "$ENGINE_VERSION" | grep 'unreleased/.*\.yaml$' | xargs -r git rm -q
  ```

- [ ] Snapshot the released docs from the tag for the post-release PR:

  ```console
  dagger api call docs generate-version --source="https://github.com/dagger/dagger#$ENGINE_VERSION" -y
  ```

  By default, numbered prereleases and patch components are collapsed into
  rolling docs channels (for example, `1.0.8-beta.10` becomes `1.0-beta`).
  Released versions are kept in newest-to-oldest semantic order.
  Review `/`, `/next/`, and older `/<version>/` routes before publishing.

  After release, make normal docs changes in `/current_docs`. Patch
  `/versioned_docs/version-<version>` only when that release line needs the fix.

  Note that `release publish` promotes the Netlify deploy already built from
  `main` (before this snapshot). Once the post-release PR merges and
  `.github/workflows/deploy-docs.yml` finishes building on Netlify, publish the
  new deploy at `https://app.netlify.com/sites/docs-dagger-io` (see
  `docs/_README.md`) so the updated `version-<major>.<minor>` snapshot goes live
  at `https://docs.dagger.io/`.

- [ ] Update non-autogenerated `.github` configs to `$ENGINE_VERSION`
  - The version numbers (of the form `<major>.<minor>.<patch>`) should be updated to the new version
  - The worker runner versions (of the form `dagger-v<major>-<minor>-<patch>-<worker>`)
  - Update the version numbers in the commands below and run:

  ```console
  old_dotted=$OLD_ENGINE_VERSION
  new_dotted=$ENGINE_VERSION
  ```

  If Linux:

  ```console
  find .github/ -type f -exec sed -i "s/${old_dotted}/${new_dotted}/g" {} +
  ```

  If MacOS (sed -i is different compared to Linux):

  ```console
  find .github/ -type f -exec sed -i '' -e "s/${old_dotted}/${new_dotted}/g" {} +
  ```

  Review `git diff .github/` afterward so comments mentioning example versions
  (such as in `.github/workflows/publish.yml`) are not unintentionally changed.

- [ ] Regenerate the internal tooling registered in `dagger.toml` using the
      published release. Run this from the repository root:

  ```console
  dagger generate \
    go-sdk:generate \
    dang-sdk:generate \
    markdown-lint:fix \
    -y
  ```

  The SDK generators regenerate Go modules and their clients, and Dang module
  configuration, for the scopes registered in `dagger.toml`. The last generator
  formats Markdown files. Replace `-y` with `--no-apply` to preview the changes.
  These selectors exclude the release-version generators.

  Review the generated changes, then commit:

  ```console
  git commit -a -s -m "chore: bump internal tooling to $ENGINE_VERSION"
  ```

  CI's checks may still run an older engine than the one just released. Code
  that only the new engine generates differently, such as a new doc comment,
  then fails the PR's `go-sdk/generate/stale` check. Keep `main`'s version of
  those files until CI's checks move to the new engine.

- [ ] Choose the next release version and update `internal/version/VERSION`.
      For stable releases, default to the next patch unless a minor or major
      release is planned. For numbered prereleases, advance the prerelease
      counter, for example `v1.0.0-beta.14` to `v1.0.0-beta.15`. Set `NEXT_VERSION`
      explicitly; adjust the example below to the intended next release:

  ```console
  NEXT_VERSION=v1.0.0-beta.15
  echo "$NEXT_VERSION" > internal/version/VERSION
  ```

  Keep `ENGINE_VERSION` set to the published release for the remaining steps.
  Regenerate the files derived from `internal/version/VERSION` with the published
  CLI, so SDK provisioning defaults, Helm version metadata, and current docs
  references match the next release version. The Go generator updates the Go SDK's
  provisioning version. CI checks that these generated files are up to date.

  ```console
  dagger generate 'release:*target-version' -y
  dagger generate 'dag://?golang-generator=sdk/go/engineconn&name=generate' -y
  ```

  The second command runs only the Go generator of `sdk/go/engineconn`, which
  writes the only Go file derived from `internal/version/VERSION`.
  `golang:generators:generate` would run every Go generator in the repository.
  The two selections can't be combined in one command.

  This updates source files for the next release. Already-published artifacts and
  the versioned docs snapshot stay at the released version; `current_docs` is the
  unreleased `/next/` documentation.

  Before the next CLI release is available, SDKs from this checkout can use an
  existing `dagger run` session or a development CLI selected with
  `_EXPERIMENTAL_DAGGER_CLI_BIN`. If the requested release is unavailable, they can
  also fall back to `dagger` on `PATH`, with a compatibility warning.

  Review the generated changes and commit them with the version bump:

  ```console
  git add internal/version/VERSION docs/current_docs sdk helm
  git commit -s -m "chore: bump next version to $NEXT_VERSION"
  ```

- [ ] When all the above is done, review this current RELEASING_DOC file
      ALL THE WAY TO THE END, to find possible improvements, then come back here.

- [ ] When done editing, add the changes with ticks unmarked

  ```console
  sed 's#- \[x\] #- [ ] #' "$RELEASING_DOC" > RELEASING.md
  git commit -a -s -m "chore: Improve RELEASING.md during $ENGINE_VERSION"
  ```

- [ ] Open a PR with the title `chore: post-release $ENGINE_VERSION`

  ```console
  git push "$DAGGER_REPO_REMOTE" "post-release-$ENGINE_VERSION"
  gh pr create -B "$RELEASE_BRANCH" --title "chore: post-release during $ENGINE_VERSION" --body ""
  ```

- [ ] If the git remote url was changed to ssh, now is a good time to revert it to https.

  ```console
  git remote set-url $DAGGER_REPO_REMOTE https://github.com/dagger/dagger.git
  ```

## Last step

- [ ] Close the GitHub milestone you created in [Let the team know](#let-the-team-know)
  - If there are remaining PRs/issues that were not resolved, then move
    them into the next milestone (or remove it from a milestone entirely)
