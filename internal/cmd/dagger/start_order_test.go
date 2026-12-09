package daggercmd

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/stretchr/testify/require"
)

// startOrderConn answers the queries runArtifactItems makes, recording the
// order in which items asked for their values.
type startOrderConn struct {
	mu     sync.Mutex
	values []string
	// selection, when set, answers a selection's items query.
	selection string
}

func (c *startOrderConn) Host() string { return "fixture.invalid" }
func (c *startOrderConn) Close() error { return nil }

func (c *startOrderConn) Do(req *http.Request) (*http.Response, error) {
	var query struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	if err := json.NewDecoder(req.Body).Decode(&query); err != nil {
		return nil, err
	}
	var body string
	switch {
	case c.selection != "" && strings.Contains(query.Query, "items: __evaluationItems"):
		body = c.selection
	case strings.Contains(query.Query, "on Artifacts{id}"):
		// A Ref's ID, materialized once.
		body = `{"data":{"node":{"id":"fixture-selection"}}}`
	case strings.Contains(query.Query, "value { id __typename }"):
		id, _ := query.Variables["id"].(string)
		c.mu.Lock()
		c.values = append(c.values, id)
		c.mu.Unlock()
		body = `{"data":{"node":{"value":{"id":"value-` + id + `","__typename":"Fixture"}}}}`
	case strings.Contains(query.Query, "__type(name: $type)"):
		// No sync field: evaluating the value is the whole run.
		body = `{"data":{"type":{"fields":[]}}}`
	default:
		return nil, errors.New("unexpected query: " + query.Query)
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}, nil
}

func TestRunArtifactItemsStartsInRankOrder(t *testing.T) {
	// Items selected from a larger list keep the ranks that list gave them.
	// One at a time, they start lowest rank first, and items of equal rank,
	// as from separate lists, in list order.
	conn := &startOrderConn{}
	dag, err := dagger.Connect(t.Context(), dagger.WithConn(conn))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, dag.Close()) })
	items := []artifactExecutionItem{
		{ID: core.ID("a"), URI: "a", StartRank: 5},
		{ID: core.ID("b"), URI: "b", StartRank: 1},
		{ID: core.ID("c"), URI: "c", StartRank: 3},
		{ID: core.ID("d"), URI: "d", StartRank: 1},
	}
	results, err := runArtifactItems(t.Context(), dag, items, false, 1)
	require.NoError(t, err)
	for i, result := range results {
		require.Nil(t, result.Error, "item %d", i)
	}
	require.Equal(t, []string{"b", "d", "c", "a"}, conn.values)
}

func TestMatchLiveCarriesTheChangedSidesRank(t *testing.T) {
	// The live checks are read a collection at a time, each read ranking its
	// own from 0. A selected check runs as the live one, at the rank the
	// changed side's one list gave it.
	key := func(name string) string { return checkKey("m", []string{name}, nil) }
	live := liveChecks([]artifactExecutionItem{
		{ID: core.ID("live-x"), ModuleName: "m", Path: []string{"x"}, StartRank: 0},
		{ID: core.ID("live-y"), ModuleName: "m", Path: []string{"y"}, StartRank: 0},
	})
	selected := []verdict{
		{Key: key("y"), Item: artifactExecutionItem{ID: core.ID("side-y"), StartRank: 7}},
		{Key: key("x"), Item: artifactExecutionItem{ID: core.ID("side-x"), StartRank: 2}},
	}
	items, err := matchLive(live, selected)
	require.NoError(t, err)
	require.Equal(t, core.ID("live-y"), items[0].ID)
	require.Equal(t, 7, items[0].StartRank)
	require.Equal(t, core.ID("live-x"), items[1].ID)
	require.Equal(t, 2, items[1].StartRank)
}

func TestStartRanks(t *testing.T) {
	ranks, err := startRanks([]int{2, 0, 1}, 3)
	require.NoError(t, err)
	require.Equal(t, []int{1, 2, 0}, ranks)
	// An engine without the field: list order.
	ranks, err = startRanks(nil, 3)
	require.NoError(t, err)
	require.Equal(t, []int{0, 1, 2}, ranks)
	_, err = startRanks([]int{0, 0, 1}, 3)
	require.Error(t, err)
}

func TestReadCheckKeysReadsStartRanks(t *testing.T) {
	// The changed side's one list gives the ranks a --since run starts by.
	conn := &startOrderConn{selection: `{"data":{"selection":{"items":[
		{"id":"a","moduleName":"m","path":["a"],"coordinates":[],"loadError":""},
		{"id":"b","moduleName":"m","path":["b"],"coordinates":[],"loadError":""},
		{"id":"c","moduleName":"m","path":["c"],"coordinates":[],"loadError":""}
	],"order":[2,0,1]}}}`}
	dag, err := dagger.Connect(t.Context(), dagger.WithConn(conn))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, dag.Close()) })
	selection := core.Ref[*core.Artifacts](core.NewQuery(dag), core.ID("fixture-selection"))
	items, err := readCheckKeys(t.Context(), dag, selection)
	require.NoError(t, err)
	var ranks []int
	for _, item := range items {
		ranks = append(ranks, item.StartRank)
	}
	require.Equal(t, []int{1, 2, 0}, ranks)
}
