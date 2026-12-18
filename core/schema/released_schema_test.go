package schema

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/mod/semver"

	codegenintrospection "github.com/dagger/dagger/cmd/codegen/introspection"
	"github.com/dagger/dagger/cmd/codegen/introspection/sdl"
	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/internal/version"
)

// untaggedGateVersions are the versions at which a gate in core/schema sits and
// no release tag has, so no tag's view stands for the views from there up to
// the next tag's. A module that declares v0.22.0 gets neither the legacy IDs,
// which BeforeVersion("v0.22.0") gates in legacy_id.go, nor the v1 API, and the
// releases before and after hold no view like it. A new gate sits at the next
// release, which will have a tag, so this list does not grow.
var untaggedGateVersions = []string{"v0.22.0"}

// TestWriteReleasedViewSDL writes the core API this tree serves at every API
// view a module can still request, for the test-split test-released-schema
// check to compare with the newest release's. The check copies this file into
// the release tag's tree, so it may use only helpers that exist there: it
// repeats TestBaseSchemaAllowlist's setup on purpose instead of sharing a
// helper.
//
// The views are the distinct engine.APIViewVersion of every release tag in
// RELEASED_SCHEMA_TAGS from engine.MinimumModuleVersion, the oldest
// engineVersion the engine accepts, up to the released version, and of
// untaggedGateVersions. A schema changes only at a version gate, and every gate
// in core/schema sits at a release that has a tag or at one of those versions,
// so each stretch of views with one schema holds a view of one of them.
//
// It writes, in RELEASED_SCHEMA_OUT:
//   - version: the released version, RELEASED_SCHEMA_VERSION or else the newest
//     tag below internal/version/VERSION
//   - views.txt: the views, oldest first, one per line
//   - views/<view>.graphqls: the SDL at that view
func TestWriteReleasedViewSDL(t *testing.T) {
	out := os.Getenv("RELEASED_SCHEMA_OUT")
	if out == "" {
		t.Skip("run by the test-split test-released-schema check")
	}
	tags := strings.Fields(os.Getenv("RELEASED_SCHEMA_TAGS"))
	released := os.Getenv("RELEASED_SCHEMA_VERSION")
	if released == "" {
		next := version.Version(version.WithV())
		for _, tag := range tags {
			if semver.IsValid(tag) && semver.Compare(tag, next) < 0 && semver.Compare(tag, released) > 0 {
				released = tag
			}
		}
		require.NotEmpty(t, released, "no release tag below %s in RELEASED_SCHEMA_TAGS", next)
	}

	// A tag that sorts above the released version is not a release before it:
	// a fork's v1.0.0-beta.27-frantjc.6 sorts above every v1.0.0-beta.N.
	seen := map[string]bool{}
	var views []string
	for _, tag := range tags {
		if !semver.IsValid(tag) || semver.Compare(tag, engine.MinimumModuleVersion) < 0 || semver.Compare(tag, released) > 0 {
			continue
		}
		if view := engine.APIViewVersion(tag); !seen[view] {
			seen[view] = true
			views = append(views, view)
		}
	}
	for _, gate := range untaggedGateVersions {
		if view := engine.APIViewVersion(gate); !seen[view] && semver.Compare(gate, released) <= 0 {
			seen[view] = true
			views = append(views, view)
		}
	}
	sort.Slice(views, func(i, j int) bool { return semver.Compare(views[i], views[j]) < 0 })
	require.NotEmpty(t, views, "no release tag from %s to %s in RELEASED_SCHEMA_TAGS", engine.MinimumModuleVersion, released)

	ctx := context.Background()
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	ctx = dagql.ContextWithCache(ctx, cache)
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{
		ClientID:  "released-schema-client",
		SessionID: "released-schema-session",
	})
	srv := &currentTypeDefsTestServer{}
	coreSchemaBase, err := NewCoreSchemaBase(ctx, srv)
	require.NoError(t, err)

	require.NoError(t, os.MkdirAll(filepath.Join(out, "views"), 0o755))
	for _, name := range views {
		view := call.View(name)
		dag, err := coreSchemaBase.Fork(ctx, core.NewRoot(srv), view)
		require.NoError(t, err)
		schemaJSON, err := getSchemaJSON(nil, nil, view, dag)
		require.NoError(t, err)
		schema := decodeSchemaResponse(t, schemaJSON).Schema
		// A client calls a field by its name, whatever its place among its type's
		// fields, and a field that becomes computed changes places: dagql lists a
		// type's explicit fields before its struct fields. So both sides list
		// fields by name.
		for _, tp := range schema.Types {
			slices.SortFunc(tp.Fields, func(a, b *codegenintrospection.Field) int {
				return strings.Compare(a.Name, b.Name)
			})
		}
		var got strings.Builder
		sdl.Format(&got, schema)
		require.NoError(t, os.WriteFile(filepath.Join(out, "views", name+".graphqls"), []byte(got.String()), 0o644))
	}
	require.NoError(t, os.WriteFile(filepath.Join(out, "views.txt"), []byte(strings.Join(views, "\n")+"\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(out, "version"), []byte(released), 0o644))
}
