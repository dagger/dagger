package schema

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/client/pathutil"
	"github.com/dagger/dagger/engine/engineutil"
	"github.com/dagger/dagger/engine/ripgrep"
	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/util/hashutil"
	"github.com/dagger/dagger/util/layercopy"
	"github.com/opencontainers/go-digest"
	"github.com/vektah/gqlparser/v2/ast"
	"golang.org/x/mod/semver"
)

type workspaceSchema struct{}

var _ SchemaResolvers = &workspaceSchema{}

func (s *workspaceSchema) Install(srv *dagql.Server) {
	// A function that reads through its session's workspace reads the commit
	// that workspace is at: the field is the handle to it, which a call at
	// another commit finds again in its own session (ReadMetadata.AmbientHandle).
	currentWorkspaceField := dagql.NodeFunc("currentWorkspace", s.currentWorkspace).
		NotReplayable("Requires the originating workspace client").
		WithInput(dagql.PerCallInput).
		AmbientHandle().
		Doc("Detect and return the current workspace.").
		Experimental("Highly experimental API extracted from a more ambitious workspace implementation.").
		PassthroughTelemetry()

	// Each invocation plans separately, but its result must remain attached so
	// callers can save the plan ID and reuse the same preview for export.
	migrateField := dagql.Func("migrate", s.migrate).
		View(AfterVersion("v1.0.0-0")).
		WithInput(dagql.PerCallInput).World(dagql.WorldInherited).
		Doc("Plan the explicit migration needed for the current workspace.",
			"Include installed local modules and their local dependencies. Other module candidates remain unchanged unless selected.",
			"The returned plan has an empty changeset and no steps when no migration is needed.").
		Args(
			dagql.Arg("modules").Doc("Additional local modules to migrate. Relative paths start at the workspace cwd; absolute paths start at the workspace root."),
		).
		PassthroughTelemetry()

	dagql.Fields[*core.Query]{
		currentWorkspaceField,
	}.Install(srv)

	// withSdk and withoutSdk are withSDK and withoutSDK in views before
	// engine.IdentifierCasingVersion.
	withSDKField := dagql.NodeFunc("withSdk", s.withSDK).
		View(AfterVersion("v1.0.0-0")).
		WithInput(dagql.PerClientInput).World(dagql.WorldInherited).
		Doc("Return this workspace with an SDK installed in its config.").
		Args(
			dagql.Arg("ref").Doc("SDK module reference to install."),
			dagql.Arg("name").Doc("Override name for the installed SDK entry."),
			dagql.Arg("here").Doc("Write to the workspace config directory at the workspace cwd."),
			dagql.Arg("asSdkName").Doc("Optional override for the SDK name conventionally derived from the installed module name."),
		)
	withoutSDKField := dagql.NodeFunc("withoutSdk", s.withoutSDK).
		View(AfterVersion("v1.0.0-0")).
		WithInput(dagql.PerClientInput).World(dagql.WorldInherited).
		Doc("Return this workspace with an SDK removed from its config.").
		Args(
			dagql.Arg("name").Doc("Name of the installed SDK entry to remove."),
			dagql.Arg("here").Doc("Write to the workspace config directory at the workspace cwd."),
		)

	// From v1.0.0-beta.33 on, withCommitsFrom and withCommit document how a
	// module's or agent's commit identity is approved; earlier views keep the
	// docs they were released with. Each field is installed once per view,
	// with the same implementation.
	beforeAgentIdentityDocsView := core.WithinView(AfterVersion("v1.0.0-0"), BeforeVersion("v1.0.0-beta.33"))
	agentIdentityDocsView := AfterVersion("v1.0.0-beta.33")
	withCommitsFromField := func(view dagql.ViewFilter, identityDoc string) dagql.Field[*core.Workspace] {
		return dagql.NodeFunc("withCommitsFrom", s.withCommitsFrom).
			View(view).
			DoNotCache("Captures local receivers before integrating commits").World(dagql.WorldInherited).Reevaluate().
			Doc("Integrate source commits into this workspace and return the result, preserving this workspace's uncommitted changes and metadata.",
				"Fast-forward when the selected commits include all new ancestors of their tip; otherwise cherry-pick them oldest first. Already integrated commits and patches already present are skipped. Any conflict fails the operation. Source uncommitted changes are not transferred; merge them explicitly if needed. Use compareCommitsFrom to preview the integration.",
				"A local receiver is snapshotted automatically; untracked files require interactive approval. The checkout is not modified. Export the result with an explicit path to write it to a checkout.",
				identityDoc).
			Args(dagql.Arg("source").Doc("Git-backed source workspace. For a local checkout, call snapshot on the source first and pass the returned workspace."),
				dagql.Arg("commits").Doc("Full lowercase commit hashes or unambiguous lowercase hex prefixes (4-40 characters) to select, in any order. Prefixes resolve against the frozen source's Git objects and are recorded as full hashes; duplicate selections after resolution are rejected. Empty selects all new source commits. Selected commits must be within the source's latest 10000 commits."),
				dagql.Arg("maxCommits").Doc("Maximum commits in either differing history, from 1 to 1000. Exceeding the limit fails; nothing is silently omitted."))
	}
	withCommitField := func(view dagql.ViewFilter, identityDoc, authorNameDoc, authorEmailDoc string) dagql.Field[*core.Workspace] {
		return dagql.NodeFunc("withCommit", s.withCommit).
			View(view).
			DoNotCache("Freezes host-backed receivers before committing").World(dagql.WorldInherited).Reevaluate().
			Doc("Create a Git commit from a changeset and return a stable workspace with HEAD advanced.",
				"The changeset is three-way merged into both HEAD and the frozen working tree. Compatible unselected edits remain uncommitted; incoming changes need not already be in the working tree. Conflicts with either tree fail without modifying the workspace. Empty changesets, or changes already present in HEAD, fail with nothing to commit.",
				"A local workspace is snapshotted automatically before committing; untracked files require interactive approval. The host checkout is not modified.",
				identityDoc).
			Args(
				dagql.Arg("changes").Doc("Changeset to commit, for example git.uncommitted.filter(...). Paths are rooted at the repository; rename sides are determined by the changeset. Git metadata (.git) is ignored; metadata-only changes fail with nothing to commit."),
				dagql.Arg("message").Doc("Commit message."),
				dagql.Arg("date").Doc("RFC3339 author and committer date. Required for reproducible commits."),
				dagql.Arg("authorName").Doc(authorNameDoc),
				dagql.Arg("authorEmail").Doc(authorEmailDoc),
				dagql.Arg("signoff").Doc("Add a Signed-off-by trailer using the commit author's name and email."),
			)
	}

	identifyModuleSourceResults(identifyWorkspaceResults(dagql.Fields[*core.Workspace]{
		dagql.NodeFunc("resolve", s.resolve).FollowsFromInputs().
			View(AfterVersion("v1.0.0-0")).
			Doc("Resolve an address in this workspace.",
				"A DAG address (dag://<path>) selects exactly one workspace artifact: artifacts.filterUri(value).one(). Its typed loaders use that artifact and never fall back to external resolution.",
				"A value without the dag:// scheme keeps its external meaning, such as a container image reference.",
				"The Address retains this workspace across module calls and ID reloads.").
			Args(dagql.Arg("value").Doc("A DAG address, or an external reference.")),
		dagql.NodeFunc("withInitialized", s.withInitialized).
			View(AfterVersion("v1.0.0-0")).
			WithInput(dagql.PerClientInput).World(dagql.WorldInherited).
			Doc("Return this workspace with a native configuration, without changing an existing configuration.",
				"Fail if legacy configuration needs workspace migration."),
		dagql.Func("migrateModule", s.migrateModule).
			View(AfterVersion("v1.0.0-0")).
			WithInput(dagql.PerCallInput).World(dagql.WorldInherited).
			Doc("Plan migration of one local module without migrating its dependencies or creating a workspace configuration.",
				"Include SDK registration when a workspace configuration exists and remove obsolete generated-file ignore rules.").
			Args(
				dagql.Arg("path").Doc("Module directory. Relative paths start at the workspace cwd; absolute paths start at the workspace root."),
			).
			PassthroughTelemetry(),
		dagql.NodeFunc("compareCommitsFrom", s.compareCommitsFrom).
			View(AfterVersion("v1.0.0-0")).
			DoNotCache("Captures local receivers before planning integration").World(dagql.WorldInherited).
			Doc("Preview which source commits withCommitsFrom would apply, skip, or report as conflicting.",
				"Results are ordered oldest first and account for earlier applicable commits in the same preview. The preview does not apply commits or write to the checkout.",
				"A local receiver is snapshotted automatically; untracked files require interactive approval. Source uncommitted changes are ignored. Exceeding maxCommits fails rather than returning a partial preview. Divergent merge commits require manual integration.").
			Args(dagql.Arg("source").Doc("Git-backed source workspace. For a local checkout, call snapshot on the source first and pass the returned workspace."),
				dagql.Arg("commits").Doc("Full lowercase commit hashes or unambiguous lowercase hex prefixes (4-40 characters) to select, in any order. Prefixes resolve against the frozen source's Git objects and are recorded as full hashes; duplicate selections after resolution are rejected. Empty selects all new source commits. Selected commits must be within the source's latest 10000 commits."),
				dagql.Arg("maxCommits").Doc("Maximum commits in either differing history, from 1 to 1000. Exceeding the limit fails; nothing is silently omitted.")),
		withCommitsFromField(beforeAgentIdentityDocsView,
			"Cherry-picks preserve the source author and author date, use the calling client's Git config for committer identity, and reuse the source committer date for reproducible hashes. Origin trailers track cherry-picked commits. Divergent merge commits require manual integration."),
		withCommitsFromField(agentIdentityDocsView,
			"Cherry-picks preserve the source author and author date, use the calling client's Git config for committer identity, and reuse the source committer date for reproducible hashes. When a module or an agent pulls, that identity is used only with the owner's approval, otherwise the commits are attributed to the agent that asked (see withCommit); a fast-forward commits nothing and needs no committer. Origin trailers track cherry-picked commits. Divergent merge commits require manual integration."),
		dagql.NodeFunc("__pullDirectory", s.pullDirectory).View(AfterVersion("v1.0.0-0")).IsPersistable().Doc("(Internal-only) Apply a bounded pull in a scratch repository."),
		dagql.NodeFunc("__pullRepository", s.pullRepository).View(AfterVersion("v1.0.0-0")).IsPersistable().Doc("(Internal-only) Preserve pull provenance for incremental source checkouts."),
		dagql.NodeFunc("__saveDirectory", s.saveDirectory).View(AfterVersion("v1.0.0-0")).NotReplayable("Export destination is session-local").Doc("(Internal-only) Integrate source work into a captured destination and bundle the result."),
		withCommitField(beforeAgentIdentityDocsView,
			"Missing author fields are resolved from Git config in the calling client's working directory at commit time, then recorded explicitly for reproducible commits. Unconfigured fields default to Dagger and dagger@localhost.",
			"Author and committer name. Defaults to git config user.name in the calling client's working directory, otherwise Dagger.",
			"Author and committer email. Defaults to git config user.email in the calling client's working directory, otherwise dagger@localhost."),
		withCommitField(agentIdentityDocsView,
			"Missing author fields are resolved from Git config in the calling client's working directory at commit time, then recorded explicitly for reproducible commits. Unconfigured fields default to Dagger and dagger@localhost. When a module or an agent commits, that identity is used only with the owner's approval; if it is denied or cannot be asked, the commit is attributed to the agent that asked, as <agent>@<trace ID> named for the agent (for a module without an agent, the module's name; otherwise dagger), or as Dagger <dagger@localhost> outside a trace.",
			"Author and committer name. Defaults to git config user.name in the calling client's working directory, otherwise Dagger. A module or agent gets that default only with the owner's approval, otherwise the asking agent's name.",
			"Author and committer email. Defaults to git config user.email in the calling client's working directory, otherwise dagger@localhost. A module or agent gets that default only with the owner's approval, otherwise <agent>@<trace ID>."),
		dagql.NodeFunc("withReset", s.withReset).
			View(AfterVersion("v1.0.0-0")).
			DoNotCache("Freezes host-backed receivers before resetting").World(dagql.WorldInherited).Reevaluate().
			Doc("Move this workspace's Git HEAD to a commit and return the resulting stable workspace.",
				"A local workspace is snapshotted automatically before resetting; untracked files require interactive approval. The host checkout is not modified. By default the difference between the previous working tree and the target commit stays uncommitted, as with git reset --mixed, so history can be reworked and reapplied with withCommit — e.g. to amend the latest commit message, reset to its parent and commit again.",
				"With hard, the working tree is reset to the commit and every uncommitted change is discarded.",
				"Commits orphaned by the reset are not preserved: the frozen repository keeps reachable history only, so a reset cannot be undone by resetting forward again.").
			Args(
				dagql.Arg("commit").Doc("Commit to reset HEAD to, resolved against this workspace's repository like GitRepository.ref: a full commit hash, an unambiguous hex prefix (4-40 characters), or a ref name, optionally followed by revision suffixes such as HEAD~1, main^2 or abc1234~2. Only the commit it resolves to is used: a ref name selects its commit, it does not check out that ref."),
				dagql.Arg("hard").Doc("Discard uncommitted changes, resetting the working tree to the commit."),
			),
		dagql.NodeFunc("snapshot", s.snapshot).
			View(AfterVersion("v1.0.0-0")).
			DoNotCache("Captures the client's current Git state after approval").World(dagql.WorldInherited).Reevaluate().
			Experimental("Best-effort capture for resumable sessions; capture and fallback behavior may change.").
			Doc("Return a snapshot of this workspace as a stable value.",
				"Git capture is a progressive enhancement: if the workspace has no Git repository or commits, or the client cannot capture Git, return this workspace unchanged. Approval rejections and capture failures remain errors.",
				"Use the returned workspace for subsequent reads, edits, and module loading against the captured baseline. Snapshotting an existing stable value preserves its baseline; snapshot currentWorkspace again to capture later checkout changes.",
				"Only the owning client can capture a local checkout. Tracked changes are captured automatically; untracked files require interactive approval. Remote Git refs are pinned to their resolved commits. Capturing leaves the checkout unchanged.",
				"The recipe is portable when a remote can serve its base; otherwise it is frozen for this session only."),
		dagql.NodeFunc("withConfigPaths", s.withConfigPaths).
			View(AfterVersion("v1.0.0-0")).
			Doc("Select workspace-root-relative config and lockfile paths. Empty paths clear the selection.").
			Args(dagql.Arg("configFile").Doc("Config file path."), dagql.Arg("lockFile").Doc("Lockfile path.")),
		dagql.NodeFunc("withConfigEnvironment", s.withConfigEnvironment).
			View(AfterVersion("v1.0.0-0")).
			Doc("Select the config environment carried by this workspace.").
			Args(dagql.Arg("name").Doc("Environment name, or empty to clear the selection.")),
		dagql.NodeFunc("withUserConfig", s.withUserConfig).
			View(AfterVersion("v1.0.0-0")).
			DoNotCache("Reads the calling client's user config").World(dagql.WorldInherited).Reevaluate().
			Doc("Return this workspace with the calling client's user-level config re-read and applied.",
				"User-level config (the [workspaces.*] section of the Dagger config file) is read when a session loads its workspace, and snapshots keep that configuration. Call this to pick up edits made since, for example when an agent reloads its modules.",
				"The entry is matched by the workspace's git origin remote. A workspace without one, or without a matching entry, gets no user-level config."),
		dagql.Func("__withUserConfigOverlay", s.withUserConfigOverlay).FollowsFromInputs().
			View(AfterVersion("v1.0.0-0")),
		dagql.Func("__workspaceModule", s.workspaceModule).FollowsFromInputs().
			View(AfterVersion("v1.0.0-0")),
		dagql.NodeFunc("__workspaceSDK", s.workspaceSDK).FollowsFromInputs().
			View(AfterVersion("v1.0.0-0")),
		dagql.Func("path", s.legacyPath).
			View(BeforeVersion("v1.0.0-0")).
			Doc("Workspace directory path relative to the workspace boundary."),
		dagql.Func("configPath", s.legacyConfigPath).
			View(BeforeVersion("v1.0.0-0")).
			Doc("Path to config.toml relative to the workspace boundary (empty if not initialized)."),
		dagql.Func("configFile", s.configFile).
			View(AfterVersion("v1.0.0-0")).
			Doc("Selected native workspace config file relative to the workspace cwd, if any."),
		dagql.Func("hasConfig", s.legacyHasConfig).
			View(BeforeVersion("v1.0.0-0")).
			Doc("Whether a config.toml file exists in the workspace."),
		dagql.Func("initialized", s.legacyInitialized).
			View(BeforeVersion("v1.0.0-0")).
			Doc("Whether .dagger/config.toml exists."),
		dagql.NodeFuncWithDynamicInputs("directory", s.directory, workspaceDirectoryReadCacheKey).World(dagql.WorldExternal).ReadsOwner().
			Doc(`Returns a Directory from the workspace.`,
				`Relative paths resolve from the workspace cwd. Absolute paths resolve from the workspace root.`).
			Args(
				dagql.Arg("path").Doc(`Location of the directory to retrieve. Relative paths (e.g., "src") resolve from the workspace cwd; absolute paths (e.g., "/src") resolve from the workspace root.`),
				dagql.Arg("exclude").Doc(`Exclude artifacts that match the given pattern (e.g., ["node_modules/", ".git*"]).`),
				dagql.Arg("include").Doc(`Include only artifacts that match the given pattern (e.g., ["app/", "package.*"]).`),
				dagql.Arg("gitignore").Doc(`Apply .gitignore filter rules inside the directory.`),
			),
		dagql.NodeFuncWithDynamicInputs("file", s.file, workspaceFileReadCacheKey).World(dagql.WorldExternal).ReadsOwner().
			Doc(`Returns a File from the workspace.`,
				`Relative paths resolve from the workspace cwd. Absolute paths resolve from the workspace root.`).
			Args(
				dagql.Arg("path").Doc(`Location of the file to retrieve. Relative paths (e.g., "go.mod") resolve from the workspace cwd; absolute paths (e.g., "/go.mod") resolve from the workspace root.`),
			),
		dagql.NodeFuncWithDynamicInputs("glob", s.glob, workspaceFilesReadCacheKey[workspaceGlobArgs]).World(dagql.WorldExternal).ReadsOwner().
			View(AfterVersion("v1.0.0-0")).
			Doc(`Returns a list of files and directories that match the given pattern.`,
				`Patterns match paths relative to the workspace root.`).
			Args(
				dagql.Arg("pattern").Doc(`Pattern to match (e.g., "*.md").`),
			),
		dagql.NodeFuncWithDynamicInputs("search", s.search, workspaceReadCacheKey[workspaceSearchArgs]).World(dagql.WorldExternal).ReadsOwner().
			View(AfterVersion("v1.0.0-0")).
			Doc(
				`Searches for content matching the given regular expression or literal string.`,
				`Uses Rust regex syntax; escape literal ., [, ], {, }, | with backslashes.`,
				`Runs ripgrep on the client host, falling back to grep if unavailable.`,
			).
			Args((func() []dagql.Argument {
				args := []dagql.Argument{
					dagql.Arg("paths").Doc("Directory or file paths to search"),
					dagql.Arg("globs").Doc("Glob patterns to match (e.g., \"*.md\")"),
				}
				args = append(args, (core.SearchOpts{}).Args()...)
				return args
			})()...),
		dagql.NodeFuncWithDynamicInputs("findUp", s.findUp, workspaceFilesReadCacheKey[workspaceFindUpArgs]).World(dagql.WorldExternal).ReadsOwner().
			Doc(`Search for a file or directory by walking up from the start path within the workspace.`,
				`Returns the absolute workspace path if found, or null if not found.`,
				`Relative start paths resolve from the workspace cwd.`,
				`The search stops at the workspace root and will not traverse above it.`).
			Args(
				dagql.Arg("name").Doc(`The name of the file or directory to search for.`),
				dagql.Arg("from").Doc(`Path to start the search from. Relative paths resolve from the workspace cwd; absolute paths resolve from the workspace root.`),
			),
		dagql.NodeFuncWithDynamicInputs("findRoots", s.findRoots, workspaceFilesReadCacheKey[workspaceFindRootsArgs]).World(dagql.WorldExternal).ReadsOwner().
			View(AfterVersion("v1.0.0-0")).
			Doc(`Find project roots marked by any of the given filenames, starting from a path relative to the workspace cwd.`,
				`Returns cwd-relative directory paths for every marked directory at or below start, plus the nearest marked ancestor when start itself is not marked.`,
				`Each returned path is usable as-is with other workspace APIs, e.g. directory(path).`).
			Args(
				dagql.Arg("start").Doc(`Directory to start from. Relative paths resolve from the workspace cwd.`),
				dagql.Arg("markers").Doc(`File basenames that mark a project root (e.g. ["go.mod"] or ["deno.json", "deno.jsonc"]).`),
				dagql.Arg("exclude").Doc(`Glob patterns pruning the walk below start (e.g. ["**/node_modules/**"]).`),
			),
		dagql.NodeFuncWithDynamicInputs("git", s.git, workspaceFilesReadCacheKey[struct{}]).FollowsFromInputs().World(dagql.WorldExternal).ReadsOwner().PassthroughHandle().
			View(AfterVersion("v1.0.0-0")).
			Doc("Git state for this workspace. Errors if the workspace is not in a git repository."),
		dagql.NodeFunc("withNewFile", s.withNewFile).
			View(AfterVersion("v1.0.0-0")).
			Doc("Return this workspace with a new or replaced file, without mutating the source.").
			Args(
				dagql.Arg("path").Doc("Path of the new file. Relative paths resolve from the workspace cwd."),
				dagql.Arg("contents").Doc("Contents of the new file."),
				dagql.Arg("permissions").Doc("Permissions of the new file."),
			),
		dagql.NodeFunc("withFile", s.withFile).
			View(AfterVersion("v1.0.0-0")).
			Doc("Return this workspace with a file added or replaced, without mutating the source.").
			Args(
				dagql.Arg("path").Doc("Destination path. Relative paths resolve from the workspace cwd."),
				dagql.Arg("source").Doc("File to add."),
				dagql.Arg("permissions").Doc("Permissions of the added file. Defaults to the source file permissions."),
			),
		dagql.NodeFunc("withNewDirectory", s.withNewDirectory).
			View(AfterVersion("v1.0.0-0")).
			Doc("Return this workspace with the given path replaced by a directory, without mutating the source.",
				"The source becomes the entire contents of the path: anything already there that the source does not carry is removed. Use withDirectory to keep it instead.").
			Args(
				dagql.Arg("path").Doc("Path to replace. Relative paths resolve from the workspace cwd."),
				dagql.Arg("source").Doc("Directory to write there."),
			),
		dagql.NodeFunc("withDirectory", s.withDirectory).
			View(AfterVersion("v1.0.0-0")).
			Doc("Return this workspace with a directory merged into the given path, without mutating the source.",
				"Anything already at the path stays, and files the source carries win, as with Directory.withDirectory. Use withNewDirectory to replace the path instead.").
			Args(
				dagql.Arg("path").Doc("Path to merge into. Relative paths resolve from the workspace cwd."),
				dagql.Arg("source").Doc("Directory to merge there."),
			),
		dagql.NodeFunc("withoutFile", s.withoutFile).
			View(AfterVersion("v1.0.0-0")).
			Doc("Return this workspace with a file removed, without mutating the source.").
			Args(
				dagql.Arg("path").Doc("Path of the file to remove. Relative paths resolve from the workspace cwd."),
			),
		dagql.NodeFunc("withoutFiles", s.withoutFiles).
			View(AfterVersion("v1.0.0-0")).
			Doc("Return this workspace with files removed, without mutating the source.").
			Args(
				dagql.Arg("paths").Doc("Paths of the files to remove. Relative paths resolve from the workspace cwd."),
			),
		dagql.NodeFunc("withoutDirectory", s.withoutDirectory).
			View(AfterVersion("v1.0.0-0")).
			Doc("Return this workspace with a directory removed, without mutating the source.").
			Args(
				dagql.Arg("path").Doc("Path of the directory to remove. Relative paths resolve from the workspace cwd."),
			),
		dagql.NodeFunc("withChanges", s.withChanges).
			View(AfterVersion("v1.0.0-0")).
			Doc("Return this workspace with a changeset applied, without mutating the source.").
			Args(
				dagql.Arg("changes").Doc("Changes to apply."),
			),
		dagql.NodeFunc("withPatchFile", s.withPatchFile).
			View(AfterVersion("v1.0.0-0")).
			Experimental("This API is highly experimental and may be removed or replaced entirely.").
			Doc("Return this workspace with the given Git-compatible patch file applied, without mutating the source.",
				"Paths in the patch are relative to the workspace root, whatever its cwd, as `git diff` writes them. Sections for paths in a mount apply to the mounted content; a section cannot move a file across a mount boundary or delete a mount point.").
			Args(
				dagql.Arg("patch").Doc(`File containing the patch to apply`),
				dagql.Arg("onConflict").
					Doc(`How to handle hunks that no longer apply to the target content: fail (default), or apply what fits and leave git-style conflict markers where it doesn't.`),
			),
		// It is the same workspace, and what is read through it is that one's.
		dagql.NodeFunc("withWorkdir", s.withWorkdir).PassthroughHandle().
			View(AfterVersion("v1.0.0-0")).
			Doc("Return this workspace with its working directory pointed at the given workspace-relative path.").
			Args(
				dagql.Arg("path").Doc("Workspace-relative path to use as the working directory."),
			),
		dagql.NodeFunc("withMountedDirectory", s.withMountedDirectory).
			View(AfterVersion("v1.0.0-0")).
			Doc("Return this workspace with a directory mounted at the given path, without mutating the source.",
				"Mounted content is readable and editable through the normal workspace file tools but shadows the source at the mount path and stays out of the pending changeset: neither it nor edits to it appear in changes or are exported. Use withoutMount to remove the mount.").
			Args(
				dagql.Arg("path").Doc("Location of the mounted directory. Relative paths resolve from the workspace cwd."),
				dagql.Arg("source").Doc("Directory to mount."),
			),
		dagql.NodeFunc("withMountedFile", s.withMountedFile).
			View(AfterVersion("v1.0.0-0")).
			Doc("Return this workspace with a file mounted at the given path, without mutating the source.",
				"Mounted content is readable and editable through the normal workspace file tools but shadows the source at the mount path and stays out of the pending changeset: neither it nor edits to it appear in changes or are exported. Use withoutMount to remove the mount.").
			Args(
				dagql.Arg("path").Doc("Location of the mounted file. Relative paths resolve from the workspace cwd."),
				dagql.Arg("source").Doc("File to mount."),
			),
		dagql.NodeFunc("withoutMount", s.withoutMount).
			View(AfterVersion("v1.0.0-0")).
			Doc("Return this workspace with the content mounted at the given path unmounted.",
				"Removes directory and file mounts at or below the path, revealing the underlying workspace content. Other mounts and pending changes are preserved.").
			Args(
				dagql.Arg("path").Doc("Location of the mount to remove. Relative paths resolve from the workspace cwd. Use / to remove all mounts."),
			),
		dagql.NodeFunc("withModule", s.withModule).
			View(AfterVersion("v1.0.0-0")).
			// Env-sensitive writes: what this records depends on the client's env
			// selection, which travels in client metadata rather than the
			// workspace ID, so a recipe recorded under one env must not be reused
			// under another.
			WithInput(dagql.PerClientInput).World(dagql.WorldInherited).
			Doc("Return this workspace with a module installed in its config.",
				"When the session selects an env, the module is recorded in that env's overlay and the env is created if missing.").
			Args(
				dagql.Arg("ref").Doc("Module reference to install."),
				dagql.Arg("name").Doc("Override name for the installed module entry."),
				dagql.Arg("here").Doc("Write to the workspace config directory at the workspace cwd."),
			),
		dagql.NodeFunc("withoutModule", s.withoutModule).
			View(AfterVersion("v1.0.0-0")).
			WithInput(dagql.PerClientInput).World(dagql.WorldInherited).
			Doc("Return this workspace with a module removed from its config.",
				"When the session selects an env, only that env's overlay entry is removed.").
			Args(
				dagql.Arg("name").Doc("Installed module name or source to remove. Version selectors are not accepted."),
				dagql.Arg("here").Doc("Write to the workspace config directory at the workspace cwd."),
			),
		casedField(withSDKField),
		legacyField(withSDKField, "withSDK"),
		casedField(withoutSDKField),
		legacyField(withoutSDKField, "withoutSDK"),
		dagql.NodeFunc("withMain", s.withMain).
			View(AfterVersion("v1.0.0-0")).
			WithInput(dagql.PerClientInput).World(dagql.WorldInherited).
			Doc("Return this workspace with an installed module selected as its main.",
				"Every other main selection is cleared. The main module lives in the base workspace config.").
			Args(
				dagql.Arg("name").Doc("Exact installed module name."),
			),
		dagql.NodeFunc("withEntrypoint", s.withMain).
			View(AfterVersion("v1.0.0-0")).
			WithInput(dagql.PerClientInput).World(dagql.WorldInherited).
			Deprecated("Use withMain.").
			Doc("Compatibility alias for withMain.").
			Args(
				dagql.Arg("name").Doc("Exact installed module name."),
			),
		dagql.NodeFunc("withoutMain", s.withoutMain).
			View(AfterVersion("v1.0.0-0")).
			WithInput(dagql.PerClientInput).World(dagql.WorldInherited).
			Doc("Return this workspace with no module selected as its main."),
		dagql.NodeFunc("withoutEntrypoint", s.withoutMain).
			View(AfterVersion("v1.0.0-0")).
			WithInput(dagql.PerClientInput).World(dagql.WorldInherited).
			Deprecated("Use withoutMain.").
			Doc("Compatibility alias for withoutMain."),
		dagql.NodeFunc("withInitModule", s.withSDKModuleInitialized).PinCaller().
			View(AfterVersion("v1.0.0-0")).
			Doc("Return this workspace with a location initialized as a module scope.",
				"The selected SDK module records the scope and generates the module source.").
			Args(
				dagql.Arg("sdk").Doc("Workspace SDK name or module entry name to use. Required."),
				dagql.Arg("name").Doc("Module name. The engine infers it from path, the active config file, or the workspace root when omitted."),
				dagql.Arg("path").Doc("Module path relative to the workspace cwd, or an absolute workspace path. Defaults to .dagger/modules/<name> beside the active workspace config."),
				dagql.Arg("install").View(AfterVersion("v1.0.0-0")).Doc("Install the module. When omitted, install only if path is omitted."),
				dagql.Arg("main").View(AfterVersion("v1.0.0-0")).Doc("Select this module as the workspace main and install it. False prevents automatic selection. When omitted, select only if both path and name are omitted and the module is installed."),
				dagql.Arg("entrypoint").View(AfterVersion("v1.0.0-0")).Deprecated("Use main.").Doc("Compatibility alias for main."),
				dagql.Arg("settings").Doc("Explicit SDK-module constructor setting overrides for this scope."),
			),
		dagql.NodeFunc("detectScope", s.sdkModuleDetectScope).PinCaller().
			View(AfterVersion("v1.0.0-0")).
			Doc("Return the selected SDK module's current scope at this workspace location.").
			Args(
				dagql.Arg("sdk").Doc("SDK name to probe. Required."),
			),
		dagql.NodeFunc("withClient", s.withSDKModuleClient).
			// Adding or refreshing a client can resolve its module live, through the
			// calling client.
			WithInput(dagql.PerClientInput).World(dagql.WorldInherited).
			View(AfterVersion("v1.0.0-0")).
			Doc("Return this workspace with a generated module client added to one SDK scope.",
				"Select the deepest detected or registered scope. Fail if several SDKs have that deepest scope.").
			Args(
				dagql.Arg("module").Doc("Explicit local path or module address to generate a client for. Installed module names are not supported."),
				dagql.Arg("sdk").Doc("Optional SDK name. Inspect all installed SDKs when omitted."),
				dagql.Arg("settings").Doc("Explicit SDK-module constructor setting overrides for this scope. Requires an explicit SDK name."),
			),
		dagql.NodeFunc("withoutClient", s.withoutSDKModuleClient).PinCaller().
			View(AfterVersion("v1.0.0-0")).
			Doc("Return this workspace with a module client removed from the deepest matching recorded scope.",
				"Fail if several SDKs have that deepest scope. The selected SDK module regenerates the complete scope.",
				"If invalid client targets remain, save the removal and skip generation until those targets are corrected or removed.").
			Args(
				dagql.Arg("module").Doc("The recorded target to remove."),
				dagql.Arg("sdk").Doc("Optional SDK name. Search all installed SDKs when omitted."),
			),
		dagql.NodeFunc("withUpdatedClients", s.withUpdatedSDKModuleClients).
			// Adding or refreshing a client can resolve its module live, through the
			// calling client.
			WithInput(dagql.PerClientInput).World(dagql.WorldInherited).
			View(AfterVersion("v1.0.0-0")).
			Doc("Return this workspace with the selected module clients updated.",
				"The engine re-reads the source of each selected client target and writes the lock entries that those targets reach.",
				"The selected SDK module then regenerates every scope that owns one of the targets.").
			Args(
				dagql.Arg("modules").Doc("Recorded client targets to update. All targets in the selected scopes are updated when omitted."),
				dagql.Arg("all").Doc("Select clients in every scope instead of only the scopes containing the workspace cwd."),
				dagql.Arg("sdk").Doc("Optional SDK name. All installed SDK modules are selected when omitted."),
			),
		dagql.NodeFunc("withConfigValue", s.withConfigValue).
			View(AfterVersion("v1.0.0-0")).
			WithInput(dagql.PerClientInput).World(dagql.WorldInherited).
			Doc("Return this workspace with a configuration value written.",
				"When the session selects an env, the key is scoped to that env's overlay and the env is created if missing.").
			Args(
				dagql.Arg("key").Doc("Dotted key path."),
				dagql.Arg("value").Doc("Value to set. Bools, integers, and comma-separated arrays are auto-detected."),
				dagql.Arg("values").Doc("List value to set. Elements are stored verbatim, with no auto-detection. Mutually exclusive with value."),
				dagql.Arg("here").Doc("Write to the workspace config directory at the workspace cwd."),
			),
		dagql.NodeFunc("withoutConfigValue", s.withoutConfigValue).
			View(AfterVersion("v1.0.0-0")).
			WithInput(dagql.PerClientInput).World(dagql.WorldInherited).
			Doc("Return this workspace with a configuration value removed.",
				"Errors when the key is not currently set.",
				"When the session selects an env, the key is scoped to that env's overlay.").
			Args(
				dagql.Arg("key").Doc("Dotted key path (e.g. modules.greeter.settings.greeting)."),
				dagql.Arg("here").Doc("Write to the workspace config directory at the workspace cwd."),
			),
		dagql.NodeFunc("withConfigEnv", s.withConfigEnv).
			View(AfterVersion("v1.0.0-0")).
			WithInput(dagql.PerClientInput).World(dagql.WorldInherited).
			Doc("Return this workspace with a named config environment created.").
			Args(
				dagql.Arg("name").Doc("Environment name."),
				dagql.Arg("here").Doc("Write to the workspace config directory at the workspace cwd."),
			),
		dagql.NodeFunc("withoutConfigEnv", s.withoutConfigEnv).
			View(AfterVersion("v1.0.0-0")).
			WithInput(dagql.PerClientInput).World(dagql.WorldInherited).
			Doc("Return this workspace with a named config environment removed.").
			Args(
				dagql.Arg("name").Doc("Environment name."),
				dagql.Arg("here").Doc("Write to the workspace config directory at the workspace cwd."),
			),
		dagql.NodeFunc("withUpdatedLock", s.withUpdatedLock).
			// Refreshing resolves versions live, through the calling client.
			WithInput(dagql.PerClientInput).World(dagql.WorldInherited).
			View(AfterVersion("v1.0.0-0")).
			Doc("Return this workspace with refreshed lockfile state.",
				"SDK client scopes are regenerated unless noGenerate is true.").
			Args(
				dagql.Arg("noGenerate").Doc("Do not regenerate SDK client scopes."),
			),
		dagql.NodeFunc("__withUpdatedLock", s.withSelectedUpdatedLock).
			// Refreshing resolves versions live, through the calling client.
			WithInput(dagql.PerClientInput).World(dagql.WorldInherited).
			View(AfterVersion("v1.0.0-0")).
			Doc("Return this workspace with selected lockfile entries refreshed.").
			Args(
				dagql.Arg("noGenerate").Doc("Do not regenerate SDK client scopes."),
				dagql.Arg("selectors").Doc("Lock entry patterns to refresh. An empty list refreshes all entries."),
			),
		dagql.Func("__lockEntries", s.lockEntries).
			View(AfterVersion("v1.0.0-0")).
			Doc("Return printable selectors for lock entries selected for refresh.").
			Args(
				dagql.Arg("selectors").Doc("Lock entry patterns to select. An empty list selects all entries."),
			),
		dagql.NodeFunc("withUpdatedModules", s.withUpdatedModules).
			View(AfterVersion("v1.0.0-0")).
			WithInput(dagql.PerClientInput).World(dagql.WorldInherited).
			Doc("Return this workspace with updated module sources, versions and lockfile state.",
				"An SDK client scope is regenerated when it targets an updated module.").
			Args(
				dagql.Arg("names").Doc("Installed module names or sources. A version suffix sets a new request. An empty list refreshes all installed modules."),
				dagql.Arg("version").View(AfterVersion("v1.0.0-0")).Doc("New version request for exactly one selected module. Cannot be combined with a version suffix."),
				dagql.Arg("source").View(AfterVersion("v1.0.0-0")).Doc("New source for exactly one selected module. Resolved like an install source. Cannot be combined with a version or a version suffix."),
			),
		dagql.NodeFunc("sdks", s.sdks).
			View(AfterVersion("v1.0.0-0")).
			Doc("Installed SDKs."),
		dagql.NodeFunc("sdk", s.sdk).
			View(AfterVersion("v1.0.0-0")).
			Doc("An installed SDK, by name.").
			Args(
				dagql.Arg("name").Doc("SDK name to look up."),
			),
		dagql.NodeFunc("changes", s.changes).
			View(AfterVersion("v1.0.0-0")).
			Doc("Return this workspace's changes, with paths relative to its working directory.",
				"Pass from to compare against an earlier workspace state. Omitting it preserves the cumulative behavior used by clients from before this argument was added.").
			Args(
				dagql.Arg("from").Doc("An earlier workspace state to compare against."),
			),
		dagql.NodeFunc("export", s.export).
			View(AfterVersion("v1.0.0-0")).
			DoNotCache("Writes workspace commits and changes to the calling client's host").World(dagql.WorldNeutral).
			Doc("Write this workspace's commits and pending changes to a checkout on the calling client.",
				"Path selects the destination; omitting it uses the calling client's current local workspace root, including when exporting a snapshot or committed workspace. Exported file paths are relative to the workspace root regardless of its working directory. This writes only to the client making the call, never the source's client.",
				"A live workspace exported to its own checkout applies only its overlay edits, without capturing the whole checkout. This also applies with an explicit path. Pass from with the same live base to apply only changes since that overlay state.",
				"Other exports integrate divergent commits by cherry-picking, preserve unrelated checkout edits, and refuse conflicts. Live inputs are snapshotted automatically; capturing untracked source files requires interactive approval. Stable inputs retain their baseline. Pass from to save only work since an earlier source value, including previously saved pending edits that are now committed.").
			Args(
				dagql.Arg("path").Doc("Destination checkout path on the calling client. Relative paths start at the client's working directory. Omit to use the calling client's current local workspace root."),
				dagql.Arg("from").Doc("Earlier workspace state to compare against. For Git integration, live inputs are snapshotted at export time; use a snapshot to retain the baseline of a previous export."),
			),
		dagql.Func("configRead", s.configRead).
			View(AfterVersion("v1.0.0-0")).
			DoNotCache("Reads live config from host").World(dagql.WorldInherited).
			Doc("Read a configuration value from dagger.toml.",
				"If key is empty, returns the full config.",
				"If key points to a scalar, returns the value.",
				"If key points to a table, returns flattened dotted-key output.").
			Args(
				dagql.Arg("key").Doc("Dotted key path (e.g. modules.greeter.source). Empty for full config."),
				dagql.Arg("effective").Doc("Include the selected environment, user overrides, and legacy workspace settings."),
			),
		dagql.Func("main", s.main).
			View(AfterVersion("v1.0.0-0")).
			DoNotCache("Reads live config from host").World(dagql.WorldInherited).
			Doc("Installed name of the module selected as the workspace main, or an empty string when none is selected.",
				"Reflects the selected env's effective view. Fails if several modules are selected."),
		dagql.Func("entrypoint", s.main).
			View(AfterVersion("v1.0.0-0")).
			DoNotCache("Reads live config from host").World(dagql.WorldInherited).
			Deprecated("Use main.").
			Doc("Compatibility alias for main."),
		dagql.Func("envList", s.envList).
			View(AfterVersion("v1.0.0-0")).
			DoNotCache("Reads live config from host").World(dagql.WorldInherited).
			Doc("List named environments defined in the workspace configuration."),
		dagql.NodeFunc("modules", s.modules).
			View(AfterVersion("v1.0.0-0")).
			// The listing is the env-effective view, and the selected env comes
			// from client metadata rather than the workspace ID.
			DoNotCache("Reads live config from host").World(dagql.WorldInherited).
			Doc("List modules defined in the workspace configuration.",
				"Reflects the selected env's effective view."),
		dagql.NodeFunc("module", s.module).
			View(AfterVersion("v1.0.0-0")).
			DoNotCache("Reads live config from host").World(dagql.WorldInherited).Reevaluate().
			Doc("Return a module defined in the workspace configuration.",
				"Reflects the selected env's effective view.").
			Args(
				dagql.Arg("name").Doc("Module name to inspect."),
			),
		dagql.NodeFunc("moduleSource", s.moduleSource).
			View(AfterVersion("v1.0.0-0")).
			WithInput(dagql.PerClientInput).World(dagql.WorldInherited).
			Doc("Load a module source from a path within the workspace.",
				`Relative paths (e.g., "foo") resolve from the workspace cwd; absolute paths (e.g., "/foo") resolve from the workspace root.`,
				"Fails if the path does not point to an initialized module.").
			Args(
				dagql.Arg("path").Doc(`Location of the module source to load, relative to the workspace cwd or absolute from the workspace root.`),
				dagql.Arg("allowNotExists").View(AfterVersion("v1.0.0-beta.26")),
			),
		dagql.Func("cwd", s.cwd).
			View(AfterVersion("v1.0.0-0")).
			Doc("Current location within the workspace root.",
				`The workspace root is returned as "/".`,
				"Relative paths in workspace APIs resolve from here."),
		dagql.NodeFuncWithDynamicInputs("artifacts", s.artifacts, s.artifactsCacheKey).World(dagql.WorldInherited).
			View(AfterVersion("v1.0.0-0")).
			Doc("Discover static object artifacts from workspace modules without evaluating their values.",
				"Omits the paths that the workspace's check.skip, generate.skip, and up.skip settings skip.").
			Args(
				dagql.Arg("include").Doc("Include whole matrix addresses or path patterns. A path selects itself and its children."),
			),
		dagql.NodeFunc("__doctor", s.workspaceDoctor).
			WithInput(dagql.PerClientInput).World(dagql.WorldInherited).
			Doc("(Internal-only) Validate workspace module loading and configured settings."),
		migrateField,
	})).Install(srv)

	srv.InstallObject(dagql.NewClass[*core.WorkspaceGit](srv).View(AfterVersion("v1.0.0-0")))
	srv.InstallObject(dagql.NewClass[*core.WorkspaceCommitPick](srv).View(AfterVersion("v1.0.0-0")))
	core.WorkspaceCommitPickStatuses.Install(srv, AfterVersion("v1.0.0-0"))
	core.WorkspaceCommitPickReasons.Install(srv, AfterVersion("v1.0.0-0"))
	dagql.Fields[*core.WorkspaceCommitPick]{}.Install(srv)
	srv.InstallObject(dagql.NewClass[*core.WorkspaceModule](srv).View(AfterVersion("v1.0.0-0")))
	srv.InstallObject(dagql.NewClass[*core.WorkspaceModuleSetting](srv).View(AfterVersion("v1.0.0-0")))
	srv.InstallObject(dagql.NewClass[*core.WorkspaceSDK](srv).View(AfterVersion("v1.0.0-0")))
	srv.InstallObject(dagql.NewClass[*core.WorkspaceMigration](srv).View(AfterVersion("v1.0.0-0")))
	srv.InstallObject(dagql.NewClass[*core.WorkspaceMigrationStep](srv).View(AfterVersion("v1.0.0-0")))

	dagql.Fields[*core.WorkspaceGit]{
		dagql.NodeFunc("__repository", s.workspaceGitRepository).
			Doc("(Internal-only) The git repository backing this workspace git state.",
				"With commits, the repository of a local checkout is scoped: it holds the trees of the checkout's HEAD and of those commits, and none of their history. A partial clone then fetches only the blobs of those trees.",
				"A scoped repository reads any other part of its history, such as its tags, a log or another commit, from the repository of the checkout of the client that reads it, which this field returns without commits, when a read first needs it.").
			Args(
				dagql.Arg("commits").Doc("Full names of the commits, besides HEAD, whose trees the repository holds: sorted, without repeats. Empty for HEAD's tree alone. Unset for the whole repository."),
			),
		dagql.NodeFunc("__refs", s.workspaceGitRefs).
			Doc("(Internal-only) The git repository of this workspace's refs, commits and trees.",
				"For a local checkout it holds what the client says of the checkout's refs. The client packs their objects when a read first needs one, and what is uncommitted is read when something asks for it. Any other workspace has one repository, the one __repository returns."),
		// The checkout and its HEAD are the workspace's, seen as a repository: a
		// function that only reads the tags at HEAD, say, is not one that reads
		// which commit HEAD is.
		dagql.NodeFunc("head", s.workspaceGitHead).ReadsOwner().PassthroughHandle().
			Doc("The checked-out HEAD of this workspace."),
		dagql.NodeFunc("__checkout", s.workspaceGitFullCheckout).
			WithInput(core.GitCheckoutTimesInput, core.GitCheckoutTagsInput).
			IsPersistable().
			Doc("(Internal-only) Materialize a clean full-history checkout with Git metadata retained, without tags."),
		dagql.NodeFuncWithDynamicInputs("directory", s.workspaceGitDirectory, s.workspaceGitDirectoryCacheKey).
			IsPersistable().ReadsOwner().PlannedReads().
			Doc("Return a self-contained Git metadata directory for this workspace's HEAD, including its full reachable history and an index matching HEAD.",
				"Mount this directory at .git alongside workspace.directory(\"/\") to create a usable checkout. Pending workspace edits remain uncommitted; the original checkout's staging state is not preserved.",
				"This is a snapshot: Git writes to a mounted copy do not update the workspace. The workspace must have a Git repository with a HEAD commit."),
		dagql.NodeFunc("uncommitted", s.workspaceGitUncommitted).ReadsOwner().PassthroughHandle().
			Doc("Uncommitted changes in this workspace, using the same rules as GitRepository.uncommitted."),
	}.Install(srv)

	dagql.Fields[*core.WorkspaceModule]{
		dagql.Func("entrypoint", s.workspaceModuleEntrypoint).
			Deprecated("Use main.").
			Doc("Compatibility alias for main."),
		dagql.NodeFunc("settings", s.moduleSettings).
			DoNotCache("Reads live config and module metadata from the workspace").World(dagql.WorldInherited).
			Doc("List constructor-backed settings for this module."),
		dagql.NodeFunc("functions", s.moduleFunctions).
			DoNotCache("Reads live config and module metadata from the workspace").World(dagql.WorldInherited).
			Doc("List the functions of this module's main object, in GraphQL field form."),
	}.Install(srv)
	dagql.Fields[*core.WorkspaceModuleSetting]{}.Install(srv)
	sdkGenerate := dagql.NodeFunc("generate", func(_ context.Context, sdk dagql.ObjectResult[*core.WorkspaceSDK], _ struct{}) (*core.Generator, error) {
		return &core.Generator{Receiver: sdk, Function: "generate"}, nil
	}).View(AfterVersion(core.GeneratorProjectionVersion)).Doc("Generate the modules and clients managed by this SDK.")
	sdkGenerate.Spec.Directives = append(sdkGenerate.Spec.Directives, &ast.Directive{Name: "generate"})
	legacyGenerate := dagql.Func("generate", s.sdkGenerate).PinCaller().View(BeforeVersion(core.GeneratorProjectionVersion)).Doc(sdkGenerate.Spec.Description)
	legacyGenerate.Spec.Directives = sdkGenerate.Spec.Directives
	dagql.Fields[*core.WorkspaceSDK]{
		legacyGenerate,
		sdkGenerate,
		dagql.Func("scopeSetting", s.sdkScopeSetting).
			View(AfterVersion("v1.0.0-beta.26")).
			DoNotCache("Reads live config from host").World(dagql.WorldInherited).
			Doc("The value a setting records in this SDK's scope settings, as a native JSON value.",
				`Reads [sdks.<name>.scopes."<scope>".settings] from the workspace config, in the scope whose key resolves to path. The setting key is matched without regard to case.`,
				"Null when no scope resolves to path, or the scope records no such setting. Fails when the config is invalid, path escapes the workspace root, key matches several recorded settings, or the value cannot be represented as JSON.",
				"Fails when this SDK is no longer installed in the workspace config, even if Workspace.sdk returned it earlier.").
			Args(
				dagql.Arg("path").Doc("Scope path, relative to the workspace cwd or absolute from the workspace root."),
				dagql.Arg("key").Doc("Setting name, matched without regard to case."),
			),
	}.Install(srv)
	dagql.Fields[*core.WorkspaceMigration]{}.Install(srv)
	dagql.Fields[*core.WorkspaceMigrationStep]{}.Install(srv)
}

type workspaceArgs struct {
	Cwd string `default:"/"`
}

func syntheticWorkspaceFromRootfs(
	ctx context.Context,
	root dagql.ObjectResult[*core.Directory],
	cwdArg string,
	addressScheme string,
) (dagql.ObjectResult[*core.Workspace], error) {
	return syntheticWorkspaceFromDirectory(ctx, root, cwdArg, addressScheme)
}

func syntheticWorkspaceFromDirectory(
	ctx context.Context,
	root dagql.ObjectResult[*core.Directory],
	cwdArg string,
	addressScheme string,
) (dagql.ObjectResult[*core.Workspace], error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}

	cwd, err := resolveWorkspacePath(cwdArg, ".")
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	detected, err := detectWorkspaceFilesInDirectory(ctx, root, cwd)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}

	// The address names the directory by its value. A digest of its content is
	// known or not by when this runs, so two engines would store two workspaces
	// of one directory. It is taken after the files are detected: where that
	// runs the directory's steps, the directory is named by their runs from then
	// on.
	rootValue, err := dagql.ValueDigest(ctx, root)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	ws := &core.Workspace{
		Cwd:        detected.Cwd,
		ConfigFile: detected.ConfigFile,
		LockFile:   detected.LockFile,
		Address:    addressScheme + rootValue.String(),
	}
	ws.SetRootfs(root)
	ws.SetSource(core.NewWorkspaceSourceDirectory(root))
	return dagql.NewObjectResultForCurrentCall(ctx, srv, ws)
}

func syntheticWorkspaceFromGitRef(
	ctx context.Context,
	ref dagql.ObjectResult[*core.GitRef],
	cwdArg string,
) (dagql.ObjectResult[*core.Workspace], error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}

	cwd, err := resolveWorkspacePath(cwdArg, ".")
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}

	var rootResult dagql.ObjectResult[*core.Directory]
	if err := srv.Select(ctx, ref, &rootResult, dagql.Selector{
		Field: "tree",
		Args: []dagql.NamedInput{
			{Name: "discardGitDir", Value: dagql.NewBoolean(true)},
		},
	}); err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	detected, err := detectWorkspaceFilesInDirectory(ctx, rootResult, cwd)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}

	ws := &core.Workspace{
		Cwd:        detected.Cwd,
		ConfigFile: detected.ConfigFile,
		LockFile:   detected.LockFile,
		Address:    "git-ref://" + ref.Self().Ref.SHA,
	}
	ws.SetRootfs(rootResult)
	ws.SetSource(core.NewWorkspaceSourceGitRef(ref.Result))
	inst, err := dagql.NewObjectResultForCurrentCall(ctx, srv, ws)
	if err != nil {
		return inst, err
	}
	// The workspace of one ref is the same one however it was reached, such as
	// from a clean checkout or, through gitRefAsWorkspace, one with edits.
	return withWorkspaceContentIdentity(ctx, inst)
}

func detectWorkspaceFilesInDirectory(
	ctx context.Context,
	root dagql.ObjectResult[*core.Directory],
	cwd string,
) (*workspace.Workspace, error) {
	statFS := &core.DirectoryStatFS{Dir: root}
	detected, err := workspace.DetectInRoot(ctx, func(ctx context.Context, path string) (string, bool, error) {
		return core.StatFSExists(ctx, statFS, filepath.ToSlash(path))
	}, cwd, ".")
	if err != nil {
		return nil, fmt.Errorf("detect workspace files: %w", err)
	}
	return detected, nil
}

func (s *workspaceSchema) currentWorkspace(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Query],
	_ struct{},
) (inst dagql.ObjectResult[*core.Workspace], _ error) {
	// Prefer a Workspace explicitly bound into the context (an LLM operating on
	// its own, possibly overlaid, Workspace; a generator/check group threading
	// the workspace it was rolled up from) over the session's frozen current
	// workspace, so module tools observe edits the agent has applied. This
	// mirrors loadWorkspaceArg's preference for the bound workspace.
	if boundWS, ok := core.WorkspaceFromContext(ctx); ok {
		return boundWS, nil
	}

	ws, err := parent.Self().Server.CurrentWorkspace(ctx)
	if err != nil {
		return inst, err
	}
	// Artifact discovery also lists the modules the client served beside the
	// workspace's own, so they are part of a workspace identified by content.
	if ws.HasContentIdentity() {
		mods, err := parent.Self().Server.CurrentClientModules(ctx)
		if err != nil {
			return inst, err
		}
		ws = ws.Clone()
		ws.SetClientModules(mods)
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	inst, err = dagql.NewObjectResultForCurrentCall(ctx, srv, ws)
	if err != nil {
		return inst, err
	}
	// Each call is keyed separately, since a host checkout can change between
	// calls. A workspace that holds its own content can't.
	return withWorkspaceContentIdentity(ctx, inst)
}

// withWorkspaceContentIdentity identifies a workspace that holds its own
// content (a Git ref or an in-engine directory) by that content: functions that
// take it then hit across calls, sessions and engines.
func withWorkspaceContentIdentity(ctx context.Context, inst dagql.ObjectResult[*core.Workspace]) (dagql.ObjectResult[*core.Workspace], error) {
	return inst.WithDigestOver(ctx, func(digests dagql.InputDigests) (digest.Digest, error) {
		identity, _, err := inst.Self().ContentIdentity(ctx, digests)
		return identity, err
	})
}

func (s *workspaceSchema) cwd(
	ctx context.Context,
	parent *core.Workspace,
	_ struct{},
) (dagql.String, error) {
	_ = ctx
	return dagql.NewString(workspaceAPIPath(parent.Cwd)), nil
}

func (s *workspaceSchema) configFile(
	ctx context.Context,
	parent *core.Workspace,
	_ struct{},
) (dagql.String, error) {
	_ = ctx
	configFile, err := workspacePathRelativeToCwd(parent.ConfigFile, parent.Cwd)
	if err != nil {
		return "", err
	}
	return dagql.NewString(configFile), nil
}

func (s *workspaceSchema) legacyPath(
	ctx context.Context,
	parent *core.Workspace,
	_ struct{},
) (dagql.String, error) {
	_ = ctx
	p := cleanWorkspaceRelPath(parent.Cwd)
	if p == "." {
		p = ""
	}
	return dagql.NewString(p), nil
}

func (s *workspaceSchema) legacyConfigPath(
	ctx context.Context,
	parent *core.Workspace,
	_ struct{},
) (dagql.String, error) {
	_ = ctx
	return dagql.NewString(parent.ConfigFile), nil
}

func (s *workspaceSchema) legacyHasConfig(
	ctx context.Context,
	parent *core.Workspace,
	_ struct{},
) (dagql.Boolean, error) {
	_ = ctx
	return dagql.NewBoolean(parent.ConfigFile != ""), nil
}

func (s *workspaceSchema) legacyInitialized(
	ctx context.Context,
	parent *core.Workspace,
	_ struct{},
) (dagql.Boolean, error) {
	_ = ctx
	return dagql.NewBoolean(parent.ConfigFile != ""), nil
}

type workspaceDirectoryArgs struct {
	Path string

	core.CopyFilter

	Gitignore bool `default:"false"`
}

// resolveReadRootfs resolves a workspace read (Workspace.directory/file) with
// mounted content visible:
//   - Paths at or under a mount point resolve entirely against the mounts
//     tree — mounted content shadows the source.
//   - Paths with mount points beneath them get the mounted content overlaid on
//     the source read, so listings include it. As with container mounts, the
//     mount point's parents don't need to exist in the source.
//
// Everything that materializes the workspace *source* (module loading,
// lockfiles, migration, git) resolves through resolveRootfs directly and never
// sees mounts, mirroring how changes and export exclude them.
//
// onUse leaves a filtered read of a Git workspace that needs a tree of its own
// to be read when it is used (core.GitSparseRead). Without it, the read's
// files are read here, and it is identified by them.
func (s *workspaceSchema) resolveReadRootfs(
	ctx context.Context,
	ws *core.Workspace,
	resolvedPath string,
	filter core.CopyFilter,
	gitignore bool,
	onUse bool,
) (inst dagql.ObjectResult[*core.Directory], _ error) {
	mounts, ok := ws.MountsDir()
	if !ok {
		return s.resolveSourceRootfs(ctx, ws, resolvedPath, filter, gitignore, onUse)
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	if ws.MountedPath(resolvedPath) {
		return s.resolveRootfsFromDirectory(ctx, srv, ws, mounts, resolvedPath, filter, gitignore)
	}
	if !ws.HasMountsUnder(resolvedPath) {
		return s.resolveSourceRootfs(ctx, ws, resolvedPath, filter, gitignore, onUse)
	}
	sub, err := s.resolveRootfsFromDirectory(ctx, srv, ws, mounts, resolvedPath, filter, gitignore)
	if err != nil {
		return inst, err
	}
	// The source path itself may not exist (mounts materialize their own
	// parents); serve the mounted content alone rather than erroring on the
	// source read.
	exists, err := s.workspaceReadPathExists(ctx, ws, resolvedPath)
	if err != nil {
		return inst, err
	}
	if !exists {
		return sub, nil
	}
	base, err := s.resolveRootfs(ctx, ws, resolvedPath, filter, gitignore)
	if err != nil {
		return inst, err
	}
	subID, err := sub.ID()
	if err != nil {
		return inst, err
	}
	var merged dagql.ObjectResult[*core.Directory]
	if err := srv.Select(ctx, base, &merged, dagql.Selector{
		Field: "withDirectory",
		Args: []dagql.NamedInput{
			{Name: "path", Value: dagql.NewString("/")},
			{Name: "source", Value: dagql.NewID[*core.Directory](subID)},
		},
	}); err != nil {
		return inst, err
	}
	return merged, nil
}

// workspaceReadPathExists reports whether a resolved workspace path exists in
// the workspace source (host, overlay edits, or in-engine tree), without
// considering mounts.
func (s *workspaceSchema) workspaceReadPathExists(
	ctx context.Context,
	ws *core.Workspace,
	resolvedPath string,
) (bool, error) {
	rp := path.Clean(filepath.ToSlash(resolvedPath))
	if exists, decided, err := workspaceOverlayDeltaExists(ctx, ws, rp); decided {
		return exists, err
	}
	return s.workspaceBasePathExists(ctx, ws, rp)
}

// workspaceOverlayDeltaExists answers for a resolved path whose existence a
// host workspace's edits decide; where they don't, the host decides.
func workspaceOverlayDeltaExists(ctx context.Context, ws *core.Workspace, rp string) (exists, decided bool, _ error) {
	delta, ok := ws.OverlayDeltaRoot()
	if !ok {
		return false, false, nil
	}
	// The delta contains created paths and parents of edited children. A
	// touched path (or its descendants) is authoritative even when absent:
	// deleting it must not expose the old host path again.
	_, exists, err := core.StatFSExists(ctx, &core.DirectoryStatFS{Dir: delta}, rp)
	return exists, err != nil || exists || ws.OverlayPathTouched(rp), err
}

// workspaceBasePathExists excludes host overlay edits: a path created only
// in the overlay must not become an operand of the host's ripgrep process.
func (s *workspaceSchema) workspaceBasePathExists(
	ctx context.Context,
	ws *core.Workspace,
	resolvedPath string,
) (bool, error) {
	rp := filepath.ToSlash(resolvedPath)
	if ws.HostPath() != "" && ws.ClientLocalBase() {
		ctx, err := s.withWorkspaceClientContext(ctx, ws)
		if err != nil {
			return false, err
		}
		query, err := core.CurrentQuery(ctx)
		if err != nil {
			return false, err
		}
		bk, err := query.Engine(ctx)
		if err != nil {
			return false, fmt.Errorf("buildkit: %w", err)
		}
		statPath, err := pathutil.ResolvePathWithinRoot(resolvedPath, ws.HostPath())
		if err != nil {
			return false, err
		}
		_, exists, err := core.StatFSExists(ctx, core.NewCallerStatFS(bk), statPath)
		return exists, err
	}
	if root, ok := ws.SourceDirectory(); ok && root.Self() != nil {
		_, exists, err := core.StatFSExists(ctx, &core.DirectoryStatFS{Dir: root}, rp)
		return exists, err
	}
	// Rootless/synthetic workspaces have no base content.
	return false, nil
}

// resolveRootfs returns a directory reference for a resolved workspace path.
// Local: per-call host.directory(absPath, include, exclude) via workspace client session.
// Local with overlay edits: sparse host base + changeset applied on top.
// Remote: navigates the pre-fetched rootfs; a filtered read is evaluated and
// identified by its content (contentKeyedFilteredRead).
//
// A host-backed workspace's root carries the checkout's dangling .git pointer
// file (worktree/submodule); the engine never interprets it -- git-ness is
// provided canonically via materializeWorkspaceGit -- so it is dropped from the
// root snapshot here, covering every route resolveRootfsInner takes to a root
// read (host, overlay, references, mount) without disturbing their logic. Only
// the workspace root carries the pointer, and DropRootGitPointerFile is a no-op
// unless a `.git` *file* is actually present, so a plain .git directory and
// value-backed workspaces are untouched.
func (s *workspaceSchema) resolveRootfs(
	ctx context.Context,
	ws *core.Workspace,
	resolvedPath string,
	filter core.CopyFilter,
	gitignore bool,
) (dagql.ObjectResult[*core.Directory], error) {
	return s.resolveSourceRootfs(ctx, ws, resolvedPath, filter, gitignore, false)
}

// resolveSourceRootfs is resolveRootfs with resolveReadRootfs's onUse.
func (s *workspaceSchema) resolveSourceRootfs(
	ctx context.Context,
	ws *core.Workspace,
	resolvedPath string,
	filter core.CopyFilter,
	gitignore bool,
	onUse bool,
) (dagql.ObjectResult[*core.Directory], error) {
	inst, err := s.resolveRootfsInner(ctx, ws, resolvedPath, filter, gitignore, onUse)
	if err != nil {
		return inst, err
	}
	isRoot := resolvedPath == "." || resolvedPath == "/" || resolvedPath == ""
	if ws.HostPath() != "" && isRoot && inst.Self() != nil {
		srv, err := core.CurrentDagqlServer(ctx)
		if err != nil {
			return inst, err
		}
		inst, err = core.DropRootGitPointerFile(ctx, srv, inst)
		if err != nil {
			return inst, err
		}
	}
	return inst, nil
}

func (s *workspaceSchema) resolveRootfsInner(
	ctx context.Context,
	ws *core.Workspace,
	resolvedPath string,
	filter core.CopyFilter,
	gitignore bool,
	onUse bool,
) (inst dagql.ObjectResult[*core.Directory], _ error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}

	if ws.HostPath() != "" && ws.ClientLocalBase() {
		if changes, ok := ws.OverlayChanges(); ok {
			return s.resolveHostOverlayRootfs(ctx, srv, ws, changes, resolvedPath, filter, gitignore)
		}
	}

	if root, ok := ws.SourceDirectory(); ok && root.Self() != nil {
		// A gitignore filter reads the files it applies, so it reads them here.
		onUse = onUse && !gitignore
		var ownTree bool
		if sparse, ok := ws.GitSparseTree(); ok {
			ref, _ := ws.SourceGitRef()
			root, ownTree, err = gitSparseReadRoot(ctx, srv, sparse, ref, root, resolvedPath, filter, gitignore, onUse)
			if err != nil {
				return inst, fmt.Errorf("workspace directory %q: %w", resolvedPath, err)
			}
		}
		if unedited, ok := uneditedReadRoot(ctx, ws, resolvedPath, filter, gitignore); ok {
			root, ownTree = unedited, false
		}
		if ownTree && onUse {
			return s.filteredCopy(ctx, srv, root, resolvedPath, filter, false)
		}
		return s.resolveRootfsFromDirectory(ctx, srv, ws, root, resolvedPath, filter, gitignore)
	}
	if _, ok := ws.BaseSource().(*core.WorkspaceSourceRootlessLocal); ok {
		var empty dagql.ObjectResult[*core.Directory]
		if err := srv.Select(ctx, srv.Root(), &empty, dagql.Selector{Field: "directory"}); err != nil {
			return inst, fmt.Errorf("workspace directory %q: create rootless directory: %w", resolvedPath, err)
		}
		return s.resolveRootfsFromDirectory(ctx, srv, ws, empty, resolvedPath, filter, gitignore)
	}

	if ws.HostPath() != "" {
		ctx, err = s.withWorkspaceHostReadContext(ctx, ws)
		if err != nil {
			return inst, err
		}
		absPath, err := pathutil.ResolvePathWithinRoot(resolvedPath, ws.HostPath())
		if err != nil {
			return inst, err
		}

		args := []dagql.NamedInput{
			{Name: "path", Value: dagql.NewString(absPath)},
		}
		if len(filter.Include) > 0 {
			includes := make(dagql.ArrayInput[dagql.String], len(filter.Include))
			for i, p := range filter.Include {
				includes[i] = dagql.String(p)
			}
			args = append(args, dagql.NamedInput{Name: "include", Value: includes})
		}
		if len(filter.Exclude) > 0 {
			excludes := make(dagql.ArrayInput[dagql.String], len(filter.Exclude))
			for i, p := range filter.Exclude {
				excludes[i] = dagql.String(p)
			}
			args = append(args, dagql.NamedInput{Name: "exclude", Value: excludes})
		}
		if gitignore {
			args = append(args,
				dagql.NamedInput{Name: "gitignore", Value: dagql.NewBoolean(true)},
				dagql.NamedInput{Name: "gitIgnoreRoot", Value: dagql.NewString(ws.HostPath())},
			)
		}
		err = srv.Select(ctx, srv.Root(), &inst,
			dagql.Selector{Field: "host"},
			dagql.Selector{Field: "directory", Args: args},
		)
		if err != nil {
			return inst, fmt.Errorf("workspace directory %q: %w", resolvedPath, err)
		}
		return inst, nil
	}

	root, err := workspaceRootfs(ws)
	if err != nil {
		return inst, fmt.Errorf("workspace directory %q: %w", resolvedPath, err)
	}
	return s.resolveRootfsFromDirectory(ctx, srv, ws, root, resolvedPath, filter, gitignore)
}

func (s *workspaceSchema) resolveRootfsFromDirectory(
	ctx context.Context,
	srv *dagql.Server,
	ws *core.Workspace,
	root dagql.ObjectResult[*core.Directory],
	resolvedPath string,
	filter core.CopyFilter,
	gitignore bool,
) (inst dagql.ObjectResult[*core.Directory], _ error) {
	_ = ws
	if gitignore && resolvedPath != "." && resolvedPath != "" {
		// A workspace's .gitignore files apply from its root, as Git applies
		// them, so copy the subpath out of the root rather than out of a
		// subdirectory, which applies only its own.
		rootID, err := root.ID()
		if err != nil {
			return inst, fmt.Errorf("workspace directory %q: get filtered source id: %w", resolvedPath, err)
		}
		withDirArgs := append(workspaceFilterWithDirectoryArgs(rootID, filter, gitignore),
			dagql.NamedInput{Name: "sourcePath", Value: dagql.NewString(resolvedPath)})
		var read dagql.ObjectResult[*core.Directory]
		err = srv.Select(ctx, srv.Root(), &read,
			dagql.Selector{Field: "directory"},
			dagql.Selector{Field: "withDirectory", Args: withDirArgs},
		)
		if err != nil {
			return inst, fmt.Errorf("workspace directory %q (filtering): %w", resolvedPath, err)
		}
		return contentKeyedFilteredRead(ctx, resolvedPath, read)
	}
	if len(filter.Include) > 0 || len(filter.Exclude) > 0 || gitignore {
		filtered, err := s.filteredCopy(ctx, srv, root, resolvedPath, filter, gitignore)
		if err != nil {
			return inst, err
		}
		return contentKeyedFilteredRead(ctx, resolvedPath, filtered)
	}

	return s.subpathRead(ctx, srv, root, resolvedPath)
}

// subpathRead returns root's directory at resolvedPath, or root itself.
func (s *workspaceSchema) subpathRead(
	ctx context.Context,
	srv *dagql.Server,
	root dagql.ObjectResult[*core.Directory],
	resolvedPath string,
) (inst dagql.ObjectResult[*core.Directory], _ error) {
	if resolvedPath == "." || resolvedPath == "" {
		return root, nil
	}
	if err := srv.Select(ctx, root, &inst,
		dagql.Selector{
			Field: "directory",
			Args:  []dagql.NamedInput{{Name: "path", Value: dagql.NewString(resolvedPath)}},
		},
	); err != nil {
		return inst, fmt.Errorf("workspace directory %q: %w", resolvedPath, err)
	}
	return inst, nil
}

// filteredCopy returns the copy of what filter selects of root's directory at
// resolvedPath, not yet read.
func (s *workspaceSchema) filteredCopy(
	ctx context.Context,
	srv *dagql.Server,
	root dagql.ObjectResult[*core.Directory],
	resolvedPath string,
	filter core.CopyFilter,
	gitignore bool,
) (inst dagql.ObjectResult[*core.Directory], _ error) {
	ctxDir, err := s.subpathRead(ctx, srv, root, resolvedPath)
	if err != nil {
		return inst, err
	}
	ctxDirID, err := ctxDir.ID()
	if err != nil {
		return inst, fmt.Errorf("workspace directory %q: get filtered source id: %w", resolvedPath, err)
	}
	if err := srv.Select(ctx, srv.Root(), &inst,
		dagql.Selector{Field: "directory"},
		dagql.Selector{Field: "withDirectory", Args: workspaceFilterWithDirectoryArgs(ctxDirID, filter, gitignore)},
	); err != nil {
		return inst, fmt.Errorf("workspace directory %q (filtering): %w", resolvedPath, err)
	}
	return inst, nil
}

// uneditedReadRoot returns the tree an edited workspace's edits apply to, if a
// filtered read of the workspace root can be made from it: one that selects
// nothing the edits touch holds the same files from either tree, so it is the
// same read, and from the unedited tree it is found where it was read before.
func uneditedReadRoot(
	ctx context.Context,
	ws *core.Workspace,
	resolvedPath string,
	filter core.CopyFilter,
	gitignore bool,
) (none dagql.ObjectResult[*core.Directory], _ bool) {
	if (resolvedPath != "." && resolvedPath != "") || (filter.IsEmpty() && !gitignore) {
		return none, false
	}
	changes, ok := ws.OverlayChanges()
	if !ok || changes.Self().Before.Self() == nil {
		return none, false
	}
	touched, err := changes.Self().CopyDifferences(ctx)
	apart := false
	if err == nil {
		apart, err = selectsNone(touched, filter, gitignore)
	}
	if err != nil {
		slog.Warn("comparing a read with the workspace's edits failed; reading the edited tree", "error", err)
		return none, false
	}
	if !apart {
		return none, false
	}
	return changes.Self().Before, true
}

// selectsNone reports whether a copy with filter selects none of paths, where a
// path ending in a slash is a directory. A gitignore filter only narrows what
// is selected, except by what an edited .gitignore says.
func selectsNone(paths []string, filter core.CopyFilter, gitignore bool) (bool, error) {
	if gitignore && slices.ContainsFunc(paths, func(p string) bool { return path.Base(p) == ".gitignore" }) {
		return false, nil
	}
	files, dirs, err := layercopy.NewPathTree(paths).SelectedPaths(".", layercopy.Filter{
		Include: filter.Include,
		Exclude: filter.Exclude,
	})
	if err != nil {
		return false, err
	}
	return len(files) == 0 && len(dirs) == 0, nil
}

// contentKeyedFilteredRead identifies a filtered read by the files it selects.
// Otherwise its identity is its recipe over the workspace root, and a Git
// root's identity is its commit, so every commit would give every read, and
// all work on it, a new key even where the selected files are unchanged. Reads
// from an unedited host workspace are host.directory syncs, which already carry
// the content digest of what they synced. Reads from a host workspace with
// overlay edits, under a mounted path or from a rootless local workspace read
// from a Directory root, and come through here.
//
// A filtered read is a copy into a fresh directory, so it holds nothing but the
// selected files and its content hash covers everything it can reach. A
// subpath read without a filter doesn't come through here: it is the root's
// directory(path), which takes a content digest when the root has one
// (maintainContentHashing) and otherwise is identified by its recipe.
//
// Hashing evaluates the read. A read that fails to evaluate or hash, such as
// one of a subpath the root doesn't have, is returned as it is, with no content
// digest, since there is none to give it. That must not fail the workspace
// call: a missing path is something a caller handles where it uses the read,
// as Directory.exists does by reporting it missing.
func contentKeyedFilteredRead(
	ctx context.Context,
	resolvedPath string,
	dir dagql.ObjectResult[*core.Directory],
) (dagql.ObjectResult[*core.Directory], error) {
	call, err := dir.ResultCall()
	if err != nil {
		return dir, err
	}
	if call.JoinableContentDigest() != "" {
		return dir, nil
	}
	if dir.Self() == nil {
		return dir, fmt.Errorf("workspace directory %q: nil directory result", resolvedPath)
	}
	dgst, ok := filteredReadContentHash(ctx, dir)
	if !ok {
		return dir, nil
	}
	return dir.WithContentDigest(ctx, dgst)
}

// filteredReadContentHash evaluates a filtered read and returns the content
// hash of its files, or false if the read fails to evaluate or hash.
func filteredReadContentHash(ctx context.Context, dir dagql.ObjectResult[*core.Directory]) (digest.Digest, bool) {
	snapshot, err := dir.Self().Snapshot.GetOrEval(ctx, dir.Result)
	if err != nil {
		return "", false
	}
	dirPath, err := dir.Self().Dir.GetOrEval(ctx, dir.Result)
	if err != nil {
		return "", false
	}
	// A filtered read is a copy rooted at /, which is keyed by its files alone,
	// so it has no files hash apart from its content digest.
	dgst, _, err := core.GetContentHashFromDirectory(ctx, snapshot, dirPath)
	if err != nil {
		return "", false
	}
	return dgst, true
}

// gitSparseReadRoot picks the tree a Git workspace's read comes from: its sparse
// tree if that holds what the read selects, a sparse tree of the read's own if
// it selects anything else that a sparse tree can serve, and otherwise its full
// tree, checked out first.
//
// Either way, a read of a path the tree doesn't have fails when it's made, as
// hashing a subdirectory of a checked-out tree does. ownTree reports a tree of
// the read's own, which onUse leaves unread: it has every directory the read
// is of, so there is nothing to fail for.
func gitSparseReadRoot(
	ctx context.Context,
	srv *dagql.Server,
	sparse *core.GitSparseTree,
	ref dagql.Result[*core.GitRef],
	full dagql.ObjectResult[*core.Directory],
	resolvedPath string,
	filter core.CopyFilter,
	gitignore bool,
	onUse bool,
) (root dagql.ObjectResult[*core.Directory], ownTree bool, _ error) {
	isRoot := resolvedPath == "." || resolvedPath == ""
	if isRoot && filter.IsEmpty() && !gitignore {
		// The tree itself, which something may never read.
		return full, false, nil
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return full, false, err
	}
	source := core.GitSparseReadFull
	if !filter.IsEmpty() || gitignore {
		filter.Gitignore = gitignore
		source, err = sparse.ReadSource(ctx, resolvedPath, filter)
		if err != nil {
			slog.Warn("reading the sparse tree's paths failed; reading the full tree", "error", err)
			source = core.GitSparseReadFull
		}
	}
	root = sparse.Root
	switch source {
	case core.GitSparseReadFull:
		return full, false, cache.Evaluate(ctx, full)
	case core.GitSparseReadOwn:
		files, err := sparse.ReadFiles(ctx, resolvedPath, filter)
		if err != nil {
			// The sparse tree's objects list couldn't be read: the full tree
			// serves the same read.
			slog.Warn("reading the sparse tree's objects failed; reading the full tree", "error", err)
			return full, false, cache.Evaluate(ctx, full)
		}
		if files == nil {
			// A sparse tree written before they listed their objects.
			return full, false, cache.Evaluate(ctx, full)
		}
		gitRef := ref.Self()
		if gitRef == nil {
			return full, false, fmt.Errorf("sparse files: workspace has no git ref")
		}
		repo, err := gitRepositoryWithoutHead(ctx, srv, gitRef.Repo)
		if err != nil {
			return full, false, fmt.Errorf("sparse files: %w", err)
		}
		root, err = core.LoadGitSparseFiles(ctx, srv, repo, files)
		if err != nil {
			return full, false, err
		}
		ownTree = true
		if onUse {
			return root, true, nil
		}
		// The read is made now, so failing to fetch its files is its failure.
		if err := cache.Evaluate(ctx, root); err != nil {
			return full, false, err
		}
	}
	if !isRoot {
		var sub dagql.ObjectResult[*core.Directory]
		if err := srv.Select(ctx, root, &sub, dagql.Selector{
			Field: "directory",
			Args:  []dagql.NamedInput{{Name: "path", Value: dagql.NewString(resolvedPath)}},
		}); err != nil {
			return full, false, err
		}
		if err := cache.Evaluate(ctx, sub); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return full, false, err
			}
			// The tree to copy from, this one or a tree of the read's own,
			// couldn't be had, as a tree held as another engine's record whose
			// content can't be fetched or made again can't: the full tree
			// serves the same read.
			slog.Warn("reading the sparse tree failed; reading the full tree", "path", resolvedPath, "error", err)
			return full, false, cache.Evaluate(ctx, full)
		}
	}
	return root, ownTree, nil
}

// resolveHostOverlayRootfs resolves a read against a host-backed overlay
// workspace: a sparse host.directory sync of just the requested paths, with the
// overlay's changeset applied on top. The overlay stores no full read root —
// materializing one would force the whole host tree to upload (see overlayEdit)
// — so reads stay as sparse as pristine host reads, at the cost of a cheap
// changeset apply per read. Reads reflect the host at read time plus the
// overlay's edits, matching pristine workspaces' per-call resolution.
func (s *workspaceSchema) resolveHostOverlayRootfs(
	ctx context.Context,
	srv *dagql.Server,
	ws *core.Workspace,
	changes dagql.ObjectResult[*core.Changeset],
	resolvedPath string,
	filter core.CopyFilter,
	gitignore bool,
) (inst dagql.ObjectResult[*core.Directory], _ error) {
	hostCtx, err := s.withWorkspaceHostReadContext(ctx, ws)
	if err != nil {
		return inst, err
	}
	absPath, err := pathutil.ResolvePathWithinRoot(".", ws.HostPath())
	if err != nil {
		return inst, err
	}

	// The host base is rooted at the workspace root (not resolvedPath) so the
	// changeset's root-relative paths line up; the filter is re-rooted to match.
	// The base only needs the requested paths: the changeset's diff layer carries
	// full content for touched paths, and whiteouts/modifications apply cleanly
	// onto a base that lacks them — exactly as building the delta root on an
	// empty base does. Keeping the base independent of the touched set also keeps
	// its cache identity stable across edits.
	args := []dagql.NamedInput{
		{Name: "path", Value: dagql.NewString(absPath)},
	}
	includes := rerootPatterns(resolvedPath, filter.Include)
	if len(includes) == 0 && resolvedPath != "." && resolvedPath != "" {
		// No include filter: request only the resolved subtree.
		subtree := strings.TrimSuffix(resolvedPath, "/")
		includes = []string{subtree, subtree + "/**"}
	}
	if len(includes) > 0 {
		arr := make(dagql.ArrayInput[dagql.String], len(includes))
		for i, p := range includes {
			arr[i] = dagql.String(p)
		}
		args = append(args, dagql.NamedInput{Name: "include", Value: arr})
	}
	if excludes := rerootPatterns(resolvedPath, filter.Exclude); len(excludes) > 0 {
		arr := make(dagql.ArrayInput[dagql.String], len(excludes))
		for i, p := range excludes {
			arr[i] = dagql.String(p)
		}
		args = append(args, dagql.NamedInput{Name: "exclude", Value: arr})
	}
	if gitignore {
		overrides, err := s.workspaceGitignoreOverrides(ctx, ws, changes.Self())
		if err != nil {
			return inst, err
		}
		if len(overrides) > 0 {
			data, err := json.Marshal(overrides)
			if err != nil {
				return inst, err
			}
			args = append(args, dagql.NamedInput{Name: "gitIgnoreOverrides", Value: dagql.NewString(string(data))})
		}
		args = append(args,
			dagql.NamedInput{Name: "gitignore", Value: dagql.NewBoolean(true)},
			dagql.NamedInput{Name: "gitIgnoreRoot", Value: dagql.NewString(ws.HostPath())},
		)
	}
	var base dagql.ObjectResult[*core.Directory]
	if err := srv.Select(hostCtx, srv.Root(), &base,
		dagql.Selector{Field: "host"},
		dagql.Selector{Field: "directory", Args: args},
	); err != nil {
		return inst, fmt.Errorf("workspace directory %q: %w", resolvedPath, err)
	}
	if len(filter.Include) > 0 && resolvedPath != "." && resolvedPath != "" {
		base, err = s.withHostDirectory(hostCtx, srv, ws, base, resolvedPath)
		if err != nil {
			return inst, fmt.Errorf("workspace directory %q: %w", resolvedPath, err)
		}
	}

	changesID, err := changes.ID()
	if err != nil {
		return inst, err
	}
	var merged dagql.ObjectResult[*core.Directory]
	if err := srv.Select(ctx, base, &merged, dagql.Selector{
		Field: "withChanges",
		Args:  []dagql.NamedInput{{Name: "changes", Value: dagql.NewID[*core.Changeset](changesID)}},
	}); err != nil {
		return inst, fmt.Errorf("workspace directory %q (overlay): %w", resolvedPath, err)
	}

	// Descend and re-apply the filter: the changeset applies at the workspace
	// root, so merged also contains touched paths outside the requested scope;
	// the descent plus filter trims them back out. The client applies effective
	// ignore rules before transfer; explicitly staged overlay files still win.
	return s.resolveRootfsFromDirectory(ctx, srv, ws, merged, resolvedPath, filter, false)
}

// withHostDirectory returns base, a filtered read of the workspace root from
// the host, with dirPath in it when dirPath is a directory on the host. The
// read holds only the files its filter selects and their parents, so a
// directory whose files it selects none of is missing from it, where the same
// read without edits, rooted at that directory, finds it empty.
func (s *workspaceSchema) withHostDirectory(
	ctx context.Context,
	srv *dagql.Server,
	ws *core.Workspace,
	base dagql.ObjectResult[*core.Directory],
	dirPath string,
) (dagql.ObjectResult[*core.Directory], error) {
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return base, err
	}
	bk, err := query.Engine(ctx)
	if err != nil {
		return base, fmt.Errorf("buildkit: %w", err)
	}
	statPath, err := pathutil.ResolvePathWithinRoot(dirPath, ws.HostPath())
	if err != nil {
		return base, err
	}
	_, stat, err := core.NewCallerStatFS(bk).Stat(ctx, statPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return base, nil
	case err != nil:
		return base, fmt.Errorf("stat host directory: %w", err)
	case stat.FileType != core.FileTypeDirectory:
		return base, nil
	}
	if err := srv.Select(ctx, base, &base, dagql.Selector{
		Field: "withNewDirectory",
		Args: []dagql.NamedInput{
			{Name: "path", Value: dagql.NewString(dirPath)},
			{Name: "permissions", Value: dagql.NewInt(stat.Permissions)},
		},
	}); err != nil {
		return base, fmt.Errorf("add host directory: %w", err)
	}
	return base, nil
}

func (s *workspaceSchema) workspaceGitignoreOverrides(ctx context.Context, ws *core.Workspace, changes *core.Changeset) (map[string]string, error) {
	paths, err := changes.ComputePaths(ctx)
	if err != nil {
		return nil, err
	}
	overrides := map[string]string{}
	for _, removed := range paths.AllRemoved {
		if path.Base(removed) == ".gitignore" {
			overrides[removed] = ""
		}
	}
	for _, changed := range slices.Concat(paths.Added, paths.Modified) {
		if path.Base(changed) != ".gitignore" {
			continue
		}
		data, err := s.workspaceReadMetadataFile(ctx, ws, changed)
		if err != nil {
			return nil, err
		}
		overrides[changed] = string(data)
	}

	return overrides, nil
}

// rerootPatterns prefixes filter patterns (relative to a resolved workspace
// path) with that path, producing workspace-root-relative patterns.
func rerootPatterns(resolvedPath string, patterns []string) []string {
	if len(patterns) == 0 {
		return nil
	}
	if resolvedPath == "." || resolvedPath == "" {
		return patterns
	}
	out := make([]string, len(patterns))
	for i, p := range patterns {
		out[i] = path.Join(resolvedPath, p)
	}
	return out
}

func workspaceRootfs(ws *core.Workspace) (dagql.ObjectResult[*core.Directory], error) {
	if ws == nil {
		return dagql.ObjectResult[*core.Directory]{}, fmt.Errorf("workspace is nil")
	}
	rootfs, ok := ws.SourceDirectory()
	if !ok || rootfs.Self() == nil {
		return rootfs, fmt.Errorf("workspace has no root filesystem")
	}
	return rootfs, nil
}

// gitWorkspaceLists returns the lists of paths and objects of a Git workspace
// with no edits, which answer questions of its tree without making the full
// checkout. They are for a read that runs: it is false where they can't
// answer, and the read goes to the full tree.
func gitWorkspaceLists(ctx context.Context, ws *core.Workspace) (*core.GitSparseLists, bool) {
	sparse, ok := ws.GitSparseTree()
	if !ok {
		return nil, false
	}
	return sparse.Lists(ctx)
}

// listedExistsFS answers whether a path exists from a Git workspace's lists
// where they decide it, and from its full tree where they don't.
type listedExistsFS struct {
	lists *core.GitSparseLists
	full  core.StatFS
}

func (fs *listedExistsFS) Stat(ctx context.Context, p string) (string, *core.Stat, error) {
	return fs.full.Stat(ctx, p)
}

func (fs *listedExistsFS) Exists(ctx context.Context, p string) (string, bool, error) {
	if exists, decided := fs.lists.PathExists(p); decided {
		return path.Dir(p), exists, nil
	}
	return core.StatFSExists(ctx, fs.full, p)
}

func (s *workspaceSchema) workspaceOverlayRootfs(ctx context.Context, ws *core.Workspace) (dagql.ObjectResult[*core.Directory], error) {
	if ws == nil {
		return dagql.ObjectResult[*core.Directory]{}, fmt.Errorf("workspace is required")
	}
	rootfs, ok := ws.SourceDirectory()
	if ok && rootfs.Self() != nil {
		return rootfs, nil
	}
	if ws.HostPath() == "" {
		return rootfs, fmt.Errorf("workspace has no root filesystem")
	}
	// Whole-tree unfiltered materialization. Callers that can reach a host-backed
	// workspace must intentionally require ignored content; engine-owned broad
	// reads should normally pass gitignore=true to resolveRootfs instead. For a
	// host overlay this resolves as full host + changeset via the overlay branch
	// in resolveRootfs; edits and diffs never come through here (see overlayEdit,
	// which keeps the changeset delta-native).
	return s.resolveRootfs(ctx, ws, ".", core.CopyFilter{}, false)
}

// filteredWorkspaceRootfs applies upload ignore rules only to host workspaces.
// Existing value and Git trees remain authoritative.
func (s *workspaceSchema) filteredWorkspaceRootfs(ctx context.Context, ws *core.Workspace) (dagql.ObjectResult[*core.Directory], error) {
	return s.resolveRootfs(ctx, ws, ".", core.CopyFilter{}, ws.ClientLocalBase())
}

func requireLocalWorkspace(ws *core.Workspace, operation string) error {
	if ws == nil {
		return fmt.Errorf("workspace is required")
	}
	if ws.HostPath() == "" {
		return fmt.Errorf("%s is local-only", operation)
	}
	return nil
}

func workspaceFilterWithDirectoryArgs(dirID *call.ID, filter core.CopyFilter, gitignore bool) []dagql.NamedInput {
	withDirArgs := []dagql.NamedInput{
		{Name: "path", Value: dagql.NewString("/")},
		{Name: "source", Value: dagql.NewID[*core.Directory](dirID)},
	}
	if len(filter.Include) > 0 {
		includes := make(dagql.ArrayInput[dagql.String], len(filter.Include))
		for i, p := range filter.Include {
			includes[i] = dagql.String(p)
		}
		withDirArgs = append(withDirArgs, dagql.NamedInput{Name: "include", Value: includes})
	}
	if len(filter.Exclude) > 0 {
		excludes := make(dagql.ArrayInput[dagql.String], len(filter.Exclude))
		for i, p := range filter.Exclude {
			excludes[i] = dagql.String(p)
		}
		withDirArgs = append(withDirArgs, dagql.NamedInput{Name: "exclude", Value: excludes})
	}
	if gitignore {
		withDirArgs = append(withDirArgs, dagql.NamedInput{Name: "gitignore", Value: dagql.NewBoolean(true)})
	}
	return withDirArgs
}

// workspaceReadCacheKey keys a read of a workspace (directory, file, glob,
// search, findUp, findRoots, git) by what decides it.
//
// A workspace with a content identity (see core.Workspace.ContentIdentity)
// holds everything such a read observes: its files, its cwd, its mounts and
// its edits. The read is keyed by that identity, the receiver's content
// digest, and its own arguments, so every client, session and engine making
// it shares one result, and it is kept past the session, as the workspace's
// artifact discovery is. Each module function call is a client of its own, so
// a module reading its workspace argument would otherwise read it again on
// every call.
//
// Any other workspace reads a client's host, whose files can change between
// clients and after an export (see invalidateExportedWorkspace), so its reads
// stay keyed per client, with the same input dagql.PerClientInput gives, and per
// read epoch of the workspace's client, so that a client that exported reads what
// it wrote.
func workspaceReadCacheKey[A any](ctx context.Context, parent dagql.ObjectResult[*core.Workspace], _ A, req *dagql.CallRequest) error {
	if !parent.Self().HasContentIdentity() {
		client, err := dagql.PerClientInput.Resolver(ctx, nil)
		if err != nil {
			return err
		}
		// A workspace whose client is gone can't be read. Its read says so.
		if hostCtx, err := core.WorkspaceClientContext(ctx, parent.Self()); err == nil {
			epoch, err := core.WorkspaceReadEpoch(hostCtx)
			if err != nil {
				return err
			}
			if epoch != "" {
				client = dagql.NewString(fmt.Sprintf("%s:exports=%s", client, epoch))
			}
		}
		return req.SetImplicitInput(ctx, dagql.PerClientInput.Name, client)
	}
	req.IsPersistable = true
	return nil
}

// workspaceFilesReadCacheKey keys a read like workspaceReadCacheKey, for a read
// whose result is a function of the files it reads (all but search, whose
// results come in the order ripgrep's parallel walk finds them).
//
// A Git workspace with no edits and no mounts reads only its commit's files,
// through its sparse tree, sparse files of its own or a tree that discards
// .git (see core.CloneWorkspaceGitTree), so such a read also follows from its
// inputs. Edits, mounts and a directory root can hold a tree that keeps .git,
// whose bytes can differ between runs.
func workspaceFilesReadCacheKey[A any](ctx context.Context, parent dagql.ObjectResult[*core.Workspace], args A, req *dagql.CallRequest) error {
	if err := workspaceReadCacheKey(ctx, parent, args, req); err != nil {
		return err
	}
	ws := parent.Self()
	if _, ok := ws.Source().(*core.WorkspaceSourceGitRef); ok {
		if _, mounted := ws.MountsDir(); !mounted {
			req.ResultCall.FollowsFromInputs = true
		}
	}
	return nil
}

// gitWorkspaceSparseTree is the sparse tree of a Git workspace whose reads come
// from its commit's files alone, as workspaceFilesReadCacheKey says: one with no
// edits and no mounts.
func gitWorkspaceSparseTree(ws *core.Workspace) (*core.GitSparseTree, bool) {
	if _, mounted := ws.MountsDir(); mounted {
		return nil, false
	}
	return ws.GitSparseTree()
}

// withManifestDigest names the call's result by the files its read selects
// (call.ExtraDigestLabelManifest), so that the same read at another commit
// finds it before anything runs.
func withManifestDigest(req *dagql.CallRequest, dgst digest.Digest) {
	req.ExtraDigests = append(req.ExtraDigests, call.ExtraDigest{
		Label:  call.ExtraDigestLabelManifest,
		Digest: dgst,
	})
}

// workspaceFileReadCacheKey keys a read of a file like
// workspaceFilesReadCacheKey, and also names a read of a Git workspace by the
// file it selects (core.GitSparseTree.FileDigest). A commit that doesn't change
// the file, or any attribute file that applies to it, reads what the commit
// before it did, so the call finds that result where it was read. A path the
// digest can't be made for runs as it does without one.
func workspaceFileReadCacheKey(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	args workspaceFileArgs,
	req *dagql.CallRequest,
) error {
	if err := workspaceFilesReadCacheKey(ctx, parent, args, req); err != nil {
		return err
	}
	ws := parent.Self()
	sparse, ok := gitWorkspaceSparseTree(ws)
	if !ok {
		return nil
	}
	// A path that escapes the workspace is the call's error to report.
	resolvedPath, err := resolveWorkspacePath(args.Path, ws.Cwd)
	if err != nil {
		return nil //nolint:nilerr // the call has no digest, and reports the error when it runs
	}
	if dgst, ok := sparse.FileDigest(ctx, resolvedPath); ok {
		withManifestDigest(req, dgst)
	}
	return nil
}

// repositoryReadDigest adds a Git workspace's repository to files, the name of
// the files a read selects, so that only a read of that repository finds the
// result. Every commit of the repository makes the same name.
func repositoryReadDigest(ctx context.Context, ws *core.Workspace, files digest.Digest) (digest.Digest, bool) {
	ref, ok := ws.SourceGitRef()
	if !ok || ref.Self() == nil {
		return "", false
	}
	repository, err := repositoryWithoutHeadDigest(ctx, ref.Self().Repo)
	if err != nil {
		slog.Warn("identifying the workspace's repository failed; the read isn't found by its files", "error", err)
		return "", false
	}
	return hashutil.HashStrings(files.String(), repository.String()), true
}

// repositoryWithoutHeadDigest identifies the repository a read's objects are
// fetched from (gitRepositoryWithoutHead), as its call names it: which
// repository that is, at any commit and on any engine, so that a read one
// engine made is found by another.
func repositoryWithoutHeadDigest(ctx context.Context, repo dagql.ObjectResult[*core.GitRepository]) (digest.Digest, error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return "", err
	}
	headless, err := gitRepositoryWithoutHead(ctx, srv, repo)
	if err != nil {
		return "", err
	}
	call, err := headless.ResultCall()
	if err != nil {
		return "", err
	}
	return call.ContentPreferredDigest(ctx)
}

// workspaceDirectoryReadCacheKey keys a read of a directory like
// workspaceFilesReadCacheKey, and also names a read of a Git workspace by the
// files it selects (core.GitSparseTree.CopyDigest and ViewDigest). A read that
// filters is a copy of those files, which another commit that holds the same
// ones makes the same. Without a gitignore filter it can be left unread
// (gitSparseReadRoot), to be fetched from its repository when it is used, so it
// is named by that repository too (repositoryReadDigest). An unfiltered read of
// a subdirectory is confined to its own root and named by its files unless a
// symlink or submodule is at, above or under it; a submodule's files are not in
// the lists, and directories with symlinks are still left to the full read. The
// root without a filter is the tree itself, and has no digest.
func workspaceDirectoryReadCacheKey(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	args workspaceDirectoryArgs,
	req *dagql.CallRequest,
) error {
	if err := workspaceFilesReadCacheKey(ctx, parent, args, req); err != nil {
		return err
	}
	ws := parent.Self()
	sparse, ok := gitWorkspaceSparseTree(ws)
	if !ok {
		return nil
	}
	// A path that escapes the workspace is the call's error to report.
	resolvedPath, err := resolveWorkspacePath(args.Path, ws.Cwd)
	if err != nil {
		return nil //nolint:nilerr // the call has no digest, and reports the error when it runs
	}
	var (
		dgst  digest.Digest
		found bool
	)
	switch {
	case !args.CopyFilter.IsEmpty() || args.Gitignore:
		dgst, found = sparse.CopyDigest(ctx, resolvedPath, args.CopyFilter, args.Gitignore)
		if found && !args.Gitignore {
			dgst, found = repositoryReadDigest(ctx, ws, dgst)
		}
	case resolvedPath != "." && resolvedPath != "":
		dgst, found = sparse.ViewDigest(ctx, resolvedPath)
	}
	if found {
		withManifestDigest(req, dgst)
	}
	return nil
}

func (s *workspaceSchema) directory(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	args workspaceDirectoryArgs,
) (inst dagql.ObjectResult[*core.Directory], _ error) {
	ws := parent.Self()
	// A module may only select parts of the read, so it isn't read until it
	// is used (core.GitSparseRead).
	return s.directoryAt(ctx, ws, ws.Cwd, args, true)
}

func (s *workspaceSchema) directoryAt(
	ctx context.Context,
	ws *core.Workspace,
	basePath string,
	args workspaceDirectoryArgs,
	onUse bool,
) (inst dagql.ObjectResult[*core.Directory], _ error) {
	resolvedPath, err := resolveWorkspacePath(args.Path, basePath)
	if err != nil {
		return inst, err
	}
	return s.resolveReadRootfs(ctx, ws, resolvedPath, args.CopyFilter, args.Gitignore, onUse)
}

type workspaceFileArgs struct {
	Path string
}

func (s *workspaceSchema) file(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	args workspaceFileArgs,
) (inst dagql.Result[*core.File], _ error) {
	ws := parent.Self()
	return s.fileAt(ctx, ws, ws.Cwd, args)
}

func (s *workspaceSchema) fileAt(
	ctx context.Context,
	ws *core.Workspace,
	basePath string,
	args workspaceFileArgs,
) (inst dagql.Result[*core.File], _ error) {
	resolvedPath, err := resolveWorkspacePath(args.Path, basePath)
	if err != nil {
		return inst, err
	}
	parentDir := filepath.Dir(resolvedPath)
	basename := filepath.Base(resolvedPath)

	dir, err := s.resolveReadRootfs(ctx, ws, parentDir, core.CopyFilter{
		Include: []string{basename},
	}, false, false)
	if err != nil {
		return inst, fmt.Errorf("workspace file %q: %w", args.Path, err)
	}

	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	if err := srv.Select(ctx, dir, &inst,
		dagql.Selector{
			Field: "file",
			Args:  []dagql.NamedInput{{Name: "path", Value: dagql.NewString(basename)}},
		},
	); err != nil {
		return inst, fmt.Errorf("workspace file %q: %w", args.Path, err)
	}

	return inst, nil
}

func (s *workspaceSchema) withNewFile(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	args WithNewFileArgs,
) (dagql.ObjectResult[*core.Workspace], error) {
	resolvedPath, err := resolveWorkspacePath(args.Path, parent.Self().Cwd)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	return s.pathEdit(ctx, parent, resolvedPath, nil, func(base dagql.ObjectResult[*core.Directory]) (dagql.ObjectResult[*core.Directory], error) {
		var updated dagql.ObjectResult[*core.Directory]
		err := srv.Select(ctx, base, &updated, dagql.Selector{
			Field: "withNewFile",
			Args: []dagql.NamedInput{
				{Name: "path", Value: dagql.NewString(resolvedPath)},
				{Name: "contents", Value: dagql.NewString(args.Contents)},
				{Name: "permissions", Value: dagql.NewInt(args.Permissions)},
			},
		})
		return updated, err
	})
}

type workspaceWithFileArgs struct {
	Path        string
	Source      core.FileID
	Permissions dagql.Optional[dagql.Int]
}

func (s *workspaceSchema) withFile(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	args workspaceWithFileArgs,
) (dagql.ObjectResult[*core.Workspace], error) {
	resolvedPath, err := resolveWorkspacePath(args.Path, parent.Self().Cwd)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	sourceID, err := args.Source.ID()
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	return s.pathEdit(ctx, parent, resolvedPath, nil, func(base dagql.ObjectResult[*core.Directory]) (dagql.ObjectResult[*core.Directory], error) {
		selectorArgs := []dagql.NamedInput{
			{Name: "path", Value: dagql.NewString(resolvedPath)},
			{Name: "source", Value: dagql.NewID[*core.File](sourceID)},
		}
		if args.Permissions.Valid {
			selectorArgs = append(selectorArgs, dagql.NamedInput{Name: "permissions", Value: args.Permissions.Value})
		}
		var updated dagql.ObjectResult[*core.Directory]
		err := srv.Select(ctx, base, &updated, dagql.Selector{
			Field: "withFile",
			Args:  selectorArgs,
		})
		return updated, err
	})
}

type workspaceSearchArgs struct {
	core.SearchOpts
	Paths []string `default:"[]"`
	Globs []string `default:"[]"`
}

func (s *workspaceSchema) search(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	args workspaceSearchArgs,
) (dagql.Array[*core.SearchResult], error) {
	ws := parent.Self()

	// Mounted content lives in the mounts tree, never in the source rootfs or
	// on the host, and ripgrep hard-errors on path operands that don't exist.
	// So explicit paths that resolve to mounted content are withheld from the
	// source-side searches — the mounts-side search below covers them via
	// post-filter — and when every requested path is mount-covered the source
	// side is skipped entirely.
	sourcePaths, searchSource, err := s.searchSourcePaths(ctx, ws, args.Paths)
	if err != nil {
		return nil, fmt.Errorf("search: %w", err)
	}
	sourceArgs := args
	sourceArgs.Paths = sourcePaths

	var results []*core.SearchResult
	switch {
	case !searchSource:
		// Every requested path is covered by mounts: results come solely from
		// the mounts tree below.
	case ws.HostPath() == "":
		// No host boundary: search the workspace's in-engine root filesystem.
		// Overlay edits are already visible here: value/git overlays surface
		// the changeset's after-tree as the source directory.
		rootfs, err := workspaceRootfs(ws)
		if err != nil {
			return nil, err
		}
		opts := sourceArgs.SearchOpts
		if len(ws.MountPoints()) > 0 {
			// What the mounts shadow is dropped from the merge below: drop it
			// as it's read, so it counts against neither the limit nor the
			// budget.
			opts.KeepPath = func(p string) bool { return !ws.MountedPath(path.Clean(p)) }
		}
		results, err = rootfs.Self().Search(ctx, rootfs, opts, false, sourceArgs.Paths, sourceArgs.Globs)
		if err != nil {
			return nil, fmt.Errorf("search: %w", err)
		}
	default:
		results, err = s.searchHost(ctx, ws, sourceArgs)
		if err != nil {
			return nil, fmt.Errorf("search: %w", err)
		}
	}

	// The overlay may be the only source for every requested path.
	if _, ok := ws.OverlayChanges(); ok && ws.ClientLocalBase() {
		overlayResults, err := s.overlaySearchResults(ctx, ws, args)
		if err != nil {
			return nil, fmt.Errorf("search: %w", err)
		}
		results = mergeSearchResults(results, overlayResults, ws.OverlayPathTouched, args.Limit)
	}

	// Mounted content is readable through the normal workspace file tools, so
	// it is searchable too: the mounts tree's results win at and under mount
	// points, mirroring resolveReadRootfs's shadowing, and explicit search
	// paths under mounts — withheld from the source side above — are honored
	// here via searchDirectoryTree's post-filter.
	if mounts, ok := ws.MountsDir(); ok && searchReachesMounts(ws, args.Paths) {
		mountResults, err := searchDirectoryTree(ctx, mounts, args)
		if err != nil {
			return nil, fmt.Errorf("search: mounts: %w", err)
		}
		results = mergeSearchResults(results, mountResults, ws.MountedPath, args.Limit)
	}
	// Each side kept within the budget; together they must too.
	if maxResults := ripgrep.DefaultMaxResults; args.Limit == nil && len(results) > maxResults {
		unit := "lines"
		if args.FilesOnly {
			unit = "files"
		}
		return nil, fmt.Errorf("search: %w", &ripgrep.BudgetError{Unit: unit, MaxResults: maxResults})
	}

	core.EmitSearchResults(ctx, results, args.FilesOnly)
	return dagql.Array[*core.SearchResult](results), nil
}

// searchReachesMounts reports whether a search of the given paths (none: the
// whole workspace) covers any mounted content.
func searchReachesMounts(ws *core.Workspace, paths []string) bool {
	if len(paths) == 0 {
		return true
	}
	for _, p := range paths {
		scope := cleanSearchScope(p)
		if ws.MountedPath(scope) || ws.HasMountsUnder(scope) {
			return true
		}
	}
	return false
}

// searchSourcePaths filters explicit search paths down to the operands the
// source-side search (rootfs or host) can safely receive. Mounted content
// exists only in the mounts tree, and ripgrep hard-errors on missing path
// operands, so:
//
//   - a path at or under a mount point is always dropped: the mounts-side
//     search covers it via searchDirectoryTree's post-filter;
//   - a path that is a strict ancestor of a mount point is dropped when the
//     source doesn't have it — mounts materialize their own parents, so the
//     path can exist in the workspace view through the mount alone.
//
// Host overlay edits also shadow the base. Their explicit paths are dropped,
// and ancestors created only by the overlay are omitted from the host search.
// Paths uninvolved with mounts or overlays pass through untouched, so a genuinely
// nonexistent path still errors like today. The boolean reports whether the
// source-side search should run at all: false when the caller scoped the
// search entirely to mounted or host-overlay content.
func (s *workspaceSchema) searchSourcePaths(
	ctx context.Context,
	ws *core.Workspace,
	paths []string,
) ([]string, bool, error) {
	if len(paths) == 0 {
		return nil, true, nil
	}
	hostOverlay := ws.ClientLocalBase() && len(ws.OverlayTouchedPaths()) > 0
	sourcePaths := make([]string, 0, len(paths))
	for _, p := range paths {
		scope := cleanSearchScope(p)
		if ws.MountedPath(scope) {
			continue
		}
		overlayUnder := false
		if hostOverlay {
			if ws.OverlayPathTouched(scope) {
				continue
			}
			for _, touched := range ws.OverlayTouchedPaths() {
				if scope == "." || strings.HasPrefix(cleanSearchScope(touched), scope+"/") {
					overlayUnder = true
					break
				}
			}
		}
		if ws.HasMountsUnder(scope) || overlayUnder {
			exists, err := s.workspaceBasePathExists(ctx, ws, scope)
			if err != nil {
				return nil, false, err
			}
			if !exists {
				continue
			}
		}
		sourcePaths = append(sourcePaths, p)
	}
	return sourcePaths, len(sourcePaths) > 0, nil
}

// searchHost runs the search client-side against the workspace's host path
// and converts the results, without emitting them to span stdio.
func (s *workspaceSchema) searchHost(
	ctx context.Context,
	ws *core.Workspace,
	args workspaceSearchArgs,
) ([]*core.SearchResult, error) {
	ctx, err := s.withWorkspaceClientContext(ctx, ws)
	if err != nil {
		return nil, err
	}

	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}
	bk, err := query.Engine(ctx)
	if err != nil {
		return nil, fmt.Errorf("buildkit: %w", err)
	}

	localResults, err := bk.SearchCallerHostPath(ctx, ws.HostPath(), &engine.LocalSearchOpts{
		Pattern:     args.Pattern,
		Literal:     args.Literal,
		Multiline:   args.Multiline,
		Dotall:      args.Dotall,
		Insensitive: args.Insensitive,
		SkipIgnored: args.SkipIgnored,
		SkipHidden:  args.SkipHidden,
		FilesOnly:   args.FilesOnly,
		Limit:       args.Limit,
		Paths:       args.Paths,
		Globs:       args.Globs,
	})
	if err != nil {
		return nil, err
	}

	results := make([]*core.SearchResult, len(localResults))
	for i, lr := range localResults {
		result := &core.SearchResult{
			FilePath:       lr.FilePath,
			LineNumber:     lr.LineNumber,
			AbsoluteOffset: lr.AbsoluteOffset,
			MatchedLines:   lr.MatchedLines,
		}
		for _, sm := range lr.Submatches {
			result.Submatches = append(result.Submatches, &core.SearchSubmatch{
				Text:  sm.Text,
				Start: sm.Start,
				End:   sm.End,
			})
		}
		results[i] = result
	}
	return results, nil
}

// overlaySearchResults searches the overlay's delta root — the accumulated
// edits applied to an empty base, which holds the full after-state of every
// touched path.
func (s *workspaceSchema) overlaySearchResults(
	ctx context.Context,
	ws *core.Workspace,
	args workspaceSearchArgs,
) ([]*core.SearchResult, error) {
	delta, ok := ws.OverlayDeltaRoot()
	if !ok || delta.Self() == nil {
		return nil, nil
	}
	results, err := searchDirectoryTree(ctx, delta, args)
	if err != nil {
		return nil, fmt.Errorf("overlay: %w", err)
	}
	return results, nil
}

// searchDirectoryTree runs the search against a sparse in-engine tree (the
// overlay's delta root or the mounts tree). The tree lacks paths that only
// exist elsewhere in the workspace, so explicit search paths are applied as a
// filter of ripgrep's results instead of being passed to it (it errors on
// missing path operands). The filter applies as they are read, before they
// count against the limit and the search's budgets, so a large tree outside
// the requested paths neither crowds them out nor fails the search.
//
// The limit applies to this side as it does to the source side. This side's
// results win the merge (none of them is dropped by it), so capping them at
// limit still leaves the merge as many results as the limit allows when this
// side has that many. Which ones, like a limited ripgrep search's, depends on
// the order ripgrep finds them in.
func searchDirectoryTree(
	ctx context.Context,
	tree dagql.ObjectResult[*core.Directory],
	args workspaceSearchArgs,
) ([]*core.SearchResult, error) {
	opts := args.SearchOpts
	if len(args.Paths) > 0 {
		opts.KeepPath = func(p string) bool {
			return searchPathInScopes(p, args.Paths)
		}
	}
	return tree.Self().Search(ctx, tree, opts, false, nil, args.Globs)
}

// mergeSearchResults combines two sides of a workspace search with per-file
// replacement: the second side's view wins for every path the predicate
// claims (an overlay's touched paths, a mount's shadowed paths), so replaced
// files don't surface stale lines and removed files drop out entirely. The
// merged set is sorted for determinism and capped at limit when set.
func mergeSearchResults(
	base, winning []*core.SearchResult,
	claimed func(string) bool,
	limit *int,
) []*core.SearchResult {
	merged := make([]*core.SearchResult, 0, len(base)+len(winning))
	for _, r := range base {
		if !claimed(r.FilePath) {
			merged = append(merged, r)
		}
	}
	merged = append(merged, winning...)
	sort.SliceStable(merged, func(i, j int) bool {
		if merged[i].FilePath != merged[j].FilePath {
			return merged[i].FilePath < merged[j].FilePath
		}
		return merged[i].LineNumber < merged[j].LineNumber
	})
	if limit != nil && *limit >= 0 && len(merged) > *limit {
		merged = merged[:*limit]
	}
	return merged
}

// cleanSearchScope normalizes a caller-supplied search path to the
// workspace-root-relative form used for scope comparisons.
func cleanSearchScope(scope string) string {
	return path.Clean(strings.TrimPrefix(filepath.ToSlash(scope), "/"))
}

// searchPathInScopes reports whether a result path falls under any of the
// requested search paths (matching a file itself or anything beneath a
// directory).
func searchPathInScopes(filePath string, scopes []string) bool {
	fp := path.Clean(filepath.ToSlash(filePath))
	for _, scope := range scopes {
		sc := cleanSearchScope(scope)
		if sc == "." || fp == sc || strings.HasPrefix(fp, sc+"/") {
			return true
		}
	}
	return false
}

type workspaceGlobArgs struct {
	Pattern string
}

func (s *workspaceSchema) glob(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	args workspaceGlobArgs,
) (dagql.Array[dagql.String], error) {
	ws := parent.Self()

	var matches []string
	if ws.HostPath() != "" {
		// Glob as the workspace's client, under its read epoch, so every
		// caller shares the client's walk, as host directory reads do.
		hostCtx, err := s.withWorkspaceHostReadContext(ctx, ws)
		if err != nil {
			return nil, err
		}
		srv, err := core.CurrentDagqlServer(ctx)
		if err != nil {
			return nil, err
		}
		// Select the list itself and read its payload: a slice destination
		// would make a cached result of every match.
		var list dagql.AnyResult
		if err := srv.Select(hostCtx, srv.Root(), &list,
			dagql.Selector{Field: "host"},
			dagql.Selector{Field: "__glob", Args: []dagql.NamedInput{
				{Name: "path", Value: dagql.NewString(ws.HostPath())},
				{Name: "pattern", Value: dagql.NewString(args.Pattern)},
			}},
		); err != nil {
			return nil, fmt.Errorf("glob: %w", err)
		}
		hostMatches, ok := list.Unwrap().(dagql.Enumerable)
		if !ok {
			return nil, fmt.Errorf("glob: unexpected %T", list.Unwrap())
		}
		for nth := 1; nth <= hostMatches.Len(); nth++ {
			value, err := hostMatches.Nth(nth)
			if err != nil {
				return nil, fmt.Errorf("glob: %w", err)
			}
			match, ok := dagql.UnwrapAs[dagql.String](value)
			if !ok {
				return nil, fmt.Errorf("glob: unexpected %T", value)
			}
			matches = append(matches, match.String())
		}
		if _, ok := ws.OverlayChanges(); ok && ws.ClientLocalBase() {
			overlayMatches, err := s.overlayGlobMatches(ctx, ws, args.Pattern)
			if err != nil {
				return nil, fmt.Errorf("glob: %w", err)
			}
			matches = mergeGlobMatches(matches, overlayMatches, ws.OverlayPathTouched)
		}
	} else {
		listed := false
		if lists, ok := gitWorkspaceLists(ctx, ws); ok {
			matches, listed = lists.Glob(ctx, args.Pattern)
		}
		if !listed {
			rootfs, err := workspaceRootfs(ws)
			if err != nil {
				return nil, err
			}
			matches, err = globDirectoryTree(ctx, rootfs, args.Pattern)
			if err != nil {
				return nil, fmt.Errorf("glob: %w", err)
			}
		}
	}

	// Mounted content is readable through the normal workspace file tools, so
	// it is globbable too: the mounts tree's matches win at and under mount
	// points, mirroring resolveReadRootfs's shadowing.
	if mounts, ok := ws.MountsDir(); ok {
		mountMatches, err := globDirectoryTree(ctx, mounts, args.Pattern)
		if err != nil {
			return nil, fmt.Errorf("glob: mounts: %w", err)
		}
		matches = mergeGlobMatches(matches, mountMatches, ws.MountedPath)
	}

	return dagql.NewStringArray(matches...), nil
}

// overlayGlobMatches runs the glob against the overlay's delta root — the
// accumulated edits applied to an empty base, which holds the full
// after-state of every touched path.
func (s *workspaceSchema) overlayGlobMatches(
	ctx context.Context,
	ws *core.Workspace,
	pattern string,
) ([]string, error) {
	delta, ok := ws.OverlayDeltaRoot()
	if !ok || delta.Self() == nil {
		return nil, nil
	}
	matches, err := globDirectoryTree(ctx, delta, pattern)
	if err != nil {
		return nil, fmt.Errorf("overlay: %w", err)
	}
	return matches, nil
}

// globDirectoryTree runs a glob against an in-engine directory tree (the
// workspace rootfs, the overlay's delta root, or the mounts tree).
func globDirectoryTree(
	ctx context.Context,
	tree dagql.ObjectResult[*core.Directory],
	pattern string,
) ([]string, error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, err
	}
	var matches dagql.Array[dagql.String]
	if err := srv.Select(ctx, tree, &matches, dagql.Selector{
		Field: "glob",
		Args: []dagql.NamedInput{
			{Name: "pattern", Value: dagql.NewString(pattern)},
		},
	}); err != nil {
		return nil, err
	}
	out := make([]string, len(matches))
	for i, m := range matches {
		out[i] = string(m)
	}
	return out, nil
}

// mergeGlobMatches combines two sides of a workspace glob with per-path
// replacement: the second side's view wins for every path the predicate
// claims (an overlay's touched paths, a mount's shadowed paths), so removed
// paths drop out and added ones come from the winning tree. Parent
// directories that exist in both trees dedup to the base's entry. The merged
// set is sorted for determinism.
func mergeGlobMatches(base, winning []string, claimed func(string) bool) []string {
	seen := make(map[string]bool, len(base)+len(winning))
	merged := make([]string, 0, len(base)+len(winning))
	add := func(m string) {
		key := path.Clean(filepath.ToSlash(m))
		if !seen[key] {
			seen[key] = true
			merged = append(merged, m)
		}
	}
	for _, m := range base {
		if claimed(m) {
			continue
		}
		add(m)
	}
	for _, m := range winning {
		add(m)
	}
	sort.Strings(merged)
	return merged
}

type workspaceWriteDirectoryArgs struct {
	Path   string
	Source core.DirectoryID
}

func (s *workspaceSchema) withNewDirectory(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	args workspaceWriteDirectoryArgs,
) (dagql.ObjectResult[*core.Workspace], error) {
	resolvedPath, err := resolveWorkspacePath(args.Path, parent.Self().Cwd)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	sourceID, err := args.Source.ID()
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	return s.pathEdit(ctx, parent, resolvedPath, nil, func(base dagql.ObjectResult[*core.Directory]) (dagql.ObjectResult[*core.Directory], error) {
		// Clearing first is what lets both overlay branches share this edit:
		// an edit that ignores whatever the base holds at the path reads the
		// same on a full read root as on a host overlay's delta root.
		cleared, err := clearedForWrite(ctx, srv, base, resolvedPath)
		if err != nil {
			return cleared, err
		}
		var updated dagql.ObjectResult[*core.Directory]
		err = srv.Select(ctx, cleared, &updated, dagql.Selector{
			Field: "withDirectory",
			Args: []dagql.NamedInput{
				{Name: "path", Value: dagql.NewString(resolvedPath)},
				{Name: "source", Value: dagql.NewID[*core.Directory](sourceID)},
			},
		})
		return updated, err
	})
}

func (s *workspaceSchema) withDirectory(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	args workspaceWriteDirectoryArgs,
) (dagql.ObjectResult[*core.Workspace], error) {
	resolvedPath, err := resolveWorkspacePath(args.Path, parent.Self().Cwd)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	sourceID, err := args.Source.ID()
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	// The edit layers onto what the path already holds, so the base has to
	// carry it — see overlayEdit's readsExisting.
	return s.pathEdit(ctx, parent, resolvedPath, []string{resolvedPath}, func(base dagql.ObjectResult[*core.Directory]) (dagql.ObjectResult[*core.Directory], error) {
		var updated dagql.ObjectResult[*core.Directory]
		err := srv.Select(ctx, base, &updated, dagql.Selector{
			Field: "withDirectory",
			Args: []dagql.NamedInput{
				{Name: "path", Value: dagql.NewString(resolvedPath)},
				{Name: "source", Value: dagql.NewID[*core.Directory](sourceID)},
			},
		})
		return updated, err
	})
}

// clearedForWrite returns base holding nothing at path, ready for a write that
// replaces what was there. Clearing the workspace root starts from an empty
// directory instead: Directory.withoutDirectory removes the path itself, which
// at the root is the tree rather than its contents.
func clearedForWrite(
	ctx context.Context,
	srv *dagql.Server,
	base dagql.ObjectResult[*core.Directory],
	resolvedPath string,
) (dagql.ObjectResult[*core.Directory], error) {
	var cleared dagql.ObjectResult[*core.Directory]
	if resolvedPath == "." {
		err := srv.Select(ctx, srv.Root(), &cleared, dagql.Selector{Field: "directory"})
		return cleared, err
	}
	err := srv.Select(ctx, base, &cleared, dagql.Selector{
		Field: "withoutDirectory",
		Args:  []dagql.NamedInput{{Name: "path", Value: dagql.NewString(resolvedPath)}},
	})
	return cleared, err
}

type workspaceWithoutFileArgs struct {
	Path string
}

//nolint:dupl // symmetric with (*workspaceSchema).withoutDirectory; sharing hides the file vs directory semantic
func (s *workspaceSchema) withoutFile(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	args workspaceWithoutFileArgs,
) (dagql.ObjectResult[*core.Workspace], error) {
	resolvedPath, err := resolveWorkspacePath(args.Path, parent.Self().Cwd)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	if err := guardMountPointRemoval(parent.Self(), resolvedPath); err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	return s.pathEdit(ctx, parent, resolvedPath, nil, func(base dagql.ObjectResult[*core.Directory]) (dagql.ObjectResult[*core.Directory], error) {
		var updated dagql.ObjectResult[*core.Directory]
		err := srv.Select(ctx, base, &updated, dagql.Selector{
			Field: "withoutFile",
			Args: []dagql.NamedInput{
				{Name: "path", Value: dagql.NewString(resolvedPath)},
			},
		})
		return updated, err
	})
}

type workspaceWithoutFilesArgs struct {
	Paths []string
}

// withoutFiles is withoutFile for many paths in one step, as
// Directory.withoutFiles is for a directory. Paths in a mount are removed
// from the mounts tree, the rest from the overlay.
func (s *workspaceSchema) withoutFiles(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	args workspaceWithoutFilesArgs,
) (dagql.ObjectResult[*core.Workspace], error) {
	ws := parent.Self()
	var rootPaths, mountPaths []string
	for _, p := range args.Paths {
		resolvedPath, err := resolveWorkspacePath(p, ws.Cwd)
		if err != nil {
			return dagql.ObjectResult[*core.Workspace]{}, err
		}
		if err := guardMountPointRemoval(ws, resolvedPath); err != nil {
			return dagql.ObjectResult[*core.Workspace]{}, err
		}
		if ws.MountedPath(resolvedPath) {
			mountPaths = append(mountPaths, resolvedPath)
		} else {
			rootPaths = append(rootPaths, resolvedPath)
		}
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	removeFiles := func(paths []string) func(dagql.ObjectResult[*core.Directory]) (dagql.ObjectResult[*core.Directory], error) {
		pathInputs := dagql.ArrayInput[dagql.String](dagql.NewStringArray(paths...))
		return func(base dagql.ObjectResult[*core.Directory]) (dagql.ObjectResult[*core.Directory], error) {
			var updated dagql.ObjectResult[*core.Directory]
			err := srv.Select(ctx, base, &updated, dagql.Selector{
				Field: "withoutFiles",
				Args: []dagql.NamedInput{
					{Name: "paths", Value: pathInputs},
				},
			})
			return updated, err
		}
	}
	var mutate func(*core.Workspace)
	if len(mountPaths) > 0 {
		newMounts, err := editMounts(ws, removeFiles(mountPaths))
		if err != nil {
			return dagql.ObjectResult[*core.Workspace]{}, err
		}
		if len(rootPaths) == 0 {
			return dagql.NewObjectResultForCurrentCall(ctx, srv, ws.WithMountsDir(newMounts))
		}
		mutate = withMountsDirMutation(newMounts)
	}
	return s.overlayEdit(ctx, parent, rootPaths, nil, removeFiles(rootPaths), mutate)
}

type workspaceWithoutDirectoryArgs struct {
	Path string
}

//nolint:dupl // symmetric with (*workspaceSchema).withoutFile; sharing hides the directory vs file semantic
func (s *workspaceSchema) withoutDirectory(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	args workspaceWithoutDirectoryArgs,
) (dagql.ObjectResult[*core.Workspace], error) {
	resolvedPath, err := resolveWorkspacePath(args.Path, parent.Self().Cwd)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	if err := guardMountPointRemoval(parent.Self(), resolvedPath); err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	return s.pathEdit(ctx, parent, resolvedPath, nil, func(base dagql.ObjectResult[*core.Directory]) (dagql.ObjectResult[*core.Directory], error) {
		var updated dagql.ObjectResult[*core.Directory]
		err := srv.Select(ctx, base, &updated, dagql.Selector{
			Field: "withoutDirectory",
			Args: []dagql.NamedInput{
				{Name: "path", Value: dagql.NewString(resolvedPath)},
			},
		})
		return updated, err
	})
}

func (s *workspaceSchema) withChanges(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	args withChangesArgs,
) (dagql.ObjectResult[*core.Workspace], error) {
	return s.applyChangeset(ctx, parent, args.Changes, nil)
}

// applyChangeset overlays a changeset onto the workspace, optionally mutating
// the resulting workspace value.
//
// What the changeset changes in a mount goes to the mounts tree, the rest to
// the overlay. A changeset entirely within mounts applies to the mounts tree
// as is. One spanning both is split by restricting both of its sides to, or
// excluding them from, the mount points: copies of both trees, paid only by a
// changeset that crosses the boundary.
func (s *workspaceSchema) applyChangeset(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	changes dagql.ID[*core.Changeset],
	mutate func(*core.Workspace),
) (dagql.ObjectResult[*core.Workspace], error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	changesID, err := changes.ID()
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	changesObj, err := changes.Load(ctx, srv)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	ws := parent.Self()
	touched, err := changesetTouchedPaths(ctx, changesObj.Self())
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	if len(ws.MountPoints()) > 0 {
		split, err := splitChangesetAtMounts(ctx, ws, changesObj.Self())
		if err != nil {
			return dagql.ObjectResult[*core.Workspace]{}, err
		}
		if split.inMounts {
			mountChanges := changesObj
			if split.inRoot {
				mountChanges, err = filteredChangeset(ctx, srv, changesObj, core.CopyFilter{
					Include: mountPointPatterns(ws.MountPoints()),
				})
				if err != nil {
					return dagql.ObjectResult[*core.Workspace]{}, err
				}
			}
			mountChangesID, err := mountChanges.ID()
			if err != nil {
				return dagql.ObjectResult[*core.Workspace]{}, err
			}
			newMounts, err := editMounts(ws, func(mounts dagql.ObjectResult[*core.Directory]) (dagql.ObjectResult[*core.Directory], error) {
				var updated dagql.ObjectResult[*core.Directory]
				err := srv.Select(ctx, mounts, &updated, dagql.Selector{
					Field: "withChanges",
					Args: []dagql.NamedInput{
						{Name: "changes", Value: dagql.NewID[*core.Changeset](mountChangesID)},
					},
				})
				return updated, err
			})
			if err != nil {
				return dagql.ObjectResult[*core.Workspace]{}, err
			}
			if !split.inRoot {
				newWS := ws.WithMountsDir(newMounts)
				if mutate != nil {
					mutate(newWS)
				}
				return dagql.NewObjectResultForCurrentCall(ctx, srv, newWS)
			}
			rootChanges, err := filteredChangeset(ctx, srv, changesObj, core.CopyFilter{
				Exclude: mountPointPatterns(ws.MountPoints()),
			})
			if err != nil {
				return dagql.ObjectResult[*core.Workspace]{}, err
			}
			if changesID, err = rootChanges.ID(); err != nil {
				return dagql.ObjectResult[*core.Workspace]{}, err
			}
			touched = slices.DeleteFunc(touched, ws.MountedPath)
			mutate = chainMutations(withMountsDirMutation(newMounts), mutate)
		}
	}
	return s.overlayEdit(ctx, parent, touched, nil, func(base dagql.ObjectResult[*core.Directory]) (dagql.ObjectResult[*core.Directory], error) {
		var updated dagql.ObjectResult[*core.Directory]
		err := srv.Select(ctx, base, &updated, dagql.Selector{
			Field: "withChanges",
			Args: []dagql.NamedInput{
				{Name: "changes", Value: dagql.NewID[*core.Changeset](changesID)},
			},
		})
		return updated, err
	}, mutate)
}

type workspaceWithPatchFileArgs struct {
	Patch      core.FileID
	OnConflict core.PatchConflict `default:"FAIL"`
}

// withPatchFile applies a Git patch at the workspace root. It is how an
// agent's changesets are recorded (see core.MCP.applyChangeset): the patch is
// rendered against the workspace itself (core.Changeset.RenderPatchOnto), so
// the overlay's recipe is the prior workspace plus the patch rather than the
// producer of the changeset, and applying it compares no trees.
//
// A host-backed workspace's overlay holds just its edits (see overlayEdit),
// so the patch applies to those, with the host's content at the paths the
// patch reads from (what it modifies, deletes, or renames or copies from)
// seeded in first. Those paths come from the patch's own headers. What the
// overlay does not hold, `git apply` cannot see, so two of its checks on the
// tree are made against the host instead: a path the patch creates must not
// exist yet (refuseExistingCreates), and a directory the patch empties is
// removed only if the host holds nothing else in it (restorePrunedParents).
//
// A patch section for a path in a mount applies to the mounts tree instead:
// the patch is split by section, and each part applies to its own tree. A
// section that renames or copies across a mount boundary, or deletes a mount
// point itself, is refused.
func (s *workspaceSchema) withPatchFile(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	args workspaceWithPatchFileArgs,
) (dagql.ObjectResult[*core.Workspace], error) {
	ws := parent.Self()
	host := ws.HostPath() != "" && ws.ClientLocalBase()
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	patchID, err := args.Patch.ID()
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	var (
		paths  patchedWorkspacePaths
		mutate func(*core.Workspace)
	)
	if host || len(ws.MountPoints()) > 0 {
		// Otherwise an in-engine workspace needs no paths, so the patch is
		// not read at all.
		patch, err := args.Patch.Load(ctx, srv)
		if err != nil {
			return dagql.ObjectResult[*core.Workspace]{}, err
		}
		contents, err := patch.Self().Contents(ctx, patch, nil, nil)
		if err != nil {
			return dagql.ObjectResult[*core.Workspace]{}, fmt.Errorf("read patch: %w", err)
		}
		sections, err := core.ParsePatchSections(contents)
		if err != nil {
			return dagql.ObjectResult[*core.Workspace]{}, fmt.Errorf("parse patch: %w", err)
		}
		rootSections, mountSections, err := splitPatchAtMounts(ws, sections)
		if err != nil {
			return dagql.ObjectResult[*core.Workspace]{}, err
		}
		if len(mountSections) > 0 {
			mountPatchID := patchID
			if len(rootSections) > 0 {
				if mountPatchID, err = patchBlob(ctx, srv, mountSections); err != nil {
					return dagql.ObjectResult[*core.Workspace]{}, err
				}
			}
			newMounts, err := editMounts(ws, func(mounts dagql.ObjectResult[*core.Directory]) (dagql.ObjectResult[*core.Directory], error) {
				var patched dagql.ObjectResult[*core.Directory]
				err := srv.Select(ctx, mounts, &patched, dagql.Selector{
					Field: "withPatchFile",
					Args: []dagql.NamedInput{
						{Name: "patch", Value: dagql.NewID[*core.File](mountPatchID)},
						{Name: "onConflict", Value: args.OnConflict},
					},
				})
				return patched, err
			})
			if err != nil {
				return dagql.ObjectResult[*core.Workspace]{}, err
			}
			if len(rootSections) == 0 {
				return dagql.NewObjectResultForCurrentCall(ctx, srv, ws.WithMountsDir(newMounts))
			}
			if patchID, err = patchBlob(ctx, srv, rootSections); err != nil {
				return dagql.ObjectResult[*core.Workspace]{}, err
			}
			mutate = withMountsDirMutation(newMounts)
		}
		if host {
			paths = patchWorkspacePaths(rootSections)
		}
	}
	// Every path the overlay's delta root has the final say on once the
	// patch is in.
	touchedAll := unionPaths(ws.OverlayTouchedPaths(), paths.touched)
	var emptied []string
	return s.overlayEditWithHost(ctx, parent, paths.touched, paths.reads, func(base, hostBase dagql.ObjectResult[*core.Directory]) (dagql.ObjectResult[*core.Directory], error) {
		if host {
			if err := refuseExistingCreates(ctx, srv, ws, hostBase, paths.created, args.OnConflict); err != nil {
				return base, err
			}
		}
		var patched dagql.ObjectResult[*core.Directory]
		if err := srv.Select(ctx, base, &patched, dagql.Selector{
			Field: "withPatchFile",
			Args: []dagql.NamedInput{
				{Name: "patch", Value: dagql.NewID[*core.File](patchID)},
				{Name: "onConflict", Value: args.OnConflict},
			},
		}); err != nil {
			return patched, err
		}
		if !host {
			return patched, nil
		}
		restored, dirs, err := s.restorePrunedParents(ctx, srv, ws, touchedAll, base, hostBase, patched, paths.removed)
		emptied = dirs
		return restored, err
	}, chainMutations(mutate, func(newWS *core.Workspace) {
		// The directories the patch emptied are the overlay's from now on:
		// left untouched, the next edit would seed them back into the delta
		// root as the parents of the removed files (seedDeltaRootParents).
		if overlay, ok := newWS.Source().(*core.WorkspaceSourceOverlay); ok && len(emptied) > 0 {
			overlay.TouchedPaths = unionPaths(overlay.TouchedPaths, emptied)
		}
	}))
}

// refuseExistingCreates fails, as `git apply` does, when a host-backed
// workspace already holds a path the patch creates. The patch applies to the
// overlay's delta root, which holds only paths earlier edits touched, so git
// apply catches just those; anywhere else the workspace holds what the host
// does, and the sparse host base carries it, the patch's own paths being
// touched. A path the patch also removes (a type change, a rename onto a
// renamed-away path) is free, as for git apply.
func refuseExistingCreates(
	ctx context.Context,
	srv *dagql.Server,
	ws *core.Workspace,
	hostBase dagql.ObjectResult[*core.Directory],
	created []string,
	onConflict core.PatchConflict,
) error {
	var existing []string
	for _, p := range created {
		if ws.OverlayPathTouched(p) {
			continue
		}
		var exists dagql.Boolean
		if err := srv.Select(ctx, hostBase, &exists, dagql.Selector{
			Field: "exists",
			Args: []dagql.NamedInput{
				{Name: "path", Value: dagql.NewString(p)},
				{Name: "doNotFollowSymlinks", Value: dagql.Opt(dagql.Boolean(true))},
			},
		}); err != nil {
			return fmt.Errorf("check patch target %q: %w", p, err)
		}
		if exists {
			existing = append(existing, p)
		}
	}
	if len(existing) > 0 {
		return core.PatchCreatesExistingError(onConflict, existing)
	}
	return nil
}

// restorePrunedParents puts back the parent directories of removed paths
// that `git apply` pruned from a host-backed overlay's delta root, unless the
// host holds nothing else in them. The delta root holds only the overlay's
// paths, so emptying a directory there says nothing about the host directory,
// which may hold other files: diffed against the sparse host base, a pruned
// parent would read as removed, and exporting would delete the whole host
// directory with its siblings (dagger/dagger#14057).
//
// So each pruned directory that exists on the host is listed there, names
// only, and stays removed only if every entry is a path the overlay has the
// final say on (touched, so gone with the directory) or a subdirectory that is
// itself emptied — which is when `git apply` on the checkout would remove it.
// It returns the directories it leaves removed.
func (s *workspaceSchema) restorePrunedParents(
	ctx context.Context,
	srv *dagql.Server,
	ws *core.Workspace,
	touched []string,
	base, hostBase, patched dagql.ObjectResult[*core.Directory],
	removed []string,
) (dagql.ObjectResult[*core.Directory], []string, error) {
	dirExists := func(dir dagql.ObjectResult[*core.Directory], p string) (bool, error) {
		var exists dagql.Boolean
		err := srv.Select(ctx, dir, &exists, dagql.Selector{
			Field: "exists",
			Args: []dagql.NamedInput{
				{Name: "path", Value: dagql.NewString(p)},
				{Name: "expectedType", Value: dagql.Opt(core.ExistsTypeDirectory)},
			},
		})
		return bool(exists), err
	}
	// Outermost first: every directory comes before those under it.
	parents := touchedParentDirs(removed)
	pruned := make(map[string]bool, len(parents))
	for _, dir := range parents {
		onHost, err := dirExists(hostBase, dir)
		if err != nil {
			return patched, nil, fmt.Errorf("restore pruned parent %q: %w", dir, err)
		}
		if !onHost {
			continue
		}
		kept, err := dirExists(patched, dir)
		if err != nil {
			return patched, nil, fmt.Errorf("restore pruned parent %q: %w", dir, err)
		}
		pruned[dir] = !kept
	}
	// Innermost first, so a directory's emptied subdirectories are known.
	emptied := make(map[string]bool, len(pruned))
	for _, dir := range slices.Backward(parents) {
		if !pruned[dir] {
			continue
		}
		entries, err := s.listHostDir(ctx, ws, dir)
		if err != nil {
			return patched, nil, fmt.Errorf("restore pruned parent %q: %w", dir, err)
		}
		emptied[dir] = !slices.ContainsFunc(entries, func(entry string) bool {
			p := path.Join(dir, strings.TrimSuffix(entry, "/"))
			if strings.HasSuffix(entry, "/") && emptied[p] {
				return false
			}
			return !pathUnderAny(p, touched)
		})
	}
	var gone []string
	for _, dir := range parents {
		if !pruned[dir] {
			continue
		}
		if emptied[dir] {
			gone = append(gone, dir)
			continue
		}
		var info *core.Stat
		if err := srv.Select(ctx, base, &info, dagql.Selector{
			Field: "stat",
			Args:  []dagql.NamedInput{{Name: "path", Value: dagql.NewString(dir)}},
		}); err != nil {
			return patched, nil, fmt.Errorf("restore pruned parent %q: %w", dir, err)
		}
		if err := srv.Select(ctx, patched, &patched, dagql.Selector{
			Field: "withNewDirectory",
			Args: []dagql.NamedInput{
				{Name: "path", Value: dagql.NewString(dir)},
				{Name: "permissions", Value: dagql.NewInt(info.Permissions)},
			},
		}); err != nil {
			return patched, nil, fmt.Errorf("restore pruned parent %q: %w", dir, err)
		}
	}
	return patched, gone, nil
}

// listHostDir lists the entries of a host-backed workspace's directory on the
// host, by name (a directory's with a trailing "/"), without syncing any
// content: the client walks the directory and its subdirectories, one level
// down, and sends back just the names.
func (s *workspaceSchema) listHostDir(ctx context.Context, ws *core.Workspace, dir string) ([]string, error) {
	ctx, err := s.withWorkspaceClientContext(ctx, ws)
	if err != nil {
		return nil, err
	}
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}
	bk, err := query.Engine(ctx)
	if err != nil {
		return nil, fmt.Errorf("buildkit: %w", err)
	}
	absPath, err := pathutil.ResolvePathWithinRoot(dir, ws.HostPath())
	if err != nil {
		return nil, err
	}
	return bk.GlobCallerHostPath(ctx, absPath, "*")
}

// pathUnderAny reports whether p is one of paths or under one of them.
func pathUnderAny(p string, paths []string) bool {
	return slices.ContainsFunc(paths, func(other string) bool {
		other = strings.TrimPrefix(path.Clean(filepath.ToSlash(other)), "/")
		return p == other || strings.HasPrefix(p, other+"/")
	})
}

// patchedWorkspacePaths are the workspace-root-relative paths a patch
// touches.
type patchedWorkspacePaths struct {
	// touched is every path on either side.
	touched []string
	// reads are the paths the patch reads: those it modifies, deletes, or
	// renames or copies from.
	reads []string
	// removed are the paths it deletes or renames from.
	removed []string
	// created are the paths it creates — new files, rename and copy
	// targets — and does not also remove.
	created []string
}

// patchWorkspacePaths returns the paths a patch's sections touch.
func patchWorkspacePaths(sections []workspacePatchSection) patchedWorkspacePaths {
	var out patchedWorkspacePaths
	for _, f := range sections {
		oldPath, newPath := f.oldPath, f.newPath
		if oldPath != "" {
			out.touched = append(out.touched, oldPath)
			out.reads = append(out.reads, oldPath)
		}
		if newPath != "" {
			out.touched = append(out.touched, newPath)
			if newPath != oldPath {
				out.created = append(out.created, newPath)
			}
		}
		if oldPath != "" && newPath != oldPath && !f.Copy {
			out.removed = append(out.removed, oldPath)
		}
	}
	out.touched = unionPaths(nil, out.touched)
	out.reads = unionPaths(nil, out.reads)
	out.removed = unionPaths(nil, out.removed)
	out.created = slices.DeleteFunc(unionPaths(nil, out.created), func(p string) bool {
		return slices.Contains(out.removed, p)
	})
	return out
}

// workspacePatchSection is one file section of a patch applied to a
// workspace, with its paths resolved against the workspace root: "" where the
// section names none.
type workspacePatchSection struct {
	core.PatchSection
	oldPath, newPath string
}

// splitPatchAtMounts resolves each section of a patch applied at the
// workspace root, refusing paths outside the workspace, and sorts the
// sections by the tree they apply to: the overlay's, or the mounts tree's for
// paths at or under a mount point. A section that renames or copies across a
// mount boundary is refused, since neither tree holds both of its sides, as
// is one that deletes or renames away a mount point itself: unmounting is
// withoutMount's job.
func splitPatchAtMounts(ws *core.Workspace, sections []core.PatchSection) (root, mounted []workspacePatchSection, _ error) {
	resolve := func(p string) (string, error) {
		if p == "" {
			return "", nil
		}
		resolved, err := resolveWorkspacePath("/"+p, ".")
		if err != nil {
			return "", err
		}
		if resolved == "." {
			return "", fmt.Errorf("patch names the workspace root")
		}
		return resolved, nil
	}
	for _, section := range sections {
		oldPath, err := resolve(section.Old)
		if err != nil {
			return nil, nil, err
		}
		newPath, err := resolve(section.New)
		if err != nil {
			return nil, nil, err
		}
		resolved := workspacePatchSection{PatchSection: section, oldPath: oldPath, newPath: newPath}
		oldMounted := oldPath != "" && ws.MountedPath(oldPath)
		newMounted := newPath != "" && ws.MountedPath(newPath)
		if oldPath != "" && newPath != "" && oldMounted != newMounted {
			return nil, nil, fmt.Errorf("patch moves %q to %q across a workspace mount boundary", oldPath, newPath)
		}
		if oldPath != "" && oldPath != newPath && !section.Copy {
			if err := guardMountPointRemoval(ws, oldPath); err != nil {
				return nil, nil, err
			}
		}
		if oldMounted || newMounted {
			mounted = append(mounted, resolved)
		} else {
			root = append(root, resolved)
		}
	}
	return root, mounted, nil
}

// patchBlob makes a patch file of the given sections, in order.
func patchBlob(ctx context.Context, srv *dagql.Server, sections []workspacePatchSection) (*call.ID, error) {
	var contents []byte
	for _, section := range sections {
		contents = append(contents, section.Patch...)
	}
	var blob dagql.ObjectResult[*core.File]
	if err := srv.Select(ctx, srv.Root(), &blob, dagql.Selector{
		Field: "blob",
		Args: []dagql.NamedInput{
			{Name: "name", Value: dagql.NewString("workspace.patch")},
			{Name: "contents", Value: dagql.Bytes(contents)},
			{Name: "permissions", Value: dagql.NewInt(0o600)},
		},
	}); err != nil {
		return nil, fmt.Errorf("split patch: %w", err)
	}
	return blob.ID()
}

func (s *workspaceSchema) withWorkdir(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	args struct {
		Path string
	},
) (dagql.ObjectResult[*core.Workspace], error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	// Public schema surface: keep the working directory inside the workspace root.
	// cleanWorkspaceRelPath is only filepath.Clean, so reject absolute paths and
	// anything escaping via "..".
	cwd := cleanWorkspaceRelPath(args.Path)
	if filepath.IsAbs(args.Path) || cwd == ".." || strings.HasPrefix(cwd, ".."+string(filepath.Separator)) {
		return dagql.ObjectResult[*core.Workspace]{}, fmt.Errorf("workspace working directory %q must be a relative path within the workspace root", args.Path)
	}
	ws := parent.Self().Clone()
	ws.Cwd = cwd
	return dagql.NewObjectResultForCurrentCall(ctx, srv, ws)
}

type workspaceWithMountedDirectoryArgs struct {
	Path   string
	Source core.DirectoryID
}

func (s *workspaceSchema) withMountedDirectory(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	args workspaceWithMountedDirectoryArgs,
) (dagql.ObjectResult[*core.Workspace], error) {
	return withMountedSource(ctx, parent, args.Path, args.Source, "withDirectory")
}

type workspaceWithMountedFileArgs struct {
	Path   string
	Source core.FileID
}

func (s *workspaceSchema) withMountedFile(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	args workspaceWithMountedFileArgs,
) (dagql.ObjectResult[*core.Workspace], error) {
	return withMountedSource(ctx, parent, args.Path, args.Source, "withFile")
}

type workspaceWithoutMountArgs struct {
	Path string
}

func (s *workspaceSchema) withoutMount(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	args workspaceWithoutMountArgs,
) (dagql.ObjectResult[*core.Workspace], error) {
	ws := parent.Self()
	resolvedPath, err := resolveWorkspacePath(args.Path, ws.Cwd)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	mounts, ok := ws.MountsDir()
	if !ok {
		return dagql.NewObjectResultForCurrentCall(ctx, srv, ws.Clone())
	}
	if resolvedPath == "." {
		return dagql.NewObjectResultForCurrentCall(ctx, srv, ws.WithoutMountedAt(dagql.ObjectResult[*core.Directory]{}, resolvedPath))
	}
	// withoutDirectory removes the path whatever its type, so this also
	// removes mounted files and any mounts nested beneath the path.
	var updated dagql.ObjectResult[*core.Directory]
	if err := srv.Select(ctx, mounts, &updated, dagql.Selector{
		Field: "withoutDirectory",
		Args:  []dagql.NamedInput{{Name: "path", Value: dagql.NewString(resolvedPath)}},
	}); err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	return dagql.NewObjectResultForCurrentCall(ctx, srv, ws.WithoutMountedAt(updated, resolvedPath))
}

// withMountedSource is the shared implementation of withMountedDirectory and
// withMountedFile: it attaches the given source (a Directory or File) into the
// workspace's mounts tree at the resolved workspace path via the
// named Directory field ("withDirectory" or "withFile"), and records the mount
// point.
func withMountedSource[T dagql.Typed](
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	path string,
	source dagql.ID[T],
	field string,
) (dagql.ObjectResult[*core.Workspace], error) {
	resolvedPath, err := resolveWorkspacePath(path, parent.Self().Cwd)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	if resolvedPath == "." {
		return dagql.ObjectResult[*core.Workspace]{}, fmt.Errorf("cannot mount over the workspace root")
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	sourceID, err := source.ID()
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	mounts, ok := parent.Self().MountsDir()
	if !ok {
		if err := srv.Select(ctx, srv.Root(), &mounts, dagql.Selector{Field: "directory"}); err != nil {
			return dagql.ObjectResult[*core.Workspace]{}, err
		}
	}
	var updated dagql.ObjectResult[*core.Directory]
	if err := srv.Select(ctx, mounts, &updated, dagql.Selector{
		Field: field,
		Args: []dagql.NamedInput{
			{Name: "path", Value: dagql.NewString(resolvedPath)},
			{Name: "source", Value: dagql.NewID[T](sourceID)},
		},
	}); err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	ws := parent.Self().WithMounted(updated, resolvedPath)
	return dagql.NewObjectResultForCurrentCall(ctx, srv, ws)
}

// pathEdit applies an edit at a single workspace path: to the mounts tree for
// a path at or under a mount point, to the overlay otherwise (see overlayEdit
// for readsExisting). The mounts tree is keyed by workspace-root-relative
// path, like the overlay's trees, so the same edit applies to either.
func (s *workspaceSchema) pathEdit(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	resolvedPath string,
	readsExisting []string,
	edit func(base dagql.ObjectResult[*core.Directory]) (dagql.ObjectResult[*core.Directory], error),
) (dagql.ObjectResult[*core.Workspace], error) {
	ws := parent.Self()
	if !ws.MountedPath(resolvedPath) {
		return s.overlayEdit(ctx, parent, []string{resolvedPath}, readsExisting, edit, nil)
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	newMounts, err := editMounts(ws, edit)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	return dagql.NewObjectResultForCurrentCall(ctx, srv, ws.WithMountsDir(newMounts))
}

// editMounts applies an edit to the workspace's mounts tree. Mounted content
// lives only in that tree, never in the overlay, so the edit never reaches
// the workspace's pending changes or the host: it is part of the workspace
// value, carried by its recipe like any other edit.
func editMounts(
	ws *core.Workspace,
	edit func(base dagql.ObjectResult[*core.Directory]) (dagql.ObjectResult[*core.Directory], error),
) (dagql.ObjectResult[*core.Directory], error) {
	mounts, ok := ws.MountsDir()
	if !ok {
		return dagql.ObjectResult[*core.Directory]{}, fmt.Errorf("workspace has no mounts")
	}
	return edit(mounts)
}

// withMountsDirMutation returns an overlayEdit mutation swapping in the given
// mounts tree, for an edit whose mounted part is already applied.
func withMountsDirMutation(mounts dagql.ObjectResult[*core.Directory]) func(*core.Workspace) {
	return func(ws *core.Workspace) {
		*ws = *ws.WithMountsDir(mounts)
	}
}

// chainMutations runs each non-nil mutation in order.
func chainMutations(mutations ...func(*core.Workspace)) func(*core.Workspace) {
	return func(ws *core.Workspace) {
		for _, mutate := range mutations {
			if mutate != nil {
				mutate(ws)
			}
		}
	}
}

// guardMountPointRemoval refuses removing a mount point itself through a
// content edit. Edits beneath a mount point land in the mounts tree, but the
// mount point is the mount: deleting it there would leave a mount of nothing
// shadowing the source, and dropping the mount instead would bring the source
// content back, the opposite of a removal. Workspace.withoutMount unmounts.
func guardMountPointRemoval(ws *core.Workspace, resolvedPath string) error {
	if ws.IsMountPoint(resolvedPath) {
		return fmt.Errorf("workspace path %q is a mount point and cannot be removed; use withoutMount to unmount it", resolvedPath)
	}
	return nil
}

// mountPointPatterns returns copy filter patterns matching each mount point
// and everything beneath it.
func mountPointPatterns(points []string) []string {
	patterns := make([]string, 0, len(points)*2)
	for _, p := range points {
		patterns = append(patterns, p, p+"/**")
	}
	return patterns
}

// changesetMountSplit says which of a workspace's trees a changeset touches.
type changesetMountSplit struct {
	inMounts, inRoot bool
}

// splitChangesetAtMounts reports whether a changeset touches mounted paths,
// other paths, or both. A directory above a mount point counts for neither:
// both trees hold it, and a changeset of a workspace read carries it whenever
// it carries a mount. A changeset that removes a mount point itself is
// refused (see guardMountPointRemoval).
func splitChangesetAtMounts(ctx context.Context, ws *core.Workspace, ch *core.Changeset) (changesetMountSplit, error) {
	var split changesetMountSplit
	paths, err := ch.ComputePaths(ctx)
	if err != nil {
		return split, err
	}
	for _, p := range paths.AllRemoved {
		p = strings.TrimSuffix(p, "/")
		if slices.Contains(paths.Added, p) || slices.Contains(paths.Added, p+"/") {
			// Replaced, not removed.
			continue
		}
		if err := guardMountPointRemoval(ws, p); err != nil {
			return split, err
		}
	}
	for _, p := range slices.Concat(paths.Added, paths.Modified, paths.AllRemoved) {
		dir := strings.HasSuffix(p, "/")
		p = strings.TrimSuffix(p, "/")
		switch {
		case ws.MountedPath(p):
			split.inMounts = true
		case dir && ws.HasMountsUnder(p):
		default:
			split.inRoot = true
		}
	}
	return split, nil
}

// filteredChangeset returns the changeset between both sides of ch with the
// filter applied to each.
func filteredChangeset(
	ctx context.Context,
	srv *dagql.Server,
	ch dagql.ObjectResult[*core.Changeset],
	filter core.CopyFilter,
) (dagql.ObjectResult[*core.Changeset], error) {
	var filtered dagql.ObjectResult[*core.Changeset]
	filterDir := func(dir dagql.ObjectResult[*core.Directory]) (dagql.ObjectResult[*core.Directory], error) {
		var out dagql.ObjectResult[*core.Directory]
		dirID, err := dir.ID()
		if err != nil {
			return out, err
		}
		err = srv.Select(ctx, srv.Root(), &out,
			dagql.Selector{Field: "directory"},
			dagql.Selector{Field: "withDirectory", Args: workspaceFilterWithDirectoryArgs(dirID, filter, false)},
		)
		return out, err
	}
	before, err := filterDir(ch.Self().Before)
	if err != nil {
		return filtered, fmt.Errorf("split changeset: %w", err)
	}
	after, err := filterDir(ch.Self().After)
	if err != nil {
		return filtered, fmt.Errorf("split changeset: %w", err)
	}
	return directoryChangesBetween(ctx, srv, before, after)
}

func (s *workspaceSchema) changes(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	args struct {
		From dagql.Optional[dagql.ID[*core.Workspace]]
	},
) (dagql.ObjectResult[*core.Changeset], error) {
	var inst dagql.ObjectResult[*core.Changeset]
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	if !args.From.Valid {
		var changes dagql.ObjectResult[*core.Changeset]
		if overlay, ok := parent.Self().OverlayChanges(); ok {
			changes = overlay
		} else {
			empty, err := core.NewEmptyChangeset(ctx)
			if err != nil {
				return inst, err
			}
			changes, err = dagql.NewObjectResultForCurrentCall(ctx, srv, empty)
			if err != nil {
				return inst, err
			}
		}
		if callerPastChangesetCwdCutover(ctx) {
			return reRootChangesetToCwd(ctx, changes, parent.Self().Cwd)
		}
		return changes, nil
	}

	from, err := args.From.Value.Load(ctx, srv)
	if err != nil {
		return inst, fmt.Errorf("load comparison workspace: %w", err)
	}
	changes, err := s.workspaceChangesBetween(ctx, from, parent)
	if err != nil {
		return inst, err
	}

	if callerPastChangesetCwdCutover(ctx) {
		return reRootChangesetToCwd(ctx, changes, parent.Self().Cwd)
	}
	return changes, nil
}

// workspaceChangesBetween compares two workspace values without materializing
// an entire client-local workspace. Host-backed workspaces are reconstructed
// over a sparse host view containing only paths touched by either side; all
// other workspace kinds already have full in-engine roots.
func (s *workspaceSchema) workspaceChangesBetween(
	ctx context.Context,
	from dagql.ObjectResult[*core.Workspace],
	after dagql.ObjectResult[*core.Workspace],
) (dagql.ObjectResult[*core.Changeset], error) {
	var inst dagql.ObjectResult[*core.Changeset]
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}

	var beforeRoot, afterRoot dagql.ObjectResult[*core.Directory]
	if from.Self().ClientLocalBase() || after.Self().ClientLocalBase() {
		if !from.Self().ClientLocalBase() || !after.Self().ClientLocalBase() ||
			from.Self().HostPath() != after.Self().HostPath() ||
			from.Self().ClientID != after.Self().ClientID {
			return inst, fmt.Errorf("cannot compare workspaces with different host roots")
		}

		touched := unionPaths(from.Self().OverlayTouchedPaths(), after.Self().OverlayTouchedPaths())
		base, err := s.sparseHostBase(ctx, after.Self(), touched)
		if err != nil {
			return inst, err
		}
		beforeRoot, err = workspaceOverlayRootOnBase(ctx, srv, base, from.Self())
		if err != nil {
			return inst, err
		}
		afterRoot, err = workspaceOverlayRootOnBase(ctx, srv, base, after.Self())
		if err != nil {
			return inst, err
		}
	} else {
		beforeRoot, err = s.workspaceOverlayRootfs(ctx, from.Self())
		if err != nil {
			return inst, err
		}
		afterRoot, err = s.workspaceOverlayRootfs(ctx, after.Self())
		if err != nil {
			return inst, err
		}
	}

	return directoryChangesBetween(ctx, srv, beforeRoot, afterRoot)
}

func workspaceOverlayRootOnBase(
	ctx context.Context,
	srv *dagql.Server,
	base dagql.ObjectResult[*core.Directory],
	ws *core.Workspace,
) (dagql.ObjectResult[*core.Directory], error) {
	changes, ok := ws.OverlayChanges()
	if !ok {
		return base, nil
	}
	changesID, err := changes.ID()
	if err != nil {
		return dagql.ObjectResult[*core.Directory]{}, err
	}
	var root dagql.ObjectResult[*core.Directory]
	err = srv.Select(ctx, base, &root, dagql.Selector{
		Field: "withChanges",
		Args:  []dagql.NamedInput{{Name: "changes", Value: dagql.NewID[*core.Changeset](changesID)}},
	})
	return root, err
}

func directoryChangesBetween(
	ctx context.Context,
	srv *dagql.Server,
	before dagql.ObjectResult[*core.Directory],
	after dagql.ObjectResult[*core.Directory],
) (dagql.ObjectResult[*core.Changeset], error) {
	var changes dagql.ObjectResult[*core.Changeset]
	beforeID, err := before.ID()
	if err != nil {
		return changes, err
	}
	if err := srv.Select(ctx, after, &changes, dagql.Selector{
		Field: "changes",
		Args:  []dagql.NamedInput{{Name: "from", Value: dagql.NewID[*core.Directory](beforeID)}},
	}); err != nil {
		return changes, err
	}
	return changes, nil
}

// changesetCwdCutover is the first module engine version whose changesets
// come back from the engine measured from the workspace cwd instead of the
// workspace root. Clients apply a returned changeset at their own cwd, so
// cwd-measured is what lands files in the right place; modules built before
// the cutover keep the root-measured form and do the translation themselves
// (via the polyfill, #13769).
//
// NOTE: this must be the release that ships the polyfill-removal surface —
// adjust here if that release ends up with a different number.
const changesetCwdCutover = "v1.0.0-beta.10"

// callerPastChangesetCwdCutover reports whether the calling module declares
// an engine version at or past the cwd cutover. The schema view cannot carry
// this decision — every v1.0.0 prerelease before engine.PrereleaseViewsVersion
// shares one view, so v1.0.0-beta.7 and the cutover can't be told apart —
// hence the exact declared version decides. Callers that are not module code
// (the CLI, SDK clients, tests) always get the new behavior.
//
// Call this at resolver entry: some resolvers swap in another client's
// metadata mid-flight, which would change the answer.
func callerPastChangesetCwdCutover(ctx context.Context) bool {
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return true
	}
	mod, err := query.CurrentModule(ctx)
	if err != nil {
		return errors.Is(err, core.ErrNoCurrentModule)
	}
	return semver.Compare(mod.Self().Source.Value.Self().EngineVersion, changesetCwdCutover) >= 0
}

// reRootChangesetToCwd re-measures a workspace-root-measured changeset from
// the workspace cwd, so a client applying it at its own cwd writes the right
// files. A change outside the cwd cannot be expressed cwd-relative, so it
// fails loudly instead of silently losing an edit.
func reRootChangesetToCwd(
	ctx context.Context,
	changeset dagql.ObjectResult[*core.Changeset],
	cwd string,
) (dagql.ObjectResult[*core.Changeset], error) {
	var inst dagql.ObjectResult[*core.Changeset]
	cwd = cleanWorkspaceRelPath(cwd)
	if cwd == "" || cwd == "." {
		return changeset, nil
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}

	paths, err := changeset.Self().ComputePaths(ctx)
	if err != nil {
		return inst, err
	}
	var outside []string
	for _, group := range [][]string{paths.Added, paths.Modified, paths.Removed} {
		for _, p := range group {
			// Sparse snapshots carry structural changes for the directories
			// leading to cwd. Selecting the cwd subtree drops those ancestors;
			// only a sibling or other unrelated path is truly outside scope.
			if !workspacePathInOrLeadingToCwd(p, cwd) {
				outside = append(outside, p)
			}
		}
	}
	if len(outside) > 0 {
		return inst, fmt.Errorf("changes fall outside the current directory %q: %s", cwd, strings.Join(outside, ", "))
	}
	if len(paths.Added)+len(paths.Modified)+len(paths.Removed) == 0 {
		return changeset, nil
	}

	// Selecting a subdirectory is metadata only, so this costs nothing. A
	// side that holds nothing under the cwd (e.g. the before side of a pure
	// addition in a sparse comparison) becomes an empty directory.
	subdirOrEmpty := func(dir dagql.ObjectResult[*core.Directory]) (dagql.ObjectResult[*core.Directory], error) {
		var exists bool
		if err := srv.Select(ctx, dir, &exists, dagql.Selector{
			Field: "exists",
			Args:  []dagql.NamedInput{{Name: "path", Value: dagql.NewString(cwd)}},
		}); err != nil {
			return dagql.ObjectResult[*core.Directory]{}, err
		}
		var sub dagql.ObjectResult[*core.Directory]
		if !exists {
			err := srv.Select(ctx, srv.Root(), &sub, dagql.Selector{Field: "directory"})
			return sub, err
		}
		err := srv.Select(ctx, dir, &sub, dagql.Selector{
			Field: "directory",
			Args:  []dagql.NamedInput{{Name: "path", Value: dagql.NewString(cwd)}},
		})
		return sub, err
	}
	before, err := subdirOrEmpty(changeset.Self().Before)
	if err != nil {
		return inst, err
	}
	after, err := subdirOrEmpty(changeset.Self().After)
	if err != nil {
		return inst, err
	}
	beforeID, err := before.ID()
	if err != nil {
		return inst, err
	}
	if err := srv.Select(ctx, after, &inst, dagql.Selector{
		Field: "changes",
		Args:  []dagql.NamedInput{{Name: "from", Value: dagql.NewID[*core.Directory](beforeID)}},
	}); err != nil {
		return inst, err
	}
	return inst, nil
}

// workspacePathInOrLeadingToCwd accepts a path inside cwd and the structural
// parent directories a sparse changeset needs in order to contain that path.
func workspacePathInOrLeadingToCwd(p, cwd string) bool {
	p = cleanWorkspaceRelPath(strings.TrimSuffix(p, "/"))
	cwd = cleanWorkspaceRelPath(cwd)
	return p == cwd || strings.HasPrefix(p, cwd+"/") || strings.HasPrefix(cwd, p+"/")
}

func (s *workspaceSchema) exportOverlay(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	args workspaceExportArgs,
) (core.Void, error) {
	ws := parent.Self()
	changes, ok := ws.OverlayChanges()
	wrote := false
	defer func() {
		if wrote {
			invalidateExportedWorkspace(ctx)
		}
	}()
	if !args.From.Valid && (!ok || changes.Self() == nil) {
		return core.Void{}, nil
	}
	if args.From.Valid {
		srv, err := core.CurrentDagqlServer(ctx)
		if err != nil {
			return core.Void{}, err
		}
		from, err := args.From.Value.Load(ctx, srv)
		if err != nil {
			return core.Void{}, fmt.Errorf("load comparison workspace: %w", err)
		}
		// Export applies at the host root. Unlike the public changes field,
		// this comparison must retain paths outside the workspace's cwd.
		changes, err = s.workspaceChangesBetween(ctx, from, parent)
		if err != nil {
			return core.Void{}, err
		}
	} else if ws.ClientLocalBase() {
		srv, err := core.CurrentDagqlServer(ctx)
		if err != nil {
			return core.Void{}, err
		}
		base, err := s.sparseHostBase(ctx, ws, ws.OverlayTouchedPaths())
		if err != nil {
			return core.Void{}, err
		}
		after, err := workspaceOverlayRootOnBase(ctx, srv, base, ws)
		if err != nil {
			return core.Void{}, err
		}
		changes, err = directoryChangesBetween(ctx, srv, base, after)
		if err != nil {
			return core.Void{}, err
		}
	}
	isEmpty, err := changes.Self().IsEmpty(ctx)
	if err != nil {
		return core.Void{}, err
	}
	if isEmpty {
		return core.Void{}, nil
	}

	// Deliberately no withWorkspaceClientContext here: export is a side
	// effect on the calling client, like Directory.export — never on the
	// client that created the workspace (dagger/dagger#14007).
	wrote = true // Filesync can partially write before returning an error.
	exportCtx, exported := filesyncExport(ctx, changes)
	err = changes.Self().Export(exportCtx, args.Path)
	exported(err)
	if err != nil {
		return core.Void{}, err
	}
	return core.Void{}, nil
}

// invalidateExportedWorkspace drops the calling client's cached workspace
// detection and bumps its workspace read epoch: the export just changed the
// workspace's on-disk content, so host reads (Workspace.file / .directory and
// the sparse baseline a later export diffs against) cached earlier in this
// session are stale — they are cached per client for the client's whole
// lifetime (dagql.PerClientInput). Bumping the epoch lands subsequent reads in
// a fresh per-client cache namespace so they re-read the live host. This only
// matters when the caller owns the workspace: a non-owner's export never
// touched the owner's host, and this workspace's reads resolve under the
// owner's epoch, so the bump is a harmless no-op. Best-effort: a bookkeeping
// failure must not fail an export that already succeeded.
func invalidateExportedWorkspace(ctx context.Context) {
	if err := core.InvalidateCurrentWorkspace(ctx); err != nil {
		slog.Warn("could not invalidate workspace after export", "error", err)
	}
	if err := core.BumpWorkspaceReadEpoch(ctx); err != nil {
		slog.Warn("could not bump workspace read epoch after export", "error", err)
	}
}

func (s *workspaceSchema) overlayWorkspaceWithMutation(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	root dagql.ObjectResult[*core.Directory],
	mutate func(*core.Workspace),
) (dagql.ObjectResult[*core.Workspace], error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}

	var baseRoot dagql.ObjectResult[*core.Directory]
	if changes, ok := parent.Self().OverlayChanges(); ok {
		baseRoot = changes.Self().Before
	} else {
		baseRoot, err = s.workspaceOverlayRootfs(ctx, parent.Self())
		if err != nil {
			return dagql.ObjectResult[*core.Workspace]{}, err
		}
	}

	baseRootID, err := baseRoot.ID()
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	var changesResult dagql.ObjectResult[*core.Changeset]
	if err := srv.Select(ctx, root, &changesResult, dagql.Selector{
		Field: "changes",
		Args: []dagql.NamedInput{
			{Name: "from", Value: dagql.NewID[*core.Directory](baseRootID)},
		},
	}); err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}

	ws := parent.Self().Clone()
	ws.SetRootfs(dagql.ObjectResult[*core.Directory]{})
	// Value/git/rootless workspaces diff full in-engine trees (no TouchedPaths);
	// the sparse delta-native path is host-only (see overlayEdit).
	ws.SetSource(core.NewWorkspaceSourceOverlay(parent.Self().Source(), nil, nil, changesResult))
	if mutate != nil {
		mutate(ws)
	}
	return dagql.NewObjectResultForCurrentCall(ctx, srv, ws)
}

// overlayEdit applies an edit to a workspace, producing a new overlay workspace.
// `edit` applies the operation to a given base directory: for value/git/rootless
// workspaces the full read root (already in-engine, nothing to upload), for
// host-backed workspaces the delta root — the accumulated edits applied to an
// empty base, stored as the overlay changeset's After side, which never
// references the host tree. `touched` are the workspace-relative paths this
// edit affects.
//
// `readsExisting` names the touched paths whose current content the edit builds
// on, rather than overwriting outright. Those two bases hold different things
// at a path — the full read root has the workspace's content, the delta root
// only what earlier edits wrote — so an edit that reads the base means two
// different things across workspace kinds unless the delta root is first seeded
// with what the workspace holds there (dagger/dagger#13955). Leave it empty
// whenever the edit's result at `touched` is independent of what was there.
//
// Host-backed overlays store no full read root at all: Directory.withChanges
// must materialize its base, so a host-tree root would force the whole
// workspace to upload on every edit. Instead the overlay's changes are computed
// as the delta root diffed against a sparse base — host.directory including
// only the cumulative touched paths — so forcing changes/export syncs just
// those files (new files sync nothing), and reads resolve sparsely against the
// host with the changeset applied on top (resolveHostOverlayRootfs).
//
// The sparse base preserves changeset semantics: rename detection pairs a
// removal with an addition, and any removal comes from an edit, which makes
// both paths touched and therefore present in the base.
func (s *workspaceSchema) overlayEdit(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	touched []string,
	readsExisting []string,
	edit func(base dagql.ObjectResult[*core.Directory]) (dagql.ObjectResult[*core.Directory], error),
	mutate func(*core.Workspace),
) (dagql.ObjectResult[*core.Workspace], error) {
	return s.overlayEditWithHost(ctx, parent, touched, readsExisting, func(base, _ dagql.ObjectResult[*core.Directory]) (dagql.ObjectResult[*core.Directory], error) {
		return edit(base)
	}, mutate)
}

// overlayEditWithHost is overlayEdit for an edit that also consults the host:
// for a host-backed workspace, `edit` gets the sparse host base over the
// touched paths alongside the delta root — the host's content at those paths,
// read once for the diff anyway, so consulting it adds no host reads. For any
// other workspace it gets a zero result: the base is already the full tree.
func (s *workspaceSchema) overlayEditWithHost(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	touched []string,
	readsExisting []string,
	edit func(base, host dagql.ObjectResult[*core.Directory]) (dagql.ObjectResult[*core.Directory], error),
	mutate func(*core.Workspace),
) (dagql.ObjectResult[*core.Workspace], error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	ws := parent.Self()

	// Value/git/rootless workspaces: the edit applies to an in-engine tree
	// (empty for rootless), so keep the full-root changeset accumulation.
	if ws.HostPath() == "" || !ws.ClientLocalBase() {
		fullBase, err := s.workspaceOverlayRootfs(ctx, ws)
		if err != nil {
			return dagql.ObjectResult[*core.Workspace]{}, err
		}
		fullRoot, err := edit(fullBase, dagql.ObjectResult[*core.Directory]{})
		if err != nil {
			return dagql.ObjectResult[*core.Workspace]{}, err
		}
		return s.overlayWorkspaceWithMutation(ctx, parent, fullRoot, mutate)
	}

	// Host-backed: apply the edit to the accumulated empty-based delta root, so
	// neither the overlay build nor computing changes/export ever references the
	// full host tree.
	touchedAll := unionPaths(ws.OverlayTouchedPaths(), touched)
	seededAll := unionPaths(ws.OverlaySeededPaths(), readsExisting)
	// Resolved before the edit so the seed below comes out of the very base the
	// changeset is diffed against: one host read on both sides means seeded
	// content can never read as a change.
	sparseBase, err := s.sparseHostBase(ctx, ws, touchedAll)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}

	deltaBase, ok := ws.OverlayDeltaRoot()
	if !ok {
		if err := srv.Select(ctx, srv.Root(), &deltaBase, dagql.Selector{Field: "directory"}); err != nil {
			return dagql.ObjectResult[*core.Workspace]{}, err
		}
	}
	deltaBase, err = s.seedDeltaRootParents(ctx, srv, deltaBase, sparseBase, touchedAll)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	if len(seededAll) > 0 {
		deltaBase, err = s.seedDeltaRoot(ctx, srv, ws, deltaBase, sparseBase, seededAll)
		if err != nil {
			return dagql.ObjectResult[*core.Workspace]{}, err
		}
	}
	deltaRoot, err := edit(deltaBase, sparseBase)
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}

	sparseBaseID, err := sparseBase.ID()
	if err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}
	var changesResult dagql.ObjectResult[*core.Changeset]
	if err := srv.Select(ctx, deltaRoot, &changesResult, dagql.Selector{
		Field: "changes",
		Args:  []dagql.NamedInput{{Name: "from", Value: dagql.NewID[*core.Directory](sparseBaseID)}},
	}); err != nil {
		return dagql.ObjectResult[*core.Workspace]{}, err
	}

	newWS := ws.Clone()
	newWS.SetRootfs(dagql.ObjectResult[*core.Directory]{})
	newWS.SetSource(core.NewWorkspaceSourceOverlay(ws.Source(), touchedAll, seededAll, changesResult))
	if mutate != nil {
		mutate(newWS)
	}
	return dagql.NewObjectResultForCurrentCall(ctx, srv, newWS)
}

// seedDeltaRootParents adds to the delta root the parent directories of the
// outermost touched paths that the sparse base already holds, so a file
// removal diffs as that file rather than as its parent directory (which the
// export would RemoveAll — dagger/dagger#14057).
//
// Each seed carries the permissions the base holds, because the changeset diff
// compares directory mode as well as existence: a marker left at
// withNewDirectory's default would read as a modification and the export would
// chmod the host directory to it.
func (s *workspaceSchema) seedDeltaRootParents(
	ctx context.Context,
	srv *dagql.Server,
	delta dagql.ObjectResult[*core.Directory],
	base dagql.ObjectResult[*core.Directory],
	touched []string,
) (dagql.ObjectResult[*core.Directory], error) {
	parents := touchedParentDirs(touched)
	if len(parents) == 0 {
		return delta, nil
	}
	for _, dir := range parents {
		var exists dagql.Boolean
		if err := srv.Select(ctx, base, &exists, dagql.Selector{
			Field: "exists",
			Args: []dagql.NamedInput{
				{Name: "path", Value: dagql.NewString(dir)},
				{Name: "expectedType", Value: dagql.Opt(core.ExistsTypeDirectory)},
			},
		}); err != nil {
			return delta, fmt.Errorf("seed overlay delta root parents: %w", err)
		}
		if !exists {
			continue
		}

		// Parents from earlier edits are already in the accumulated delta.
		// withNewDirectory commits a snapshot even when MkdirAll is a no-op,
		// so only seed parents that are currently missing from the delta.
		var alreadySeeded dagql.Boolean
		if err := srv.Select(ctx, delta, &alreadySeeded, dagql.Selector{
			Field: "exists",
			Args: []dagql.NamedInput{
				{Name: "path", Value: dagql.NewString(dir)},
				{Name: "expectedType", Value: dagql.Opt(core.ExistsTypeDirectory)},
			},
		}); err != nil {
			return delta, fmt.Errorf("inspect overlay delta root parent %q: %w", dir, err)
		}
		if alreadySeeded {
			continue
		}

		var info *core.Stat
		if err := srv.Select(ctx, base, &info, dagql.Selector{
			Field: "stat",
			Args: []dagql.NamedInput{
				{Name: "path", Value: dagql.NewString(dir)},
			},
		}); err != nil {
			return delta, fmt.Errorf("seed overlay delta root parents: %w", err)
		}
		var seeded dagql.ObjectResult[*core.Directory]
		if err := srv.Select(ctx, delta, &seeded, dagql.Selector{
			Field: "withNewDirectory",
			Args: []dagql.NamedInput{
				{Name: "path", Value: dagql.NewString(dir)},
				{Name: "permissions", Value: dagql.NewInt(info.Permissions)},
			},
		}); err != nil {
			return delta, fmt.Errorf("seed overlay delta root parents: %w", err)
		}
		delta = seeded
	}
	return delta, nil
}

// touchedParentDirs returns the de-duplicated ancestor directories of the
// touched paths that are not nested under another touched path, outermost
// first. Every ancestor is listed rather than just the immediate parent:
// withNewDirectory creates the whole chain at once, so a level that is not
// seeded in its own right would be created with its child's permissions.
func touchedParentDirs(touched []string) []string {
	cleaned := make([]string, 0, len(touched))
	for _, p := range touched {
		p = path.Clean(filepath.ToSlash(p))
		if p == "." || p == "/" {
			continue
		}
		cleaned = append(cleaned, strings.TrimPrefix(p, "/"))
	}
	slices.Sort(cleaned)
	seen := make(map[string]struct{})
	var out []string
outer:
	for _, p := range cleaned {
		for _, other := range cleaned {
			if other != p && strings.HasPrefix(p, other+"/") {
				continue outer
			}
		}
		for dir := path.Dir(p); dir != "."; dir = path.Dir(dir) {
			if _, ok := seen[dir]; ok {
				// every walk runs to the root, so its ancestors are recorded too
				break
			}
			seen[dir] = struct{}{}
			out = append(out, dir)
		}
	}
	slices.Sort(out)
	return out
}

// seedDeltaRoot layers the workspace's current content at the given paths onto
// the delta root, for edits that build on what a path already holds. The delta
// root carries only what overlay edits wrote, so such an edit would otherwise
// find the path empty and — once the delta root is diffed against the sparse
// host base, which does carry the host's content there — read as having
// replaced it.
//
// The seed comes out of `base`, the very sparse host base the resulting
// changeset is diffed against, with the overlay's own changeset applied so that
// earlier edits still win and earlier removals stay removed. Taking it from
// there rather than from a host read of its own is what keeps seeded content
// from ever reading as a change: both sides of the diff see one host snapshot,
// and because every later edit re-seeds these paths from its own base, content
// the caller never wrote is never pinned to a stale one. Layering onto the
// delta root rather than replacing it keeps edits outside these paths intact.
//
// Sizing the sparse base to the paths the source writes, instead of seeding,
// would also stop the removals — but a path the host does not have yet matches
// nothing, so its parent directories are absent from the base and the changeset
// reports directories the workspace already has as added.
func (s *workspaceSchema) seedDeltaRoot(
	ctx context.Context,
	srv *dagql.Server,
	ws *core.Workspace,
	delta dagql.ObjectResult[*core.Directory],
	base dagql.ObjectResult[*core.Directory],
	paths []string,
) (dagql.ObjectResult[*core.Directory], error) {
	existing := base
	if changes, ok := ws.OverlayChanges(); ok {
		changesID, err := changes.ID()
		if err != nil {
			return delta, err
		}
		if err := srv.Select(ctx, base, &existing, dagql.Selector{
			Field: "withChanges",
			Args:  []dagql.NamedInput{{Name: "changes", Value: dagql.NewID[*core.Changeset](changesID)}},
		}); err != nil {
			return delta, fmt.Errorf("seed overlay delta root: %w", err)
		}
	}
	existingID, err := existing.ID()
	if err != nil {
		return delta, err
	}
	// The base spans every touched path, not just the seeded ones; trim to the
	// seeded paths so the rest of the delta root stays the caller's own writes.
	var scoped dagql.ObjectResult[*core.Directory]
	if err := srv.Select(ctx, srv.Root(), &scoped,
		dagql.Selector{Field: "directory"},
		dagql.Selector{Field: "withDirectory", Args: []dagql.NamedInput{
			{Name: "path", Value: dagql.NewString("/")},
			{Name: "source", Value: dagql.NewID[*core.Directory](existingID)},
			{Name: "include", Value: sparseIncludePatterns(paths)},
		}},
	); err != nil {
		return delta, fmt.Errorf("seed overlay delta root: %w", err)
	}
	scopedID, err := scoped.ID()
	if err != nil {
		return delta, err
	}
	var seeded dagql.ObjectResult[*core.Directory]
	if err := srv.Select(ctx, delta, &seeded, dagql.Selector{
		Field: "withDirectory",
		Args: []dagql.NamedInput{
			{Name: "path", Value: dagql.NewString("/")},
			{Name: "source", Value: dagql.NewID[*core.Directory](scopedID)},
		},
	}); err != nil {
		return delta, fmt.Errorf("seed overlay delta root: %w", err)
	}
	return seeded, nil
}

// unionPaths returns the ordered union of two path slices, preserving first-seen
// order and dropping duplicates.
func unionPaths(a, b []string) []string {
	seen := make(map[string]struct{}, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, group := range [][]string{a, b} {
		for _, p := range group {
			if _, ok := seen[p]; ok {
				continue
			}
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	return out
}

// sparseHostBase resolves the host workspace's base directory including only the
// given touched paths (and their subtrees), so diffing/exporting the overlay
// syncs just those files from the host rather than the whole tree. With no
// touched paths — or when none exist on the host — it is an empty directory.
func (s *workspaceSchema) sparseHostBase(
	ctx context.Context,
	ws *core.Workspace,
	touched []string,
) (dagql.ObjectResult[*core.Directory], error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return dagql.ObjectResult[*core.Directory]{}, err
	}
	var empty dagql.ObjectResult[*core.Directory]
	if err := srv.Select(ctx, srv.Root(), &empty, dagql.Selector{Field: "directory"}); err != nil {
		return dagql.ObjectResult[*core.Directory]{}, err
	}
	if len(touched) == 0 {
		return empty, nil
	}

	includes := sparseIncludePatterns(touched)

	// Read the baseline under the read epoch: after an export the on-disk
	// content moved, and the next export must diff against what is on disk
	// now rather than the snapshot cached earlier in the session.
	ctx, err = s.withWorkspaceHostReadContext(ctx, ws)
	if err != nil {
		return dagql.ObjectResult[*core.Directory]{}, err
	}
	absPath, err := pathutil.ResolvePathWithinRoot(".", ws.HostPath())
	if err != nil {
		return dagql.ObjectResult[*core.Directory]{}, err
	}
	var out dagql.ObjectResult[*core.Directory]
	if err := srv.Select(ctx, srv.Root(), &out,
		dagql.Selector{Field: "host"},
		dagql.Selector{Field: "directory", Args: []dagql.NamedInput{
			{Name: "path", Value: dagql.NewString(absPath)},
			{Name: "include", Value: includes},
		}},
	); err != nil {
		return dagql.ObjectResult[*core.Directory]{}, fmt.Errorf("sparse host base: %w", err)
	}

	return mergeParentDirs(ctx, srv, out, touched, func(filter core.CopyFilter) (dagql.ObjectResult[*core.Directory], error) {
		var parents dagql.ObjectResult[*core.Directory]
		err := srv.Select(ctx, srv.Root(), &parents,
			dagql.Selector{Field: "host"},
			dagql.Selector{Field: "directory", Args: []dagql.NamedInput{
				{Name: "path", Value: dagql.NewString(absPath)},
				{Name: "include", Value: sparseStringInput(filter.Include)},
				{Name: "exclude", Value: sparseStringInput(filter.Exclude)},
			}},
		)
		return parents, err
	})
}

// sparseStringInput adapts a path list to a dagql string array argument.
func sparseStringInput(paths []string) dagql.ArrayInput[dagql.String] {
	out := make(dagql.ArrayInput[dagql.String], 0, len(paths))
	for _, p := range paths {
		out = append(out, dagql.String(p))
	}
	return out
}

// touchedParentDirPatterns returns host.directory include/exclude patterns that
// bring in the directories leading to the touched paths and nothing under them.
// Only the deepest directory of each chain is included: host.directory emits the
// parents of whatever it matches, so the shallower ones come with it. Excluding
// a shallower directory's children would prune the deeper ones, which is why
// they are left out.
func touchedParentDirPatterns(touched []string) (includes, excludes []string) {
	parents := touchedParentDirs(touched)
	for _, dir := range parents {
		if slices.ContainsFunc(parents, func(other string) bool {
			return other != dir && strings.HasPrefix(other, dir+"/")
		}) {
			continue
		}
		includes = append(includes, dir)
		excludes = append(excludes, dir+"/*")
	}
	return includes, excludes
}

// mergeParentDirs layers dir onto a second read covering only the directories
// leading to paths, resolved by read. A path the tree does not hold yet matches
// nothing, so those directories are missing from a base scoped to the paths
// themselves and the changeset reports directories the workspace already has as
// added, with metadata the workspace never chose (dagger/dagger#13947). They
// have to come from a read of their own because excluding a directory's
// children in the main read would drop the paths it exists to carry.
func mergeParentDirs(
	ctx context.Context,
	srv *dagql.Server,
	dir dagql.ObjectResult[*core.Directory],
	paths []string,
	read func(core.CopyFilter) (dagql.ObjectResult[*core.Directory], error),
) (dagql.ObjectResult[*core.Directory], error) {
	includes, excludes := touchedParentDirPatterns(paths)
	if len(includes) == 0 {
		return dir, nil
	}
	parents, err := read(core.CopyFilter{Include: includes, Exclude: excludes})
	if err != nil {
		return dir, err
	}
	parentsID, err := parents.ID()
	if err != nil {
		return dir, err
	}
	dirID, err := dir.ID()
	if err != nil {
		return dir, err
	}
	var merged dagql.ObjectResult[*core.Directory]
	if err := srv.Select(ctx, srv.Root(), &merged,
		dagql.Selector{Field: "directory"},
		dagql.Selector{Field: "withDirectory", Args: []dagql.NamedInput{
			{Name: "path", Value: dagql.NewString("/")},
			{Name: "source", Value: dagql.NewID[*core.Directory](parentsID)},
		}},
		dagql.Selector{Field: "withDirectory", Args: []dagql.NamedInput{
			{Name: "path", Value: dagql.NewString("/")},
			{Name: "source", Value: dagql.NewID[*core.Directory](dirID)},
		}},
	); err != nil {
		return dir, fmt.Errorf("merge parent dirs: %w", err)
	}
	return merged, nil
}

// sparseIncludePatterns turns workspace-relative paths into include patterns
// covering each path and everything under it.
func sparseIncludePatterns(paths []string) dagql.ArrayInput[dagql.String] {
	includes := make(dagql.ArrayInput[dagql.String], 0, len(paths)*2)
	for _, p := range paths {
		p = strings.TrimSuffix(p, "/")
		includes = append(includes, dagql.String(p), dagql.String(p+"/**"))
	}
	return includes
}

// changesetTouchedPaths returns the workspace-relative file paths a changeset
// affects, used to size the sparse diff base. Directory entries are skipped: a
// directory in the sparse base pulls in the whole host subtree, which then
// reads as removed (dagger/dagger#14057).
func changesetTouchedPaths(ctx context.Context, ch *core.Changeset) ([]string, error) {
	paths, err := ch.ComputePaths(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(paths.Added)+len(paths.Modified)+len(paths.AllRemoved))
	for _, group := range [][]string{paths.Added, paths.Modified, paths.AllRemoved} {
		for _, p := range group {
			if strings.HasSuffix(p, "/") {
				continue
			}
			out = append(out, p)
		}
	}
	return out, nil
}

func (s *workspaceSchema) git(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	_ struct{},
) (dagql.ObjectResult[*core.WorkspaceGit], error) {
	var inst dagql.ObjectResult[*core.WorkspaceGit]
	if _, ok := parent.Self().SourceGitRef(); !ok {
		if err := s.ensureWorkspaceGitDirectory(ctx, parent.Self()); err != nil {
			return inst, err
		}
	}

	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	return dagql.NewObjectResultForCurrentCall(ctx, srv, &core.WorkspaceGit{
		Workspace: parent,
	})
}

func (s *workspaceSchema) ensureWorkspaceGitDirectory(ctx context.Context, ws *core.Workspace) error {
	if _, ok := ws.SourceGitRef(); ok {
		return nil
	}
	var (
		statFS   core.StatFS
		statPath = ".git"
	)
	if ws.HostPath() != "" {
		var err error
		ctx, err = s.withWorkspaceClientContext(ctx, ws)
		if err != nil {
			return err
		}

		query, err := core.CurrentQuery(ctx)
		if err != nil {
			return err
		}
		bk, err := query.Engine(ctx)
		if err != nil {
			return fmt.Errorf("buildkit: %w", err)
		}

		statFS = core.NewCallerStatFS(bk)
		statPath, err = pathutil.ResolvePathWithinRoot(".git", ws.HostPath())
		if err != nil {
			return err
		}
	} else {
		statFS = &core.DirectoryStatFS{Dir: ws.Rootfs()}
	}

	_, st, err := statFS.Stat(ctx, statPath)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("workspace is not in a git repository")
	}
	if err != nil {
		return fmt.Errorf("workspace git metadata: %w", err)
	}
	// Git worktree and submodule checkouts have a .git *file* pointing at
	// metadata outside the workspace; that layout is never interpreted by the
	// engine -- the repository is reconstructed canonically from the client's
	// own git pack when it is resolved (see materializeWorkspaceGit) -- so a
	// regular .git file is acceptable here.
	if st.FileType != core.FileTypeRegular && !st.IsDir() {
		return fmt.Errorf("workspace git metadata .git has type %s, expected directory or pointer file", st.FileType)
	}
	return nil
}

type workspaceGitRepositoryArgs struct {
	Commits dagql.Optional[dagql.ArrayInput[dagql.String]]
}

func (s *workspaceSchema) workspaceGitRepository(
	ctx context.Context,
	parent dagql.ObjectResult[*core.WorkspaceGit],
	args workspaceGitRepositoryArgs,
) (dagql.ObjectResult[*core.GitRepository], error) {
	var inst dagql.ObjectResult[*core.GitRepository]

	// A scope names the commits whose trees the repository of a local
	// checkout holds. A repository that is not read from a client's checkout
	// has all of its history already, whatever it is asked.
	var scope *[]string
	if args.Commits.Valid {
		commits := hostGitTreesCommits(args.Commits.Value)
		if err := core.ValidateGitTreesCommits(commits); err != nil {
			return inst, fmt.Errorf("workspace git repository: %w", err)
		}
		scope = &commits
	}

	ws := parent.Self().Workspace.Self()
	if ref, ok := ws.SourceGitRef(); ok {
		return ref.Self().Repo, nil
	}
	if err := s.ensureWorkspaceGitDirectory(ctx, ws); err != nil {
		return inst, err
	}

	var backend *core.LocalGitRepository
	if ws.HostPath() != "" && ws.ClientLocalBase() {
		var err error
		backend, err = s.materializeWorkspaceGitUncommitted(ctx, ws, scope)
		if err != nil {
			return inst, fmt.Errorf("workspace git uncommitted: %w", err)
		}
	}
	if backend == nil {
		dir, err := s.resolveRootfs(ctx, ws, ".", core.CopyFilter{}, false)
		if err != nil {
			return inst, fmt.Errorf("workspace git directory: %w", err)
		}

		// Git worktree and submodule checkouts have a .git *pointer file* at
		// their root, whose target lives outside the workspace boundary.
		// Replace whatever .git the synced tree carries with a canonical
		// reconstruction of the checkout's repository (packed by the client's
		// own git), so the LocalGitRepository sees a plain repository.
		dir, err = s.materializeWorkspaceGit(ctx, ws, dir)
		if err != nil {
			return inst, fmt.Errorf("workspace git directory: %w", err)
		}
		backend = &core.LocalGitRepository{Directory: dir}
	} else if changes, ok := ws.OverlayChanges(); ok && changes.Self() != nil {
		changesID, err := changes.ID()
		if err != nil {
			return inst, err
		}
		srv, err := core.CurrentDagqlServer(ctx)
		if err != nil {
			return inst, err
		}
		if err := srv.Select(ctx, backend.Directory, &backend.Directory, dagql.Selector{
			Field: "withChanges",
			Args:  []dagql.NamedInput{{Name: "changes", Value: dagql.NewID[*core.Changeset](changesID)}},
		}); err != nil {
			return inst, fmt.Errorf("workspace git directory (overlay): %w", err)
		}
		// An overlay that edits .git may move what is committed, which the
		// committed directory would not follow. Any other edit is one more
		// uncommitted change, and what is committed stays the same.
		backend.Edited = true
		if overlayEditsGitDir(ctx, changes) {
			backend.Committed = dagql.ObjectResult[*core.Directory]{}
		}
	}
	repo, err := core.NewGitRepository(ctx, backend)
	if err != nil {
		return inst, err
	}

	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	inst, err = dagql.NewObjectResultForCurrentCall(ctx, srv, repo)
	if err != nil {
		return inst, err
	}
	recordCheckoutRepository(ctx, ws, inst)
	return inst, nil
}

// workspaceGitRefs is the repository that the workspace's refs, commits and
// trees are read from. That of a local checkout is what the client says of the
// checkout's refs, without their objects and the working tree (see
// core.LiveGitCheckout). Reading those takes a pack of the checkout's history, a
// checkout of HEAD and the client's uncommitted changes, and a read of a ref's
// name, commit or release tag needs none of them.
//
// The checkout is read once in a read epoch, apart from the repository that holds
// the working tree (__repository). Each is one moment of the checkout, and the
// two can be of different ones when the host commits in between: a read that
// combines them checks that they aren't.
func (s *workspaceSchema) workspaceGitRefs(
	ctx context.Context,
	parent dagql.ObjectResult[*core.WorkspaceGit],
	_ struct{},
) (inst dagql.ObjectResult[*core.GitRepository], _ error) {
	ws := parent.Self().Workspace.Self()
	if ref, ok := ws.SourceGitRef(); ok {
		return ref.Self().Repo, nil
	}
	if err := s.ensureWorkspaceGitDirectory(ctx, ws); err != nil {
		return inst, err
	}
	repo, err := s.liveCheckoutRepository(ctx, parent)
	if err != nil {
		return inst, fmt.Errorf("workspace git refs: %w", err)
	}
	if repo == nil {
		return s.selectWorkspaceGitRepository(ctx, parent)
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	inst, err = dagql.NewObjectResultForCurrentCall(ctx, srv, repo)
	if err != nil {
		return inst, err
	}
	recordCheckoutRepository(ctx, ws, inst)
	return inst, nil
}

// liveCheckoutRepository is the repository of the host checkout that the
// workspace is read from, as its client describes it. It is nil where the
// workspace's repository can't be told from that: the workspace isn't a host
// checkout, its own edits change .git, the checkout has no commit yet, or its
// client predates describing it.
func (s *workspaceSchema) liveCheckoutRepository(
	ctx context.Context,
	workspaceGit dagql.ObjectResult[*core.WorkspaceGit],
) (*core.GitRepository, error) {
	ws := workspaceGit.Self().Workspace.Self()
	if ws.HostPath() == "" || !ws.ClientLocalBase() {
		return nil, nil
	}
	if changes, ok := ws.OverlayChanges(); ok && overlayEditsGitDir(ctx, changes) {
		return nil, nil
	}
	clientCtx, err := s.withWorkspaceClientContext(ctx, ws)
	if err != nil {
		return nil, err
	}
	owner, err := engine.ClientMetadataFromContext(clientCtx)
	if err != nil {
		return nil, err
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, err
	}
	epoch, err := core.WorkspaceReadEpoch(clientCtx)
	if err != nil {
		return nil, err
	}
	state, err := core.PinnedHostGitCheckout(clientCtx, srv, ws.HostPath(), "epoch:"+epoch)
	if errors.Is(err, engineutil.ErrGitPackUnsupported) || errors.Is(err, engineutil.ErrGitCheckoutMetadataUnsupported) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if state.HeadSha == "" {
		return nil, nil
	}
	return core.NewLiveGitRepository(&core.LiveGitCheckout{
		Git:       workspaceGit,
		SessionID: owner.SessionID,
		Owner:     core.HostGitCheckoutOwner(owner),
		ClientID:  owner.ClientID,
		Epoch:     epoch,
		State:     state,
	})
}

// recordCheckoutRepository remembers a repository made of the calling client's
// own checkout, so that a workspace of one of its commits can be told apart
// (see withWorkspaceDotEnv). One that can't be remembered only loses that, so it
// doesn't fail the repository.
func recordCheckoutRepository(
	ctx context.Context,
	ws *core.Workspace,
	repo dagql.ObjectResult[*core.GitRepository],
) {
	if ws.HostPath() == "" || !ws.ClientLocalBase() {
		return
	}
	err := func() error {
		client, err := engine.ClientMetadataFromContext(ctx)
		if err != nil || client.ClientID != ws.ClientID {
			return err
		}
		query, err := core.CurrentQuery(ctx)
		if err != nil {
			return err
		}
		return query.RecordCheckoutRepository(core.CheckoutRepository{
			ClientID: client.ClientID,
			Path:     ws.HostPath(),
			Repo:     repo,
		})
	}()
	if err != nil {
		slog.Warn("recording a checkout's repository failed; its commits will read the host's .env", "error", err)
	}
}

// overlayEditsGitDir reports whether a workspace's own edits touch .git. When
// that can't be told, it says they do.
func overlayEditsGitDir(ctx context.Context, changes dagql.ObjectResult[*core.Changeset]) bool {
	if changes.Self().Before.Self() == nil {
		return true
	}
	touched, err := changes.Self().CopyDifferences(ctx)
	if err != nil {
		slog.Warn("comparing a workspace's edits with .git failed; reading its repository as edited", "error", err)
		return true
	}
	return slices.ContainsFunc(touched, func(p string) bool {
		return p == ".git" || strings.HasPrefix(p, ".git/")
	})
}

// materializeWorkspaceGitUncommitted builds a host-backed workspace repository
// without resolving its whole root directory. It checks out the canonical pack
// for HEAD, asks the client for only the uncommitted changes (the git-visible
// working-tree delta, including untracked files), and applies that delta
// directly to an engine snapshot: the repository's directory, beside the
// checkout of HEAD it was made from. It is nil when the client predates the
// delta RPC (or the checkout has no canonical HEAD), in which case callers
// retain the full-directory compatibility path.
//
// With a scope, the canonical pack holds only the trees of HEAD and of the
// scope's commits, so the client packs no history (see Host.__gitTrees). A
// client that predates that pack is read as without a scope.
func (s *workspaceSchema) materializeWorkspaceGitUncommitted(
	ctx context.Context,
	ws *core.Workspace,
	scope *[]string,
) (*core.LocalGitRepository, error) {
	clientCtx, err := s.withWorkspaceClientContext(ctx, ws)
	if err != nil {
		return nil, err
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, err
	}
	// Pin the session's view of the checkout to the read epoch, so an export
	// that moved the working tree is re-read rather than served from the
	// pre-export materialization.
	epoch, err := core.WorkspaceReadEpoch(clientCtx)
	if err != nil {
		return nil, err
	}
	// canonical holds the checkout's .git, and no working tree.
	var canonical dagql.ObjectResult[*core.Directory]
	scoped := false
	if scope != nil {
		var scratch dagql.ObjectResult[*core.Directory]
		if err := srv.Select(clientCtx, srv.Root(), &scratch, dagql.Selector{Field: "directory"}); err != nil {
			return nil, err
		}
		canonical, err = core.MaterializeHostGitTrees(clientCtx, srv, scratch, ws.HostPath(), "epoch:"+epoch, *scope)
		scoped = err == nil
	}
	if scope == nil || errors.Is(err, engineutil.ErrGitPackUnsupported) {
		canonical, err = core.PinnedHostGitDir(clientCtx, srv, ws.HostPath(), "epoch:"+epoch)
		if errors.Is(err, engineutil.ErrGitPackUnsupported) {
			return nil, nil // fall back to the full-directory path
		}
	}
	if err != nil {
		return nil, err
	}

	var repoResult dagql.ObjectResult[*core.GitRepository]
	if err := srv.Select(clientCtx, canonical, &repoResult, dagql.Selector{Field: "asGit"}); err != nil {
		return nil, err
	}
	var head dagql.Result[*core.GitRef]
	if err := srv.Select(clientCtx, repoResult, &head, dagql.Selector{Field: "head"}); err != nil {
		// An unborn checkout has no HEAD tree. The old directory route retains
		// its existing behavior for this uncommon state.
		return nil, nil //nolint:nilerr // fall back to the full-directory path
	}
	if head.Self() == nil || head.Self().Ref == nil || head.Self().Ref.SHA == "" {
		return nil, nil
	}
	headID, err := head.ID()
	if err != nil {
		return nil, err
	}
	headObject, err := dagql.NewID[*core.GitRef](headID).Load(clientCtx, srv)
	if err != nil {
		return nil, err
	}

	var clean dagql.ObjectResult[*core.Directory]
	if scoped {
		clean, err = scopedHeadCheckout(clientCtx, srv, canonical, headObject)
	} else {
		err = srv.Select(clientCtx, headObject, &clean, treeSelector(treeArgs{Depth: 0, IncludeTags: true}))
	}
	if err != nil {
		return nil, err
	}

	// The checkout's HEAD tree is shared across epochs and sessions; its
	// uncommitted changes are read again in each epoch, as an export may have
	// changed them without moving HEAD.
	var dirty dagql.ObjectResult[*core.Directory]
	if err := srv.Select(dagql.WithNamedPerClientCacheScope(clientCtx, epoch), clean, &dirty, dagql.Selector{
		Field: "__withGitUncommitted",
		Args: []dagql.NamedInput{
			{Name: "checkoutPath", Value: dagql.NewString(ws.HostPath())},
			{Name: "expectedHeadSHA", Value: dagql.NewString(head.Self().Ref.SHA)},
		},
	}); errors.Is(err, engineutil.ErrGitUncommittedUnsupported) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	return &core.LocalGitRepository{Directory: dirty, Committed: clean, Scoped: scoped}, nil
}

// scopedHeadCheckout is the retained checkout of HEAD for a scoped repository:
// HEAD's tree with canonical's .git, which holds the trees of the scope's
// commits as well.
//
// The retained checkout of a ref is made by fetching that ref alone from the
// repository (GitRef.tree with discardGitDir false), and canonical is shallow,
// so it would keep HEAD and lose the other commits of the scope: the merge base
// --since reads would be gone from the repository it names it in. The index of
// canonical's .git is HEAD's without stat data, as a retained checkout's is.
func scopedHeadCheckout(
	ctx context.Context,
	srv *dagql.Server,
	canonical dagql.ObjectResult[*core.Directory],
	head dagql.ObjectResult[*core.GitRef],
) (dagql.ObjectResult[*core.Directory], error) {
	var none dagql.ObjectResult[*core.Directory]
	var files dagql.ObjectResult[*core.Directory]
	if err := srv.Select(ctx, head, &files, dagql.Selector{
		Field: "tree",
		Args:  []dagql.NamedInput{{Name: "discardGitDir", Value: dagql.NewBoolean(true)}},
	}); err != nil {
		return none, fmt.Errorf("tree of HEAD: %w", err)
	}
	var gitDir dagql.ObjectResult[*core.Directory]
	if err := srv.Select(ctx, canonical, &gitDir, dagql.Selector{
		Field: "directory",
		Args:  []dagql.NamedInput{{Name: "path", Value: dagql.NewString(".git")}},
	}); err != nil {
		return none, fmt.Errorf("scoped .git: %w", err)
	}
	gitDirID, err := gitDir.ID()
	if err != nil {
		return none, err
	}
	var clean dagql.ObjectResult[*core.Directory]
	if err := srv.Select(ctx, files, &clean, dagql.Selector{
		Field: "withDirectory",
		Args: []dagql.NamedInput{
			{Name: "path", Value: dagql.NewString(".git")},
			{Name: "source", Value: dagql.NewID[*core.Directory](gitDirID)},
		},
	}); err != nil {
		return none, fmt.Errorf("compose HEAD's checkout: %w", err)
	}
	return clean, nil
}

// materializeWorkspaceGit replaces a host-backed workspace's synced .git with
// a canonical reconstruction of the checkout's repository. The client's own
// git packs the repository (HEAD plus all branches and tags) and the engine
// rebuilds a standalone .git from that pack. The engine never interprets the
// host checkout's raw git layout -- worktree/submodule pointer files,
// commondirs, separate git dirs are all the client git's business -- so the
// result is identical for a given ref state regardless of how the checkout is
// laid out on the host.
//
// A workspace with no host (in-memory rootfs) keeps its embedded .git: there
// is no client checkout to pack. A checkout that is not a git repository is
// returned unchanged so downstream git operations surface the plain "not a git
// repository" failure, matching pre-worktree behavior.
func (s *workspaceSchema) materializeWorkspaceGit(
	ctx context.Context,
	ws *core.Workspace,
	dir dagql.ObjectResult[*core.Directory],
) (dagql.ObjectResult[*core.Directory], error) {
	if ws.HostPath() == "" {
		return dir, nil
	}
	clientCtx, err := s.withWorkspaceClientContext(ctx, ws)
	if err != nil {
		return dir, err
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return dir, err
	}
	// Live workspaces retain their session-local Git view. Call snapshot to
	// capture a fresh, independently stable workspace from the live checkout.
	out, err := core.MaterializeHostGitCheckout(clientCtx, srv, dir, ws.HostPath(), "workspace")
	if errors.Is(err, core.ErrNoGitContext) {
		// No .git at all: leave the original directory so downstream callers
		// surface the plain "not a git repository" failure, matching
		// pre-worktree behavior.
		return dir, nil
	}
	return out, err
}

func (s *workspaceSchema) workspaceGitHead(
	ctx context.Context,
	parent dagql.ObjectResult[*core.WorkspaceGit],
	_ struct{},
) (dagql.Result[*core.GitRef], error) {
	var inst dagql.Result[*core.GitRef]
	if ref, ok := parent.Self().Workspace.Self().SourceGitRef(); ok {
		return ref, nil
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	if err := srv.Select(ctx, parent, &inst, dagql.Selector{Field: "__refs"}, dagql.Selector{Field: "head"}); err != nil {
		return inst, err
	}
	return inst, nil
}

func (s *workspaceSchema) workspaceGitUncommitted(
	ctx context.Context,
	parent dagql.ObjectResult[*core.WorkspaceGit],
	_ struct{},
) (dagql.ObjectResult[*core.Changeset], error) {
	var inst dagql.ObjectResult[*core.Changeset]
	ws := parent.Self().Workspace.Self()
	if changes, ok := ws.OverlayChanges(); ok {
		if ref, ok := ws.SourceGitRef(); ok {
			return gitRefWorkspaceChanges(ctx, ws, ref, true)
		}
		return changes, nil
	}
	if _, ok := ws.SourceGitRef(); ok {
		empty, err := core.NewEmptyChangeset(ctx)
		if err != nil {
			return inst, err
		}
		srv, err := core.CurrentDagqlServer(ctx)
		if err != nil {
			return inst, err
		}
		return dagql.NewObjectResultForCurrentCall(ctx, srv, empty)
	}
	repo, err := s.selectWorkspaceGitRepository(ctx, parent)
	if err != nil {
		return inst, err
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	if err := srv.Select(ctx, repo, &inst, dagql.Selector{Field: "uncommitted"}); err != nil {
		return inst, err
	}
	return inst, nil
}

// gitRefWorkspaceChanges compares a Git-backed workspace's overlay against its
// ref's tree. With honorGitignore, additions the tree's .gitignore rules
// ignore are left out, as git status would; export passes false because an
// overlay edit is explicit content to write out even when a rule matches it.
func gitRefWorkspaceChanges(
	ctx context.Context,
	ws *core.Workspace,
	ref dagql.Result[*core.GitRef],
	honorGitignore bool,
) (dagql.ObjectResult[*core.Changeset], error) {
	var inst dagql.ObjectResult[*core.Changeset]
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	refID, err := ref.ID()
	if err != nil {
		return inst, err
	}
	refResult, err := dagql.NewID[*core.GitRef](refID).Load(ctx, srv)
	if err != nil {
		return inst, err
	}
	var base dagql.ObjectResult[*core.Directory]
	if err := srv.Select(ctx, refResult, &base, dagql.Selector{
		Field: "tree",
		Args: []dagql.NamedInput{
			{Name: "discardGitDir", Value: dagql.NewBoolean(true)},
		},
	}); err != nil {
		return inst, err
	}
	baseID, err := base.ID()
	if err != nil {
		return inst, err
	}
	root, err := workspaceRootfs(ws)
	if err != nil {
		return inst, err
	}
	changesFrom := func(after dagql.ObjectResult[*core.Directory]) (dagql.ObjectResult[*core.Changeset], error) {
		var changes dagql.ObjectResult[*core.Changeset]
		err := srv.Select(ctx, after, &changes, dagql.Selector{
			Field: "changes",
			Args: []dagql.NamedInput{
				{Name: "from", Value: dagql.NewID[*core.Directory](baseID)},
			},
		})
		return changes, err
	}
	inst, err = changesFrom(root)
	if err != nil || !honorGitignore {
		return inst, err
	}
	after, changed, err := withoutGitIgnoredAdditions(ctx, srv, root, inst)
	if err != nil {
		return inst, err
	}
	if !changed {
		return inst, nil
	}
	return changesFrom(after)
}

// withoutGitIgnoredAdditions removes from after every path that changes reports
// as added and the after tree's .gitignore rules ignore, mirroring git: ignore
// rules only ever hide untracked files, so modifications and deletions of
// tracked paths are kept even when those paths match a rule. Directories left
// empty by the removals, and that only exist because of them, are removed too,
// since git never reports an empty directory. Reports whether anything was
// removed.
func withoutGitIgnoredAdditions(
	ctx context.Context,
	srv *dagql.Server,
	after dagql.ObjectResult[*core.Directory],
	changes dagql.ObjectResult[*core.Changeset],
) (dagql.ObjectResult[*core.Directory], bool, error) {
	paths, err := changes.Self().ComputePaths(ctx)
	if err != nil {
		return after, false, err
	}
	ignored, err := after.Self().GitIgnoredPaths(ctx, after, paths.Added)
	if err != nil {
		return after, false, err
	}
	if len(ignored) == 0 {
		return after, false, nil
	}
	added := make(map[string]struct{}, len(paths.Added))
	for _, p := range paths.Added {
		added[p] = struct{}{}
	}
	// Ignored directories are added wholesale (a directory in Added does not
	// exist in the baseline), so dropping the outermost ones covers their
	// contents. Everything else is dropped file by file.
	var dirs, files []string
	for _, p := range ignored {
		if strings.HasSuffix(p, "/") {
			dirs = append(dirs, p)
		}
	}
	slices.Sort(dirs)
	var outermost []string
	for _, d := range dirs {
		if !underAnyDir(d, outermost) {
			outermost = append(outermost, d)
		}
	}
	for _, p := range ignored {
		if !strings.HasSuffix(p, "/") && !underAnyDir(p, outermost) {
			files = append(files, p)
		}
	}
	for _, d := range outermost {
		if err := srv.Select(ctx, after, &after, dagql.Selector{Field: "withoutDirectory", Args: []dagql.NamedInput{
			{Name: "path", Value: dagql.NewString(strings.TrimSuffix(d, "/"))},
		}}); err != nil {
			return after, false, err
		}
	}
	if len(files) > 0 {
		if err := srv.Select(ctx, after, &after, dagql.Selector{Field: "withoutFiles", Args: []dagql.NamedInput{
			{Name: "paths", Value: dagql.ArrayInput[dagql.String](dagql.NewStringArray(files...))},
		}}); err != nil {
			return after, false, err
		}
	}
	// Prune newly added directories that held nothing but ignored files,
	// deepest first so a chain of them collapses.
	var parents []string
	seen := map[string]struct{}{}
	for _, f := range files {
		for dir := path.Dir(f); dir != "." && dir != "/"; dir = path.Dir(dir) {
			if _, ok := seen[dir]; ok {
				break
			}
			seen[dir] = struct{}{}
			if _, ok := added[dir+"/"]; ok {
				parents = append(parents, dir)
			}
		}
	}
	slices.SortFunc(parents, func(a, b string) int { return strings.Count(b, "/") - strings.Count(a, "/") })
	for _, dir := range parents {
		entries, err := after.Self().Entries(ctx, after, dir)
		if err != nil {
			return after, false, err
		}
		if len(entries) > 0 {
			continue
		}
		if err := srv.Select(ctx, after, &after, dagql.Selector{Field: "withoutDirectory", Args: []dagql.NamedInput{
			{Name: "path", Value: dagql.NewString(dir)},
		}}); err != nil {
			return after, false, err
		}
	}
	return after, true, nil
}

// underAnyDir reports whether p lies beneath one of dirs (each ending in "/").
func underAnyDir(p string, dirs []string) bool {
	for _, d := range dirs {
		if p != d && strings.HasPrefix(p, d) {
			return true
		}
	}
	return false
}

// workspaceExportChanges returns every pending overlay edit of a Git-backed
// workspace, including additions its .gitignore rules would hide from
// Workspace.git.uncommitted: an export writes what the agent explicitly wrote.
func workspaceExportChanges(
	ctx context.Context,
	srv *dagql.Server,
	ws dagql.ObjectResult[*core.Workspace],
) (dagql.ObjectResult[*core.Changeset], error) {
	if _, ok := ws.Self().OverlayChanges(); ok {
		if ref, ok := ws.Self().SourceGitRef(); ok {
			return gitRefWorkspaceChanges(ctx, ws.Self(), ref, false)
		}
	}
	var dirty dagql.ObjectResult[*core.Changeset]
	err := srv.Select(ctx, ws, &dirty, dagql.Selector{Field: "git"}, dagql.Selector{Field: "uncommitted"})
	return dirty, err
}

func (s *workspaceSchema) selectWorkspaceGitRepository(
	ctx context.Context,
	parent dagql.ObjectResult[*core.WorkspaceGit],
) (dagql.ObjectResult[*core.GitRepository], error) {
	var repo dagql.ObjectResult[*core.GitRepository]
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return repo, err
	}
	if err := srv.Select(ctx, parent, &repo, dagql.Selector{Field: "__repository"}); err != nil {
		return repo, err
	}
	return repo, nil
}

// resolveWorkspacePath resolves a workspace API path into a boundary-relative path:
//   - Relative paths resolve from the given boundary-relative base path.
//   - Absolute paths resolve from the workspace boundary (/).
//
// Returns a path relative to the workspace boundary.
//
// A path typed on Windows arrives spelled with backslashes, which mean nothing
// to the Linux engine resolving it — filepath would keep "a\b" as a single
// element named "a\b" — so separators are normalized first, as they are for
// host paths (see engine/client/pathutil). The cost is that a file whose name
// really does contain a backslash cannot be addressed through these APIs.
func resolveWorkspacePath(pathArg, basePath string) (string, error) {
	if basePath == "" {
		basePath = "."
	}
	clean := filepath.Clean(strings.ReplaceAll(pathArg, `\`, "/"))
	var resolved string
	if filepath.IsAbs(clean) {
		// Absolute path: relative to workspace boundary (strip leading /).
		resolved = strings.TrimPrefix(clean, string(filepath.Separator))
	} else {
		resolved = filepath.Join(basePath, clean)
	}
	resolved = filepath.Clean(resolved)
	if resolved == "" {
		resolved = "."
	}
	if filepath.IsAbs(resolved) || resolved == ".." || strings.HasPrefix(resolved, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("workspace path %q escapes workspace root", pathArg)
	}
	return resolved, nil
}

func workspaceAPIPath(resolvedPath string) string {
	clean := path.Clean(filepath.ToSlash(resolvedPath))
	if clean == "." || clean == "" {
		return "/"
	}
	return "/" + strings.TrimPrefix(clean, "/")
}

func workspacePathRelativeToCwd(rootRelPath, cwd string) (string, error) {
	if rootRelPath == "" {
		return "", nil
	}
	rel, err := filepath.Rel(cleanWorkspaceRelPath(cwd), cleanWorkspaceRelPath(rootRelPath))
	if err != nil {
		return "", fmt.Errorf("workspace path relative to cwd: %w", err)
	}
	if rel == "" {
		return ".", nil
	}
	return filepath.ToSlash(rel), nil
}

type workspaceFindUpArgs struct {
	Name string
	From string `default:"."`
}

func (s *workspaceSchema) findUp(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	args workspaceFindUpArgs,
) (dagql.Nullable[dagql.String], error) {
	none := dagql.Null[dagql.String]()
	ws := parent.Self()
	if args.Name == "." {
		// Existing SDK code uses "." to ask for the resolved start directory.
		// It is safe here because resolveWorkspacePath still enforces the
		// workspace boundary for args.From below.
	} else if !isWorkspaceBasename(args.Name) {
		return none, fmt.Errorf("workspace findUp name must be a basename")
	}

	resolvedFrom, err := resolveWorkspacePath(args.From, ws.Cwd)
	if err != nil {
		return none, err
	}
	curDir := path.Clean(filepath.ToSlash(resolvedFrom))
	if curDir == "" {
		curDir = "."
	}

	// A copy's edits are in the engine, read as the caller, not as the host's
	// owner.
	editsCtx := ctx
	var statFS core.StatFS
	pathForStat := func(candidate string) (string, error) {
		return candidate, nil
	}
	if ws.HostPath() != "" {
		ctx, err = s.withWorkspaceClientContext(ctx, ws)
		if err != nil {
			return none, err
		}
		query, err := core.CurrentQuery(ctx)
		if err != nil {
			return none, err
		}
		bk, err := query.Engine(ctx)
		if err != nil {
			return none, fmt.Errorf("buildkit: %w", err)
		}
		statFS = core.NewCallerStatFS(bk)
		boundaryRoot := ws.HostPath()
		pathForStat = func(candidate string) (string, error) {
			return pathutil.ResolvePathWithinRoot(candidate, boundaryRoot)
		}
	} else {
		rootfs, err := workspaceRootfs(ws)
		if err != nil {
			return none, err
		}
		statFS = &core.DirectoryStatFS{Dir: rootfs}
		if lists, ok := gitWorkspaceLists(ctx, ws); ok {
			statFS = &listedExistsFS{lists: lists, full: statFS}
		}
	}

	// Mounted content is visible to findUp like any other workspace read: the
	// mounts tree (which also materializes mount points' parents) is consulted
	// first, and at or under a mount point it fully shadows the source.
	var mountsFS core.StatFS
	if mounts, ok := ws.MountsDir(); ok {
		mountsFS = &core.DirectoryStatFS{Dir: mounts}
	}
	candidateExists := func(candidate string) (bool, error) {
		if mountsFS != nil {
			_, exists, err := core.StatFSExists(ctx, mountsFS, candidate)
			if err != nil {
				return false, err
			}
			if exists {
				return true, nil
			}
			if ws.MountedPath(candidate) {
				// The mount shadows whatever the source holds here.
				return false, nil
			}
		}
		if exists, decided, err := workspaceOverlayDeltaExists(editsCtx, ws, candidate); decided {
			return exists, err
		}
		statPath, err := pathForStat(candidate)
		if err != nil {
			return false, err
		}
		_, exists, err := core.StatFSExists(ctx, statFS, statPath)
		return exists, err
	}

	// Walk up from the resolved start path, stopping at the workspace boundary.
	for {
		candidate := path.Join(curDir, args.Name)
		exists, err := candidateExists(candidate)
		if err != nil {
			return none, fmt.Errorf("stat %s: %w", candidate, err)
		}
		if exists {
			return dagql.NonNull(dagql.NewString(workspaceAPIPath(candidate))), nil
		}

		// Stop at workspace boundary.
		if path.Clean(curDir) == "." {
			break
		}

		nextDir := path.Dir(curDir)
		if nextDir == curDir {
			// hit filesystem root (shouldn't happen since we check workspace boundary first)
			break
		}
		curDir = nextDir
	}

	return none, nil
}

type workspaceFindRootsArgs struct {
	Start   string `default:"."`
	Markers []string
	Exclude []string `default:"[]"`
}

func (s *workspaceSchema) findRoots(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	args workspaceFindRootsArgs,
) (dagql.Array[dagql.String], error) {
	if len(args.Markers) == 0 {
		return nil, fmt.Errorf("workspace findRoots requires at least one marker")
	}
	for _, name := range args.Markers {
		if !isWorkspaceBasename(name) {
			return nil, fmt.Errorf("workspace findRoots marker must be a basename: %q", name)
		}
	}
	start, err := resolveWorkspacePath(args.Start, parent.Self().Cwd)
	if err != nil {
		return nil, err
	}

	var dirs []string
	seen := map[string]bool{}
	add := func(dir string) {
		if !seen[dir] {
			seen[dir] = true
			dirs = append(dirs, dir)
		}
	}

	ancestor, err := s.nearestAncestorRoot(ctx, parent, start, args.Markers)
	if err != nil {
		return nil, err
	}
	if ancestor != "" {
		add(ancestor)
	}

	descendants, err := s.descendantRoots(ctx, parent, start, args.Markers, args.Exclude)
	if err != nil {
		return nil, err
	}
	for _, dir := range descendants {
		add(dir)
	}

	return dagql.NewStringArray(dirs...), nil
}

// nearestAncestorRoot returns the closest strict ancestor of start holding a
// marker, as a cwd-relative path, or "" when there is none.
func (s *workspaceSchema) nearestAncestorRoot(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	start string,
	markers []string,
) (string, error) {
	bestDir := ""
	bestDepth := -1
	for _, name := range markers {
		hit, err := s.findUp(ctx, parent, workspaceFindUpArgs{Name: name, From: workspaceAPIPath(start)})
		if err != nil {
			return "", err
		}
		if !hit.Valid {
			continue
		}
		// findUp returns a workspace-absolute path like "/sub/deno.json".
		dir := strings.TrimPrefix(path.Dir(hit.Value.String()), "/")
		if dir == "" {
			dir = "."
		}
		if depth := workspaceDirDepth(dir); depth > bestDepth {
			bestDepth = depth
			bestDir = dir
		}
	}
	if bestDepth < 0 {
		return "", nil
	}
	if bestDir == cleanWorkspaceRelPath(start) {
		return "", nil
	}
	return workspacePathRelativeToCwd(bestDir, parent.Self().Cwd)
}

// workspaceDirDepth returns the depth of a workspace-root-relative directory,
// 0 at the root.
func workspaceDirDepth(dir string) int {
	if dir == "." {
		return 0
	}
	return strings.Count(dir, "/") + 1
}

// descendantRoots returns every directory at or below start holding one of the
// markers, as cwd-relative paths.
func (s *workspaceSchema) descendantRoots(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Workspace],
	start string,
	markers []string,
	exclude []string,
) ([]string, error) {
	ws := parent.Self()
	include := make([]string, len(markers))
	for i, name := range markers {
		include[i] = "**/" + name
	}
	filter := core.CopyFilter{
		Include: include,
		Exclude: exclude,
	}
	// A Git workspace's lists name the files the copy of the markers holds, so
	// where they decide the glob of the copy, the copy is not made, and the
	// markers are not read. A copy under mounts holds their content too, which
	// the lists don't.
	var (
		lists  *core.GitSparseLists
		listed bool
	)
	if _, mounted := ws.MountsDir(); !mounted {
		lists, listed = gitWorkspaceLists(ctx, ws)
	}
	var (
		dir  dagql.ObjectResult[*core.Directory]
		made bool
	)
	globCopy := func(name string) ([]string, error) {
		pattern := "**/" + name
		if listed {
			if matches, ok := lists.GlobCopy(ctx, start, filter, pattern); ok {
				return matches, nil
			}
		}
		if !made {
			var err error
			dir, err = s.directoryAt(ctx, ws, start, workspaceDirectoryArgs{
				Path:       ".",
				CopyFilter: filter,
			}, false)
			if err != nil {
				return nil, err
			}
			made = true
		}
		srv, err := core.CurrentDagqlServer(ctx)
		if err != nil {
			return nil, err
		}
		var selected dagql.Array[dagql.String]
		if err := srv.Select(ctx, dir, &selected, dagql.Selector{
			Field: "glob",
			Args: []dagql.NamedInput{
				{Name: "pattern", Value: dagql.NewString(pattern)},
			},
		}); err != nil {
			return nil, fmt.Errorf("glob %s: %w", name, err)
		}
		matches := make([]string, len(selected))
		for i, match := range selected {
			matches[i] = match.String()
		}
		return matches, nil
	}
	var dirs []string
	for _, name := range markers {
		matches, err := globCopy(name)
		if err != nil {
			return nil, err
		}
		for _, match := range matches {
			descendant := path.Dir(match)
			if descendant == "/" || descendant == "" {
				descendant = "."
			}
			root := cleanWorkspaceRelPath(filepath.Join(start, descendant))
			rel, err := workspacePathRelativeToCwd(root, ws.Cwd)
			if err != nil {
				return nil, err
			}
			dirs = append(dirs, rel)
		}
	}
	return dirs, nil
}

func isWorkspaceBasename(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	if name != path.Base(name) {
		return false
	}
	return !strings.Contains(name, "\\")
}

func (s *workspaceSchema) workspaceTargetModules(
	ctx context.Context,
	parentResult dagql.ObjectResult[*core.Workspace],
	include []string,
	mode core.ModuleLoadMode,
) ([]dagql.ObjectResult[*core.Module], []core.ModuleLoadFailure, error) {
	removed, err := workspaceRemovedModuleNames(ctx, parentResult.Self())
	if err != nil {
		return nil, nil, err
	}
	var mods []dagql.ObjectResult[*core.Module]
	var failures []core.ModuleLoadFailure
	if len(removed) > 0 {
		// Config edits reload remaining native entries through the overlay.
		// Legacy defaultPath entries still need the session loader; narrow its
		// input so removed modules are not loaded before they can be filtered.
		cfg, configErr := workspaceEffectiveConfig(ctx, parentResult.Self())
		if configErr != nil {
			return nil, nil, configErr
		}
		names := make([]string, 0, len(cfg.Modules))
		for name := range cfg.Modules {
			names = append(names, name)
		}
		wanted := overlayIncludedModuleNames(names, include)
		var legacy []string
		for name, entry := range cfg.Modules {
			if !entry.LegacyDefaultPath {
				continue
			}
			if wanted != nil {
				if _, selected := wanted[canonicalOverlayModuleName(name)]; !selected {
					continue
				}
			}
			legacy = append(legacy, name)
		}
		sort.Strings(legacy)
		if len(legacy) > 0 {
			var err error
			failures, err = ensureWorkspaceModulesLoaded(ctx, legacy, mode)
			if err != nil {
				return nil, nil, err
			}
		}
		mods, err = currentWorkspacePrimaryModules(ctx)
	} else {
		mods, failures, err = s.workspacePrimaryModules(ctx, parentResult, include, mode)
	}
	if err != nil {
		return nil, nil, err
	}
	if parentResult.Self().IsValueWorkspace() {
		return mods, failures, nil
	}
	unrecorded, err := unrecordedClientModules(ctx, parentResult.Self())
	if err != nil {
		return nil, nil, err
	}
	mods = slices.DeleteFunc(mods, func(mod dagql.ObjectResult[*core.Module]) bool {
		return unrecorded[mod.Self().Name()]
	})

	// The served modules above are the workspace as it was on disk when the
	// session started. Re-resolve whatever the workspace's pending overlay
	// touches, so an agent recomposing itself (install/reload) sees its own
	// staged edits to module source and to dagger.toml.
	overlayMods, overlayFailures, err := s.workspaceOverlayModulesWithLoadFailures(ctx, parentResult, include, mode)
	if err != nil {
		return nil, nil, err
	}
	if removed == nil {
		removed = map[string]bool{}
	}
	for _, failure := range overlayFailures {
		removed[canonicalOverlayModuleName(failure.Name)] = true
	}
	// An overlay's load result replaces the original session's result.
	failures = slices.DeleteFunc(failures, func(failure core.ModuleLoadFailure) bool {
		name := canonicalOverlayModuleName(failure.Name)
		return removed[name] || slices.ContainsFunc(overlayMods, func(mod overlayModule) bool {
			return canonicalOverlayModuleName(mod.name) == name
		})
	})
	failures = append(failures, overlayFailures...)
	merged := mergeOverlayModules(mods, overlayMods)
	return slices.DeleteFunc(merged, func(mod dagql.ObjectResult[*core.Module]) bool {
		return removed[canonicalOverlayModuleName(mod.Self().Name())]
	}), failures, nil
}

func workspaceIncludePatterns(includeArg dagql.Optional[dagql.ArrayInput[dagql.String]]) []string {
	if !includeArg.Valid {
		return nil
	}
	patterns := make([]string, 0, len(includeArg.Value))
	for _, pattern := range includeArg.Value {
		patterns = append(patterns, pattern.String())
	}
	return patterns
}

func matchWorkspaceIncludePath(
	namer core.Namer,
	path core.ModTreePath,
	include []string,
) (bool, error) {
	if len(include) == 0 {
		return true, nil
	}
	if len(path) == 0 {
		return false, nil
	}
	for _, pattern := range include {
		if match, err := path.Glob(namer, pattern); err != nil {
			return false, err
		} else if match {
			return true, nil
		}
		if match, err := path.Glob(namer, pattern+":**"); err != nil || match {
			return match, err
		}
	}
	return false, nil
}

// ensureWorkspaceModulesLoaded loads the workspace modules the include patterns
// demand (all when they don't narrow). Selector fields validate against the
// core schema, so loading can wait until resolution. In a best-effort mode,
// per-module load failures are collected and returned instead of aborting
// (`dagger generate`, `dagger check`); up and the target resolvers stay strict.
func ensureWorkspaceModulesLoaded(ctx context.Context, include []string, mode core.ModuleLoadMode) ([]core.ModuleLoadFailure, error) {
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}
	return query.Server.EnsureWorkspaceModules(ctx, include, mode)
}

// unrecordedClientModules returns the names of the modules the client served
// beside the workspace's own that ws didn't record when it was loaded. A
// workspace identified by its content covers the modules it recorded, so
// discovery through it must not see others.
func unrecordedClientModules(ctx context.Context, ws *core.Workspace) (map[string]bool, error) {
	if !ws.HasContentIdentity() {
		return nil, nil
	}
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}
	live, err := query.Server.CurrentClientModules(ctx)
	if err != nil {
		return nil, fmt.Errorf("current client modules: %w", err)
	}
	recorded := map[string]core.WorkspaceClientModule{}
	for _, mod := range ws.ClientModules() {
		recorded[mod.Name] = mod
	}
	unrecorded := map[string]bool{}
	for _, mod := range live {
		if rec, ok := recorded[mod.Name]; !ok || rec.Digest != mod.Digest {
			unrecorded[mod.Name] = true
		}
	}
	return unrecorded, nil
}

func currentWorkspacePrimaryModules(ctx context.Context) ([]dagql.ObjectResult[*core.Module], error) {
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}
	served, err := query.Server.CurrentServedDeps(ctx)
	if err != nil {
		return nil, fmt.Errorf("current served deps: %w", err)
	}

	mods := make([]dagql.ObjectResult[*core.Module], 0, len(served.PrimaryMods()))
	for _, mod := range served.PrimaryMods() {
		modResult := mod.ModuleResult()
		if modResult.Self() == nil {
			continue
		}
		if modResult.Self().Name() == core.ModuleName {
			continue
		}
		mods = append(mods, modResult)
	}
	return mods, nil
}

// workspaceConfigWithCompatFallback returns the real workspace config when it
// exists, the shared legacy compat projection when it does not, or an empty
// config for workspaces with neither.
func workspaceConfigWithCompatFallback(
	ctx context.Context,
	ws *core.Workspace,
) (*workspace.Config, error) {
	if ws.ConfigFile != "" {
		cfg, err := readWorkspaceConfig(ctx, ws)
		if err != nil {
			return nil, err
		}
		return cfg, nil
	}

	if compat := ws.CompatWorkspace(); compat != nil {
		return compat.WorkspaceConfig(), nil
	}

	return &workspace.Config{}, nil
}

// workspaceEffectiveConfig applies user and environment settings consistently
// for workspace discovery and address resolution.
func workspaceEffectiveConfig(ctx context.Context, ws *core.Workspace) (*workspace.Config, error) {
	cfg, err := workspaceConfigWithCompatFallback(ctx, ws)
	if err != nil {
		return nil, err
	}
	cfg, err = workspace.ApplyUserOverlay(cfg, ws.UserConfigOverlay())
	if err != nil {
		return nil, err
	}
	if env, ok := selectedWorkspaceEnv(ctx, ws); ok {
		return workspace.ApplyEnvOverlay(cfg, env)
	}
	return cfg, nil
}

// workspaceRemovedModuleNames distinguishes removed config entries from
// explicit -m extras, which remain available despite being absent from config.
func workspaceRemovedModuleNames(ctx context.Context, ws *core.Workspace) (map[string]bool, error) {
	if ws.IsValueWorkspace() || ws.ConfigFile == "" || !ws.OverlayPathTouched(ws.ConfigFile) {
		return nil, nil
	}
	current, err := workspaceEffectiveConfig(ctx, ws)
	if err != nil {
		return nil, err
	}
	base := ws.Clone()
	base.SetSource(ws.BaseSource())
	original, err := workspaceEffectiveConfig(ctx, base)
	if errors.Is(err, os.ErrNotExist) {
		// The overlay created the config, so it removed no original entries.
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	present := map[string]bool{}
	for name := range current.Modules {
		present[canonicalOverlayModuleName(name)] = true
	}
	removed := map[string]bool{}
	for name := range original.Modules {
		name = canonicalOverlayModuleName(name)
		if !present[name] {
			removed[name] = true
		}
	}
	return removed, nil
}

func reparentWorkspaceTreeRoot(root *core.ModTreeNode, modName string, main bool) {
	if root == nil {
		return
	}
	root.Parent = &core.ModTreeNode{}
	root.Name = modName
	root.WorkspaceMain = main
}

func matchWorkspaceInclude(node *core.ModTreeNode, include []string) (bool, error) {
	if len(include) == 0 {
		return true, nil
	}
	if node == nil {
		return false, nil
	}
	match, err := node.Match(include)
	if err != nil || match {
		return match, err
	}
	if match, err := matchWorkspaceIncludePath(core.LatestNamer, node.Path(), include); err != nil || match {
		return match, err
	}
	return matchWorkspaceIncludePath(core.LatestNamer, node.CommandPath(), include)
}

// withWorkspaceClientContext stamps the workspace owner's immutable client
// metadata for host/resource routing, even from a module context. It does not
// replace ClientScope, so runtime-backed operations remain authorized by the
// caller's held scope rather than metadata selecting another executable runtime.
func (s *workspaceSchema) withWorkspaceClientContext(ctx context.Context, ws *core.Workspace) (context.Context, error) {
	return withWorkspaceClientContext(ctx, ws)
}

// withWorkspaceHostReadContext is withWorkspaceClientContext plus the owner's
// current workspace read epoch folded into the per-client cache namespace, so
// cached host.directory reads are scoped per epoch. When the epoch is bumped
// (Workspace.export, after the changes are written to disk), reads issued
// afterwards land in a fresh namespace and re-read the live host instead of
// returning a per-client snapshot cached earlier in the same session. Use it
// for host reads that must reflect on-disk content (Workspace.file /
// Workspace.directory and the baseline of edits and exports). A later read of the
// workspace makes the same reads of its host (dagql.WithRepeatableReads).
func (s *workspaceSchema) withWorkspaceHostReadContext(ctx context.Context, ws *core.Workspace) (context.Context, error) {
	ctx, err := withWorkspaceClientContext(ctx, ws)
	if err != nil {
		return nil, err
	}
	return hostReadContext(ctx)
}

// hostReadContext is ctx, of the client whose host is read, for a read of its files that
// is made again after an export (withWorkspaceHostReadContext). A read plan finds what
// the function read, and the other way around: such a read does nothing besides.
func hostReadContext(ctx context.Context) (context.Context, error) {
	epoch, err := core.WorkspaceReadEpoch(ctx)
	if err != nil {
		return nil, err
	}
	ctx = dagql.WithPlanCacheScope(ctx, false)
	return dagql.WithRepeatableReads(dagql.WithNamedPerClientCacheScope(ctx, epoch)), nil
}

// withWorkspaceClientContext stamps owner metadata for host/resource routing;
// the caller's ClientScope remains the only runtime execution authority.
func withWorkspaceClientContext(ctx context.Context, ws *core.Workspace) (context.Context, error) {
	return core.WorkspaceClientContext(ctx, ws)
}

func (*workspaceSchema) resolve(ctx context.Context, parent dagql.ObjectResult[*core.Workspace], args struct{ Value dagql.String }) (*core.Address, error) {
	addr, err := newAddress(args.Value.String())
	if err != nil {
		return nil, err
	}
	addr.BoundWorkspace = parent
	return addr, nil
}
