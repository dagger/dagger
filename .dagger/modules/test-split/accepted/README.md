# Accepted released-schema differences

The `test-split` check `test-released-schema` fails when this tree serves a
different core API from the newest release in any API view a module can still
request. A patch here records a difference accepted on purpose, so that the
check passes while the release notes tell readers about it.

- **Name:** `<newest release>-<topic>.patch`, such as
  `v1.0.0-beta.33-artifacts-matrices.patch`. A patch applies to the dump of
  every view of that release, one file per view, and what remains must match
  this tree's dump exactly. Patches apply in name order.
- **Write it:** the failure of the check prints the command,
  `dagger api call test-split released-schema-patch --topic <topic> export --path ...`.
- **Name it in the release notes:** the entry in `.changes/unreleased/` that
  tells readers about the change lists the patch's file name under `custom:`,
  where changie ignores it:

  ```yaml
  custom:
      Accepts: v1.0.0-beta.33-artifacts-matrices.patch
      Author: someone
      PR: "1234"
  ```

  Separate several names with spaces. The check fails for a patch that no
  entry names.

  While a patch is here, `test-split` reads the unreleased entries, so editing
  one changes every `test-split` check for `dagger check`'s selection of the
  checks a change affects. With no patch here, no release note is part of what
  any check reads.
- **Delete it** in the pull request that moves `internal/version/VERSION` to
  the next release: its difference is part of the newest release from then on,
  and the check fails for a patch that names an earlier release.

## Regenerated modules

The `engine-dev` check `all-sdks-upgrade` fails when this tree's engine and CLI
regenerate the modules that the newest release generated differently. A patch
in `.dagger/accepted/all-sdks-upgrade/` records such a difference accepted on
purpose, under the same rules: the same name, the same `Accepts` in a release
note, the same deletion. It lives outside every module's source, so adding one
changes no module. It applies at the root of the workspace that the release
generated, and the regenerated workspace must match the result exactly.

That workspace holds, beside the modules of the seven SDKs, a Go module on an
old `engineVersion` (`.dagger/modules/my-go-legacy-mod/`), and under
`dagger-workspace/` the files of four scopes of this repository's own
`dagger.toml`, with its settings and its `dagger.lock`. The scopes are
`repositoryScopes` in `.dagger/modules/engine-dev/all_sdks_upgrade.go`, which
says what each covers. A difference in the files of either is accepted by a
patch that names them under those paths. Write it with:

```console
dagger api call engine-dev all-sdks-upgrade-changes as-patch export --path .dagger/accepted/all-sdks-upgrade/<newest release>-<topic>.patch
```
