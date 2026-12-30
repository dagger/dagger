package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"strings"

	"dagger/dep/internal/dagger"
)

// Dep is a module the probe calls. Its result changes whenever its body runs.
type Dep struct {
	// Ws is the workspace an object keeps, when Kept made it.
	Ws *dagger.Workspace // +private
	// WsID is the ID of the workspace an object keeps, when KeptRaw made it.
	WsID string // +private
}

// Pure reads nothing of the commit its module is loaded from.
func (m *Dep) Pure() string {
	return rand.Text()
}

// Fingerprint is the digest of a directory it is given. Its result changes
// whenever its body runs.
func (m *Dep) Fingerprint(ctx context.Context, dir *dagger.Directory) (string, error) {
	digest, err := dir.Digest(ctx)
	if err != nil {
		return "", err
	}
	return rand.Text() + ":" + digest, nil
}

// Note reads a file of the workspace its module is loaded from, which the
// commit decides, without being given the workspace. Its result changes
// whenever its body runs.
func (m *Dep) Note(ctx context.Context) (string, error) {
	var note string
	q := dag.QueryBuilder().Select("currentWorkspace").Select("file").Arg("path", "notes/unrelated.md").Select("contents").Bind(&note)
	if err := q.Execute(ctx); err != nil {
		return "", err
	}
	return rand.Text() + ":" + strings.TrimSpace(note), nil
}

// NoteOf reads a file of the workspace it is given, which the commit decides.
// Its result changes whenever its body runs.
func (m *Dep) NoteOf(ctx context.Context, ws *dagger.Workspace) (string, error) {
	note, err := ws.File("notes/unrelated.md").Contents(ctx)
	if err != nil {
		return "", err
	}
	return rand.Text() + ":" + strings.TrimSpace(note), nil
}

// NoteByDefault reads a file that is the same one of the workspace its module is loaded
// from, unless its caller gives another. Its result changes whenever its body runs.
func (m *Dep) NoteByDefault(
	ctx context.Context,
	// +defaultPath="/notes/unrelated.md"
	note *dagger.File,
) (string, error) {
	contents, err := note.Contents(ctx)
	if err != nil {
		return "", err
	}
	return rand.Text() + ":" + strings.TrimSpace(contents), nil
}

// WithNothing returns an object of the module, as a method that is called in a
// chain does.
func (m *Dep) WithNothing() *Dep {
	return &Dep{}
}

// currentWorkspaceID is the ID of the workspace the module is loaded from. The
// bindings of a module have no function for the current workspace, which is
// experimental, so it is asked for with a query.
func currentWorkspaceID(ctx context.Context) (string, error) {
	var id string
	q := dag.QueryBuilder().Select("currentWorkspace").Select("id").Bind(&id)
	if err := q.Execute(ctx); err != nil {
		return "", err
	}
	return id, nil
}

// workspaceFromID makes a workspace from its ID, as the bindings make one that
// a function is given. It is loaded from the ID by a query.
func workspaceFromID(id string) (*dagger.Workspace, error) {
	encoded, err := json.Marshal(id)
	if err != nil {
		return nil, err
	}
	ws := &dagger.Workspace{}
	if err := json.Unmarshal(encoded, ws); err != nil {
		return nil, err
	}
	return ws, nil
}

// Kept returns an object of the module that keeps the workspace its module is
// loaded from, which the commit decides. The workspace is loaded from its ID
// before the object is returned.
func (m *Dep) Kept(ctx context.Context) (*Dep, error) {
	id, err := currentWorkspaceID(ctx)
	if err != nil {
		return nil, err
	}
	ws, err := workspaceFromID(id)
	if err != nil {
		return nil, err
	}
	return &Dep{Ws: ws}, nil
}

// KeptNote reads a file of the workspace the object keeps. Its result changes
// whenever its body runs.
func (m *Dep) KeptNote(ctx context.Context) (string, error) {
	note, err := m.Ws.File("notes/unrelated.md").Contents(ctx)
	if err != nil {
		return "", err
	}
	return rand.Text() + ":" + strings.TrimSpace(note), nil
}

// KeptRaw is Kept with the workspace kept as the ID the query returned, in a
// field that is a string: the function loads nothing from the ID.
func (m *Dep) KeptRaw(ctx context.Context) (*Dep, error) {
	id, err := currentWorkspaceID(ctx)
	if err != nil {
		return nil, err
	}
	return &Dep{WsID: id}, nil
}

// KeptRawNote reads a file of the workspace the object keeps as an ID. Its
// result changes whenever its body runs.
func (m *Dep) KeptRawNote(ctx context.Context) (string, error) {
	ws, err := workspaceFromID(m.WsID)
	if err != nil {
		return "", err
	}
	note, err := ws.File("notes/unrelated.md").Contents(ctx)
	if err != nil {
		return "", err
	}
	return rand.Text() + ":" + strings.TrimSpace(note), nil
}

// Verified is a check that passes.
// +check
func (m *Dep) Verified(ctx context.Context) error {
	return nil
}

// Generated is a generator whose changes no commit decides. Its result changes
// whenever its body runs.
// +generate
func (m *Dep) Generated() *dagger.Changeset {
	return dag.Directory().WithNewFile("g.txt", rand.Text()).Changes(dag.Directory())
}
