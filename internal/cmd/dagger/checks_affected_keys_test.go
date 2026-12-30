package daggercmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/dagger/core/artifact"
	"github.com/dagger/dagger/core/dagaddress"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/semaphore"
)

// pageDimensions are the definitions of a selection with a collection of owners
// and, under each and by itself, a collection of pages.
func pageDimensions() artifact.Dimensions {
	return artifact.Dimensions{
		{Kind: "COLLECTION", Identifier: "SiteOwners", CollectionType: "SiteOwners", Name: "owner", QualifiedName: "SiteOwners", ItemType: "SiteOwner"},
		{Kind: "COLLECTION", Identifier: "SitePages", CollectionType: "SitePages", Name: "page", QualifiedName: "SitePages", ItemType: "SitePage"},
	}
}

func matrixURI(pairs ...dagaddress.Pair) string {
	return (&dagaddress.Address{HasScheme: true, Matrix: "SitePage.verify", Query: pairs}).String()
}

func pairOf(dimension, value string) dagaddress.Pair {
	return dagaddress.Pair{Dimension: dimension, Key: value, HasKey: true}
}

func TestAddressCoordinates(t *testing.T) {
	// A key may hold anything that would end or split a query pair.
	odd := "a=b&c#d?e %f!g+h/i:j@k"
	for _, tc := range []struct {
		name string
		uri  string
		want []coordinate
	}{
		{"keys, outer collection first", matrixURI(pairOf("owner", "north"), pairOf("page", "p")),
			[]coordinate{{Dimension: "SiteOwners", Key: "north"}, {Dimension: "SitePages", Key: "p"}}},
		{"an escaped key", matrixURI(pairOf("page", odd)),
			[]coordinate{{Dimension: "SitePages", Key: odd}}},
		{"an empty key", matrixURI(pairOf("page", "")),
			[]coordinate{{Dimension: "SitePages", Key: ""}}},
		{"an absent dimension has no key", matrixURI(pairOf("page", "p"), dagaddress.Pair{Dimension: "owner", Absent: true}),
			[]coordinate{{Dimension: "SitePages", Key: "p"}}},
		{"a module's name", matrixURI(pairOf("page", "p"), pairOf("module", "site2")),
			[]coordinate{{Dimension: "SitePages", Key: "p"}, {Dimension: artifact.ModuleDimension, Key: "site2"}}},
		{"a name qualified as the identifier", matrixURI(pairOf("SitePages", "p")),
			[]coordinate{{Dimension: "SitePages", Key: "p"}}},
		{"an absolute address", "dag://github.com/acme/site@abc123#SitePage.verify&page=p",
			[]coordinate{{Dimension: "SitePages", Key: "p"}}},
		{"a matrix with one row", matrixURI(), []coordinate{}},
		// The query of an address without a matrix is its type and path.
		{"a module that did not load", "dag://mended/load?type:Check=/mended/load", []coordinate{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr, err := dagaddress.Parse(tc.uri)
			require.NoError(t, err)
			got, err := addressCoordinates(pageDimensions(), addr)
			require.NoError(t, err)
			// Not nil even when empty: a table tells the two apart.
			require.Equal(t, tc.want, got)
		})
	}

	addr, err := dagaddress.Parse(matrixURI(pairOf("missing", "p")))
	require.NoError(t, err)
	_, err = addressCoordinates(pageDimensions(), addr)
	require.ErrorContains(t, err, `unknown dimension "missing"`)
}

// engineConn answers the queries that list and build the checks of a selection,
// recording which were asked.
type engineConn struct {
	mu      sync.Mutex
	queries []string
	// ids are the object IDs the queries were asked of, by query.
	ids []string
	// selection answers a query of the selection's items.
	selection string
	// asChecks answers an asChecks query.
	asChecks func() string
}

func (c *engineConn) asked(part string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.queries) - len(slices.DeleteFunc(slices.Clone(c.queries), func(q string) bool { return strings.Contains(q, part) }))
}

// askedOf are the object IDs that the queries holding part were asked of.
func (c *engineConn) askedOf(part string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var ids []string
	for i, query := range c.queries {
		if strings.Contains(query, part) {
			ids = append(ids, c.ids[i])
		}
	}
	return ids
}

func (c *engineConn) client(t *testing.T) *dagger.Client {
	t.Helper()
	dag, err := dagger.Connect(t.Context(), dagger.WithConn(agentTestConn{do: func(req *http.Request) (*http.Response, error) {
		var query struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(req.Body).Decode(&query); err != nil {
			return nil, err
		}
		id, _ := query.Variables["id"].(string)
		c.mu.Lock()
		c.queries = append(c.queries, query.Query)
		c.ids = append(c.ids, id)
		c.mu.Unlock()
		var body string
		switch {
		case strings.Contains(query.Query, "on Artifacts{id}"):
			body = `{"data":{"node":{"id":"fixture-selection"}}}`
		case strings.Contains(query.Query, "asChecks"):
			body = c.asChecks()
		case strings.Contains(query.Query, "value { id"):
			body = `{"data":{"node":{"value":{"id":"value-` + id + `","reads":{"id":"reads-` + id + `"}}}}}`
		case strings.Contains(query.Query, "configRead"):
			body = `{"data":{"node":{"configRead":""}}}`
		case strings.Contains(query.Query, "filterTypes"):
			// The ID of a listed selection, which is another at each fetch.
			body = fmt.Sprintf(`{"data":{"node":{"artifacts":{"filterTypes":{"filterParentTypes":{"id":"selection-%d"}}}}}}`, c.asked("filterTypes"))
		default:
			body = c.selection
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	}}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, dag.Close()) })
	return dag
}

func TestBuildSideBuildsASelectionAtOnce(t *testing.T) {
	items := []keyedCheck{
		{ID: "a", ModuleName: "m", Path: []string{"a"}},
		{ID: "b", ModuleName: "m", Path: []string{"b"}},
		{ID: "broken", ModuleName: "broken", Path: []string{"broken", "load"}, LoadError: "no such type"},
	}
	// The engine gives a failed check for a module that did not load, which is
	// not the check's object.
	asChecks := func() string {
		return `{"data":{"node":{"asChecks":[
			{"id":"check-a","reads":{"id":"reads-a"}},
			{"id":"check-b","reads":null},
			{"id":"failed-check","reads":null}
		]}}}`
	}
	unloaded := checkValue{Item: "broken", Error: "no such type", Unloaded: "broken"}

	build := func(ctx context.Context, t *testing.T, conn *engineConn, unpicked map[string]string) (checkPlan, error) {
		t.Helper()
		dag := conn.client(t)
		side := sideChecks{selection: core.Ref[*core.Artifacts](core.NewQuery(dag), core.ID("fixture-selection")), items: items, unpicked: unpicked}
		return buildSide(ctx, dag, side, semaphore.NewWeighted(planConcurrency), true)
	}

	t.Run("in one request", func(t *testing.T) {
		conn := &engineConn{asChecks: asChecks}
		plan, err := build(t.Context(), t, conn, nil)
		require.NoError(t, err)
		require.Equal(t, checkPlan{
			items[0].key(): {Item: "a", ID: "check-a", Reads: "reads-a"},
			items[1].key(): {Item: "b", ID: "check-b"},
			items[2].key(): unloaded,
		}, plan)
		require.Equal(t, 1, conn.asked("asChecks"))
		require.Zero(t, conn.asked("value { id"))
	})

	oneByOne := checkPlan{
		items[0].key(): {Item: "a", ID: "value-a", Reads: "reads-a"},
		items[1].key(): {Item: "b", ID: "value-b", Reads: "reads-b"},
		items[2].key(): unloaded,
	}
	for name, answer := range map[string]string{
		"each by itself when the request fails":     `{"errors":[{"message":"boom"}],"data":null}`,
		"each by itself when one is missing":        `{"data":{"node":{"asChecks":[{"id":"check-a"}]}}}`,
		"each by itself when there are more checks": `{"data":{"node":{"asChecks":[{"id":"1"},{"id":"2"},{"id":"3"},{"id":"4"}]}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			conn := &engineConn{asChecks: func() string { return answer }}
			plan, err := build(t.Context(), t, conn, nil)
			require.NoError(t, err)
			require.Equal(t, oneByOne, plan)
			require.Equal(t, 2, conn.asked("value { id"))
		})
	}

	t.Run("picked checks each by itself, as the side lists them without the pick", func(t *testing.T) {
		// Building the selection at once would build each in the view of the
		// pick, which any edit changes.
		conn := &engineConn{asChecks: asChecks}
		plan, err := build(t.Context(), t, conn, map[string]string{items[0].key(): "unpicked-a"})
		require.NoError(t, err)
		require.Zero(t, conn.asked("asChecks"))
		require.Equal(t, checkValue{Item: "a", ID: "value-unpicked-a", Reads: "reads-unpicked-a"}, plan[items[0].key()])
		require.Equal(t, checkValue{Item: "b", ID: "value-b", Reads: "reads-b"}, plan[items[1].key()])
	})

	t.Run("nothing more once canceled", func(t *testing.T) {
		// A base that fails cancels the build of the changed side.
		ctx, cancel := context.WithCancel(t.Context())
		conn := &engineConn{asChecks: func() string {
			cancel()
			return `{"errors":[{"message":"boom"}],"data":null}`
		}}
		_, err := build(ctx, t, conn, nil)
		require.ErrorIs(t, err, context.Canceled)
		require.Zero(t, conn.asked("value { id"))
	})
}

func TestASideIsListedAndBuiltFromOneSelection(t *testing.T) {
	// Each fetch of a selection's ID evaluates it again, which can find other
	// checks, and a build is paired with its listing by position.
	conn := &engineConn{
		selection: `{"data":{"selection":{"dimensionDefinitions":[],"items":[{"id":"a","moduleName":"m","path":["m","a"],"uri":"dag://#M.a"}]}}}`,
		asChecks:  func() string { return `{"data":{"node":{"asChecks":[{"id":"check-a"}]}}}` },
	}
	dag := conn.client(t)
	cmd := &cobra.Command{Use: "check"}
	// Without generated checks, listing asks nothing of generators.
	cmd.Flags().Bool("generated", true, "")
	require.NoError(t, cmd.Flags().Set("generated", "false"))

	side, err := listSide(t.Context(), dag, core.Loaded[*core.Workspace](core.NewQuery(dag), core.ID("side")), cmd, nil)
	require.NoError(t, err)
	plan, err := buildSide(t.Context(), dag, side, semaphore.NewWeighted(planConcurrency), false)
	require.NoError(t, err)
	require.Equal(t, checkPlan{side.items[0].key(): {Item: "a", ID: "check-a"}}, plan)

	require.Equal(t, 1, conn.asked("filterTypes"))
	require.Equal(t, []string{"selection-1"}, conn.askedOf("items {"))
	require.Equal(t, []string{"selection-1"}, conn.askedOf("asChecks"))
}

func TestAffectedKeysAreReadFromAddresses(t *testing.T) {
	// A request to the engine for each item's dimensionKeys costs seconds on a
	// large workspace: the addresses already say them.
	const definitions = `"dimensionDefinitions":[
		{"kind":"COLLECTION","identifier":"SiteOwners","collectionType":"SiteOwners","name":"owner","qualifiedName":"SiteOwners","itemType":"SiteOwner"},
		{"kind":"COLLECTION","identifier":"SitePages","collectionType":"SitePages","name":"page","qualifiedName":"SitePages","itemType":"SitePage"}
	]`
	const items = `"items":[
		{"id":"a","moduleName":"site","path":["site","pages","verify"],"uri":"dag://#SitePage.verify&owner=north&page=p","typeName":"Check"},
		{"id":"b","moduleName":"broken","path":["broken","load"],"uri":"dag://broken/load?type:Check=/broken/load","typeName":"Check","loadError":"no such type"}
	]`
	keys := [][]coordinate{{{Dimension: "SiteOwners", Key: "north"}, {Dimension: "SitePages", Key: "p"}}, {}}
	selectionOf := func(dag *dagger.Client) *core.Artifacts {
		return core.Ref[*core.Artifacts](core.NewQuery(dag), core.ID("fixture-selection"))
	}

	t.Run("items", func(t *testing.T) {
		conn := &engineConn{selection: `{"data":{"selection":{` + definitions + `,` + items + `}}}`}
		dag := conn.client(t)
		got, err := readKeyedItems(t.Context(), dag, selectionOf(dag), "typeName")
		require.NoError(t, err)
		require.Len(t, got, 2)
		for i := range got {
			require.Equal(t, keys[i], got[i].Coordinates)
		}
		require.Zero(t, conn.asked("dimensionKeys"))
	})

	t.Run("what a comparison affects and removes", func(t *testing.T) {
		const affected = `"uri":"dag://#SitePage.verify&owner=north&page=p","moduleName":"site","path":["site","pages","verify"]`
		const removed = `"uri":"dag://broken/load?type:Check=/broken/load","moduleName":"broken","path":["broken","load"]`
		for name, tc := range map[string]struct {
			reasons bool
			changes string
		}{
			"of a run":     {false, `"affected":{"items":[{` + affected + `}]},"removed":{"items":[{` + removed + `}]}`},
			"of a listing": {true, `"items":[{"kind":"MODIFIED","artifact":{` + affected + `}},{"kind":"REMOVED","artifact":{` + removed + `}}]`},
		} {
			t.Run(name, func(t *testing.T) {
				conn := &engineConn{selection: `{"data":{"after":{` + definitions + `,"changes":{` + tc.changes + `}},"before":{` + definitions + `}}}`}
				dag := conn.client(t)
				got, err := askArtifactChanges(t.Context(), dag, selectionOf(dag), selectionOf(dag), tc.reasons)
				require.NoError(t, err)
				var coordinates [][]coordinate
				for _, item := range append(got.Affected.Items, got.Removed.Items...) {
					coordinates = append(coordinates, item.Coordinates)
				}
				for _, item := range got.Items {
					coordinates = append(coordinates, item.Artifact.Coordinates)
				}
				require.Equal(t, keys, coordinates)
				require.Zero(t, conn.asked("dimensionKeys"))
			})
		}
	})

	t.Run("rows of a listing", func(t *testing.T) {
		conn := &engineConn{selection: `{"data":{"node":{` + definitions + `,` + items + `}}}`}
		dag := conn.client(t)
		got, err := readListedArtifacts(t.Context(), dag, selectionOf(dag), artifactListOptions{checkIdentity: true})
		require.NoError(t, err)
		require.Len(t, got, 2)
		for i := range got {
			require.Equal(t, keys[i], got[i].Coordinates)
		}
		require.Zero(t, conn.asked("dimensionKeys"))
	})
}
