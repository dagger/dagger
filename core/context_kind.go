package core

import (
	"fmt"

	"github.com/dagger/dagger/dagql"
)

// contextKindInput puts the kind of source a module reads its context from
// into the cache identity of its function calls.
//
// A module reads its context through +defaultPath arguments and the workspace,
// and the cache answers a call by what it is given. Without the kind, a result
// made from one kind of source answers a call on another: HEAD's copy of a
// repository, its checkout on the host and a clone of a remote are three such
// kinds, and the files each holds are not the others'.
//
// The kind is in the cache's key, but in no record of what a run read (see
// dagql.LeaveOutOfRecords). Comparing two recipes reports it as a difference,
// like any other input. A record says what a run read of the observed
// directories it was given. That does not depend on the kind of source the run
// was bound to, so a record made by a run in one kind holds for a run in
// another where the directories hold the same files.
const contextKindInput = "contextKind"

func init() {
	dagql.LeaveOutOfRecords(contextKindInput)
}

// The kinds of source that a module's context comes from. A source of no kind
// named here is named by its Go type.
const (
	// contextKindHost is the checkout on the client's host.
	contextKindHost = "host"
	// contextKindRootless is a local directory read without a checkout.
	contextKindRootless = "rootless"
	// contextKindDirectory is a directory given as a value.
	contextKindDirectory = "directory"
	// contextKindGitLocal is a ref of a repository on the host, such as the
	// copy of HEAD.
	contextKindGitLocal = "git-local"
	// contextKindGitRemote is a ref of a remote repository.
	contextKindGitRemote = "git-remote"
)

// contextKind is the kind of the source that mod reads its context from, or ""
// for a module with none.
func contextKind(mod *Module) string {
	if mod == nil || !mod.ContextSource.Valid || mod.ContextSource.Value.Self() == nil {
		return ""
	}
	return contextSourceKind(mod.ContextSource.Value.Self())
}

// contextSourceKind is the kind of source that src, a module's context, is.
//
// A source loaded through a workspace has the kind of the workspace's source,
// which tells a ref of a repository on the host from one of a remote, as the
// kind of the module source itself does not. Any other source has the kind of
// the module source.
func contextSourceKind(src *ModuleSource) string {
	if ws := src.Workspace.Self(); ws != nil {
		return workspaceSourceKind(ws.BaseSource())
	}
	switch src.Kind {
	case ModuleSourceKindLocal:
		return contextKindHost
	case ModuleSourceKindGit:
		return contextKindGitRemote
	case ModuleSourceKindDir:
		return contextKindDirectory
	default:
		return "module-source-" + string(src.Kind)
	}
}

// workspaceSourceKind is the kind of a workspace's source, without the edits an
// overlay makes to it.
func workspaceSourceKind(src WorkspaceSource) string {
	switch src := src.(type) {
	case *WorkspaceSourceClientLocal:
		return contextKindHost
	case *WorkspaceSourceRootlessLocal:
		return contextKindRootless
	case *WorkspaceSourceDirectory:
		return contextKindDirectory
	case *WorkspaceSourceOverlay:
		return workspaceSourceKind(src.Base)
	case *WorkspaceSourceGitRef:
		ref := src.Ref.Self()
		if ref == nil || ref.Repo.Self() == nil {
			return fmt.Sprintf("%T", src)
		}
		switch ref.Repo.Self().Backend.(type) {
		case *LocalGitRepository:
			return contextKindGitLocal
		case *RemoteGitRepository:
			return contextKindGitRemote
		default:
			return fmt.Sprintf("git-%T", ref.Repo.Self().Backend)
		}
	default:
		return fmt.Sprintf("%T", src)
	}
}
