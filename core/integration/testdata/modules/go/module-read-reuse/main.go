package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"strconv"
	"strings"

	"dagger/probe/internal/dagger"
)

// Probe has functions whose result changes whenever their bodies run, so two
// calls return the same value only when the second was answered without
// running the function.
type Probe struct{}

// Pure reads nothing of the commit its module is loaded from.
func (m *Probe) Pure() string {
	return rand.Text()
}

// Echo is Pure for each tag.
func (m *Probe) Echo(tag string) string {
	return tag + ":" + rand.Text()
}

// Head reads the commit of the workspace it is given.
func (m *Probe) Head(ctx context.Context, ws *dagger.Workspace) (string, error) {
	sha, err := ws.Git().Head().CommitSHA(ctx)
	if err != nil {
		return "", err
	}
	return rand.Text() + ":" + sha, nil
}

// GitConfig reads the .git of the workspace it is given, which has what the config
// says of its remotes and none of the files that the workspace has besides HEAD.
func (m *Probe) GitConfig(ctx context.Context, ws *dagger.Workspace) (string, error) {
	config, err := ws.Git().Directory().File("config").Contents(ctx)
	if err != nil {
		return "", err
	}
	return rand.Text() + ":" + strings.Join(strings.Fields(config), " "), nil
}

// Note reads a file of the workspace its module is loaded from, which the
// commit decides, without being given the workspace.
func (m *Probe) Note(ctx context.Context) (string, error) {
	var note string
	q := dag.QueryBuilder().Select("currentWorkspace").Select("file").Arg("path", "notes/unrelated.md").Select("contents").Bind(&note)
	if err := q.Execute(ctx); err != nil {
		return "", err
	}
	return rand.Text() + ":" + strings.TrimSpace(note), nil
}

// CopyNote reads a file through a directory of the workspace its module is
// loaded from that it reads with a filter, a copy of the files it selects.
func (m *Probe) CopyNote(ctx context.Context) (string, error) {
	var note string
	q := dag.QueryBuilder().Select("currentWorkspace").
		Select("directory").Arg("path", "notes").Arg("include", []string{"unrelated.md"}).
		Select("file").Arg("path", "unrelated.md").Select("contents").Bind(&note)
	if err := q.Execute(ctx); err != nil {
		return "", err
	}
	return rand.Text() + ":" + strings.TrimSpace(note), nil
}

// filesOf lists the files of a directory of the workspace its module is loaded
// from, which it reads without a filter, a view into the whole tree.
func filesOf(ctx context.Context, dir string) (string, error) {
	var entries []string
	q := dag.QueryBuilder().Select("currentWorkspace").
		Select("directory").Arg("path", dir).
		Select("entries").Bind(&entries)
	if err := q.Execute(ctx); err != nil {
		return "", err
	}
	return rand.Text() + ":" + strings.Join(entries, ","), nil
}

// CtorFiles lists the files of a directory that no commit changes.
func (m *Probe) CtorFiles(ctx context.Context) (string, error) {
	return filesOf(ctx, ".dagger/modules/ctor")
}

// NotesFiles lists the files of a directory that a commit changes.
func (m *Probe) NotesFiles(ctx context.Context) (string, error) {
	return filesOf(ctx, "notes")
}

// listOf runs a read of the workspace its module is loaded from that lists
// paths, as a function's plan makes it again at another commit.
func listOf(ctx context.Context, field string, args map[string]any, listed *[]string) (string, error) {
	q := dag.QueryBuilder().Select("currentWorkspace").Select(field)
	for name, value := range args {
		q = q.Arg(name, value)
	}
	if err := q.Bind(listed).Execute(ctx); err != nil {
		return "", err
	}
	return rand.Text() + ":" + strings.Join(*listed, ","), nil
}

// GlobConfig lists the files at the root of the workspace that no commit
// changes.
func (m *Probe) GlobConfig(ctx context.Context) (string, error) {
	var listed []string
	return listOf(ctx, "glob", map[string]any{"pattern": "*.toml"}, &listed)
}

// GlobNotes lists the notes, which a commit changes.
func (m *Probe) GlobNotes(ctx context.Context) (string, error) {
	var listed []string
	return listOf(ctx, "glob", map[string]any{"pattern": "notes/*.md"}, &listed)
}

// FindConfig finds the workspace's config file from the notes.
func (m *Probe) FindConfig(ctx context.Context) (string, error) {
	var found string
	q := dag.QueryBuilder().Select("currentWorkspace").Select("findUp").
		Arg("name", "dagger.toml").Arg("from", "notes").Bind(&found)
	if err := q.Execute(ctx); err != nil {
		return "", err
	}
	return rand.Text() + ":" + found, nil
}

// RootsOfConfig finds the directories that hold the workspace's config file,
// from the notes.
func (m *Probe) RootsOfConfig(ctx context.Context) (string, error) {
	var listed []string
	return listOf(ctx, "findRoots", map[string]any{"start": "notes", "markers": []string{"dagger.toml"}}, &listed)
}

// Stamp reads the commit of the workspace its module is loaded from through
// the workspace of the session, without being given the workspace.
func (m *Probe) Stamp(ctx context.Context) (string, error) {
	var sha string
	q := dag.QueryBuilder().Select("currentWorkspace").Select("git").Select("head").Select("commit").Bind(&sha)
	if err := q.Execute(ctx); err != nil {
		return "", err
	}
	return rand.Text() + ":" + sha, nil
}

// Modules lists the modules that artifact discovery finds through the
// workspace of its session, which the modules its client loads decide besides
// the commit. It is not given the workspace.
func (m *Probe) Modules(ctx context.Context) (string, error) {
	var id string
	q := dag.QueryBuilder().Select("currentWorkspace").Select("id").Bind(&id)
	if err := q.Execute(ctx); err != nil {
		return "", err
	}
	encoded, err := json.Marshal(id)
	if err != nil {
		return "", err
	}
	ws := &dagger.Workspace{}
	if err := json.Unmarshal(encoded, ws); err != nil {
		return "", err
	}
	mods, err := ws.Artifacts().Modules(ctx)
	if err != nil {
		return "", err
	}
	names := make([]string, 0, len(mods))
	for _, mod := range mods {
		name, err := mod.Name(ctx)
		if err != nil {
			return "", err
		}
		names = append(names, name)
	}
	return rand.Text() + ":" + strings.Join(names, ","), nil
}

// ModulesOf lists the modules that artifact discovery finds through the
// workspace it is given, which the modules its client loads decide besides the
// commit.
func (m *Probe) ModulesOf(ctx context.Context, ws *dagger.Workspace) (string, error) {
	mods, err := ws.Artifacts().Modules(ctx)
	if err != nil {
		return "", err
	}
	names := make([]string, 0, len(mods))
	for _, mod := range mods {
		name, err := mod.Name(ctx)
		if err != nil {
			return "", err
		}
		names = append(names, name)
	}
	return rand.Text() + ":" + strings.Join(names, ","), nil
}

// serveSibling serves a module of the tree of this module to the client of the
// function, as a module's own generated client does.
func serveSibling(ctx context.Context, name string) error {
	return dag.QueryBuilder().Select("serveModule").Arg("address", "../"+name).Execute(ctx)
}

// callMarked serves the module of the tree whose entrypoint declares a
// callDigest, and calls a function of it that reads nothing.
func callMarked(ctx context.Context) (string, error) {
	if err := serveSibling(ctx, "marked"); err != nil {
		return "", err
	}
	var out string
	if err := dag.QueryBuilder().Select("marked").Select("pure").Bind(&out).Execute(ctx); err != nil {
		return "", err
	}
	return out, nil
}

// ServeThenRead serves a module, then reads a file of the workspace of its
// session.
func (m *Probe) ServeThenRead(ctx context.Context) (string, error) {
	if err := serveSibling(ctx, "aux"); err != nil {
		return "", err
	}
	return m.Note(ctx)
}

// ReadThenServe reads a file of the workspace of its session, then serves a
// module.
func (m *Probe) ReadThenServe(ctx context.Context) (string, error) {
	note, err := m.Note(ctx)
	if err != nil {
		return "", err
	}
	return note, serveSibling(ctx, "aux")
}

// CallSibling serves a module of its own tree, and calls a function of it.
func (m *Probe) CallSibling(ctx context.Context) (string, error) {
	out, err := callMarked(ctx)
	if err != nil {
		return "", err
	}
	return rand.Text() + ":" + out, nil
}

// SiblingCheck is CallSibling as a check, which discards what the function of
// the module returns.
// +check
func (m *Probe) SiblingCheck(ctx context.Context) error {
	_, err := callMarked(ctx)
	return err
}

// ViaHolder serves a module of its own tree, whose function serves another and
// calls it.
func (m *Probe) ViaHolder(ctx context.Context) (string, error) {
	if err := serveSibling(ctx, "holder"); err != nil {
		return "", err
	}
	var out string
	if err := dag.QueryBuilder().Select("holder").Select("serveMarked").Bind(&out).Execute(ctx); err != nil {
		return "", err
	}
	return rand.Text() + ":" + out, nil
}

// ServeAddress serves the module at an address, which the commit the function
// is called at does not decide, and returns a value that changes whenever its
// body runs.
func (m *Probe) ServeAddress(ctx context.Context, address string) (string, error) {
	if err := dag.QueryBuilder().Select("serveModule").Arg("address", address).Execute(ctx); err != nil {
		return "", err
	}
	return rand.Text(), nil
}

// ServeAddressThenDepNote serves the module at an address, which the commit the
// function is called at does not decide, and then calls a function of the
// module this one depends on that reads a file of the workspace.
func (m *Probe) ServeAddressThenDepNote(ctx context.Context, address string) (string, error) {
	if err := dag.QueryBuilder().Select("serveModule").Arg("address", address).Execute(ctx); err != nil {
		return "", err
	}
	return dag.Dep().Note(ctx)
}

// Nested is the result of a function of a module this module depends on.
func (m *Probe) Nested(ctx context.Context) (string, error) {
	return dag.Dep().Pure(ctx)
}

// NestedDefault is the result of a function of a module this module depends on, which
// reads a file that this one doesn't name.
func (m *Probe) NestedDefault(ctx context.Context) (string, error) {
	return dag.Dep().NoteByDefault(ctx)
}

// Sourced is the result of a function of a module this module depends on,
// given the source of this module, which the commit decides only through what
// the module's files are. It is given no workspace.
func (m *Probe) Sourced(ctx context.Context) (string, error) {
	return dag.Dep().Fingerprint(ctx, dag.CurrentModule().Source())
}

// Run runs a container from the image, which is given by digest.
func (m *Probe) Run(ctx context.Context, image string) (string, error) {
	out, err := dag.Container().From(image).WithExec([]string{"echo", "ran"}).Stdout(ctx)
	if err != nil {
		return "", err
	}
	return rand.Text() + ":" + strings.TrimSpace(out), nil
}

// Locked is the commit that a tag of the lock target resolves to, which the lock
// of the workspace this module is loaded from can pin (the tag t of a
// repository: see target.go).
func (m *Probe) Locked(ctx context.Context) (string, error) {
	sha, err := dag.Git(lockTarget).Tag("t").CommitSHA(ctx)
	if err != nil {
		return "", err
	}
	return rand.Text() + ":" + sha, nil
}

// LockedCheckT is Locked as a check.
// +check
func (m *Probe) LockedCheckT(ctx context.Context) error {
	_, err := dag.Git(lockTarget).Tag("t").CommitSHA(ctx)
	return err
}

// LockedCheckU is the check that looks up another tag, whose lookup is the
// second the session makes of the workspace's lock when it runs after
// LockedCheckT.
// +check
func (m *Probe) LockedCheckU(ctx context.Context) error {
	_, err := dag.Git(lockTarget).Tag("u").CommitSHA(ctx)
	return err
}

// FromCheckA pulls an image by its tag, which the lock of the workspace can pin
// (see target.go).
// +check
func (m *Probe) FromCheckA(ctx context.Context) error {
	_, err := dag.Container().From(lockImage).Sync(ctx)
	return err
}

// FromCheckB is FromCheckA, whose lookup is the one the session made already
// when it runs after FromCheckA.
// +check
func (m *Probe) FromCheckB(ctx context.Context) error {
	_, err := dag.Container().From(lockImage).Sync(ctx)
	return err
}

// Volume runs a container that mounts a cache volume of this module.
func (m *Probe) Volume(ctx context.Context, image string) (string, error) {
	out, err := dag.Container().From(image).
		WithMountedCache("/cache", dag.CacheVolume("probe-volume")).
		WithExec([]string{"sh", "-c", "echo ran > /cache/ran && cat /cache/ran"}).
		Stdout(ctx)
	if err != nil {
		return "", err
	}
	return rand.Text() + ":" + strings.TrimSpace(out), nil
}

// Constructed is the result of a function of a module this module depends on,
// whose constructor takes a directory of the repository that is not the
// module's own.
func (m *Probe) Constructed(ctx context.Context) (string, error) {
	return dag.Ctor().Read(ctx)
}

// ConstructedNote is Constructed, read through a field of the object the
// constructor returns.
func (m *Probe) ConstructedNote(ctx context.Context) (string, error) {
	note, err := dag.Ctor().Notes().File("unrelated.md").Contents(ctx)
	if err != nil {
		return "", err
	}
	return rand.Text() + ":" + strings.TrimSpace(note), nil
}

// Statics are the digests of what the module is made of, which a record does
// not compare: they must be the same at two commits at which the module's
// files are. The function is cached for no call, so that it runs at each
// commit, whatever it has recorded.
//
// +cache="never"
func (m *Probe) Statics(ctx context.Context) (string, error) {
	module := dag.CurrentModule()
	var digests []string
	for _, dir := range []*dagger.Directory{module.Source(), module.ContextDirectory(), module.GeneratedContextDirectory()} {
		digest, err := dir.Digest(ctx)
		if err != nil {
			return "", err
		}
		digests = append(digests, digest)
	}
	return strings.Join(digests, " "), nil
}

// NoteOf reads a file of the workspace it is given, which the commit decides.
// Its result changes whenever its body runs.
func (m *Probe) NoteOf(ctx context.Context, ws *dagger.Workspace) (string, error) {
	note, err := ws.File("notes/unrelated.md").Contents(ctx)
	if err != nil {
		return "", err
	}
	return rand.Text() + ":" + strings.TrimSpace(note), nil
}

// IdOf is the ID of the workspace it is given, as a string, which names the
// commit. It reads nothing of the workspace.
func (m *Probe) IdOf(ws *dagger.Workspace) (string, error) {
	encoded, err := json.Marshal(ws)
	if err != nil {
		return "", err
	}
	var id string
	if err := json.Unmarshal(encoded, &id); err != nil {
		return "", err
	}
	return id, nil
}

// HandleOf is IdOf, returned as the scalar the engine gives an ID, and not as a
// string.
func (m *Probe) HandleOf(ctx context.Context, ws *dagger.Workspace) (dagger.ID, error) {
	return ws.ID(ctx)
}

// NoteOfID reads a file of the workspace that an ID names, which the commit
// decides. The workspace is loaded from the ID, as the bindings load one that a
// function is given.
func (m *Probe) NoteOfID(ctx context.Context, id string) (string, error) {
	encoded, err := json.Marshal(id)
	if err != nil {
		return "", err
	}
	ws := &dagger.Workspace{}
	if err := json.Unmarshal(encoded, ws); err != nil {
		return "", err
	}
	note, err := ws.File("notes/unrelated.md").Contents(ctx)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(note), nil
}

// Through reads a file of the workspace it is given through a function of a
// module it depends on, which it gives the workspace. Its result changes
// whenever its body runs.
func (m *Probe) Through(ctx context.Context, ws *dagger.Workspace) (string, error) {
	note, err := dag.Dep().NoteOf(ctx, ws)
	if err != nil {
		return "", err
	}
	return rand.Text() + ":" + note, nil
}

// Builder returns an object that is given a workspace, and keeps it.
func (m *Probe) Builder() *Builder {
	return &Builder{}
}

// Builder keeps the workspace it is given.
type Builder struct {
	// Ws is the workspace the builder keeps.
	Ws *dagger.Workspace // +private
}

// WithWorkspace keeps the workspace it is given, and reads nothing of it.
func (m *Builder) WithWorkspace(ws *dagger.Workspace) *Builder {
	return &Builder{Ws: ws}
}

// Note reads a file of the workspace the builder keeps. Its result changes
// whenever its body runs.
func (m *Builder) Note(ctx context.Context) (string, error) {
	note, err := m.Ws.File("notes/unrelated.md").Contents(ctx)
	if err != nil {
		return "", err
	}
	return rand.Text() + ":" + strings.TrimSpace(note), nil
}

// Compare reads a file through the workspace the builder keeps and through the
// one it is given, which is the same workspace when the call that makes the
// builder is given the workspace of the session, as a call on the command line
// is. Its result changes whenever its body runs.
func (m *Builder) Compare(ctx context.Context, ws *dagger.Workspace) (string, error) {
	given, err := ws.File("notes/unrelated.md").Contents(ctx)
	if err != nil {
		return "", err
	}
	kept, err := m.Ws.File("notes/unrelated.md").Contents(ctx)
	if err != nil {
		return "", err
	}
	return rand.Text() + ":" + strings.TrimSpace(given) + ":" + strings.TrimSpace(kept), nil
}

// TypeNames lists the objects the module defines, from the type definitions the
// engine holds for it, which no commit decides.
func (m *Probe) TypeNames(ctx context.Context) (string, error) {
	defs, err := dag.CurrentTypeDefs(ctx)
	if err != nil {
		return "", err
	}
	var names []string
	for _, def := range defs {
		obj, err := def.AsObject(ctx)
		if err != nil {
			return "", err
		}
		if obj == nil {
			continue
		}
		name, err := obj.Name(ctx)
		if err != nil {
			return "", err
		}
		names = append(names, name)
	}
	return rand.Text() + ":" + strings.Join(names, ","), nil
}

// SourceLink is the link to the file that declares an object of the module,
// which names the commit the module is loaded from.
func (m *Probe) SourceLink(ctx context.Context) (string, error) {
	defs, err := dag.CurrentTypeDefs(ctx)
	if err != nil {
		return "", err
	}
	for _, def := range defs {
		obj, err := def.AsObject(ctx)
		if err != nil {
			return "", err
		}
		if obj == nil {
			continue
		}
		sourceMap, err := obj.SourceMap(ctx)
		if err != nil {
			return "", err
		}
		if sourceMap == nil {
			continue
		}
		link, err := sourceMap.URL(ctx)
		if err != nil {
			return "", err
		}
		if link != "" {
			return rand.Text() + ":" + link, nil
		}
	}
	return rand.Text() + ":", nil
}

// CatchesMissing reads a file that its commit does not have, goes on, and calls
// a function of its dependency.
func (m *Probe) CatchesMissing(ctx context.Context) (string, error) {
	var note string
	missing := "found"
	q := dag.QueryBuilder().Select("currentWorkspace").Select("file").Arg("path", "notes/missing.md").Select("contents").Bind(&note)
	if err := q.Execute(ctx); err != nil {
		missing = "missing"
	}
	dep, err := dag.Dep().Pure(ctx)
	if err != nil {
		return "", err
	}
	return rand.Text() + ":" + missing + ":" + dep, nil
}

// CatchesUntainted reads a file that a directory made here does not have, which
// no commit decides, and goes on.
func (m *Probe) CatchesUntainted(ctx context.Context) (string, error) {
	_, err := dag.Directory().WithNewFile("present.txt", "x").File("absent.txt").Contents(ctx)
	return rand.Text() + ":" + strconv.FormatBool(err != nil), nil
}

// ChangesUntainted returns changes that no commit decides.
func (m *Probe) ChangesUntainted() *dagger.Changeset {
	return dag.Directory().WithNewFile("n.txt", rand.Text()).Changes(dag.Directory())
}

// ChangesOfNotes returns the changes that make a directory of the workspace it
// is given, which the commit decides through the files it holds.
func (m *Probe) ChangesOfNotes(ws *dagger.Workspace) *dagger.Changeset {
	return ws.Directory("notes").Changes(dag.Directory())
}

// ChangesOfRoot returns the changes that make the root of the workspace it is
// given, which is the whole tree.
func (m *Probe) ChangesOfRoot(ws *dagger.Workspace) *dagger.Changeset {
	return ws.Directory(".").Changes(dag.Directory())
}

// Secret sets a secret and reads it. Its result changes whenever its body runs.
func (m *Probe) Secret(ctx context.Context) (string, error) {
	plaintext, err := dag.SetSecret("probe-secret", "value").Plaintext(ctx)
	if err != nil {
		return "", err
	}
	return rand.Text() + ":" + plaintext, nil
}

// PassOf runs a check of its dependency and reads whether it passes.
func (m *Probe) PassOf(ctx context.Context) (string, error) {
	var pass bool
	q := dag.QueryBuilder().Select("dep").Select("verified").Select("pass").Bind(&pass)
	if err := q.Execute(ctx); err != nil {
		return "", err
	}
	return rand.Text() + ":" + strconv.FormatBool(pass), nil
}

// ChangesOfGenerator runs a generator of its dependency and reads whether it
// changes nothing.
func (m *Probe) ChangesOfGenerator(ctx context.Context) (string, error) {
	var empty bool
	q := dag.QueryBuilder().Select("dep").Select("generated").Select("changeset").Select("isEmpty").Bind(&empty)
	if err := q.Execute(ctx); err != nil {
		return "", err
	}
	return rand.Text() + ":" + strconv.FormatBool(empty), nil
}

// SyncRun runs a process in a container from the image, which is given by
// digest, and waits for it. Its result changes whenever its body runs.
func (m *Probe) SyncRun(ctx context.Context, image string) (string, error) {
	if _, err := dag.Container().From(image).WithExec([]string{"true"}).Sync(ctx); err != nil {
		return "", err
	}
	return rand.Text() + ":", nil
}

// CatchesFailedRun waits for a process that fails, which no commit decides, and
// goes on. Its result changes whenever its body runs.
func (m *Probe) CatchesFailedRun(ctx context.Context, image string) (string, error) {
	_, err := dag.Container().From(image).WithExec([]string{"false"}).Sync(ctx)
	return rand.Text() + ":" + strconv.FormatBool(err != nil), nil
}

// SyncNotes is a check written as a function: it copies a directory of the
// workspace it is given into a container, runs a process that reads it, waits
// for the process and returns what it printed. Its result changes whenever its
// body runs.
func (m *Probe) SyncNotes(ctx context.Context, ws *dagger.Workspace, image string) (string, error) {
	ctr := dag.Container().From(image).
		WithDirectory("/notes", ws.Directory("notes")).
		WithExec([]string{"cat", "/notes/unrelated.md"})
	if _, err := ctr.Sync(ctx); err != nil {
		return "", err
	}
	out, err := ctr.Stdout(ctx)
	if err != nil {
		return "", err
	}
	return rand.Text() + ":" + strings.TrimSpace(out), nil
}

// Built returns a container that holds a directory of the workspace it is
// given, with a process that prints it after a value that changes whenever its
// body runs. It runs nothing: the process runs where its caller asks for the
// output.
func (m *Probe) Built(ws *dagger.Workspace, image string) *dagger.Container {
	return dag.Container().From(image).
		WithDirectory("/notes", ws.Directory("notes")).
		WithEnvVariable("NONCE", rand.Text()).
		WithExec([]string{"sh", "-c", "echo $NONCE:$(cat /notes/unrelated.md)"})
}

// RootNote reads a file through the root of the workspace its module is loaded
// from, without a filter, which is the whole tree.
func (m *Probe) RootNote(ctx context.Context) (string, error) {
	var note string
	q := dag.QueryBuilder().Select("currentWorkspace").Select("directory").Arg("path", ".").
		Select("file").Arg("path", "notes/unrelated.md").Select("contents").Bind(&note)
	if err := q.Execute(ctx); err != nil {
		return "", err
	}
	return rand.Text() + ":" + strings.TrimSpace(note), nil
}
