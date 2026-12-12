package schema

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strconv"
	"strings"

	bkcache "github.com/dagger/dagger/engine/snapshots"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/util/hashutil"
	"github.com/moby/patternmatcher/ignorefile"
	"github.com/opencontainers/go-digest"
	"github.com/vektah/gqlparser/v2/ast"
)

type directorySchema struct{}

var _ SchemaResolvers = &directorySchema{}

func (s *directorySchema) Install(srv *dagql.Server) {
	dagql.Fields[*core.Query]{
		dagql.NodeFunc("directory", s.directory).FollowsFromInputs().
			WithInput(core.EngineDefaultPlatformImplicitInput).
			Doc(`Creates an empty directory.`),
	}.Install(srv)

	core.ExistsTypes.Install(srv)
	core.FileTypes.Install(srv)
	core.PatchConflicts.Install(srv, AfterVersion("v1.0.0-0"))
	dagql.Fields[*core.Stat]{}.Install(srv)
	srv.InstallObject(dagql.NewClass[*core.ObservedDirectory](srv).View(AfterVersion(observedDirectoryVersion)))

	identifyWorkspaceResults(dagql.Fields[*core.Directory]{
		dagql.NodeFunc("sync", s.sync).
			DoNotCache(syncDoNotCacheReason).
			Doc(`Force evaluation in the engine.`).
			Args(
				dagql.Arg("keyByContent").View(AfterVersion(directoryKeyByContentVersion)).Doc(`Also key the directory by its content, so that what consumes it is cached across any two recipes that produce the same directory. This hashes the directory. A directory that already has a content key, such as a copy keyed by its arguments, gets this key as well. A directory below the root of its filesystem is keyed by its path in that filesystem as well as its files.`),
			),
		dagql.NodeFunc("observed", s.observed).FollowsFromInputs().
			View(AfterVersion(observedDirectoryVersion)).
			Doc(`Returns this directory as one that can only be mounted (Container.withMountedObservedDirectory), so that the engine can record what is read of it.`,
				`The result of an exec that mounts it also serves the same exec over another directory, if everything the exec read is the same there.`),
		dagql.Func("pipeline", s.pipeline).
			View(BeforeVersion("v0.13.0")).
			Deprecated("Explicit pipeline creation is now a no-op").
			Doc(`Creates a named sub-pipeline.`).
			Args(
				dagql.Arg("name").Doc("Name of the sub-pipeline."),
				dagql.Arg("description").Doc("Description of the sub-pipeline."),
				dagql.Arg("labels").Doc("Labels to apply to the sub-pipeline."),
			),
		dagql.NodeFunc("name", s.name).FollowsFromInputs().
			View(AllVersion). // name returns different results in different versions
			Doc(`Returns the name of the directory.`),
		dagql.NodeFunc("entries", s.entries).FollowsFromInputs().
			View(AllVersion). // entries returns different results in different versions
			Doc(`Returns a list of files and directories at the given path.`).
			Args(
				dagql.Arg("path").Doc(`Location of the directory to look at (e.g., "/src").`),
			),
		dagql.NodeFunc("glob", s.glob).FollowsFromInputs().
			IsPersistable().
			View(AllVersion). // glob returns different results in different versions
			Doc(`Returns a list of files and directories that matche the given pattern.`).
			Args(
				dagql.Arg("pattern").Doc(`Pattern to match (e.g., "*.md").`),
			),
		dagql.NodeFunc("search", s.search).
			IsPersistable().
			Doc(
				// NOTE: sync with File.search
				`Searches for content matching the given regular expression or literal string.`,
				`Uses Rust regex syntax; escape literal ., [, ], {, }, | with backslashes.`,
			).
			Args((func() []dagql.Argument {
				args := []dagql.Argument{
					dagql.Arg("paths").Doc("Directory or file paths to search"),
					dagql.Arg("globs").Doc("Glob patterns to match (e.g., \"*.md\")"),
				}
				args = append(args, (core.SearchOpts{}).Args()...)
				return args
			})()...),
		dagql.NodeFunc("digest", s.digest).FollowsFromInputs().
			IsPersistable().
			Doc(
				`Return the directory's digest.
				The format of the digest is not guaranteed to be stable between releases of Dagger.
				It is guaranteed to be stable between invocations of the same Dagger engine.`,
			),
		dagql.NodeFunc("file", s.selectFile).FollowsFromInputs().
			Doc(`Retrieve a file at the given path.`).
			Args(
				dagql.Arg("path").Doc(`Location of the file to retrieve (e.g., "README.md").`),
			),
		dagql.NodeFunc("withFile", s.withFile).FollowsFromInputs().
			IsPersistable().
			Doc(`Retrieves this directory plus the contents of the given file copied to the given path.`).
			Args(
				dagql.Arg("path").Doc(`Location of the copied file (e.g., "/file.txt").`),
				dagql.Arg("source").Doc(`Identifier of the file to copy.`),
				dagql.Arg("permissions").Doc(`Permission given to the copied file (e.g., 0600).`),
				dagql.Arg("owner").Doc(`A user:group to set for the copied directory and its contents.`,
					`The user and group can either be an ID (1000:1000) or a name (foo:bar).`,
					`If the group is omitted, it defaults to the same as the user.`),
			),
		dagql.NodeFunc("withFiles", s.withFiles).FollowsFromInputs().
			IsPersistable().
			Doc(`Retrieves this directory plus the contents of the given files copied to the given path.`).
			Args(
				dagql.Arg("path").Doc(`Location where copied files should be placed (e.g., "/src").`),
				dagql.Arg("sources").Doc(`Identifiers of the files to copy.`),
				dagql.Arg("permissions").Doc(`Permission given to the copied files (e.g., 0600).`),
			),
		dagql.NodeFunc("withNewFile", s.withNewFile).FollowsFromInputs().
			IsPersistable().
			Doc(`Return a snapshot with a new file added`).
			Args(
				dagql.Arg("path").Doc(`Path of the new file. Example: "foo/bar.txt"`),
				dagql.Arg("contents").Doc(`Contents of the new file. Example: "Hello world!"`),
				dagql.Arg("permissions").Doc(`Permissions of the new file. Example: 0600`),
			),
		dagql.NodeFunc("withoutFile", s.withoutFile).FollowsFromInputs().
			IsPersistable().
			Doc(`Return a snapshot with a file removed`).
			Args(
				dagql.Arg("path").Doc(`Path of the file to remove (e.g., "/file.txt").`),
			),
		dagql.NodeFunc("withoutFiles", s.withoutFiles).FollowsFromInputs().
			IsPersistable().
			Doc(`Return a snapshot with files removed`).
			Args(
				dagql.Arg("paths").Doc(`Paths of the files to remove (e.g., ["/file.txt"]).`),
			),
		dagql.NodeFunc("exists", s.exists).FollowsFromInputs().
			IsPersistable().
			Doc(`check if a file or directory exists`).
			Args(
				dagql.Arg("path").Doc(`Path to check (e.g., "/file.txt").`),
				dagql.Arg("expectedType").Doc(`If specified, also validate the type of file (e.g. "REGULAR_TYPE", "DIRECTORY_TYPE", or "SYMLINK_TYPE").`),
				dagql.Arg("doNotFollowSymlinks").Doc(`If specified, do not follow symlinks.`),
			),
		dagql.NodeFunc("stat", s.stat).
			Doc(`Return file status`).
			Args(
				dagql.Arg("path").Doc(`Path to stat (e.g., "/file.txt").`),
				dagql.Arg("doNotFollowSymlinks").Doc(`If specified, do not follow symlinks.`),
			),
		dagql.NodeFunc("directory", s.selectDirectory).FollowsFromInputs().
			Doc(`Retrieves a directory at the given path.`).
			Args(
				dagql.Arg("path").Doc(`Location of the directory to retrieve. Example: "/src"`),
				dagql.Arg("resolveBrokenSymlinks").Doc(`Repair symlinks that directory selection would break. Copy targets from this directory into the result. Preserve working relative links and links that already have no target.`).View(AfterVersion("v1.0.0-beta.26")),
			),
		dagql.NodeFunc("withDirectory", s.withDirectory).FollowsFromInputs().
			IsPersistable().
			View(AllVersion).
			Doc(`Return a snapshot with a directory added`).
			Args(
				dagql.Arg("path").Doc(`Location of the written directory (e.g., "/src/").`),
				dagql.Arg("directory").Doc(`Identifier of the directory to copy.`).View(BeforeVersion("v0.19.0")),
				dagql.Arg("source").Doc(`Identifier of the directory to copy.`).View(AfterVersion("v0.19.0")),
				dagql.Arg("exclude").Doc(`Exclude artifacts that match the given pattern (e.g., ["node_modules/", ".git*"]).`),
				dagql.Arg("include").Doc(`Include only artifacts that match the given pattern (e.g., ["app/", "package.*"]).`),
				dagql.Arg("gitignore").Doc(`Apply .gitignore filter rules inside the directory`),
				dagql.Arg("owner").Doc(`A user:group to set for the copied directory and its contents.`,
					`The user and group can either be an ID (1000:1000) or a name (foo:bar).`,
					`If the group is omitted, it defaults to the same as the user.`),
				dagql.Arg("permissions").Doc(`Permission given to the copied directory and contents (e.g., 0755).`).
					View(AfterVersion("v0.21.0")),
			),
		dagql.NodeFunc("__withDirectoryDockerfileCompat", s.withDirectoryDockerfileCompatContentHashed).
			IsPersistable().
			View(AllVersion).
			Doc(`(Internal-only) Dockerfile-compat directory copy path.`).
			Args(
				dagql.Arg("path").Doc(`Location of the written directory (e.g., "/src/").`),
				dagql.Arg("source").Doc(`Identifier of the directory to copy.`),
				dagql.Arg("exclude").Doc(`Exclude artifacts that match the given pattern (e.g., ["node_modules/", ".git*"]).`),
				dagql.Arg("include").Doc(`Include only artifacts that match the given pattern (e.g., ["app/", "package.*"]).`),
				dagql.Arg("gitignore").Doc(`Apply .gitignore filter rules inside the directory`),
				dagql.Arg("owner").Doc(`A user:group to set for the copied directory and its contents.`,
					`The user and group can either be an ID (1000:1000) or a name (foo:bar).`,
					`If the group is omitted, it defaults to the same as the user.`),
				dagql.Arg("permissions").Doc(`Permission given to the copied directory and contents (e.g., 0755).`),
			),
		dagql.NodeFunc("filter", maintainContentHashing(s.filter, keyFilterWithoutCopy)).FollowsFromInputs().
			Doc(`Return a snapshot with some paths included or excluded`).
			Args(
				dagql.Arg("exclude").Doc(`If set, paths matching one of these glob patterns is excluded from the new snapshot. Example: ["node_modules/", ".git*", ".env"]`),
				dagql.Arg("include").Doc(`If set, only paths matching one of these glob patterns is included in the new snapshot. Example: (e.g., ["app/", "package.*"]).`),
				dagql.Arg("gitignore").Doc(`If set, apply .gitignore rules when filtering the directory.`),
			),
		dagql.NodeFunc("withNewDirectory", s.withNewDirectory).FollowsFromInputs().
			IsPersistable().
			Doc(`Retrieves this directory plus a new directory created at the given path.`).
			Args(
				dagql.Arg("path").Doc(`Location of the directory created (e.g., "/logs").`),
				dagql.Arg("permissions").Doc(`Permission granted to the created directory (e.g., 0777).`),
			),
		dagql.NodeFunc("withoutDirectory", s.withoutDirectory).FollowsFromInputs().
			IsPersistable().
			Doc(`Return a snapshot with a subdirectory removed`).
			Args(
				dagql.Arg("path").Doc(`Path of the subdirectory to remove. Example: ".github/workflows"`),
			),
		dagql.NodeFunc("diff", s.diff).FollowsFromInputs().
			IsPersistable().
			Doc(`Return the difference between this directory and an another directory. The difference is encoded as a directory.`).
			Args(
				dagql.Arg("other").Doc(`The directory to compare against`),
			),
		dagql.NodeFunc("findUp", s.findUp).
			Doc(`Search up the directory tree for a file or directory, and return its path. If no match, return null`).
			Args(
				dagql.Arg("name").Doc(`The name of the file or directory to search for`),
				dagql.Arg("start").Doc(`The path to start the search from`),
			),
		dagql.NodeFunc("changes", s.changes).FollowsFromInputs().
			Doc(
				`Return the difference between this directory and another directory, typically an older snapshot.`,
				`The difference is encoded as a changeset, which also tracks removed files, and can be applied to other directories.`,
			).
			Args(
				dagql.Arg("from").Doc(`The base directory snapshot to compare against`),
			),
		dagql.NodeFunc("withChanges", s.withChanges).FollowsFromInputs().
			IsPersistable().
			Doc(`Return a directory with changes from another directory applied to it.`).
			Args(
				dagql.Arg("changes").Doc(`Changes to apply to the directory`),
			),
		dagql.NodeFunc("export", s.export).
			WithInput(dagql.PerClientInput).
			View(AllVersion).
			DoNotCache("Writes to the local host.").
			Doc(`Writes the contents of the directory to a path on the host.`).
			Args(
				dagql.Arg("path").Doc(`Location of the copied directory (e.g., "logs/").`),
				dagql.Arg("wipe").Doc(`If true, then the host directory will be wiped clean before exporting so that it exactly matches the directory being exported; this means it will delete any files on the host that aren't in the exported dir. If false (the default), the contents of the directory will be merged with any existing contents of the host directory, leaving any existing files on the host that aren't in the exported directory alone.`),
			),
		dagql.NodeFunc("export", s.exportLegacy).
			WithInput(dagql.PerClientInput).
			View(BeforeVersion("v0.12.0")).
			Extend(),
		dagql.NodeFuncWithDynamicInputs("dockerBuild", s.dockerBuild, s.dockerBuildDynamicInputs).
			WithInput(core.EngineDefaultPlatformImplicitInput).
			Doc(`Use Dockerfile compatibility to build a container from this directory. Only use this function for Dockerfile compatibility. Otherwise use the native Container type directly, it is feature-complete and supports all Dockerfile features.`).
			Args(
				dagql.Arg("dockerfile").Doc(`Path to the Dockerfile to use (e.g., "frontend.Dockerfile").`),
				dagql.Arg("platform").Doc(`The platform to build.`),
				dagql.Arg("buildArgs").Doc(`Build arguments to use in the build.`),
				dagql.Arg("target").Doc(`Target build stage to build.`),
				dagql.Arg("secrets").Doc(`Secrets to pass to the build.`,
					`They will be mounted at /run/secrets/[secret-name].`),
				dagql.Arg("noInit").Doc(
					`If set, skip the automatic init process injected into containers created by RUN statements.`,
					`This should only be used if the user requires that their exec processes be the
				pid 1 process in the container. Otherwise it may result in unexpected behavior.`,
				),
				dagql.Arg("ssh").Doc(
					`A socket to use for SSH authentication during the build`,
					`(e.g., for Dockerfile RUN --mount=type=ssh instructions).`,
					`Typically obtained via host.unixSocket() pointing to the SSH_AUTH_SOCK.`),
			),
		dagql.NodeFuncWithDynamicInputs("withPlatform", s.withPlatform, withPlatformDynamicInputs[*core.Directory]).FollowsFromInputs().
			View(AfterVersion("v1.0.0-beta.26")).
			Doc(withPlatformDoc("directory")...).
			Args(
				dagql.Arg("platform").Doc(`The platform the directory's contents are for (e.g., "linux/arm64").`),
			),
		dagql.NodeFunc("withTimestamps", s.withTimestamps).FollowsFromInputs().
			IsPersistable().
			Doc(`Retrieves this directory with all file/dir timestamps set to the given time.`).
			Args(
				dagql.Arg("timestamp").Doc(`Timestamp to set dir/files in.`,
					`Formatted in seconds following Unix epoch (e.g., 1672531199).`),
			),
		dagql.NodeFunc("withPatch", s.withPatch).FollowsFromInputs().
			IsPersistable().
			Experimental("This API is highly experimental and may be removed or replaced entirely.").
			Doc(`Retrieves this directory with the given Git-compatible patch applied.`).
			Args(
				dagql.Arg("patch").Doc(`Patch to apply (e.g., "diff --git a/file.txt b/file.txt\nindex 1234567..abcdef8 100644\n--- a/file.txt\n+++ b/file.txt\n@@ -1,1 +1,1 @@\n-Hello\n+World\n").`),
				dagql.Arg("onConflict").
					Doc(`How to handle hunks that no longer apply to the target content: fail (default), or apply what fits and leave git-style conflict markers where it doesn't.`).
					View(AfterVersion("v1.0.0-0")),
			),
		dagql.NodeFunc("withPatchFile", s.withPatchFile).FollowsFromInputs().
			IsPersistable().
			Experimental("This API is highly experimental and may be removed or replaced entirely.").
			Doc(`Retrieves this directory with the given Git-compatible patch file applied.`).
			Args(
				dagql.Arg("patch").Doc(`File containing the patch to apply`),
				dagql.Arg("onConflict").
					Doc(`How to handle hunks that no longer apply to the target content: fail (default), or apply what fits and leave git-style conflict markers where it doesn't.`).
					View(AfterVersion("v1.0.0-0")),
			),
		dagql.NodeFunc("asGit", s.asGit).FollowsFromInputs().
			Doc(`Converts this directory to a local git repository`),
		dagql.NodeFunc("__withGitUncommitted", s.withGitUncommitted).
			NotReplayable("Reads uncommitted changes from the originating client").
			WithInput(dagql.PerClientInput).
			Doc(`(Internal-only) Apply the calling client checkout's uncommitted changes (including untracked files) to this directory, which must be a checkout of the same HEAD.`),
		dagql.NodeFunc("asWorkspace", s.asWorkspace).FollowsFromInputs().
			View(AfterVersion("v1.0.0-0")).
			Doc("Creates a synthetic workspace from this directory.").
			Args(
				dagql.Arg("cwd").Doc("Current working directory inside the workspace root. Defaults to the workspace root."),
			),
		dagql.NodeFunc("terminal", s.terminal).
			View(AfterVersion("v0.12.0")).
			DoNotCache("Only creates a temporary container for the user to interact with and then returns original parent.").Reevaluate().
			Doc(`Opens an interactive terminal in new container with this directory mounted inside.`).
			Args(
				dagql.Arg("container").Doc(`If set, override the default container used for the terminal.`),
				dagql.Arg("cmd").Doc(`If set, override the container's default terminal command and invoke these command arguments instead.`),
				disableNestingArg,
				legacyNestingArg,
				deprecatedNestingArg,
				dagql.Arg("insecureRootCapabilities").Doc(
					`Execute the command with all root capabilities. This is similar to
			running a command with "sudo" or executing "docker run" with the
			"--privileged" flag. Containerization does not provide any security
			guarantees when using this option. It should only be used when
			absolutely necessary and only with trusted commands.`),
			),
		dagql.NodeFunc("withSymlink", s.withSymlink).FollowsFromInputs().
			IsPersistable().
			Doc(`Return a snapshot with a symlink`).
			Args(
				dagql.Arg("target").Doc(`Location of the file or directory to link to (e.g., "/existing/file").`),
				dagql.Arg("linkName").Doc(`Location where the symbolic link will be created (e.g., "/new-file-link").`),
			),
		dagql.NodeFunc("chown", s.chown).FollowsFromInputs().
			IsPersistable().
			Doc(`Change the owner of the directory contents recursively.`).
			Args(
				dagql.Arg("path").Doc(`Path of the directory to change ownership of (e.g., "/").`),
				dagql.Arg("owner").Doc(`A user:group to set for the mounted directory and its contents.`,
					`The user and group can either be an ID (1000:1000) or a name (foo:bar).`,
					`If the group is omitted, it defaults to the same as the user.`),
			),
		dagql.NodeFunc("withError", s.withError).
			Doc(`Raise an error.`).
			Args(
				dagql.Arg("err").Doc(`Message of the error to raise. If empty, the error will be ignored.`),
			),
	}).Install(srv)

	dagql.Fields[*core.SearchResult]{}.Install(srv)
	dagql.Fields[*core.SearchSubmatch]{}.Install(srv)
	dagql.Fields[*core.DiffStat]{}.Install(srv)

	dagql.Fields[*core.Changeset]{
		Syncer[*core.Changeset]().
			Doc(`Force evaluation in the engine.`),
		dagql.NodeFunc("filter", s.changesetFilter).FollowsFromInputs().
			View(AfterVersion("v1.0.0-0")).
			IsPersistable().
			Doc("Select changes matching the supplied glob patterns, preserving their original baseline.",
				"Includes additions, modifications, and deletions. Selecting only one side of a rename yields an addition or deletion.").
			Args(
				dagql.Arg("include").Doc("Only include changes at paths matching these patterns. Empty includes all paths."),
				dagql.Arg("exclude").Doc("Exclude changes at paths matching these patterns."),
			),
		dagql.NodeFunc("layer", s.changesetLayer).
			Doc(`Return a snapshot containing only the created and modified files`),
		dagql.NodeFunc("asPatch", s.changesetAsPatch).FollowsFromInputs().
			Doc(`Return a Git-compatible patch of the changes`),
		dagql.NodeFunc("export", s.changesetExport).
			WithInput(dagql.PerClientInput).
			DoNotCache("Writes to the local host.").
			Doc(`Applies the diff represented by this changeset to a path on the host.`).
			Args(
				dagql.Arg("path").Doc(`Location of the copied directory (e.g., "logs/").`),
			),
		dagql.NodeFunc("isEmpty", s.changesetEmpty).
			Doc(`Returns true if the changeset is empty (i.e. there are no changes).`),
		dagql.NodeFunc("addedPaths", s.changesetAddedPaths).
			IsPersistable().
			Doc(`Files and directories that were added in the newer directory.`),
		dagql.NodeFunc("modifiedPaths", s.changesetModifiedPaths).
			IsPersistable().
			Doc(`Files and directories that existed before and were updated in the newer directory.`),
		dagql.NodeFunc("removedPaths", s.changesetRemovedPaths).
			IsPersistable().
			Doc(`Files and directories that were removed. Directories are indicated by a trailing slash, and their child paths are not included.`),
		dagql.NodeFunc("diffStats", s.changesetDiffStats).FollowsFromInputs().
			IsPersistable().
			Doc(`Structured per-path diff statistics (kind and line counts) for this changeset.`),
		dagql.NodeFunc("withChangeset", s.changesetWithChangeset).FollowsFromInputs().
			IsPersistable().
			Doc(`Add changes to an existing changeset`,
				`By default the operation will fail in case of conflicts, for instance a file modified in both changesets. The behavior can be adjusted using onConflict argument`).
			Args(
				dagql.Arg("changes").Doc(`Changes to merge into the actual changeset`),
				dagql.Arg("onConflict").Doc(`What to do on a merge conflict`),
			),
		dagql.NodeFunc("__mergeForWorkspaceCommit", s.changesetMergeForWorkspaceCommit).FollowsFromInputs().
			IsPersistable().
			View(AllVersion).
			Doc(`(Internal-only) Reconcile approved workspace edits with incoming commit changes.`),
		dagql.NodeFunc("__mergeWithChangeset", s.changesetMergeWithChangeset).FollowsFromInputs().
			IsPersistable().
			View(AllVersion).
			Doc(`(Internal-only) Produce the directory obtained by merging another changeset.`),
		dagql.NodeFunc("__mergeWithChangesets", s.changesetMergeWithChangesets).FollowsFromInputs().
			IsPersistable().
			View(AllVersion).
			Doc(`(Internal-only) Produce the directory obtained by merging two or more ordered, nonempty changesets.`),
		dagql.NodeFunc("withChangesets", s.changesetWithChangesets).FollowsFromInputs().
			IsPersistable().
			// ensure we are not exposing this feature on engines < v0.15.0
			// before v0.15.0 the Go codegen can't handle the same value in multiple enums
			// withChangeset and withChangesets features are using two different enums with some common values
			// withChangesets will only be visible on engines >= v0.15.0
			View(AfterVersion("v0.15.0")).
			Doc(`Add changes from multiple changesets, merging each one in turn`,
				`This is more efficient than chaining multiple withChangeset calls when merging many changesets.`,
				`The merge follows renames: a file that one changeset renames and another edits is merged at its new path.`,
				`Only FAIL and FAIL_EARLY conflict strategies are supported.`).
			Args(
				dagql.Arg("changes").Doc(`List of changesets to merge into the actual changeset`),
				dagql.Arg("onConflict").Doc(`What to do on a merge conflict`),
			),
	}.Install(srv)
	dagql.Fields[*core.Query]{
		dagql.Func("changeset", s.changeset).FollowsFromInputs().
			Doc(`Creates an empty changeset`),
	}.Install(srv)

	core.ChangesetMergeConflictEnum.Install(srv)
	ChangesetsMergeConflictEnum.Install(srv)
	core.DiffStatKindEnum.Install(srv)
}

type directoryPipelineArgs struct {
	Name        string
	Description string                             `default:""`
	Labels      []dagql.InputObject[PipelineLabel] `default:"[]"`
}

func (s *directorySchema) pipeline(ctx context.Context, parent *core.Directory, args directoryPipelineArgs) (*core.Directory, error) {
	// deprecated and a no-op
	return parent, nil
}

func (s *directorySchema) directory(ctx context.Context, parent dagql.ObjectResult[*core.Query], _ struct{}) (inst dagql.ObjectResult[*core.Directory], rerr error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	platform := parent.Self().Platform()

	dir := &core.Directory{
		Platform: platform,
		Dir:      new(core.LazyAccessor[string, *core.Directory]),
		Snapshot: new(core.LazyAccessor[bkcache.ImmutableRef, *core.Directory]),
		Lazy:     &core.DirectoryScratchLazy{LazyState: core.NewLazyState()},
	}
	dir.SetPath("/")

	inst, err = dagql.NewObjectResultForCurrentCall(ctx, srv, dir)
	if err != nil {
		return inst, err
	}
	return inst, nil
}

type subdirectoryArgs struct {
	ResolveBrokenSymlinks bool `default:"false"`
	Path                  string
}

func (s *directorySchema) subdirectory(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Directory],
	args subdirectoryArgs,
) (res dagql.ObjectResult[*core.Directory], err error) {
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return res, err
	}
	srv, err := query.Server.Server(ctx)
	if err != nil {
		return res, err
	}
	dir, err := parent.Self().Subdirectory(ctx, parent, args.Path, args.ResolveBrokenSymlinks)
	if err != nil {
		return res, err
	}
	return dagql.NewObjectResultForCurrentCall(ctx, srv, dir)
}

type withNewDirectoryArgs struct {
	Path        string
	Permissions int `default:"0644"`
}

func (s *directorySchema) withNewDirectory(ctx context.Context, parent dagql.ObjectResult[*core.Directory], args withNewDirectoryArgs) (inst dagql.ObjectResult[*core.Directory], err error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}

	dir := &core.Directory{
		Platform: parent.Self().Platform,
		Services: slices.Clone(parent.Self().Services),
		Lazy: &core.DirectoryWithNewDirectoryLazy{
			LazyState:   core.NewLazyState(),
			Parent:      parent,
			Dest:        args.Path,
			Permissions: fs.FileMode(args.Permissions),
		},
		Dir:      new(core.LazyAccessor[string, *core.Directory]),
		Snapshot: new(core.LazyAccessor[bkcache.ImmutableRef, *core.Directory]),
	}
	if parentDir, ok := parent.Self().Dir.Peek(); ok {
		dir.SetPath(parentDir)
	}
	return dagql.NewObjectResultForCurrentCall(ctx, srv, dir)
}

type WithDirectoryArgs struct {
	Path        string
	Owner       string `default:""`
	Permissions dagql.Optional[dagql.Int]

	Source    core.DirectoryID
	Directory core.DirectoryID // legacy, use Source instead

	core.CopyFilter
}

// directoryWithDirectoryArgs adds to withDirectory's arguments the path within
// the source to copy, for the engine's own reads of a path within a directory
// whose rules, such as its .gitignore files, apply from its root.
type directoryWithDirectoryArgs struct {
	WithDirectoryArgs
	SourcePath string `internal:"true" default:""`
}

func (s *directorySchema) withDirectory(ctx context.Context, parent dagql.ObjectResult[*core.Directory], args directoryWithDirectoryArgs) (res dagql.ObjectResult[*core.Directory], _ error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return res, err
	}
	src := cmp.Or(args.Source, args.Directory)
	srcDir, err := src.Load(ctx, srv)
	if err != nil {
		return res, err
	}
	var perms *int
	if args.Permissions.Valid {
		p := int(args.Permissions.Value)
		perms = &p
	}

	dir := &core.Directory{
		Platform: parent.Self().Platform,
		Services: slices.Clone(parent.Self().Services),
		Lazy: &core.DirectoryWithDirectoryLazy{
			LazyState:   core.NewLazyState(),
			Parent:      parent,
			DestDir:     args.Path,
			Source:      srcDir,
			SourcePath:  args.SourcePath,
			Filter:      args.CopyFilter,
			Owner:       args.Owner,
			Permissions: perms,
		},
		Dir:      new(core.LazyAccessor[string, *core.Directory]),
		Snapshot: new(core.LazyAccessor[bkcache.ImmutableRef, *core.Directory]),
	}
	if parentDir, ok := parent.Self().Dir.Peek(); ok {
		dir.SetPath(parentDir)
	}

	res, err = dagql.NewObjectResultForCurrentCall(ctx, srv, dir)
	if err != nil {
		return res, err
	}
	return withDirectoryContentDigest(ctx, res, parent, srcDir, args.WithDirectoryArgs, args.SourcePath, perms)
}

// withDirectoryContentDigest keys a copy of one content-keyed directory into
// another by the parent's content, what the copy takes from its source
// (copySourceDigest) and the copy's arguments, as a Dockerfile COPY is keyed
// (withDirectoryDockerfileCompatContentHashed). So a directory put together
// from content-keyed parts stays content-keyed, and what is read from it
// afterwards, such as a subdirectory, is keyed by what it holds rather than by
// every part it was made from. The digest comes from the inputs' digests, so
// the copy stays lazy. Either side without a content digest that says what it
// holds (dagql.ResultCall.JoinableContentDigest) leaves the copy keyed by its
// recipe.
func withDirectoryContentDigest(
	ctx context.Context,
	res dagql.ObjectResult[*core.Directory],
	parent dagql.ObjectResult[*core.Directory],
	src dagql.ObjectResult[*core.Directory],
	args WithDirectoryArgs,
	sourcePath string,
	perms *int,
) (dagql.ObjectResult[*core.Directory], error) {
	// Both are read before their digests are asked for, if they are reads of
	// trees of their own.
	parent, err := keyedSparseRead(ctx, parent)
	if err != nil {
		return res, err
	}
	src, err = keyedSparseRead(ctx, src)
	if err != nil {
		return res, err
	}
	parentCall, err := parent.ResultCall()
	if err != nil {
		return res, err
	}
	if parentCall.JoinableContentDigest() == "" {
		return res, nil
	}
	permissions := "unset"
	if perms != nil {
		permissions = strconv.Itoa(*perms)
	}
	return res.WithDigestOver(ctx, func(digests dagql.InputDigests) (digest.Digest, error) {
		srcDgst, err := copySourceDigest(ctx, digests, src, args.Gitignore)
		if err != nil || srcDgst == "" {
			return "", err
		}
		parentDgst, err := digests.Of(ctx, parent)
		if err != nil {
			return "", err
		}
		in := []string{
			"__withDirectory",
			string(parentDgst),
			args.Path,
			args.Owner,
			permissions,
			strconv.FormatBool(args.Gitignore),
			strconv.Itoa(len(args.Include)),
		}
		in = append(in, args.Include...)
		in = append(in, strconv.Itoa(len(args.Exclude)))
		in = append(in, args.Exclude...)
		in = append(in, string(srcDgst))
		if sourcePath != "" {
			in = append(in, "sourcePath", sourcePath)
		}
		return hashutil.HashStrings(in...), nil
	})
}

// copySourceDigest is what a copy of src, into a directory or a container, is
// keyed by: the hash of the files under src's root (Directory.FilesDigest).
// A copy keeps those files and not where they were rooted, so the same files
// copied to the same place from two roots are one result. A directory rooted
// at / is keyed by its files alone, and one with no files hash by what its
// content digest says, so for those it is src's content digest. A copy that
// applies .gitignore rules reads them only from src's root down, so the files
// are all it needs. It is still keyed by src's content digest, which also says
// where src is rooted: a stricter key than the copy needs, kept as it was. It
// is "" when src has no content digest. A src that is a read of a tree of its own
// has none until it is read (keyedSparseRead).
func copySourceDigest(ctx context.Context, digests dagql.InputDigests, src dagql.ObjectResult[*core.Directory], gitignore bool) (digest.Digest, error) {
	srcCall, err := src.ResultCall()
	if err != nil {
		return "", err
	}
	if srcCall.JoinableContentDigest() == "" {
		return "", nil
	}
	if filesDgst := src.Self().FilesDigest(); filesDgst != "" && !gitignore {
		return filesDgst, nil
	}
	return digests.Of(ctx, src)
}

type WithDirectoryDockerfileCompatArgs struct {
	Path        string
	Owner       string `default:""`
	Permissions dagql.Optional[dagql.Int]

	SrcPath                          string `internal:"true" default:""`
	FollowSymlink                    bool   `internal:"true" default:"false"`
	DirCopyContents                  bool   `internal:"true" default:"false"`
	AttemptUnpackDockerCompatibility bool   `internal:"true" default:"false"`
	CreateDestPath                   bool   `internal:"true" default:"false"`
	AllowWildcard                    bool   `internal:"true" default:"false"`
	AllowEmptyWildcard               bool   `internal:"true" default:"false"`
	AlwaysReplaceExistingDestPaths   bool   `internal:"true" default:"false"`

	Source core.DirectoryID

	core.CopyFilter
}

func (s *directorySchema) withDirectoryDockerfileCompat(ctx context.Context, parent dagql.ObjectResult[*core.Directory], args WithDirectoryDockerfileCompatArgs) (dagql.ObjectResult[*core.Directory], error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return dagql.ObjectResult[*core.Directory]{}, err
	}

	srcDir, err := args.Source.Load(ctx, srv)
	if err != nil {
		return dagql.ObjectResult[*core.Directory]{}, err
	}

	var perms *int
	if args.Permissions.Valid {
		p := int(args.Permissions.Value)
		perms = &p
	}

	dir := &core.Directory{
		Platform: parent.Self().Platform,
		Services: slices.Clone(parent.Self().Services),
		Lazy: &core.DirectoryWithDirectoryDockerfileCompatLazy{
			LazyState:                        core.NewLazyState(),
			Parent:                           parent,
			DestDir:                          args.Path,
			SrcPath:                          args.SrcPath,
			Source:                           srcDir,
			Filter:                           args.CopyFilter,
			Owner:                            args.Owner,
			Permissions:                      perms,
			FollowSymlink:                    args.FollowSymlink,
			DirCopyContents:                  args.DirCopyContents,
			AttemptUnpackDockerCompatibility: args.AttemptUnpackDockerCompatibility,
			CreateDestPath:                   args.CreateDestPath,
			AllowWildcard:                    args.AllowWildcard,
			AllowEmptyWildcard:               args.AllowEmptyWildcard,
			AlwaysReplaceExistingDestPaths:   args.AlwaysReplaceExistingDestPaths,
		},
		Dir:      new(core.LazyAccessor[string, *core.Directory]),
		Snapshot: new(core.LazyAccessor[bkcache.ImmutableRef, *core.Directory]),
	}
	if parentDir, ok := parent.Self().Dir.Peek(); ok {
		dir.SetPath(parentDir)
	}
	return dagql.NewObjectResultForCurrentCall(ctx, srv, dir)
}

// withDirectoryDockerfileCompatContentHashed wraps withDirectoryDockerfileCompat
// and gives the result a content-based cache identity so unrelated build-context
// changes don't re-key downstream calls.
//
// Like BuildKit's COPY cache key, the identity of an unfiltered copy is its
// parent's, its arguments and the content it copies from its source. Hashing
// the copied result instead reads every file of the parent, which for a
// Dockerfile stage is the whole image built so far, on every copy that runs.
// A filtered copy (--exclude) still hashes its result: a source hash would
// have to apply the copy's filters exactly as the copy does.
//
// A filtered copy of a whole source, with no SrcPath, is .dockerignore's: every
// COPY names a path. Like Directory.filter (maintainContentHashing), it hashes
// its result only if the source is content hashed, and stays lazy otherwise.
func (s *directorySchema) withDirectoryDockerfileCompatContentHashed(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Directory],
	args WithDirectoryDockerfileCompatArgs,
) (dagql.ObjectResult[*core.Directory], error) {
	if !args.CopyFilter.IsEmpty() {
		if args.SrcPath == "" {
			hashed, err := isContentHashedSource(ctx, args.Source)
			if err != nil {
				return dagql.ObjectResult[*core.Directory]{}, err
			}
			if !hashed {
				return s.withDirectoryDockerfileCompat(ctx, parent, args)
			}
		}
		return s.withDirectoryDockerfileCompatResultHashed(ctx, parent, args)
	}

	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return dagql.ObjectResult[*core.Directory]{}, err
	}
	srcDir, err := args.Source.Load(ctx, srv)
	if err != nil {
		return dagql.ObjectResult[*core.Directory]{}, err
	}
	dagqlCache, err := dagql.EngineCache(ctx)
	if err != nil {
		return dagql.ObjectResult[*core.Directory]{}, err
	}
	if err := dagqlCache.Evaluate(ctx, srcDir); err != nil {
		return dagql.ObjectResult[*core.Directory]{}, fmt.Errorf("failed to content hash dockerfile copy: evaluate source: %w", err)
	}
	srcSnapshot, err := srcDir.Self().Snapshot.GetOrEval(ctx, srcDir.Result)
	if err != nil {
		return dagql.ObjectResult[*core.Directory]{}, fmt.Errorf("failed to content hash dockerfile copy: source snapshot: %w", err)
	}
	srcRoot, err := srcDir.Self().Dir.GetOrEval(ctx, srcDir.Result)
	if err != nil {
		return dagql.ObjectResult[*core.Directory]{}, fmt.Errorf("failed to content hash dockerfile copy: source path: %w", err)
	}
	srcHash := "empty"
	if srcSnapshot != nil {
		dgst, err := core.GetContentHashFromCopySources(ctx, srcSnapshot, srcRoot, args.SrcPath)
		if err != nil {
			return dagql.ObjectResult[*core.Directory]{}, fmt.Errorf("failed to content hash dockerfile copy of %q: %w", args.SrcPath, err)
		}
		srcHash = string(dgst)
	}
	// A taught content digest is a global alias for the result's cache
	// identity, so it covers every argument but the source, whose copied
	// content srcHash stands for.
	permissions := "unset"
	if args.Permissions.Valid {
		permissions = strconv.Itoa(int(args.Permissions.Value))
	}

	res, err := s.withDirectoryDockerfileCompat(ctx, parent, args)
	if err != nil {
		return res, err
	}
	return res.WithDigestOver(ctx, func(digests dagql.InputDigests) (digest.Digest, error) {
		parentDgst, err := digests.Of(ctx, parent)
		if err != nil {
			return "", fmt.Errorf("failed to content hash dockerfile copy: parent digest: %w", err)
		}
		return hashutil.HashStrings(
			"__withDirectoryDockerfileCompat",
			string(parentDgst),
			args.Path,
			args.Owner,
			permissions,
			args.SrcPath,
			strconv.FormatBool(args.FollowSymlink),
			strconv.FormatBool(args.DirCopyContents),
			strconv.FormatBool(args.AttemptUnpackDockerCompatibility),
			strconv.FormatBool(args.CreateDestPath),
			strconv.FormatBool(args.AllowWildcard),
			strconv.FormatBool(args.AllowEmptyWildcard),
			strconv.FormatBool(args.AlwaysReplaceExistingDestPaths),
			srcHash,
		), nil
	})
}

// isContentHashedSource reports whether the directory has a content digest,
// reading it first if it is a read of a tree of its own (keyedSparseRead).
func isContentHashedSource(ctx context.Context, id core.DirectoryID) (bool, error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return false, err
	}
	src, err := id.Load(ctx, srv)
	if err != nil {
		return false, err
	}
	src, err = keyedSparseRead(ctx, src)
	if err != nil {
		return false, err
	}
	call, err := src.ResultCall()
	if err != nil {
		return false, err
	}
	return call.ContentDigest() != "", nil
}

// withDirectoryDockerfileCompatResultHashed performs the copy and content
// hashes its whole result.
func (s *directorySchema) withDirectoryDockerfileCompatResultHashed(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Directory],
	args WithDirectoryDockerfileCompatArgs,
) (dagql.ObjectResult[*core.Directory], error) {
	res, err := s.withDirectoryDockerfileCompat(ctx, parent, args)
	if err != nil {
		return res, err
	}
	if res.Self() == nil {
		return res, fmt.Errorf("failed to content hash dockerfile copy: nil directory result")
	}
	// On errors past this point the result may hold a committed snapshot that
	// dagql never attached, so release it instead of leaking the ref.
	releaseErr := func(err error) (dagql.ObjectResult[*core.Directory], error) {
		_ = res.Self().OnRelease(context.WithoutCancel(ctx))
		return dagql.ObjectResult[*core.Directory]{}, err
	}
	if lazy := res.Self().LazyEvalFunc(); lazy != nil {
		if err := lazy(ctx); err != nil {
			return releaseErr(fmt.Errorf("failed to content hash dockerfile copy: %w", err))
		}
	}
	snapshot, ok := res.Self().Snapshot.Peek()
	if !ok {
		return releaseErr(fmt.Errorf("failed to content hash dockerfile copy: snapshot unset"))
	}
	dirPath, ok := res.Self().Dir.Peek()
	if !ok {
		return releaseErr(fmt.Errorf("failed to content hash dockerfile copy: directory path unset"))
	}
	dgst, filesDgst, err := core.GetContentHashFromDirectory(ctx, snapshot, dirPath)
	if err != nil {
		return releaseErr(fmt.Errorf("failed to content hash dockerfile copy: %w", err))
	}
	res.Self().SetFilesDigest(filesDgst)
	res, err = res.WithContentDigest(ctx, dgst, core.TreeLabels(dirPath)...)
	if err != nil {
		return releaseErr(fmt.Errorf("failed to content hash dockerfile copy: %w", err))
	}
	return res, nil
}

type FilterArgs struct {
	core.CopyFilter
}

func (s *directorySchema) filter(ctx context.Context, parent dagql.ObjectResult[*core.Directory], args FilterArgs) (inst dagql.ObjectResult[*core.Directory], err error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}

	var filtered dagql.ObjectResult[*core.Directory]
	parentID, err := parent.ID()
	if err != nil {
		return inst, err
	}
	err = srv.Select(ctx, srv.Root(), &filtered,
		dagql.Selector{Field: "directory"}, // scratch
		dagql.Selector{Field: "withDirectory", Args: []dagql.NamedInput{
			{Name: "path", Value: dagql.String("/")},
			{Name: "source", Value: dagql.NewID[*core.Directory](parentID)},
			{Name: "exclude", Value: dagql.ArrayInput[dagql.String](dagql.NewStringArray(args.Exclude...))},
			{Name: "include", Value: dagql.ArrayInput[dagql.String](dagql.NewStringArray(args.Include...))},
			{Name: "gitignore", Value: dagql.Boolean(args.Gitignore)},
			{Name: "owner", Value: dagql.String("")},
		}},
	)
	if err != nil {
		return inst, fmt.Errorf("failed to filter: %w", err)
	}
	return filtered, nil
}

// withPlatform is a directory of its parent's contents, declared: its own
// result, whose call carries the declaration's identity to every engine the
// result goes to, such as in the entries an engine image ships. The contents
// are copied into a directory of their own: a directory read from a
// command's container sits on that container's filesystem, the platform it
// ran on's, which an engine of the declared platform has no use for.
func (s *directorySchema) withPlatform(ctx context.Context, parent dagql.ObjectResult[*core.Directory], args withPlatformArgs) (inst dagql.ObjectResult[*core.Directory], err error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	var scratch dagql.ObjectResult[*core.Directory]
	if err := srv.Select(ctx, srv.Root(), &scratch, dagql.Selector{Field: "directory"}); err != nil {
		return inst, err
	}
	dir := &core.Directory{
		Platform: args.Platform,
		Services: slices.Clone(parent.Self().Services),
		Lazy: &core.DirectoryWithDirectoryLazy{
			LazyState:        core.NewLazyState(),
			Parent:           scratch,
			DestDir:          "/",
			Source:           parent,
			DeclaredPlatform: &args.Platform,
		},
		Dir:      new(core.LazyAccessor[string, *core.Directory]),
		Snapshot: new(core.LazyAccessor[bkcache.ImmutableRef, *core.Directory]),
	}
	if scratchDir, ok := scratch.Self().Dir.Peek(); ok {
		dir.SetPath(scratchDir)
	}
	return dagql.NewObjectResultForCurrentCall(ctx, srv, dir)
}

type dirWithTimestampsArgs struct {
	Timestamp int
}

//nolint:dupl // symmetric with fileSchema.chown; each builds its own lazy object type
func (s *directorySchema) withTimestamps(ctx context.Context, parent dagql.ObjectResult[*core.Directory], args dirWithTimestampsArgs) (inst dagql.ObjectResult[*core.Directory], err error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	dir := &core.Directory{
		Platform: parent.Self().Platform,
		Services: slices.Clone(parent.Self().Services),
		Lazy: &core.DirectoryWithTimestampsLazy{
			LazyState: core.NewLazyState(),
			Parent:    parent,
			Timestamp: args.Timestamp,
		},
		Dir:      new(core.LazyAccessor[string, *core.Directory]),
		Snapshot: new(core.LazyAccessor[bkcache.ImmutableRef, *core.Directory]),
	}
	if parentDir, ok := parent.Self().Dir.Peek(); ok {
		dir.SetPath(parentDir)
	}
	return dagql.NewObjectResultForCurrentCall(ctx, srv, dir)
}

func (s *directorySchema) name(ctx context.Context, parent dagql.ObjectResult[*core.Directory], args struct{}) (dagql.String, error) {
	dirPath, err := parent.Self().PathOrEval(ctx, parent)
	if err != nil {
		return "", err
	}
	name := path.Base(dirPath)
	if core.SupportsDirSlash(ctx) {
		name = strings.TrimSuffix(name, "/") + "/"
	}
	return dagql.NewString(name), nil
}

type entriesArgs struct {
	Path dagql.Optional[dagql.String]
}

func (s *directorySchema) entries(ctx context.Context, parent dagql.ObjectResult[*core.Directory], args entriesArgs) (dagql.Array[dagql.String], error) {
	ents, err := parent.Self().Entries(ctx, parent, args.Path.Value.String())
	if err != nil {
		return nil, err
	}
	return dagql.NewStringArray(ents...), nil
}

type globArgs struct {
	Pattern string
}

func (s *directorySchema) glob(ctx context.Context, parent dagql.ObjectResult[*core.Directory], args globArgs) (dagql.Array[dagql.String], error) {
	ents, err := parent.Self().Glob(ctx, parent, args.Pattern)
	if err != nil {
		return nil, err
	}
	return dagql.NewStringArray(ents...), nil
}

type searchArgs struct {
	core.SearchOpts
	Paths []string `default:"[]"`
	Globs []string `default:"[]"`
}

func (s *directorySchema) search(ctx context.Context, parent dagql.ObjectResult[*core.Directory], args searchArgs) (dagql.Array[*core.SearchResult], error) {
	return parent.Self().Search(ctx, parent, args.SearchOpts, true, args.Paths, args.Globs)
}

type withPatchArgs struct {
	Patch      string
	OnConflict core.PatchConflict `default:"FAIL"`
}

func (s *directorySchema) withPatch(ctx context.Context, parent dagql.ObjectResult[*core.Directory], args withPatchArgs) (inst dagql.ObjectResult[*core.Directory], _ error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	var patchFile dagql.ObjectResult[*core.File]
	if err := srv.Select(ctx, srv.Root(), &patchFile, dagql.Selector{
		Field: "file",
		Args: []dagql.NamedInput{
			{Name: "name", Value: dagql.String("patch")},
			{Name: "contents", Value: dagql.String(args.Patch)},
		},
	}); err != nil {
		return inst, err
	}
	dir := &core.Directory{
		Platform: parent.Self().Platform,
		Services: slices.Clone(parent.Self().Services),
		Lazy: &core.DirectoryWithPatchFileLazy{
			LazyState:  core.NewLazyState(),
			Parent:     parent,
			Patch:      patchFile,
			OnConflict: args.OnConflict,
		},
		Dir:      new(core.LazyAccessor[string, *core.Directory]),
		Snapshot: new(core.LazyAccessor[bkcache.ImmutableRef, *core.Directory]),
	}
	if parentDir, ok := parent.Self().Dir.Peek(); ok {
		dir.SetPath(parentDir)
	}
	return dagql.NewObjectResultForCurrentCall(ctx, srv, dir)
}

type withPatchFileArgs struct {
	Patch      core.FileID
	OnConflict core.PatchConflict `default:"FAIL"`
}

func (s *directorySchema) withPatchFile(ctx context.Context, parent dagql.ObjectResult[*core.Directory], args withPatchFileArgs) (inst dagql.ObjectResult[*core.Directory], _ error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}

	patchFile, err := args.Patch.Load(ctx, srv)
	if err != nil {
		return inst, err
	}
	dir := &core.Directory{
		Platform: parent.Self().Platform,
		Services: slices.Clone(parent.Self().Services),
		Lazy: &core.DirectoryWithPatchFileLazy{
			LazyState:  core.NewLazyState(),
			Parent:     parent,
			Patch:      patchFile,
			OnConflict: args.OnConflict,
		},
		Dir:      new(core.LazyAccessor[string, *core.Directory]),
		Snapshot: new(core.LazyAccessor[bkcache.ImmutableRef, *core.Directory]),
	}
	if parentDir, ok := parent.Self().Dir.Peek(); ok {
		dir.SetPath(parentDir)
	}
	return dagql.NewObjectResultForCurrentCall(ctx, srv, dir)
}

func (s *directorySchema) digest(ctx context.Context, parent dagql.ObjectResult[*core.Directory], args struct{}) (dagql.String, error) {
	// A directory whose call records the digest of its tree has it already:
	// reading it evaluates nothing, so the digest of a lazy filter makes no
	// copy.
	if dgst, ok := core.TreeDigest(parent); ok {
		return dagql.NewString(dgst.String()), nil
	}
	digest, err := parent.Self().Digest(ctx, parent)
	if err != nil {
		return "", err
	}

	return dagql.NewString(digest), nil
}

type dirFileArgs struct {
	Path string
}

func (s *directorySchema) file(ctx context.Context, parent dagql.ObjectResult[*core.Directory], args dirFileArgs) (inst dagql.ObjectResult[*core.File], _ error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get dagql server: %w", err)
	}

	f, err := parent.Self().Subfile(ctx, parent, args.Path)
	if err != nil {
		return inst, err
	}
	fileResult, err := dagql.NewObjectResultForCurrentCall(ctx, srv, f)
	if err != nil {
		return inst, err
	}

	// Do not evaluate a lazy parent: it can run container commands. Such a
	// file has no content digest, so its cache key is its recipe. A parent
	// merged from another engine's record of an operation that completed
	// there is no lazy parent: it was evaluated where it ran, and its sync
	// here leaves its content to its reader. The file is read from it,
	// downloaded or computed, and keyed by its content, as it was there.
	//
	// A filter keyed without its copy is pending too, but the copy is of a
	// source that was evaluated to key it, so reading a file of it runs no
	// command. Its file is keyed by its content, and not by the digest of the
	// filter, which any other file the filter selects changes.
	if dagql.HasPendingLazyComputation(parent) && !dagql.CompletedElsewhere(parent) && !core.KeyedWithoutCopy(parent) {
		return fileResult, nil
	}

	if lazy := fileResult.Self().LazyEvalFunc(); lazy != nil {
		if err := lazy(ctx); err != nil {
			return inst, err
		}
	}

	dgst, err := core.FileContentDigest(ctx, fileResult.Self())
	if err != nil {
		return inst, err
	}

	return fileResult.WithContentDigest(ctx, dgst)
}

type WithNewFileArgs struct {
	Path        string
	Contents    string
	Permissions int `default:"0644"`
}

func (s *directorySchema) withNewFile(ctx context.Context, parent dagql.ObjectResult[*core.Directory], args WithNewFileArgs) (inst dagql.ObjectResult[*core.Directory], err error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	if err := core.ValidateFileName(args.Path); err != nil {
		return inst, err
	}

	dir := &core.Directory{
		Platform: parent.Self().Platform,
		Services: slices.Clone(parent.Self().Services),
		Lazy: &core.DirectoryWithNewFileLazy{
			LazyState:   core.NewLazyState(),
			Parent:      parent,
			Dest:        args.Path,
			Content:     []byte(args.Contents),
			Permissions: fs.FileMode(args.Permissions),
		},
		Dir:      new(core.LazyAccessor[string, *core.Directory]),
		Snapshot: new(core.LazyAccessor[bkcache.ImmutableRef, *core.Directory]),
	}
	if parentDir, ok := parent.Self().Dir.Peek(); ok {
		dir.SetPath(parentDir)
	}

	return dagql.NewObjectResultForCurrentCall(ctx, srv, dir)
}

type WithFileArgs struct {
	Path        string
	Source      core.FileID
	Permissions dagql.Optional[dagql.Int]
	Owner       string `default:""`
	// Hidden internal arg used for LLB fidelity; default preserves existing behavior.
	DoNotCreateDestPath bool `internal:"true" default:"false"`
	// Hidden internal arg used for LLB fidelity; when set, copy behavior matches
	// BuildKit ADD archive auto-unpack compatibility semantics.
	AttemptUnpackDockerCompatibility bool `internal:"true" default:"false"`
}

func (s *directorySchema) withFile(ctx context.Context, parent dagql.ObjectResult[*core.Directory], args WithFileArgs) (inst dagql.ObjectResult[*core.Directory], err error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}

	var perms *int
	if args.Permissions.Valid {
		p := int(args.Permissions.Value)
		perms = &p
	}

	file, err := args.Source.Load(ctx, srv)
	if err != nil {
		return inst, err
	}
	dir := &core.Directory{
		Platform: parent.Self().Platform,
		Services: slices.Clone(parent.Self().Services),
		Lazy: &core.DirectoryWithFileLazy{
			LazyState:                        core.NewLazyState(),
			Parent:                           parent,
			DestPath:                         args.Path,
			Source:                           file,
			Permissions:                      perms,
			Owner:                            args.Owner,
			DoNotCreateDestPath:              args.DoNotCreateDestPath,
			AttemptUnpackDockerCompatibility: args.AttemptUnpackDockerCompatibility,
		},
		Dir:      new(core.LazyAccessor[string, *core.Directory]),
		Snapshot: new(core.LazyAccessor[bkcache.ImmutableRef, *core.Directory]),
	}
	if parentDir, ok := parent.Self().Dir.Peek(); ok {
		dir.SetPath(parentDir)
	}
	return dagql.NewObjectResultForCurrentCall(ctx, srv, dir)
}

type WithFilesArgs struct {
	Path        string
	Sources     []core.FileID
	Permissions dagql.Optional[dagql.Int]
}

func (s *directorySchema) withFiles(ctx context.Context, parent dagql.ObjectResult[*core.Directory], args WithFilesArgs) (inst dagql.ObjectResult[*core.Directory], err error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}

	files, err := dagql.LoadIDResults(ctx, srv, args.Sources)
	if err != nil {
		return inst, err
	}
	if len(files) == 0 {
		return parent, nil
	}

	paths, err := core.SourceFilePaths(ctx, files)
	if err != nil {
		return inst, err
	}
	destPaths := make([]string, len(paths))
	for i, filePath := range paths {
		destPaths[i] = path.Join(args.Path, path.Base(filePath))
	}

	// One file is the same as withFile, so share its result.
	if len(files) == 1 {
		fileID, err := files[0].ID()
		if err != nil {
			return inst, err
		}
		withFileArgs := []dagql.NamedInput{
			{Name: "path", Value: dagql.String(destPaths[0])},
			{Name: "source", Value: dagql.NewID[*core.File](fileID)},
		}
		if args.Permissions.Valid {
			withFileArgs = append(withFileArgs, dagql.NamedInput{
				Name:  "permissions",
				Value: dagql.Opt(args.Permissions.Value),
			})
		}
		err = srv.Select(ctx, parent, &inst, dagql.Selector{
			Field: "withFile",
			Args:  withFileArgs,
		})
		return inst, err
	}

	var perms *int
	if args.Permissions.Valid {
		p := int(args.Permissions.Value)
		perms = &p
	}

	dir := &core.Directory{
		Platform: parent.Self().Platform,
		Services: slices.Clone(parent.Self().Services),
		Lazy: &core.DirectoryWithFilesLazy{
			LazyState:   core.NewLazyState(),
			Parent:      parent,
			DestPaths:   destPaths,
			Sources:     files,
			Permissions: perms,
		},
		Dir:      new(core.LazyAccessor[string, *core.Directory]),
		Snapshot: new(core.LazyAccessor[bkcache.ImmutableRef, *core.Directory]),
	}
	if parentDir, ok := parent.Self().Dir.Peek(); ok {
		dir.SetPath(parentDir)
	}
	return dagql.NewObjectResultForCurrentCall(ctx, srv, dir)
}

type withoutDirectoryArgs struct {
	Path string
}

func (s *directorySchema) withoutDirectory(ctx context.Context, parent dagql.ObjectResult[*core.Directory], args withoutDirectoryArgs) (inst dagql.ObjectResult[*core.Directory], err error) {
	return s.withoutPath(ctx, parent, args.Path)
}

type withoutFileArgs struct {
	Path string
}

func (s *directorySchema) withoutFile(ctx context.Context, parent dagql.ObjectResult[*core.Directory], args withoutFileArgs) (inst dagql.ObjectResult[*core.Directory], err error) {
	return s.withoutPath(ctx, parent, args.Path)
}

// withoutPath backs withoutDirectory and withoutFile, which only differ in
// their API argument types.
func (s *directorySchema) withoutPath(ctx context.Context, parent dagql.ObjectResult[*core.Directory], path string) (inst dagql.ObjectResult[*core.Directory], err error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}

	dir := &core.Directory{
		Platform: parent.Self().Platform,
		Services: slices.Clone(parent.Self().Services),
		Lazy: &core.DirectoryWithoutLazy{
			LazyState: core.NewLazyState(),
			Parent:    parent,
			Paths:     []string{path},
		},
		Dir:      new(core.LazyAccessor[string, *core.Directory]),
		Snapshot: new(core.LazyAccessor[bkcache.ImmutableRef, *core.Directory]),
	}
	if parentDir, ok := parent.Self().Dir.Peek(); ok {
		dir.SetPath(parentDir)
	}
	return dagql.NewObjectResultForCurrentCall(ctx, srv, dir)
}

type withoutFilesArgs struct {
	Paths []string
}

func (s *directorySchema) withoutFiles(ctx context.Context, parent dagql.ObjectResult[*core.Directory], args withoutFilesArgs) (inst dagql.ObjectResult[*core.Directory], err error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}

	dir := &core.Directory{
		Platform: parent.Self().Platform,
		Services: slices.Clone(parent.Self().Services),
		Lazy: &core.DirectoryWithoutLazy{
			LazyState: core.NewLazyState(),
			Parent:    parent,
			Paths:     slices.Clone(args.Paths),
		},
		Dir:      new(core.LazyAccessor[string, *core.Directory]),
		Snapshot: new(core.LazyAccessor[bkcache.ImmutableRef, *core.Directory]),
	}
	if parentDir, ok := parent.Self().Dir.Peek(); ok {
		dir.SetPath(parentDir)
	}
	return dagql.NewObjectResultForCurrentCall(ctx, srv, dir)
}

type directoryExistsArgs struct {
	Path                string
	ExpectedType        dagql.Optional[core.ExistsType]
	DoNotFollowSymlinks bool `default:"false"`
}

func (s *directorySchema) exists(ctx context.Context, parent dagql.ObjectResult[*core.Directory], args directoryExistsArgs) (dagql.Boolean, error) {
	// A read of a tree of its own is answered from its list where it can be,
	// without its files.
	if read := sparseReadOf(ctx, parent); read != nil {
		exists, answered, err := read.Exists(args.Path, args.ExpectedType.Value)
		if err != nil {
			slog.Warn("answering exists from a sparse read's list failed; reading its files", "error", err)
		} else if answered {
			return dagql.NewBoolean(exists), nil
		}
	}

	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return false, err
	}

	exists, err := parent.Self().Exists(ctx, parent, srv, args.Path, args.ExpectedType.Value, args.DoNotFollowSymlinks)
	return dagql.NewBoolean(exists), err
}

type statArgs struct {
	Path                string
	DoNotFollowSymlinks bool `default:"false"`
}

func (s *directorySchema) stat(ctx context.Context, parent dagql.ObjectResult[*core.Directory], args statArgs) (*core.Stat, error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, err
	}
	return parent.Self().Stat(ctx, parent, srv, args.Path, args.DoNotFollowSymlinks)
}

type diffArgs struct {
	Other core.DirectoryID
}

func (s *directorySchema) diff(ctx context.Context, parent dagql.ObjectResult[*core.Directory], args diffArgs) (res dagql.ObjectResult[*core.Directory], _ error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return res, err
	}

	parentDir, err := parent.Self().PathOrEval(ctx, parent)
	if err != nil {
		return res, err
	}
	if parentDir != "" && parentDir != "/" {
		// in order to compare different directories, they must be rebased to /
		parentID, err := parent.ID()
		if err != nil {
			return res, err
		}
		var rebasedDir dagql.ObjectResult[*core.Directory]
		err = srv.Select(ctx, srv.Root(), &rebasedDir,
			dagql.Selector{Field: "directory"}, // scratch
			dagql.Selector{Field: "withDirectory", Args: []dagql.NamedInput{
				{Name: "path", Value: dagql.String("/")},
				{Name: "source", Value: dagql.NewID[*core.Directory](parentID)},
			}},
		)
		if err != nil {
			return res, err
		}
		parent = rebasedDir
	}

	otherDir, err := args.Other.Load(ctx, srv)
	if err != nil {
		return res, err
	}

	otherDirPath, err := otherDir.Self().PathOrEval(ctx, otherDir)
	if err != nil {
		return res, err
	}
	if otherDirPath != "" && otherDirPath != "/" {
		// in order to compare different directories, they must be rebased to /
		otherDirID, err := otherDir.ID()
		if err != nil {
			return res, err
		}
		var rebasedDir dagql.ObjectResult[*core.Directory]
		err = srv.Select(ctx, srv.Root(), &rebasedDir,
			dagql.Selector{Field: "directory"}, // scratch
			dagql.Selector{Field: "withDirectory", Args: []dagql.NamedInput{
				{Name: "path", Value: dagql.String("/")},
				{Name: "source", Value: dagql.NewID[*core.Directory](otherDirID)},
			}},
		)
		if err != nil {
			return res, err
		}
		otherDir = rebasedDir
	}

	dir := &core.Directory{
		Platform: parent.Self().Platform,
		Services: slices.Clone(parent.Self().Services),
		Lazy: &core.DirectoryDiffLazy{
			LazyState: core.NewLazyState(),
			Parent:    parent,
			Other:     otherDir,
		},
		Dir:      new(core.LazyAccessor[string, *core.Directory]),
		Snapshot: new(core.LazyAccessor[bkcache.ImmutableRef, *core.Directory]),
	}
	dir.SetPath("/")

	return dagql.NewObjectResultForCurrentCall(ctx, srv, dir)
}

type findUpArgs struct {
	Name  string
	Start string
}

func (s *directorySchema) findUp(ctx context.Context, parent dagql.ObjectResult[*core.Directory], args findUpArgs) (dagql.Nullable[dagql.String], error) {
	none := dagql.Null[dagql.String]()
	if args.Name == "" {
		return none, fmt.Errorf("name cannot be empty")
	}

	searchPath := args.Start
	if searchPath == "" {
		searchPath = "."
	}
	searchPath = path.Clean(searchPath)
	if strings.HasPrefix(searchPath, "../") {
		return none, fmt.Errorf("cannot search outside parent: %s", searchPath)
	}

	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return none, err
	}

	currentPath := searchPath
	for {
		var currentDir dagql.ObjectResult[*core.Directory]
		err = srv.Select(ctx, parent, &currentDir,
			dagql.Selector{Field: "directory", Args: []dagql.NamedInput{
				{Name: "path", Value: dagql.String(currentPath)},
			}},
		)
		if err != nil {
			return none, err
		}

		var exists dagql.Boolean
		err = srv.Select(ctx, currentDir, &exists,
			dagql.Selector{Field: "exists", Args: []dagql.NamedInput{
				{Name: "path", Value: dagql.String(args.Name)},
				{Name: "doNotFollowSymlinks", Value: dagql.Boolean(true)},
			}},
		)
		if err != nil {
			return none, err
		}
		if exists {
			return dagql.NonNull(dagql.NewString(path.Clean(path.Join(currentPath, args.Name)))), nil
		}

		parentPath := path.Dir(currentPath)
		if parentPath == currentPath {
			break
		}
		currentPath = parentPath
	}

	return none, nil
}

func (s *directorySchema) changes(ctx context.Context, parent dagql.ObjectResult[*core.Directory], args struct {
	From core.DirectoryID
},
) (res *core.Changeset, _ error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return res, err
	}
	dir, err := args.From.Load(ctx, srv)
	if err != nil {
		return res, err
	}
	return core.NewChangeset(ctx, dir, parent)
}

type withChangesArgs struct {
	Changes dagql.ID[*core.Changeset]
}

func (s *directorySchema) withChanges(ctx context.Context, parent dagql.ObjectResult[*core.Directory], args withChangesArgs) (res dagql.ObjectResult[*core.Directory], _ error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return res, err
	}
	changes, err := args.Changes.Load(ctx, srv)
	if err != nil {
		return res, err
	}
	dir := &core.Directory{
		Platform: parent.Self().Platform,
		Services: slices.Clone(parent.Self().Services),
		Lazy: &core.DirectoryWithChangesLazy{
			LazyState: core.NewLazyState(),
			Parent:    parent,
			Changes:   changes,
		},
		Dir:      new(core.LazyAccessor[string, *core.Directory]),
		Snapshot: new(core.LazyAccessor[bkcache.ImmutableRef, *core.Directory]),
	}
	if parentDir, ok := parent.Self().Dir.Peek(); ok {
		dir.SetPath(parentDir)
	}
	return dagql.NewObjectResultForCurrentCall(ctx, srv, dir)
}

func (s *directorySchema) changesetLayer(ctx context.Context, parent dagql.ObjectResult[*core.Changeset], args struct{}) (inst dagql.ObjectResult[*core.Directory], _ error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}

	changes := parent.Self()

	var scopedDiff dagql.ObjectResult[*core.Directory]
	afterID, err := changes.After.ID()
	if err != nil {
		return inst, err
	}
	err = srv.Select(ctx, changes.Before, &scopedDiff,
		dagql.Selector{Field: "diff", Args: []dagql.NamedInput{
			{Name: "other", Value: dagql.NewID[*core.Directory](afterID)},
		}},
	)
	if err != nil {
		return inst, err
	}
	return scopedDiff, nil
}

type changesetAsPatchArgs struct{}

func (s *directorySchema) changesetAsPatch(ctx context.Context, parent dagql.ObjectResult[*core.Changeset], _ changesetAsPatchArgs) (inst dagql.ObjectResult[*core.File], _ error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}

	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return inst, err
	}
	patch, err := evaluatedFile(ctx, query, &core.FileChangesetPatchLazy{LazyState: core.NewLazyState(), Changeset: parent})
	if err != nil {
		return inst, err
	}
	return dagql.NewObjectResultForCurrentCall(ctx, srv, patch)
}

type changesetExportArgs struct {
	Path string
}

func (s *directorySchema) changesetExport(ctx context.Context, parent dagql.ObjectResult[*core.Changeset], args changesetExportArgs) (dagql.String, error) {
	exportCtx, exported := filesyncExport(ctx, parent)
	err := parent.Self().Export(exportCtx, args.Path)
	exported(err)
	if err != nil {
		return "", err
	}
	// Applying a changeset that writes workspace config (e.g. a `dagger setup`
	// migration creating dagger.toml / removing the legacy dagger.json) leaves
	// the caller's per-client workspace detection stale. Drop it so the next
	// access re-detects — best effort, never fail an already-applied export.
	if changesetTouchesWorkspaceConfig(ctx, parent.Self()) {
		if invErr := core.InvalidateCurrentWorkspace(ctx); invErr != nil {
			slog.Warn("could not invalidate workspace after changeset export", "error", invErr)
		}
	}
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return "", err
	}
	bk, err := query.Engine(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to get engine client: %w", err)
	}
	stat, err := bk.StatCallerHostPath(ctx, args.Path, true)
	if err != nil {
		return "", err
	}
	return dagql.String(stat.Path), err
}

// changesetTouchesWorkspaceConfig reports whether an exported changeset adds,
// modifies, or removes a workspace config file (dagger.toml / legacy
// dagger.json). Used to decide whether the caller's cached workspace detection
// must be invalidated. Best effort: a path-computation error is treated as "no
// touch" rather than failing the export.
func changesetTouchesWorkspaceConfig(ctx context.Context, ch *core.Changeset) bool {
	paths, err := ch.ComputePaths(ctx)
	if err != nil {
		slog.Warn("could not compute changeset paths for workspace invalidation", "error", err)
		return false
	}
	for _, group := range [][]string{paths.Added, paths.Modified, paths.Removed} {
		for _, p := range group {
			switch path.Base(p) {
			case workspace.ConfigFileName, workspace.LegacyModuleConfigFileName:
				return true
			}
		}
	}
	return false
}

func (s *directorySchema) changesetEmpty(ctx context.Context, parent dagql.ObjectResult[*core.Changeset], args struct{}) (dagql.Boolean, error) {
	isEmpty, err := parent.Self().IsEmpty(ctx)
	if err != nil {
		return false, err
	}
	return dagql.Boolean(isEmpty), nil
}

type changesetPathsArgs struct{}

func (s *directorySchema) changesetAddedPaths(ctx context.Context, parent dagql.ObjectResult[*core.Changeset], args changesetPathsArgs) (dagql.Array[dagql.String], error) {
	paths, err := parent.Self().ComputePaths(ctx)
	if err != nil {
		return nil, err
	}
	return dagql.NewStringArray(paths.Added...), nil
}

func (s *directorySchema) changesetModifiedPaths(ctx context.Context, parent dagql.ObjectResult[*core.Changeset], args changesetPathsArgs) (dagql.Array[dagql.String], error) {
	paths, err := parent.Self().ComputePaths(ctx)
	if err != nil {
		return nil, err
	}
	return dagql.NewStringArray(paths.Modified...), nil
}

func (s *directorySchema) changesetRemovedPaths(ctx context.Context, parent dagql.ObjectResult[*core.Changeset], args changesetPathsArgs) (dagql.Array[dagql.String], error) {
	paths, err := parent.Self().ComputePaths(ctx)
	if err != nil {
		return nil, err
	}
	return dagql.NewStringArray(paths.Removed...), nil
}

type changesetDiffStatsArgs struct{}

func (s *directorySchema) changesetDiffStats(ctx context.Context, parent dagql.ObjectResult[*core.Changeset], _ changesetDiffStatsArgs) (dagql.Array[*core.DiffStat], error) {
	return parent.Self().DiffStats(ctx)
}

type dirExportArgs struct {
	Path string
	Wipe bool `default:"false"`
}

func (s *directorySchema) export(ctx context.Context, parent dagql.ObjectResult[*core.Directory], args dirExportArgs) (dagql.String, error) {
	exportCtx, exported := filesyncExport(ctx, parent)
	err := parent.Self().Export(exportCtx, parent, args.Path, !args.Wipe)
	exported(err)
	if err != nil {
		return "", err
	}
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return "", err
	}
	bk, err := query.Engine(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to get engine client: %w", err)
	}
	stat, err := bk.StatCallerHostPath(ctx, args.Path, true)
	if err != nil {
		return "", err
	}
	return dagql.String(stat.Path), err
}

func (s *directorySchema) exportLegacy(ctx context.Context, parent dagql.ObjectResult[*core.Directory], args dirExportArgs) (dagql.Boolean, error) {
	_, err := s.export(ctx, parent, args)
	if err != nil {
		return false, err
	}
	return true, nil
}

// ChangesetsMergeConflict is the enum for the conflict strategies of merging
// several changesets (WithChangesets). Only FAIL_EARLY and FAIL are supported
// (no -X ours/theirs).
type ChangesetsMergeConflict string

var ChangesetsMergeConflictEnum = dagql.NewEnum[ChangesetsMergeConflict]()

var (
	FailEarlyOnMergeConflicts = ChangesetsMergeConflictEnum.Register("FAIL_EARLY",
		`Fail before attempting merge if file-level conflicts are detected between any changesets`)
	FailOnMergeConflicts = ChangesetsMergeConflictEnum.Register("FAIL",
		`Attempt the merge and fail if git merge fails due to conflicts`)
)

func (proto ChangesetsMergeConflict) Type() *ast.Type {
	return &ast.Type{
		NamedType: "ChangesetsMergeConflict",
		NonNull:   true,
	}
}

func (proto ChangesetsMergeConflict) TypeDescription() string {
	return "Strategy to use when merging multiple changesets."
}

func (proto ChangesetsMergeConflict) Decoder() dagql.InputDecoder {
	return ChangesetsMergeConflictEnum
}

func (proto ChangesetsMergeConflict) ToLiteral() call.Literal {
	return ChangesetsMergeConflictEnum.Literal(proto)
}

func mergeConflictsStrategyToCore(onConflict ChangesetsMergeConflict) core.WithChangesetsMergeConflict {
	switch onConflict {
	case FailEarlyOnMergeConflicts:
		return core.FailEarlyOnConflicts
	case FailOnMergeConflicts:
		fallthrough
	default:
		return core.FailOnConflicts
	}
}

type changesetWithChangesetArgs struct {
	Changes    dagql.ID[*core.Changeset]
	OnConflict core.ChangesetMergeConflict `default:"FAIL"`
}

func (s *directorySchema) changesetWithChangeset(ctx context.Context, parent dagql.ObjectResult[*core.Changeset], args changesetWithChangesetArgs) (*core.Changeset, error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, err
	}

	change, err := args.Changes.Load(ctx, srv)
	if err != nil {
		return nil, err
	}

	if parent.Self().Before.Self().IsScratch() && parent.Self().After.Self().IsScratch() {
		// An empty starting changeset has nothing to merge. Keep the input's
		// snapshots instead of round-tripping them through Git, which loses
		// permission bits. Exclude root Git metadata as the merge does.
		withoutGit := dagql.Selector{Field: "withoutDirectory", Args: []dagql.NamedInput{
			{Name: "path", Value: dagql.NewString(".git")},
		}}
		var before, after dagql.ObjectResult[*core.Directory]
		if err := srv.Select(ctx, change.Self().Before, &before, withoutGit); err != nil {
			return nil, err
		}
		if err := srv.Select(ctx, change.Self().After, &after, withoutGit); err != nil {
			return nil, err
		}
		return core.NewChangeset(ctx, before, after)
	}

	var after dagql.ObjectResult[*core.Directory]
	if err := srv.Select(ctx, parent, &after, dagql.Selector{
		Field: "__mergeWithChangeset",
		Args: []dagql.NamedInput{
			{Name: "changes", Value: args.Changes},
			{Name: "onConflict", Value: args.OnConflict},
		},
	}); err != nil {
		return nil, err
	}
	before, err := core.MergeBeforeDirectories(ctx, parent.Self(), change.Self())
	if err != nil {
		return nil, err
	}
	return core.NewChangeset(ctx, before, after)
}

type changesetWithChangesetsArgs struct {
	Changes    dagql.ArrayInput[dagql.ID[*core.Changeset]]
	OnConflict ChangesetsMergeConflict `default:"FAIL"`
}

func (s *directorySchema) changesetWithChangesets(ctx context.Context, parent dagql.ObjectResult[*core.Changeset], args changesetWithChangesetsArgs) (*core.Changeset, error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, err
	}

	changes := make([]dagql.ObjectResult[*core.Changeset], len(args.Changes))
	for i, changeID := range args.Changes {
		change, err := changeID.Load(ctx, srv)
		if err != nil {
			return nil, fmt.Errorf("load changeset %d: %w", i, err)
		}
		changes[i] = change
	}

	changes, err = core.FilterNonemptyChangesets(ctx, changes)
	if err != nil {
		return nil, err
	}
	if len(changes) == 0 {
		return parent.Self(), nil
	}
	changeIDs := make(dagql.ArrayInput[dagql.ID[*core.Changeset]], len(changes))
	changeValues := make([]*core.Changeset, len(changes))
	for i, change := range changes {
		id, err := change.ID()
		if err != nil {
			return nil, err
		}
		changeIDs[i] = dagql.NewID[*core.Changeset](id)
		changeValues[i] = change.Self()
	}
	if len(changes) == 1 {
		onConflict := core.FailOnMergeConflict
		if mergeConflictsStrategyToCore(args.OnConflict) == core.FailEarlyOnConflicts {
			onConflict = core.FailEarlyOnMergeConflict
		}
		return s.changesetWithChangeset(ctx, parent, changesetWithChangesetArgs{
			Changes: changeIDs[0], OnConflict: onConflict,
		})
	}
	var after dagql.ObjectResult[*core.Directory]
	if err := srv.Select(ctx, parent, &after, dagql.Selector{
		Field: "__mergeWithChangesets",
		Args: []dagql.NamedInput{
			{Name: "changes", Value: changeIDs},
			{Name: "onConflict", Value: args.OnConflict},
		},
	}); err != nil {
		return nil, err
	}
	before, err := core.MergeBeforeDirectories(ctx, parent.Self(), changeValues...)
	if err != nil {
		return nil, err
	}
	return core.NewChangeset(ctx, before, after)
}

func (s *directorySchema) changesetMergeWithChangeset(ctx context.Context, parent dagql.ObjectResult[*core.Changeset], args changesetWithChangesetArgs) (*core.Directory, error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, err
	}
	change, err := args.Changes.Load(ctx, srv)
	if err != nil {
		return nil, err
	}
	return newChangesetMergeDirectory(ctx, &core.DirectoryMergeChangesetsLazy{
		Parent:     parent,
		Changes:    []dagql.ObjectResult[*core.Changeset]{change},
		OnConflict: args.OnConflict,
	})
}

func (s *directorySchema) changesetMergeWithChangesets(ctx context.Context, parent dagql.ObjectResult[*core.Changeset], args changesetWithChangesetsArgs) (*core.Directory, error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, err
	}
	if len(args.Changes) < 2 {
		return nil, fmt.Errorf("multi-changeset merge requires at least two changesets")
	}
	changes := make([]dagql.ObjectResult[*core.Changeset], len(args.Changes))
	for i, changeID := range args.Changes {
		change, err := changeID.Load(ctx, srv)
		if err != nil {
			return nil, fmt.Errorf("load changeset %d: %w", i, err)
		}
		changes[i] = change
	}
	// Merging several changesets supports only FAIL_EARLY and FAIL.
	onConflict := core.FailOnMergeConflict
	if mergeConflictsStrategyToCore(args.OnConflict) == core.FailEarlyOnConflicts {
		onConflict = core.FailEarlyOnMergeConflict
	}
	return newChangesetMergeDirectory(ctx, &core.DirectoryMergeChangesetsLazy{
		Parent:     parent,
		Changes:    changes,
		OnConflict: onConflict,
	})
}

// newChangesetMergeDirectory returns the directory a changeset merge produces,
// with the merge saved as its operation.
func newChangesetMergeDirectory(ctx context.Context, lazy *core.DirectoryMergeChangesetsLazy) (*core.Directory, error) {
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}
	lazy.LazyState = core.NewLazyState()
	return evaluatedDirectory(ctx, query, lazy)
}

func (s *directorySchema) changeset(ctx context.Context, q *core.Query, args struct{}) (*core.Changeset, error) {
	return core.NewEmptyChangeset(ctx)
}

type dirDockerBuildArgs struct {
	Platform   dagql.Optional[core.Platform]
	Dockerfile string                             `default:"Dockerfile"`
	Target     string                             `default:""`
	BuildArgs  []dagql.InputObject[core.BuildArg] `default:"[]"`
	Secrets    []core.SecretID                    `default:"[]"`
	NoInit     bool                               `default:"false"`
	SSH        dagql.Optional[core.SocketID]
}

// optionalFileContents returns nil if the file does not exist. It checks
// first, because a lazy Directory.file does not report a missing file.
func optionalFileContents(ctx context.Context, srv *dagql.Server, dir dagql.ObjectResult[*core.Directory], filePath string) ([]byte, error) {
	var exists dagql.Boolean
	if err := srv.Select(ctx, dir, &exists, dagql.Selector{
		Field: "exists",
		Args:  []dagql.NamedInput{{Name: "path", Value: dagql.String(filePath)}},
	}); err != nil {
		return nil, err
	}
	if !exists {
		return nil, nil
	}
	var contents dagql.String
	if err := srv.Select(ctx, dir, &contents,
		dagql.Selector{Field: "file", Args: []dagql.NamedInput{{Name: "path", Value: dagql.String(filePath)}}},
		dagql.Selector{Field: "contents"},
	); err != nil {
		return nil, err
	}
	return []byte(contents), nil
}

func applyDockerIgnore(ctx context.Context, srv *dagql.Server, parent dagql.ObjectResult[*core.Directory], dockerfile string) (dagql.ObjectResult[*core.Directory], error) {
	var buildctxDir dagql.ObjectResult[*core.Directory]

	// use dockerfile specific .dockerfile if that exists
	// https://docs.docker.com/build/concepts/context/#filename-and-location
	specificDockerIgnoreFile := dockerfile + ".dockerignore"
	dockerIgnoreContents, err := optionalFileContents(ctx, srv, parent, specificDockerIgnoreFile)
	if err != nil {
		return buildctxDir, err
	}

	// fallback on default .dockerignore file
	if len(dockerIgnoreContents) == 0 {
		dockerIgnoreContents, err = optionalFileContents(ctx, srv, parent, ".dockerignore")
		if err != nil {
			return buildctxDir, err
		}
	}

	excludes, err := ignorefile.ReadAll(bytes.NewBuffer(dockerIgnoreContents))
	if err != nil {
		return buildctxDir, err
	}

	// if no excludes, return the parent directory itself
	if len(excludes) == 0 {
		return parent, nil
	}

	// Apply the exclusions with the Dockerfile copy, not Directory.filter: the
	// build context must hold what "docker build" sends, and the two match some
	// lists differently.
	parentID, err := parent.ID()
	if err != nil {
		return buildctxDir, err
	}
	err = srv.Select(ctx, srv.Root(), &buildctxDir,
		dagql.Selector{Field: "directory"}, // scratch
		dagql.Selector{Field: "__withDirectoryDockerfileCompat", Args: []dagql.NamedInput{
			{Name: "path", Value: dagql.String("/")},
			{Name: "source", Value: dagql.NewID[*core.Directory](parentID)},
			{Name: "exclude", Value: dagql.ArrayInput[dagql.String](dagql.NewStringArray(excludes...))},
		}},
	)
	if err != nil {
		return buildctxDir, err
	}

	return buildctxDir, nil
}

func (s *directorySchema) dockerBuild(ctx context.Context, parent dagql.ObjectResult[*core.Directory], args dirDockerBuildArgs) (inst dagql.ObjectResult[*core.Container], _ error) {
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return inst, err
	}
	srv, err := query.Server.Server(ctx)
	if err != nil {
		return inst, err
	}

	platform := query.Platform()
	if args.Platform.Valid {
		platform = args.Platform.Value
	}

	buildctxDir, err := applyDockerIgnore(ctx, srv, parent, args.Dockerfile)
	if err != nil {
		return inst, err
	}

	ctr := core.NewContainer(platform)

	secrets, err := dagql.LoadIDResults(ctx, srv, args.Secrets)
	if err != nil {
		return inst, err
	}

	var sshSocket dagql.ObjectResult[*core.Socket]
	if args.SSH.Valid {
		sshSocket, err = args.SSH.Value.Load(ctx, srv)
		if err != nil {
			return inst, fmt.Errorf("failed to load SSH socket: %w", err)
		}
		if sshSocket.Self() == nil {
			return inst, fmt.Errorf("failed to load SSH socket: nil socket")
		}
	}
	buildctxDirID, err := buildctxDir.RecipeID(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get build context recipe ID: %w", err)
	}

	return ctr.Build(
		ctx,
		parent,
		buildctxDirID,
		args.Dockerfile,
		collectInputsSlice(args.BuildArgs),
		args.Target,
		secrets,
		args.NoInit,
		sshSocket,
	)
}

func (s *directorySchema) dockerBuildDynamicInputs(
	ctx context.Context,
	_ dagql.ObjectResult[*core.Directory],
	args dirDockerBuildArgs,
	req *dagql.CallRequest,
) error {
	if args.Platform.Valid {
		return nil
	}

	platform, err := core.CurrentEngineDefaultPlatform(ctx)
	if err != nil {
		return err
	}

	return req.SetArgInput(ctx, "platform", platform, false)
}

type directoryTerminalArgs struct {
	core.TerminalArgs
	Container dagql.Optional[core.ContainerID]
}

func (s *directorySchema) terminal(
	ctx context.Context,
	dir dagql.ObjectResult[*core.Directory],
	args directoryTerminalArgs,
) (res dagql.ObjectResult[*core.Directory], _ error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return res, err
	}

	if len(args.Cmd) == 0 {
		args.Cmd = []string{"sh"}
	}
	if core.Supports(ctx, defaultNestingVersion) {
		args.ExperimentalPrivilegedNesting = dagql.Opt(dagql.Boolean(!args.DisableDaggerInDagger))
	}

	var ctr dagql.ObjectResult[*core.Container]

	if args.Container.Valid {
		inst, err := args.Container.Value.Load(ctx, srv)
		if err != nil {
			return res, err
		}
		ctr = inst
	}

	dirDig, err := dagql.HeldDigest(ctx, dir)
	if err != nil {
		return res, err
	}
	dirID, err := dir.ID()
	if err != nil {
		return res, err
	}
	err = dir.Self().Terminal(ctx, dirID, dirDig, ctr, &args.TerminalArgs, dir)
	if err != nil {
		return res, err
	}

	return dir, nil
}

type withGitUncommittedArgs struct {
	CheckoutPath    string
	ExpectedHeadSHA string `name:"expectedHeadSHA"`
}

// withGitUncommitted applies the calling client's streamed uncommitted changes
// (the git-visible working-tree delta, including untracked files) directly to
// parent. Keeping this behind a DAG field gives the resulting Directory its own
// call identity without putting patch bytes in that identity.
func (s *directorySchema) withGitUncommitted(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Directory],
	args withGitUncommittedArgs,
) (dagql.ObjectResult[*core.Directory], error) {
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return dagql.ObjectResult[*core.Directory]{}, err
	}
	bk, err := query.Engine(ctx)
	if err != nil {
		return dagql.ObjectResult[*core.Directory]{}, fmt.Errorf("buildkit: %w", err)
	}
	pack, err := bk.PackGitUncommitted(ctx, args.CheckoutPath, args.ExpectedHeadSHA)
	if err != nil {
		return dagql.ObjectResult[*core.Directory]{}, err
	}
	defer func() { _ = pack.Close() }()
	return core.MaterializeGitUncommittedPack(ctx, parent, pack)
}

type directoryAsGitArgs struct {
	// CommittedCheckout is set by the engine alone, for the directory of a
	// checkout's commit without its uncommitted changes (see
	// core.LocalGitRepository.CommittedCheckout).
	CommittedCheckout bool `internal:"true" default:"false"`
	// Scoped is set by the engine alone, with CommittedCheckout, when the
	// directory holds the trees of a scoped repository's commits and no more
	// (see core.LocalGitRepository.Scoped).
	Scoped bool `internal:"true" default:"false"`
}

func (s *directorySchema) asGit(
	ctx context.Context,
	dir dagql.ObjectResult[*core.Directory],
	args directoryAsGitArgs,
) (inst dagql.Result[*core.GitRepository], _ error) {
	backend := &core.LocalGitRepository{
		Directory:         dir,
		CommittedCheckout: args.CommittedCheckout,
		Scoped:            args.Scoped,
	}
	repo, err := core.NewGitRepository(ctx, backend)
	if err != nil {
		return inst, err
	}

	inst, err = dagql.NewResultForCurrentCall(ctx, repo)
	if err != nil {
		return inst, err
	}
	return inst, nil
}

func (s *directorySchema) asWorkspace(
	ctx context.Context,
	dir dagql.ObjectResult[*core.Directory],
	args workspaceArgs,
) (dagql.ObjectResult[*core.Workspace], error) {
	return syntheticWorkspaceFromRootfs(ctx, dir, args.Cwd, core.DirectoryWorkspaceAddressScheme)
}

type directoryWithSymlinkArgs struct {
	Target   string
	LinkName string
}

//nolint:dupl // symmetric with (*directorySchema).chown; sharing hides the symlink vs chown Lazy kinds
func (s *directorySchema) withSymlink(ctx context.Context, parent dagql.ObjectResult[*core.Directory], args directoryWithSymlinkArgs) (inst dagql.ObjectResult[*core.Directory], _ error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	dir := &core.Directory{
		Platform: parent.Self().Platform,
		Services: slices.Clone(parent.Self().Services),
		Lazy: &core.DirectoryWithSymlinkLazy{
			LazyState: core.NewLazyState(),
			Parent:    parent,
			Target:    args.Target,
			LinkName:  args.LinkName,
		},
		Dir:      new(core.LazyAccessor[string, *core.Directory]),
		Snapshot: new(core.LazyAccessor[bkcache.ImmutableRef, *core.Directory]),
	}
	if parentDir, ok := parent.Self().Dir.Peek(); ok {
		dir.SetPath(parentDir)
	}
	return dagql.NewObjectResultForCurrentCall(ctx, srv, dir)
}

func (s *directorySchema) withError(ctx context.Context, parent dagql.ObjectResult[*core.Directory], args struct{ Err string }) (dagql.ObjectResult[*core.Directory], error) {
	_ = ctx
	if args.Err == "" {
		return parent, nil
	}
	return parent, errors.New(args.Err)
}

type directoryChownArgs struct {
	Path  string
	Owner string
}

//nolint:dupl // symmetric with (*directorySchema).withSymlink; sharing hides the chown vs symlink Lazy kinds
func (s *directorySchema) chown(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Directory],
	args directoryChownArgs,
) (inst dagql.ObjectResult[*core.Directory], err error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	dir := &core.Directory{
		Platform: parent.Self().Platform,
		Services: slices.Clone(parent.Self().Services),
		Lazy: &core.DirectoryChownLazy{
			LazyState: core.NewLazyState(),
			Parent:    parent,
			ChownPath: args.Path,
			Owner:     args.Owner,
		},
		Dir:      new(core.LazyAccessor[string, *core.Directory]),
		Snapshot: new(core.LazyAccessor[bkcache.ImmutableRef, *core.Directory]),
	}
	if parentDir, ok := parent.Self().Dir.Peek(); ok {
		dir.SetPath(parentDir)
	}
	return dagql.NewObjectResultForCurrentCall(ctx, srv, dir)
}

// maintainContentHashing wraps the given directory resolver function and makes the returned directory result content-hashed
// if the parent directory was content-hashed. This allows us to re-use the content-hashing work on the parent for the returned result.
//
// A result is content-hashed by evaluating it. keyWithoutEvaluating, when not
// nil, is asked first for the digest of the result's content, which it works out
// without evaluating the result. It returns false when it can't, and then the
// result is evaluated.
func maintainContentHashing[A any](
	fn dagql.NodeFuncHandler[*core.Directory, A, dagql.ObjectResult[*core.Directory]],
	keyWithoutEvaluating func(ctx context.Context, parent dagql.ObjectResult[*core.Directory], args A) (digest.Digest, bool),
) dagql.NodeFuncHandler[*core.Directory, A, dagql.ObjectResult[*core.Directory]] {
	return func(ctx context.Context, parent dagql.ObjectResult[*core.Directory], args A) (dagql.ObjectResult[*core.Directory], error) {
		res, err := fn(ctx, parent, args)
		if err != nil {
			return res, err
		}

		parentCall, err := parent.ResultCall()
		if err != nil {
			return res, err
		}
		if parentCall.ContentDigest() != "" {
			if keyWithoutEvaluating != nil {
				if dgst, ok := keyWithoutEvaluating(ctx, parent, args); ok {
					// That digest is the one contentHashed would give res
					// (GetContentHashFromDirectory), so it is the digest of
					// the tree when res is rooted at /. The label says that
					// the result is still to be copied, which Directory.file
					// reads (core.KeyedWithoutCopy).
					labels := []string{core.ExtraDigestLabelUncopied}
					if dirPath, ok := res.Self().Dir.Peek(); ok {
						labels = append(labels, core.TreeLabels(dirPath)...)
					}
					return res.WithContentDigest(ctx, dgst, labels...)
				}
			}
			res, filesDgst, err := contentHashed(ctx, res)
			if err != nil {
				return res, err
			}
			if filesDgst != "" {
				// Only a directory rooted below / has a files hash apart from
				// its content digest. Of the two calls this wraps, only
				// Directory.directory returns one, and it returns a directory
				// of its own, not yet published; a filter's result is a copy
				// rooted at /.
				res.Self().SetFilesDigest(filesDgst)
			}
			return res, nil
		}
		return res, nil
	}
}

// keyFilterWithoutCopy is the content digest of a filter of parent, worked out
// from the digests of the files of parent that the filter selects, so that the
// copy a filter is stays lazy until its files are read. It is the digest the
// copy gets when it is evaluated and hashed (contentHashed), so that the two
// can't tell one directory from another. It returns false for a filter it
// can't answer, which then is evaluated and hashed: one with .gitignore rules,
// which read files. The parent is evaluated, which the copy would do. The
// copy's own failures, such as a full disk, come when the copy is read, not
// when it is filtered.
func keyFilterWithoutCopy(ctx context.Context, parent dagql.ObjectResult[*core.Directory], args FilterArgs) (digest.Digest, bool) {
	if args.Gitignore {
		return "", false
	}
	// The parent is keyed, so it may be a lazy copy, or a result completed on
	// another engine, that has no snapshot here yet. The copy this stands for
	// would bring it here.
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return "", false
	}
	if err := cache.Evaluate(ctx, parent); err != nil {
		slog.ExtraDebug("could not evaluate a directory to key its filter without copying it", "error", err)
		return "", false
	}
	snapshot, ok := parent.Self().Snapshot.Peek()
	if !ok || snapshot == nil {
		return "", false
	}
	dirPath, ok := parent.Self().Dir.Peek()
	if !ok {
		return "", false
	}
	dgst, err := core.GetContentHashFromFilter(ctx, snapshot, dirPath, args.CopyFilter)
	if err != nil {
		slog.ExtraDebug("could not key a filtered directory without copying it", "error", err)
		return "", false
	}
	return dgst, true
}

// directoryKeyByContentVersion is the first version where Directory.sync can
// key a directory by its content.
const directoryKeyByContentVersion = "v1.0.0-beta.34"

type directorySyncArgs struct {
	// Unset unless the caller sets it, so no client sends it to an engine
	// without it.
	KeyByContent dagql.Optional[dagql.Boolean]
	Recipe       bool `default:"false" internal:"true"`
}

func (s *directorySchema) sync(ctx context.Context, parent dagql.ObjectResult[*core.Directory], args directorySyncArgs) (res dagql.Result[dagql.ID[*core.Directory]], _ error) {
	if err := syncEvaluate(ctx, parent); err != nil {
		return res, err
	}
	if args.KeyByContent.Valid && args.KeyByContent.Value.Bool() {
		if _, err := core.KeyDirectoryOnSync(ctx, parent); err != nil {
			return res, err
		}
	}
	return syncedID(ctx, parent, args.Recipe)
}

// observedDirectoryVersion is the first version with ObservedDirectory.
const observedDirectoryVersion = "v1.0.0-beta.34"

func (s *directorySchema) observed(ctx context.Context, parent dagql.ObjectResult[*core.Directory], _ struct{}) (inst dagql.ObjectResult[*core.ObservedDirectory], _ error) {
	dir, _, err := contentHashed(ctx, parent)
	if err != nil {
		return inst, err
	}
	dirDigest, err := dir.ContentPreferredDigest(ctx)
	if err != nil {
		return inst, fmt.Errorf("observed directory digest: %w", err)
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	inst, err = dagql.NewObjectResultForCurrentCall(ctx, srv, &core.ObservedDirectory{Directory: dir})
	if err != nil {
		return inst, err
	}
	return inst.WithContentDigest(ctx, hashutil.HashStrings("ObservedDirectory", dirDigest.String()))
}

// contentHashed identifies a directory by what it holds, evaluating it first.
// It also returns the files digest of a directory rooted below /, for a caller
// whose directory it may be set on (Directory.SetFilesDigest).
func contentHashed(ctx context.Context, res dagql.ObjectResult[*core.Directory]) (dagql.ObjectResult[*core.Directory], digest.Digest, error) {
	if res.Self() == nil {
		return res, "", fmt.Errorf("failed to make directory content hashed: nil directory result")
	}
	if lazy := res.Self().LazyEvalFunc(); lazy != nil {
		if err := lazy(ctx); err != nil {
			return res, "", fmt.Errorf("failed to make directory content hashed: %w", err)
		}
	}
	snapshot, ok := res.Self().Snapshot.Peek()
	if !ok {
		return res, "", fmt.Errorf("failed to make directory content hashed: failed to get directory snapshot: unset")
	}
	dirPath, ok := res.Self().Dir.Peek()
	if !ok {
		return res, "", fmt.Errorf("failed to make directory content hashed: failed to get directory path: unset")
	}
	dgst, filesDgst, err := core.GetContentHashFromDirectory(ctx, snapshot, dirPath)
	if err != nil {
		return res, "", fmt.Errorf("failed to make directory content hashed: %w", err)
	}
	res, err = res.WithContentDigest(ctx, dgst, core.TreeLabels(dirPath)...)
	if err != nil {
		return res, "", fmt.Errorf("failed to make directory content hashed: %w", err)
	}
	return res, filesDgst, nil
}

// Keep the complete baseline: a filtered changeset must not make unselected
// baseline files look like additions when merged onto another tree.
func (s *directorySchema) changesetFilter(ctx context.Context, parent dagql.ObjectResult[*core.Changeset], args struct {
	Include []string `default:"[]"`
	Exclude []string `default:"[]"`
}) (inst dagql.ObjectResult[*core.Changeset], err error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	selector := dagql.Selector{Field: "filter", Args: []dagql.NamedInput{
		{Name: "include", Value: dagql.ArrayInput[dagql.String](dagql.NewStringArray(args.Include...))},
		{Name: "exclude", Value: dagql.ArrayInput[dagql.String](dagql.NewStringArray(args.Exclude...))},
	}}
	var before, after dagql.ObjectResult[*core.Directory]
	if err := srv.Select(ctx, parent.Self().Before, &before, selector); err != nil {
		return inst, err
	}
	if err := srv.Select(ctx, parent.Self().After, &after, selector); err != nil {
		return inst, err
	}
	beforeID, err := before.ID()
	if err != nil {
		return inst, err
	}
	selectChanges := func(after dagql.ObjectResult[*core.Directory]) (dagql.ObjectResult[*core.Changeset], error) {
		var selected dagql.ObjectResult[*core.Changeset]
		err := srv.Select(ctx, after, &selected, dagql.Selector{Field: "changes", Args: []dagql.NamedInput{{Name: "from", Value: dagql.NewID[*core.Directory](beforeID)}}})
		return selected, err
	}
	selected, err := selectChanges(after)
	if err != nil {
		return inst, err
	}
	// A removed directory may contain unselected baseline entries, even when
	// the full after side no longer has it. Restore these directories on the
	// filtered after side so applying the selection only deletes selected
	// entries. Fully selected directory removals must remain intact.
	selectedPaths, err := selected.Self().ComputePaths(ctx)
	if err != nil {
		return inst, err
	}
	restored := false
	var excludedPaths *core.ChangesetPaths
	for _, removed := range selectedPaths.AllRemoved {
		if !strings.HasSuffix(removed, "/") {
			continue
		}
		var exists bool
		if err := srv.Select(ctx, parent.Self().After, &exists, dagql.Selector{Field: "exists", Args: []dagql.NamedInput{
			{Name: "path", Value: dagql.NewString(removed)},
			{Name: "expectedType", Value: dagql.Opt(core.ExistsTypeDirectory)},
			{Name: "doNotFollowSymlinks", Value: dagql.NewBoolean(true)},
		}}); err != nil {
			return inst, err
		}
		if !exists {
			if excludedPaths == nil {
				excluded, err := core.NewChangeset(ctx, parent.Self().Before, before)
				if err != nil {
					return inst, err
				}
				excludedPaths, err = excluded.ComputePaths(ctx)
				if err != nil {
					return inst, err
				}
			}
			if !slices.ContainsFunc(excludedPaths.AllRemoved, func(p string) bool {
				return strings.HasPrefix(p, removed)
			}) {
				continue
			}
		}
		if err := srv.Select(ctx, after, &after, dagql.Selector{Field: "withNewDirectory", Args: []dagql.NamedInput{
			{Name: "path", Value: dagql.NewString(removed)},
		}}); err != nil {
			return inst, err
		}
		restored = true
	}
	if restored {
		if selected, err = selectChanges(after); err != nil {
			return inst, err
		}
	}
	selectedID, err := selected.ID()
	if err != nil {
		return inst, err
	}
	var fullAfter dagql.ObjectResult[*core.Directory]
	if err := srv.Select(ctx, parent.Self().Before, &fullAfter, dagql.Selector{Field: "withChanges", Args: []dagql.NamedInput{{Name: "changes", Value: dagql.NewID[*core.Changeset](selectedID)}}}); err != nil {
		return inst, err
	}
	fullBeforeID, err := parent.Self().Before.ID()
	if err != nil {
		return inst, err
	}
	err = srv.Select(ctx, fullAfter, &inst, dagql.Selector{Field: "changes", Args: []dagql.NamedInput{{Name: "from", Value: dagql.NewID[*core.Directory](fullBeforeID)}}})
	return inst, err
}
