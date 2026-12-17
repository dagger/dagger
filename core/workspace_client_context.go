package core

import (
	"context"
	"errors"
	"fmt"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
)

func withWorkspaceForEvaluation(ctx context.Context, ws dagql.ObjectResult[*Workspace]) (context.Context, error) {
	if ws.Self() == nil {
		return ctx, nil
	}
	ctx, err := WorkspaceClientContext(ctx, ws.Self())
	if err != nil {
		return nil, err
	}
	return WorkspaceToContext(ctx, ws), nil
}

// WithPlanningWorkspace binds into ctx, for a run, the workspace that a caller
// planned a check or generator in, and that workspace's client. A zero
// workspace binds nothing, so the run uses ctx as it is.
//
// Only an object labelled for one caller holds a workspace (see
// Check.__withAddress and Generator.__withWorkspace). A session can load the
// label of another session by its ID, and has no record of that label's
// client. It then runs the object in its own context.
func WithPlanningWorkspace(ctx context.Context, ws dagql.ObjectResult[*Workspace]) (context.Context, error) {
	planned, err := withWorkspaceForEvaluation(ctx, ws)
	if errors.Is(err, ErrClientRecordNotFound) {
		return ctx, nil
	}
	return planned, err
}

// WorkspaceClientContext uses the client that supplied a live workspace.
// Value workspaces do not depend on a client filesystem.
func WorkspaceClientContext(ctx context.Context, ws *Workspace) (context.Context, error) {
	if ws.IsValueWorkspace() {
		return ctx, nil
	}
	if ws.ClientID == "" {
		return nil, fmt.Errorf("workspace has no client ID")
	}
	query, err := CurrentQuery(ctx)
	if err != nil {
		return nil, fmt.Errorf("get current query: %w", err)
	}
	clientMetadata, err := workspaceClientMetadata(ctx, query, ws)
	if err != nil {
		return ctx, err
	}
	return engine.ContextWithClientMetadata(ctx, clientMetadata), nil
}

// workspaceClientMetadata returns the metadata of the client that host
// operations on ws go through.
//
// That is normally the client that loaded ws. A workspace that holds its own
// content is shared by cache hits across clients, sessions and engines (see
// ContentIdentity), so the client that loaded it may be closed, outside the
// caller's ancestry, or on another engine. Its content doesn't depend on that
// client, so it goes through the caller's nearest non-module client instead,
// whose loaded modules and credentials are the ones the caller's own workspace
// would use. Fields that depend on those are keyed per client, or by what
// they read from it, as Workspace.artifacts is.
func workspaceClientMetadata(ctx context.Context, query *Query, ws *Workspace) (*engine.ClientMetadata, error) {
	if contentIdentifiableSource(ws.Source()) {
		clientMetadata, err := query.NonModuleParentClientMetadata(ctx)
		if err != nil {
			return nil, fmt.Errorf("get caller client metadata: %w", err)
		}
		return clientMetadata, nil
	}
	clientMetadata, err := query.SpecificClientMetadata(ctx, ws.ClientID)
	if err != nil {
		return nil, fmt.Errorf("get client metadata: %w", err)
	}
	return clientMetadata, nil
}

// localSourceLoadClientMetadata returns the metadata of the client whose host
// a local source's files are read from while it loads: the one that supplied
// the live workspace it is loaded through, or else the nearest non-module
// client, which is the one loading it.
func localSourceLoadClientMetadata(ctx context.Context, query *Query, src *ModuleSource) (*engine.ClientMetadata, error) {
	if ws := src.Workspace.Self(); ws != nil && !ws.IsValueWorkspace() && ws.ClientID != "" {
		return workspaceClientMetadata(ctx, query, ws)
	}
	return query.NonModuleParentClientMetadata(ctx)
}

// LocalSourceHostClientMetadata returns the metadata of the client whose host
// holds src's local files, for a call made by the module src belongs to or
// by a process under it.
//
// A source loaded through a live workspace has its files on the host of the
// client that supplied the workspace. That is not always the nearest
// non-module client above the module: a client nested in a container can
// load modules through a workspace it inherited from the client that started
// it. Any other local source was loaded from the host of that nearest client.
func LocalSourceHostClientMetadata(ctx context.Context, query *Query, src *ModuleSource) (*engine.ClientMetadata, error) {
	if ws := src.Workspace.Self(); ws != nil && !ws.IsValueWorkspace() && ws.ClientID != "" {
		return workspaceClientMetadata(ctx, query, ws)
	}
	return query.ModuleParentHostClientMetadata(ctx)
}
