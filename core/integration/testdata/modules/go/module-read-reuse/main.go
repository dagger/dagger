package main

import (
	"context"
	"crypto/rand"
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

// Nested is the result of a function of a module this module depends on.
func (m *Probe) Nested(ctx context.Context) (string, error) {
	return dag.Dep().Pure(ctx)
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
// files are. The function is given the workspace so that it runs at each
// commit, whatever it has recorded.
func (m *Probe) Statics(ctx context.Context, ws *dagger.Workspace) (string, error) {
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
