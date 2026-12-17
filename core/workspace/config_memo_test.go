package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

// memoTestConfig has a value of every kind a config holds: lists, tables, and
// nested lists and tables in settings.
const memoTestConfig = `
ignore = ["a", "b"]
check-generated = true
defaults_from_dotenv = true

[[include]]
source = "../common/dagger.toml"

[modules.go]
source = "modules/go"
pin = "abc"
main = true

[modules.go.settings]
name = "x"
flags = ["-a", "-b"]
nested = { deep = ["one", "two"], n = 1 }

[modules.go.check]
skip = ["foo"]

[modules.empty]
source = "modules/empty"

[sdks.gosdk]
module = "go"

[sdks.gosdk.scopes."./app"]
is-module = true
clients = ["./c"]

[sdks.gosdk.scopes."./app".settings]
k = ["v"]

[env.ci.modules.go.settings]
name = "ci"

[ports.3000]
backendService = "go:web"
backendPort = 80
`

// TestParseConfigAtHandsOutCopies changes everything of a config a call got and
// requires that a later call for the same content still gets it as parsed.
func TestParseConfigAtHandsOutCopies(t *testing.T) {
	ctx := context.Background()
	data := []byte(memoTestConfig)

	first, err := ParseConfigAt(ctx, data, ".")
	require.NoError(t, err)
	fresh, err := parseConfigAt(data, ".")
	require.NoError(t, err)
	require.Equal(t, fresh.cfg, first)

	first.Ignore[0] = "changed"
	first.Include[0].Source = "changed"
	*first.CheckGenerated = false
	first.Modules["go"].Settings["flags"].([]any)[0] = "changed"
	first.Modules["go"].Settings["nested"].(map[string]any)["n"] = int64(2)
	first.Modules["go"].Settings["nested"].(map[string]any)["deep"].([]any)[0] = "changed"
	first.Modules["go"].Check.Skip[0] = "changed"
	first.Modules["added"] = ModuleEntry{Source: "added"}
	delete(first.Modules, "empty")
	scope := first.SDKs["gosdk"].Scopes["./app"]
	scope.Clients[0] = "changed"
	scope.Settings["k"].([]any)[0] = "changed"
	first.SDKs["gosdk"].Scopes["./other"] = SDKScope{Name: "added"}
	first.Env["ci"].Modules["go"].Settings["name"] = "changed"
	first.Ports["3000"] = PortMapping{BackendService: "changed"}
	first.Ports["4000"] = PortMapping{}

	second, err := ParseConfigAt(ctx, data, ".")
	require.NoError(t, err)
	require.Equal(t, fresh.cfg, second)
	require.NotSame(t, first, second)
}

// TestParseConfigAtOfTheRepository parses this repository's own dagger.toml, as
// large as a config gets: the copy is what the parse made, and is its own.
func TestParseConfigAtOfTheRepository(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", ConfigFileName))
	if err != nil {
		t.Skipf("the repository's config isn't there: %v", err)
	}
	fresh, err := parseConfigAt(data, ".")
	require.NoError(t, err)
	copied := copyConfig(fresh.cfg)
	require.True(t, reflect.DeepEqual(fresh.cfg, copied))
	require.NotSame(t, fresh.cfg, copied)

	got, err := ParseConfigAt(context.Background(), data, ".")
	require.NoError(t, err)
	require.True(t, reflect.DeepEqual(fresh.cfg, got))
}

// TestCopyConfigKeepsNilAndEmpty requires what reflect.DeepEqual tells apart:
// a config with an empty table and one with none are not the same to callers
// that write into the table.
func TestCopyConfigKeepsNilAndEmpty(t *testing.T) {
	for _, cfg := range []*Config{
		nil,
		{},
		{Modules: map[string]ModuleEntry{}, SDKs: map[string]SDKEntry{}, Ignore: []string{}, Include: []IncludeEntry{}},
		{Modules: map[string]ModuleEntry{"a": {Settings: map[string]any{}, Up: ModuleSkip{Skip: []string{}}}}},
		{Modules: map[string]ModuleEntry{"a": {Settings: map[string]any{"nil": nil, "empty": []any{}, "none": map[string]any(nil)}}}},
	} {
		copied := copyConfig(cfg)
		require.True(t, reflect.DeepEqual(cfg, copied), "%#v", cfg)
	}
}

// countedParse counts its calls, and fails the first failures of them with err
// and the warning "w".
func countedParse(calls *atomic.Int32, failures int32, err error) func() (*parsedConfig, error) {
	return func() (*parsedConfig, error) {
		if calls.Add(1) <= failures {
			return &parsedConfig{warnings: []string{"w"}}, err
		}
		return &parsedConfig{cfg: &Config{}}, nil
	}
}

func TestParsedConfigMemoParsesOncePerContent(t *testing.T) {
	memo := newParsedConfigMemo(8)
	var calls atomic.Int32
	parse := countedParse(&calls, 0, nil)

	var wg sync.WaitGroup
	start := make(chan struct{})
	results := make([]*parsedConfig, 32)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			parsed, err := memo.get([]byte("one"), ".", parse)
			require.NoError(t, err)
			results[i] = parsed
		}()
	}
	close(start)
	wg.Wait()
	require.EqualValues(t, 1, calls.Load(), "32 concurrent calls for one content")
	for _, parsed := range results {
		require.Same(t, results[0], parsed)
	}

	_, err := memo.get([]byte("one"), "other", parse)
	require.NoError(t, err)
	require.EqualValues(t, 2, calls.Load(), "the same content in another directory is parsed again")
	_, err = memo.get([]byte("two"), ".", parse)
	require.NoError(t, err)
	require.EqualValues(t, 3, calls.Load(), "another content is parsed")
	_, err = memo.get([]byte("one"), ".", parse)
	require.NoError(t, err)
	require.EqualValues(t, 3, calls.Load(), "and the first is still held")
}

func TestParsedConfigMemoKeepsNoError(t *testing.T) {
	memo := newParsedConfigMemo(8)
	var calls atomic.Int32
	failing := errors.New("no")
	parse := countedParse(&calls, 2, failing)
	for range 2 {
		parsed, err := memo.get([]byte("x"), ".", parse)
		require.ErrorIs(t, err, failing)
		require.Equal(t, []string{"w"}, parsed.warnings, "what a failed parse returned with its error")
	}
	_, err := memo.get([]byte("x"), ".", parse)
	require.NoError(t, err)
	_, err = memo.get([]byte("x"), ".", parse)
	require.NoError(t, err)
	require.EqualValues(t, 3, calls.Load(), "each failure parsed again, the success once")
	require.Len(t, memo.entries, 1)
	require.Len(t, memo.order, 1)
}

func TestParsedConfigMemoIsBounded(t *testing.T) {
	memo := newParsedConfigMemo(2)
	var calls atomic.Int32
	parse := countedParse(&calls, 0, nil)
	for _, content := range []string{"a", "b", "c"} {
		_, err := memo.get([]byte(content), ".", parse)
		require.NoError(t, err)
	}
	require.Len(t, memo.entries, 2)
	_, err := memo.get([]byte("c"), ".", parse)
	require.NoError(t, err)
	require.EqualValues(t, 3, calls.Load(), "the newest is held")
	_, err = memo.get([]byte("a"), ".", parse)
	require.NoError(t, err)
	require.EqualValues(t, 4, calls.Load(), "the oldest was forgotten")
}

// TestParseConfigAtReportsWhatParsingReports requires warnings and reconcile
// messages from every call's parse result, held or not.
func TestParseConfigAtReportsWhatParsingReports(t *testing.T) {
	data := []byte(`
[modules.go-sdk]
source = "sdk"

[sdks.go]
module = "go-sdk"

[sdks.go.scopes."./app"]
clients = ["./a"]

[sdks.go.scopes."app"]
name = "checkout"

[modules.go]
source = "go"
entrypoint = true # Test the deprecation warning. New configs use main.
`)
	fresh, err := parseConfigAt(data, ".")
	require.NoError(t, err)
	require.NotEmpty(t, fresh.warnings, "the deprecated entrypoint field")
	require.NotEmpty(t, fresh.messages, "the two scope keys reconciled")
	for range 2 {
		parsed, err := parsedConfigs.get(data, ".", func() (*parsedConfig, error) { return parseConfigAt(data, ".") })
		require.NoError(t, err)
		require.Equal(t, fresh.warnings, parsed.warnings)
		require.Equal(t, fresh.messages, parsed.messages)
	}
}

func BenchmarkParseConfigAtRepository(b *testing.B) {
	data, err := os.ReadFile(filepath.Join("..", "..", ConfigFileName))
	if err != nil {
		b.Skipf("the repository's config isn't there: %v", err)
	}
	ctx := context.Background()
	b.Run("parsed every time", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := parseConfigAt(data, "."); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("held", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := ParseConfigAt(ctx, data, "."); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("copy alone", func(b *testing.B) {
		fresh, err := parseConfigAt(data, ".")
		if err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		for b.Loop() {
			_ = copyConfig(fresh.cfg)
		}
	})
}
