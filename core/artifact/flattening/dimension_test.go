package flattening

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStaticDimensionNames(t *testing.T) {
	for _, identifier := range []string{ModuleDimension, NameDimension, "type:Check"} {
		require.True(t, IsStaticDimension(identifier), identifier)
	}
	require.False(t, IsStaticDimension("/app/names"))

	dimensions := CanonicalDimensions("app", nil)
	for _, dimension := range dimensions {
		for _, wholeCollection := range []bool{false, true} {
			for _, alias := range dimensions.Names(dimension, wholeCollection) {
				require.Equal(t, dimension.Identifier, alias)
			}
		}
	}
	identifier, err := dimensions.Resolve("name-name")
	require.NoError(t, err)
	require.Equal(t, "name-name", identifier, "an unknown selector must not alias the name dimension")
}

func TestCanonicalItemNamesPrecedeCollectionAliases(t *testing.T) {
	rows := (Collection{Type: "Rows", ItemType: "Row", OwnItem: true}).CanonicalDimension()
	cells := (Collection{Type: "Row", ItemType: "Cell", OwnItem: true}).CanonicalDimension()
	dimensions := Dimensions{rows, cells}
	for _, tc := range []struct{ name, identifier string }{{"row", "Rows"}, {"cell", "Row"}, {"Rows", "Rows"}, {"Row", "Row"}} {
		identifier, err := dimensions.Resolve(tc.name)
		require.NoError(t, err)
		require.Equal(t, tc.identifier, identifier)
	}
	require.Equal(t, "row", dimensions.DisplayName(rows))
	require.Equal(t, "cell", dimensions.DisplayName(cells))
}

func TestDimensionNames(t *testing.T) {
	dims := Dimensions{
		{Identifier: "golang/modules", Name: "go-module", QualifiedName: "golang-modules"},
		{Identifier: "app/dependencies", Name: "go-module", QualifiedName: "app-dependencies"},
	}
	for _, tc := range []struct{ name, id string }{
		{"golang/modules", "golang/modules"},
		{"golang-modules", "golang/modules"},
		{"app-dependencies", "app/dependencies"},
		{"missing", "missing"},
	} {
		id, err := dims.Resolve(tc.name)
		require.NoError(t, err)
		require.Equal(t, tc.id, id)
	}
	_, err := dims.Resolve("go-module")
	require.EqualError(t, err, `ambiguous dimension "go-module": use golang/modules or app/dependencies`)
	require.Equal(t, "golang-go-module", dims.DisplayName(dims[0]))
	require.Equal(t, "app-go-module", dims.DisplayName(dims[1]))
	require.Equal(t, "go-module", dims[:1].DisplayName(dims[0]))

	dims = append(dims, &Dimension{Identifier: "other/modules", Name: "golang-go-module", QualifiedName: "golang-go-module"})
	resolved, err := dims.Resolve(dims.DisplayName(dims[0]))
	require.NoError(t, err)
	require.Equal(t, dims[0].Identifier, resolved)
}

func TestCollectionSelectorNames(t *testing.T) {
	dims := Dimensions{
		{Identifier: "/module", Name: "item"},
		{Identifier: "module", Kind: "MODULE", Name: "module"},
		{Identifier: "/tools/linux/modules", Name: "module"},
		{Identifier: "/tools/windows/modules", Name: "module"},
		{Identifier: "/tools/linux/modules/cases", Name: "probe"},
		{Identifier: "/tools/windows/modules/cases", Name: "probe"},
		{Identifier: "/tools/items", Name: "item", QualifiedName: "tools-items-item"},
		{Identifier: "/tools/parents/items", Name: "item", QualifiedName: "tools-parents-items-item"},
	}
	for _, tc := range []struct{ selector, id string }{
		{"module", "module"}, {"/module", "/module"}, {"module-item", "/module"},
		{"tools-linux-module", "/tools/linux/modules"},
		{"tools-windows-module", "/tools/windows/modules"},
		{"tools-linux-probe", "/tools/linux/modules/cases"},
		{"tools-windows-probe", "/tools/windows/modules/cases"},
		{"tools-linux-cases", "/tools/linux/modules/cases"},
		{"tools-items-item", "/tools/items"},
	} {
		id, err := dims.Resolve(tc.selector)
		require.NoError(t, err)
		require.Equal(t, tc.id, id)
	}
}

func TestDimensionNamesInputOrder(t *testing.T) {
	dims := Dimensions{
		{Identifier: "/tools/linux/modules", Name: "tools-module"},
		{Identifier: "/tools/windows/modules", Name: "tools-module"},
		{Identifier: "/tools/linux/modules/cases", Name: "tools-probe"},
		{Identifier: "/tools/windows/modules/cases", Name: "tools-probe"},
	}
	want := map[string]string{
		"/tools/linux/modules":         "tools-linux-module",
		"/tools/windows/modules":       "tools-windows-module",
		"/tools/linux/modules/cases":   "tools-linux-probe",
		"/tools/windows/modules/cases": "tools-windows-probe",
	}
	var permute func(int)
	permute = func(start int) {
		if start == len(dims) {
			for _, dim := range dims {
				name := dims.DisplayName(dim)
				require.Equal(t, want[dim.Identifier], name)
				id, err := dims.Resolve(name)
				require.NoError(t, err)
				require.Equal(t, dim.Identifier, id)
			}
			return
		}
		for i := start; i < len(dims); i++ {
			dims[start], dims[i] = dims[i], dims[start]
			permute(start + 1)
			dims[start], dims[i] = dims[i], dims[start]
		}
	}
	permute(0)
}

func TestNameDimensionsWholeSchema(t *testing.T) {
	input := Dimensions{
		(Collection{Type: "Packages", ItemType: "Package", OwnItem: true}).CanonicalDimension(),
		(Collection{Type: "Dependencies", ItemType: "Package", OwnItem: true}).CanonicalDimension(),
		(Collection{Type: "Tests", ItemType: "Test", OwnItem: true}).CanonicalDimension(),
	}
	got, err := NameDimensions(input)
	require.NoError(t, err)
	require.Equal(t, Dimensions{
		{Kind: "COLLECTION", Identifier: "Dependencies", CollectionType: "Dependencies", ItemType: "Package", Name: "dependencies", QualifiedName: "Dependencies", OwnItem: true},
		{Kind: "COLLECTION", Identifier: "Packages", CollectionType: "Packages", ItemType: "Package", Name: "packages", QualifiedName: "Packages", OwnItem: true},
		{Kind: "COLLECTION", Identifier: "Tests", CollectionType: "Tests", ItemType: "Test", Name: "test", QualifiedName: "Tests", OwnItem: true},
	}, got)
	require.Equal(t, "package", input[0].Name)
	require.Equal(t, "package", input[1].Name)
	again, err := NameDimensions(got)
	require.NoError(t, err)
	require.Equal(t, got, again)
	reordered, err := NameDimensions(Dimensions{input[2], input[1], input[0]})
	require.NoError(t, err)
	require.Equal(t, got, reordered)
	got[0].KeyName = "changed"
	require.Empty(t, input[1].KeyName)
	require.Empty(t, again[0].KeyName)
}

func TestNameDimensionsCascadingCollision(t *testing.T) {
	got, err := NameDimensions(Dimensions{
		(Collection{Type: "Packages", ItemType: "Package", OwnItem: true}).CanonicalDimension(),
		(Collection{Type: "Dependencies", ItemType: "Package", OwnItem: true}).CanonicalDimension(),
		(Collection{Type: "Groups", ItemType: "Packages", OwnItem: true}).CanonicalDimension(),
	})
	require.NoError(t, err)
	require.Equal(t, []string{"dependencies", "groups", "packages"}, []string{got[0].Name, got[1].Name, got[2].Name})
}

func TestNameDimensionsStaticNames(t *testing.T) {
	got, err := NameDimensions(Dimensions{
		(Collection{Type: "Names", ItemType: "Name", OwnItem: true}).CanonicalDimension(),
		(Collection{Type: "Modules", ItemType: "Module", OwnItem: true}).CanonicalDimension(),
	})
	require.NoError(t, err)
	require.Equal(t, []string{"modules", "names"}, []string{got[0].Name, got[1].Name})
	for _, typ := range []string{"Name", "Module"} {
		t.Run(typ, func(t *testing.T) {
			_, err := NameDimensions(Dimensions{(Collection{Type: typ, ItemType: typ}).CanonicalDimension()})
			require.ErrorContains(t, err, "conflicting dimension names")
		})
	}
}

func TestNameDimensionsRejectsUnresolvableTypeNames(t *testing.T) {
	_, err := NameDimensions(Dimensions{
		(Collection{Type: "HTTPTests", ItemType: "Test", OwnItem: true}).CanonicalDimension(),
		(Collection{Type: "HttpTests", ItemType: "Test", OwnItem: true}).CanonicalDimension(),
	})
	require.ErrorContains(t, err, "conflicting dimension names")
	require.ErrorContains(t, err, "http-tests")
}

func TestNameDimensionsRejectsAnotherColumnIdentifier(t *testing.T) {
	_, err := NameDimensions(Dimensions{
		(Collection{Type: "FooTests", ItemType: "Row", OwnItem: true}).CanonicalDimension(),
		(Collection{Type: "row", ItemType: "Cell", OwnItem: true}).CanonicalDimension(),
	})
	require.ErrorContains(t, err, `dimension name "row" conflicts with collection identifier row`)
}

func TestNameDimensionsKeepsLegacyMetadata(t *testing.T) {
	legacy := &Dimension{Kind: "COLLECTION", Identifier: "/app/tests", CollectionType: "Tests", ItemType: "Name", Name: "app-name", QualifiedName: "app-tests-name"}
	got, err := NameDimensions(Dimensions{legacy})
	require.NoError(t, err)
	require.Equal(t, Dimensions{legacy}, got)
	got[0].Name = "changed"
	require.Equal(t, "app-name", legacy.Name)
}

func TestCanonicalDimensionAliasesResolveOwnColumn(t *testing.T) {
	input := Dimensions{
		{Kind: "COLLECTION", Identifier: "Tests", CollectionType: "Tests", ItemType: "Thing", QualifiedName: "tests", OwnItem: true},
		{Kind: "COLLECTION", Identifier: "Other", CollectionType: "Other", ItemType: "Tests", QualifiedName: "other", OwnItem: true},
	}
	dimensions, err := NameDimensions(input)
	require.NoError(t, err)
	for _, dimension := range dimensions {
		require.Equal(t, dimension.Identifier, dimension.QualifiedName)
		for _, alias := range []string{dimension.Name, dimension.QualifiedName} {
			identifier, err := dimensions.Resolve(alias)
			require.NoError(t, err)
			require.Equal(t, dimension.Identifier, identifier, alias)
		}
	}
}

// A collection whose item type is not its own is labeled by its collection
// type, whichever other collections exist.
func TestNameDimensionsLabelsByOwnItem(t *testing.T) {
	alpha := (Collection{Type: "AlphaPackages", ItemType: "File"}).CanonicalDimension()
	beta := (Collection{Type: "BetaDependencies", ItemType: "File"}).CanonicalDimension()
	staff := (Collection{Type: "StaffMembers", ItemType: "StaffMember", OwnItem: true}).CanonicalDimension()
	labels := func(dimensions ...*Dimension) map[string]string {
		t.Helper()
		named, err := NameDimensions(dimensions)
		require.NoError(t, err)
		result := map[string]string{}
		for _, dimension := range named {
			result[dimension.Identifier] = dimension.Name
		}
		return result
	}
	require.Equal(t, "alpha-packages", labels(alpha)["AlphaPackages"])
	require.Equal(t, "alpha-packages", labels(alpha, beta)["AlphaPackages"])
	require.Equal(t, "beta-dependencies", labels(alpha, beta)["BetaDependencies"])
	require.Equal(t, "alpha-packages", labels(alpha, beta, staff)["AlphaPackages"])
	require.Equal(t, "staff-member", labels(staff)["StaffMembers"])
	require.Equal(t, "staff-member", labels(alpha, beta, staff)["StaffMembers"])
}

// A collection with its own item type keeps the item label unless another
// label holds it, and the conflict is settled as before: by the collection
// types.
func TestNameDimensionsOwnItemConflictsFallBack(t *testing.T) {
	got, err := NameDimensions(Dimensions{
		(Collection{Type: "StaffMembers", ItemType: "StaffMember", OwnItem: true}).CanonicalDimension(),
		(Collection{Type: "StaffPeerMembers", ItemType: "StaffMember", OwnItem: true}).CanonicalDimension(),
		(Collection{Type: "OtherThings", ItemType: "Thing"}).CanonicalDimension(),
	})
	require.NoError(t, err)
	require.Equal(t, []string{"other-things", "staff-members", "staff-peer-members"}, []string{got[0].Name, got[1].Name, got[2].Name})
}

// A collection labelled by its collection type answers to its item type's name
// too, as it did when it took that name as its label, so that an input such as
// ?file=one binds to it and not to the File type. A name that two collections
// share, or that an own item holds, is not an alias.
func TestResolveAcceptsAnItemTypeNameAsAliasOfTheOnlyCollection(t *testing.T) {
	typeFile := &Dimension{Kind: "TYPE", Identifier: "type:File", Name: "file", QualifiedName: "type:File", ItemType: "File"}
	resolve := func(name string, collections ...Collection) (string, error) {
		t.Helper()
		dimensions := Dimensions{typeFile}
		for _, collection := range collections {
			dimensions = append(dimensions, collection.CanonicalDimension())
		}
		named, err := NameDimensions(dimensions)
		require.NoError(t, err)
		return named.Resolve(name)
	}
	alpha := Collection{Type: "AlphaPackages", ItemType: "File"}
	beta := Collection{Type: "BetaDependencies", ItemType: "File"}

	// The label is the collection type's, and the item type's name binds to it.
	named, err := NameDimensions(Dimensions{alpha.CanonicalDimension()})
	require.NoError(t, err)
	require.Equal(t, "alpha-packages", named[0].Name)
	got, err := resolve("file", alpha)
	require.NoError(t, err)
	require.Equal(t, "AlphaPackages", got)
	got, err = resolve("alpha-packages", alpha)
	require.NoError(t, err)
	require.Equal(t, "AlphaPackages", got)

	// Two collections have the name, so it is the type's.
	got, err = resolve("file", alpha, beta)
	require.NoError(t, err)
	require.Equal(t, "type:File", got)

	// A collection with its own item type keeps its label, whatever else is loaded.
	staff := Collection{Type: "StaffMembers", ItemType: "StaffMember", OwnItem: true}
	got, err = resolve("staff-member", staff)
	require.NoError(t, err)
	require.Equal(t, "StaffMembers", got)

	// A sibling collection of the same item type that is not reachable leaves
	// the other the only one that has the name.
	peers := Collection{Type: "StaffPeers", ItemType: "StaffMember"}
	got, err = resolve("staff-member", peers)
	require.NoError(t, err)
	require.Equal(t, "StaffPeers", got)
}
