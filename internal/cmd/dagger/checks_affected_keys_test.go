package daggercmd

import (
	"encoding/json"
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
	"github.com/stretchr/testify/require"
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

// engineConn answers the queries that list the checks of a selection, recording
// which were asked.
type engineConn struct {
	mu      sync.Mutex
	queries []string
	// selection answers a query of the selection's items.
	selection string
}

func (c *engineConn) asked(part string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.queries) - len(slices.DeleteFunc(slices.Clone(c.queries), func(q string) bool { return strings.Contains(q, part) }))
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
		c.mu.Lock()
		c.queries = append(c.queries, query.Query)
		c.mu.Unlock()
		body := c.selection
		if strings.Contains(query.Query, "on Artifacts{id}") {
			body = `{"data":{"node":{"id":"fixture-selection"}}}`
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	}}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, dag.Close()) })
	return dag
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
