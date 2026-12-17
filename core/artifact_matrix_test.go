package core

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMatrixSuppliers(t *testing.T) {
	coreTypes := map[string]bool{"File": true, "Directory": true, "WorkspaceSDK": true}
	isCore := func(name string) bool { return coreTypes[name] }
	installs := []string{"alpha", "alpha-team", "beta", "fi", "go-tests", "k8s-tools"}
	supplying := func(matrices ...string) (suppliers MatrixSuppliers, names []string) {
		suppliers = NewMatrixSuppliers(matrices, isCore)
		for _, install := range installs {
			if suppliers.Can(install) {
				names = append(names, install)
			}
		}
		return suppliers, names
	}

	for _, tc := range []struct {
		name     string
		matrices []string
		any      bool
		none     bool
		sdk      bool
		names    []string
	}{
		{name: "a type of one module", matrices: []string{"BetaThing.verify"}, names: []string{"beta"}},
		{name: "the main type of a module is the module's name", matrices: []string{"Beta.verify"}, names: []string{"beta"}},
		{name: "a name with words and digits", matrices: []string{"K8SToolsClient.verify", "GoTestsRun.test"}, names: []string{"go-tests", "k8s-tools"}},
		{name: "an install that prefixes another is a candidate too", matrices: []string{"AlphaTeamSample.verify"}, names: []string{"alpha", "alpha-team"}},
		{name: "the first type is the text before the first dot", matrices: []string{"AlphaSample.parts.verify"}, names: []string{"alpha"}},
		{name: "no install prefixes the type", matrices: []string{"Typo.verify"}},
		{name: "a core type, whatever installs prefix it", matrices: []string{"File.verify"}, any: true},
		{name: "a core type among others", matrices: []string{"BetaThing.verify", "Directory.verify"}, any: true},
		{name: "the bare matrix of a core type", matrices: []string{"WorkspaceSDK"}, any: true},
		{name: "another matrix of a core type", matrices: []string{"WorkspaceSDK.generate.other"}, any: true},
		{name: "the workspace SDK matrices need no module", matrices: []string{"WorkspaceSDK.generate", "WorkspaceSDK.generate.stale"}, none: true, sdk: true},
		{name: "the workspace SDK matrices beside a module's", matrices: []string{"WorkspaceSDK.generate.stale", "BetaThing.verify"}, sdk: true, names: []string{"beta"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			suppliers, names := supplying(tc.matrices...)
			require.Equal(t, tc.any, suppliers.Any())
			require.Equal(t, tc.none, suppliers.None())
			require.Equal(t, tc.sdk, suppliers.WorkspaceSDK())
			if tc.any {
				// The names are not read when every module can supply.
				return
			}
			require.Equal(t, tc.names, names)
		})
	}

	t.Run("no install is a name that flattens to nothing", func(t *testing.T) {
		suppliers := NewMatrixSuppliers([]string{"Beta.verify"}, isCore)
		require.False(t, suppliers.Can(""))
		require.False(t, suppliers.Can("--"))
	})
	t.Run("without a core type predicate every module can supply", func(t *testing.T) {
		suppliers := NewMatrixSuppliers([]string{"File.verify"}, nil)
		require.True(t, suppliers.Any())
		suppliers = NewMatrixSuppliers([]string{"BetaThing.verify"}, nil)
		require.True(t, suppliers.Any(), "a type that is no module's cannot be told from a core type")
		suppliers = NewMatrixSuppliers([]string{"WorkspaceSDK.generate.stale"}, nil)
		require.False(t, suppliers.Any(), "the workspace SDK matrices are known by name")
		require.True(t, suppliers.None())
	})
}

// Every type a module defines starts with the module's name, however the namer
// cuts words, so a matrix of the module's types names the module among its
// suppliers. MatrixSuppliers relies on it to load only those modules.
func TestMatrixSuppliersFindEveryTypeOfAModule(t *testing.T) {
	names := []string{"alpha", "alpha-team", "k8s-tools", "K8STools", "my2go", "sha256sum", "go-1password", "e2eapi", "http-client", "GitHub", "a", "x-y-z", "my_mod", "API"}
	for _, tc := range mainTypeSpellings {
		names = append(names, tc.module, tc.mainType)
	}
	objects := []string{"", "Client", "Sample", "FooBar", "Foobar", "HTTPClient", "TestResult", "K8STools", "Sha256Sum", "Go1Password", "bar-baz", "Part"}
	for _, namer := range []Namer{LegacyNamer, LatestNamer} {
		for _, name := range names {
			for _, original := range []string{name, "other-" + name} {
				for _, obj := range objects {
					typeName := namer.NamespaceObject(obj, name, original)
					if typeName == "" {
						continue
					}
					suppliers := NewMatrixSuppliers([]string{typeName + ".verify"}, func(string) bool { return false })
					require.True(t, suppliers.Can(name), "type %q of module %q (original name %q)", typeName, name, original)
				}
			}
		}
	}
}
