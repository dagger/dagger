package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/engineutil"
	"github.com/vektah/gqlparser/v2/ast"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type Host struct{}

func (*Host) Type() *ast.Type {
	return &ast.Type{
		NamedType: "Host",
		NonNull:   true,
	}
}

func (*Host) TypeDescription() string {
	return "Information about the host environment."
}

// ReadsOwnContainer reports whether the host that a call made under ctx reads is the
// container of the module function that makes the call: the function's process is the
// client whose host it is, and what its container holds is what the function was given
// and what it wrote. It is not when the call is routed to another client, as a read of
// a workspace is to the client whose host the workspace is on (WorkspaceClientContext).
// Nor is it when a function that this one called makes the call: the same host is
// another's to that one.
func ReadsOwnContainer(ctx context.Context) bool {
	client, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return false
	}
	scope, ok := engine.ClientScopeFromContext(ctx)
	if !ok || scope.ClientID() != client.ClientID {
		return false
	}
	query, err := CurrentQuery(ctx)
	if err != nil {
		return false
	}
	call, err := query.EnclosingFunctionCall(dagql.WithoutReadState(ctx))
	return err == nil && call.makesCallsUnder(ctx)
}

func (*Host) EncodePersistedObject(context.Context, *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	return dagql.PersistedObjectEncoding{JSON: json.RawMessage(`{}`)}, nil
}

func (*Host) DecodePersistedObject(context.Context, *dagql.PersistDecodeContext, json.RawMessage) (dagql.Typed, error) {
	return &Host{}, nil
}

// Lookup an environment variable in the host system from the current context
func (h Host) GetEnv(ctx context.Context, name string) string {
	value, _, _ := h.LookupEnv(ctx, name)
	return value
}

// LookupEnv is GetEnv that tells an unset variable from an empty one, and
// reports failures to read it.
func (Host) LookupEnv(ctx context.Context, name string) (string, bool, error) {
	clientMetadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return "", false, err
	}
	plaintext, err := (&Secret{
		URIVal:         "env://" + name,
		SourceClientID: clientMetadata.ClientID,
	}).Plaintext(ctx)
	if status.Code(err) == codes.NotFound {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return string(plaintext), true, nil
}

// find-up a given soughtName in curDirPath and its parent directories,
// return the absolute path to the dir it was found in, if any
func (Host) FindUp(
	ctx context.Context,
	statFS StatFS,
	curDirPath string,
	soughtName string,
) (string, bool, error) {
	found, err := Host{}.FindUpAll(ctx, statFS, curDirPath, map[string]struct{}{soughtName: {}})
	if err != nil {
		return "", false, err
	}
	p, ok := found[soughtName]
	return p, ok, nil
}

// find-up a set of soughtNames in curDirPath and its parent directories return what
// was found (name -> absolute path of dir containing it)
func (Host) FindUpAll(
	ctx context.Context,
	statFS StatFS,
	curDirPath string,
	soughtNames map[string]struct{},
) (map[string]string, error) {
	if fuFS, ok := statFS.(FindUpFS); ok {
		found, err := fuFS.FindUpAll(ctx, curDirPath, slices.Collect(maps.Keys(soughtNames)))
		if !errors.Is(err, engineutil.ErrFindUpUnsupported) {
			return found, err
		}
	}

	found := make(map[string]string, len(soughtNames))
	for {
		for soughtName := range soughtNames {
			dirName, exists, err := StatFSExists(ctx, statFS, filepath.Join(curDirPath, soughtName))
			if err != nil {
				return nil, fmt.Errorf("failed to lstat %s: %w", soughtName, err)
			}
			if exists {
				delete(soughtNames, soughtName)
				// NOTE: important that we use dirName here rather than curDirPath since the stat also
				// does some normalization of paths when the client is using case-insensitive filesystems
				// and we are stat'ing caller host filesystems
				found[soughtName] = dirName
			}
		}

		if len(soughtNames) == 0 {
			// found everything
			break
		}

		nextDirPath := filepath.Dir(curDirPath)
		if curDirPath == nextDirPath {
			// hit root, nowhere else to look
			break
		}
		curDirPath = nextDirPath
	}

	return found, nil
}

func (h *Host) Clone() *Host {
	cp := *h

	return &cp
}
