package dagaddress

import (
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParse(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  Address
		str   string
	}{
		{
			value: "dag://#GolangTest.test&golang-test=TestFoo%23bar%0A",
			want: Address{HasScheme: true, Matrix: "GolangTest.test", Query: []Pair{
				{Dimension: "golang-test", Key: "TestFoo#bar\n", HasKey: true},
			}},
			str: "dag://#GolangTest.test&golang-test=TestFoo%23bar%0A",
		},
		{
			value: "dag://github.com/dagger/dagger@release/v1#GolangPackage",
			want:  Address{HasScheme: true, Absolute: true, Workspace: "github.com/dagger/dagger", Version: "release/v1", Matrix: "GolangPackage"},
			str:   "dag://github.com/dagger/dagger@release/v1#GolangPackage",
		},
		{
			value: "",
			want:  Address{},
			str:   "dag://",
		},
		{
			value: "dag://",
			want:  Address{HasScheme: true},
			str:   "dag://",
		},
		{
			value: "golang/modules/tests/container",
			want:  Address{Path: "golang/modules/tests/container"},
			str:   "dag://golang/modules/tests/container",
		},
		{
			value: "golang:modules:tests:container",
			want:  Address{Path: "golang/modules/tests/container"},
			str:   "dag://golang/modules/tests/container",
		},
		{
			value: "dag://golang/modules/tests/container?go-module=sdk/go&go-test=TestConnect",
			want: Address{HasScheme: true, Path: "golang/modules/tests/container", Query: []Pair{
				{Dimension: "go-module", Key: "sdk/go", HasKey: true},
				{Dimension: "go-test", Key: "TestConnect", HasKey: true},
			}},
			str: "dag://golang/modules/tests/container?go-module=sdk/go&go-test=TestConnect",
		},
		{
			value: "dag+container://golang/modules/tests/container",
			want:  Address{HasScheme: true, Types: []string{"container"}, Path: "golang/modules/tests/container"},
			str:   "dag+container://golang/modules/tests/container",
		},
		{
			value: "dag+container+directory://",
			want:  Address{HasScheme: true, Types: []string{"container", "directory"}},
			str:   "dag+container+directory://",
		},
		{
			value: "dag://github.com/dagger/dagger@main:golang/modules/tests/container?go-module=sdk/go",
			want: Address{
				HasScheme: true, Absolute: true, Workspace: "github.com/dagger/dagger", Version: "main",
				Path:  "golang/modules/tests/container",
				Query: []Pair{{Dimension: "go-module", Key: "sdk/go", HasKey: true}},
			},
			str: "dag://github.com/dagger/dagger@main:golang/modules/tests/container?go-module=sdk/go",
		},
		{
			// A ref can contain "/" but not ":", so "@<version>:" is an exact split.
			// Later colons in the path are the old separator.
			value: "dag://github.com/dagger/dagger@release/v1:golang:modules:test",
			want: Address{
				HasScheme: true, Absolute: true, Workspace: "github.com/dagger/dagger", Version: "release/v1",
				Path: "golang/modules/test",
			},
			str: "dag://github.com/dagger/dagger@release/v1:golang/modules/test",
		},
		{
			value: "dag://github.com/dagger/dagger@c624e1f:",
			want:  Address{HasScheme: true, Absolute: true, Workspace: "github.com/dagger/dagger", Version: "c624e1f"},
			str:   "dag://github.com/dagger/dagger@c624e1f:",
		},
		{
			// Neither separator splits a key; percent-decoding applies to keys.
			value: "dag://tests?go-test=a:b/c&go-test=x%20y%2Bz%26w&go-module",
			want: Address{HasScheme: true, Path: "tests", Query: []Pair{
				{Dimension: "go-test", Key: "a:b/c", HasKey: true},
				{Dimension: "go-test", Key: "x y+z&w", HasKey: true},
				{Dimension: "go-module"},
			}},
			str: "dag://tests?go-test=a:b/c&go-test=x%20y%2Bz%26w&go-module",
		},
		{
			value: "{docs/**,base}",
			want:  Address{Path: "{docs/**,base}"},
			str:   "dag://{docs/**,base}",
		},
		{
			value: "dag://?go-module=sdk/go",
			want:  Address{HasScheme: true, Query: []Pair{{Dimension: "go-module", Key: "sdk/go", HasKey: true}}},
			str:   "dag://?go-module=sdk/go",
		},
		{
			value: "tests?source=https://example.com/repo",
			want: Address{Path: "tests", Query: []Pair{
				{Dimension: "source", Key: "https://example.com/repo", HasKey: true},
			}},
			str: "dag://tests?source=https://example.com/repo",
		},
		{
			value: "?source=dag://provider/image",
			want: Address{Query: []Pair{
				{Dimension: "source", Key: "dag://provider/image", HasKey: true},
			}},
			str: "dag://?source=dag://provider/image",
		},
	} {
		t.Run(tc.value, func(t *testing.T) {
			got, err := Parse(tc.value)
			require.NoError(t, err)
			require.Equal(t, tc.want, *got)
			require.Equal(t, tc.str, got.String())
			again, err := Parse(got.String())
			require.NoError(t, err)
			again.HasScheme = tc.want.HasScheme
			require.Equal(t, tc.want, *again)
		})
	}
}

func TestParseErrors(t *testing.T) {
	for _, tc := range []struct{ value, want string }{
		{"https://github.com/dagger/dagger", "not a DAG address"},
		{"docker://alpine", "not a DAG address"},
		{"dag://#Type..field", "invalid matrix name"},
		{"dag://#", "invalid matrix name"},
		{"dag://path#Type.field", "a matrix cannot have a field path"},
		{"dag+://base", "empty type in scheme"},
		{"dag://github.com/dagger/dagger@main", "tree addresses are not supported"},
		{"dag://@main:base", "empty workspace or version"},
		{"dag://base?=key", "empty dimension"},
		{"dag://base?go-test=%zz", "invalid URL escape"},
		{"dag://base?!cell=value", "nonempty key"},
		{"dag://base?%21cell=value", "nonempty key"},
		{"dag://base?%21", "empty dimension"},
		{"dag://base?!cell=%zz", "invalid URL escape"},
		{"dag://base?!", "empty dimension"},
		{"dag://base?!%zz", "invalid URL escape"},
		{"dag://base?%zz", "invalid URL escape"},
	} {
		t.Run(tc.value, func(t *testing.T) {
			_, err := Parse(tc.value)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestAbsentSelectors(t *testing.T) {
	for _, tc := range []struct {
		name  string
		query string
		want  []Pair
		print string
	}{
		{
			name:  "absent present and empty key",
			query: "!cell&region&name=",
			want: []Pair{
				{Dimension: "cell", Absent: true},
				{Dimension: "region"},
				{Dimension: "name", HasKey: true},
			},
			print: "!cell&region&name=",
		},
		{
			name:  "literal marker in key and inside dimension",
			query: "cell=!value&cell%21=%21",
			want: []Pair{
				{Dimension: "cell", Key: "!value", HasKey: true},
				{Dimension: "cell!", Key: "!", HasKey: true},
			},
			print: "cell=%21value&cell%21=%21",
		},
		{
			name:  "duplicate absent selectors",
			query: "!cell&!cell",
			want: []Pair{
				{Dimension: "cell", Absent: true},
				{Dimension: "cell", Absent: true},
			},
			print: "!cell&!cell",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr, err := Parse("dag://tests?" + tc.query)
			require.NoError(t, err)
			require.Equal(t, tc.want, addr.Query)
			require.Equal(t, "dag://tests?"+tc.print, addr.String())
			again, err := Parse(addr.String())
			require.NoError(t, err)
			require.Equal(t, addr, again)
		})
	}
}

func TestAbsentDimensionFilters(t *testing.T) {
	for _, tc := range []struct {
		query string
		want  []DimensionFilter
	}{
		{
			query: "cell=x&!cell&cell=y&!cell",
			want: []DimensionFilter{
				{Dimension: "cell", Keys: []string{"x", "y"}},
				{Dimension: "cell", Absent: true},
			},
		},
		{
			query: "!cell&cell=&cell=&region&cell",
			want: []DimensionFilter{
				{Dimension: "cell", Absent: true},
				{Dimension: "cell"},
				{Dimension: "region"},
			},
		},
		{
			query: "cell=&!cell&%21cell=",
			want: []DimensionFilter{
				{Dimension: "cell", Keys: []string{""}},
				{Dimension: "cell", Absent: true},
			},
		},
	} {
		t.Run(tc.query, func(t *testing.T) {
			addr, err := Parse("dag://tests?" + tc.query)
			require.NoError(t, err)
			require.Equal(t, tc.want, addr.DimensionFilters())
		})
	}
}

func TestTypeKeyIgnoresAbsent(t *testing.T) {
	addr := &Address{Query: []Pair{
		{Dimension: "type:Check", Key: "ignored", HasKey: true, Absent: true},
		{Dimension: "check", Key: "tests", HasKey: true},
	}}
	pair, ok := addr.TypeKey("check")
	require.True(t, ok)
	require.Equal(t, addr.Query[1], pair)
}

func TestDimensionFilters(t *testing.T) {
	addr, err := Parse("dag://tests?go-test=a&go-module=sdk/go&go-test=b&other&other=x")
	require.NoError(t, err)
	require.Equal(t, []DimensionFilter{
		{Dimension: "go-test", Keys: []string{"a", "b"}},
		{Dimension: "go-module", Keys: []string{"sdk/go"}},
		{Dimension: "other", Keys: nil},
	}, addr.DimensionFilters())
}

func TestIsAddress(t *testing.T) {
	require.True(t, IsAddress("dag://base"))
	require.True(t, IsAddress("dag+container://base"))
	require.False(t, IsAddress("base"))
	require.False(t, IsAddress("provider:base"))
	require.False(t, IsAddress("alpine:3.20"))
	require.False(t, IsAddress("tcp://localhost:8080"))
	require.False(t, IsAddress("dagger://x"))
}

func TestArtifactPath(t *testing.T) {
	for _, tc := range []struct {
		address string
		types   []string
		path    string
	}{
		{"dag://go/test?go-module=.", nil, "go/test"},
		{"dag://?type:Check=go/test&go-module=.", nil, "go/test"},
		{"dag+go-module://?artifact-go-module=go/modules&go-module=.", nil, "go/modules"},
		// A collection can share the plain type name: match it only when asked.
		{"dag+go-module://?go-module=.", nil, ""},
		{"dag+check://?check=go/test", []string{"check"}, "go/test"},
		{"dag://?go-module=.", []string{"container"}, ""},
	} {
		addr, err := Parse(tc.address)
		require.NoError(t, err)
		require.Equal(t, tc.path, addr.ArtifactPath(tc.types...), tc.address)
	}
}

func TestAbsentSelectorURLQueryRoundTrip(t *testing.T) {
	for _, query := range []string{"!cell", "!cell=", "%21cell="} {
		t.Run(query, func(t *testing.T) {
			parsedURL, err := url.Parse("dag://tests?" + query)
			require.NoError(t, err)
			parsedURL.RawQuery = parsedURL.Query().Encode()
			require.Equal(t, "%21cell=", parsedURL.RawQuery)
			for _, value := range []string{"dag://tests?" + query, parsedURL.String()} {
				address, err := Parse(value)
				require.NoError(t, err)
				require.Equal(t, []Pair{{Dimension: "cell", Absent: true}}, address.Query)
				require.Equal(t, "dag://tests?!cell", address.String())
			}
		})
	}
}
