package core

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/dagger/dagger/core/artifact"
	"github.com/dagger/dagger/core/dagaddress"
	"github.com/dagger/dagger/dagql"
	"github.com/vektah/gqlparser/v2/ast"
)

type ArtifactMatrix struct {
	artifact.Matrix
	Selection dagql.ObjectResult[*Artifacts]
}

func (*ArtifactMatrix) Type() *ast.Type {
	return &ast.Type{NamedType: "ArtifactMatrix", NonNull: true}
}

func (*ArtifactMatrix) TypeDescription() string {
	return "Artifacts from the same field of a collection item or module."
}

// MatrixName identifies a field relative to its nearest collection item or module root.
func (a *Artifact) MatrixName() string {
	var path []string
	for node := a.Node; node != nil; node = node.Parent {
		if node.CollectionDimension != nil {
			path = append(path, node.CollectionDimension.ItemType)
			break
		}
		if node.RootValue != nil || node.Parent == nil || node.Parent.ObjectType() == nil && node.ObjectType() != nil {
			root := node.ObjectType()
			if root == nil {
				return ""
			}
			path = append(path, root.Name)
			break
		}
		path = append(path, node.Name)
	}
	slices.Reverse(path)
	return strings.Join(path, ".")
}

type artifactMatrixShape struct {
	Module bool     `json:",omitempty"`
	Absent []string `json:",omitempty"`
}

// setMatrixShapes compares schema routes, including routes with no current keys.
func setMatrixShapes(paths artifact.Paths, entries []*Artifact) {
	byMatrix := map[string]artifact.Paths{}
	firstInstall := map[[2]string]string{}
	qualified := map[[2]string]bool{}
	for _, p := range paths {
		if p.Matrix == "" {
			continue
		}
		byMatrix[p.Matrix] = append(byMatrix[p.Matrix], p)
		if len(p.Dimensions) == 0 {
			continue
		}
		outer := p.Dimensions[0]
		key := [2]string{p.Matrix, outer}
		if first, ok := firstInstall[key]; ok && first != p.Module {
			qualified[[2]string{first, outer}] = true
			qualified[[2]string{p.Module, outer}] = true
		} else {
			firstInstall[key] = p.Module
		}
	}
	// Cloned artifacts can have distinct parent nodes for the same schema field.
	// Qualify their ancestors too: a stale check links to its parent generator.
	seen := map[*ModTreeNode]bool{}
	for _, entry := range entries {
		for node := entry.Node; node != nil && !seen[node]; node = node.Parent {
			seen[node] = true
			item := Artifact{Node: node, ModuleName: entry.ModuleName}
			candidates := byMatrix[item.MatrixName()]
			var dims []string
			for n := node; n != nil; n = n.Parent {
				if d := n.CollectionDimension; d != nil {
					dims = append(dims, d.CollectionType)
				}
			}
			if d := node.CollectionDimension; d != nil && len(dims) == 1 {
				node.CollectionInstall = ""
				if qualified[[2]string{entry.ModuleName, d.CollectionType}] {
					node.CollectionInstall = matrixInstallEscaper.Replace(entry.ModuleName)
				}
			}
			if len(candidates) == 0 {
				continue
			}
			var shape artifactMatrixShape
			for _, p := range candidates {
				if len(dims) == 0 && len(p.Dimensions) == 0 && p.Module != entry.ModuleName {
					shape.Module = true
				}
				if len(dims) >= len(p.Dimensions) || slices.ContainsFunc(dims, func(d string) bool { return !slices.Contains(p.Dimensions, d) }) {
					continue
				}
				for _, d := range p.Dimensions {
					if slices.Contains(dims, d) {
						continue
					}
					if !slices.Contains(shape.Absent, d) {
						shape.Absent = append(shape.Absent, d)
					}
					break
				}
			}
			slices.Sort(shape.Absent)
			node.MatrixShape = shape
		}
	}
}

// Install aliases can contain dots. Escape the separator within this component.
var matrixInstallEscaper = strings.NewReplacer("%", "%25", ".", "%2E")

func (a *Artifact) MatrixDimensionKeys() []*ArtifactDimensionKey {
	keys := []*ArtifactDimensionKey{}
	for node := a.Node; node != nil; node = node.Parent {
		if d := node.CollectionDimension; d != nil && node.CollectionKey != nil {
			keys = append(keys, &ArtifactDimensionKey{Dimension: d.CollectionType, Key: node.filterKey(*node.CollectionKey, true)})
		}
	}
	slices.Reverse(keys)
	if a.Node != nil && a.Node.MatrixShape.Module {
		keys = append(keys, &ArtifactDimensionKey{Dimension: artifact.ModuleDimension, Key: a.ModuleName})
	}
	return keys
}

func (node *ModTreeNode) filterKey(key string, matrix bool) string {
	key = node.coordinateKey(key)
	if matrix && node.CollectionInstall != "" {
		return node.CollectionInstall + "." + key
	}
	return key
}

// MatrixDimensions lists the collection axes of the selected matrices.
func (a *Artifacts) MatrixDimensions() []string {
	dims := map[string]struct{}{}
	for _, entry := range a.Entries {
		for node := entry.Node; node != nil; node = node.Parent {
			if d := node.CollectionDimension; d != nil {
				dims[d.CollectionType] = struct{}{}
			}
		}
		if entry.Node != nil && entry.Node.MatrixShape.Module {
			dims[artifact.ModuleDimension] = struct{}{}
		}
	}
	return slices.Sorted(maps.Keys(dims))
}

// ArtifactIncludes separates whole matrices from the legacy path patterns.
func ArtifactIncludes(include []string) (paths, matrices []string, err error) {
	for _, raw := range include {
		isMatrixLink := strings.HasPrefix(raw, "#") || dagaddress.IsAddress(raw) && strings.Contains(raw, "#")
		if !isMatrixLink {
			paths = append(paths, raw)
			continue
		}
		addr, err := dagaddress.Parse(raw)
		if err != nil {
			return nil, nil, err
		}
		if addr.Matrix == "" || len(addr.Query) > 0 || len(addr.Types) > 0 || addr.Absolute {
			return nil, nil, fmt.Errorf("include %q: use a whole matrix such as dag://#GolangTest.test and apply row selectors with filterUri", raw)
		}
		if !slices.Contains(matrices, addr.Matrix) {
			matrices = append(matrices, addr.Matrix)
		}
	}
	return paths, matrices, nil
}

// workspaceSDKMatrices are the matrices of the workspace's SDKs. The engine
// builds their rows from the [sdks.*] configuration (and walks no module for
// them), and a module's collection of WorkspaceSDK items contributes only the
// items (see walkArtifactNodes), so no module supplies them.
var workspaceSDKMatrices = []string{"WorkspaceSDK.generate", "WorkspaceSDK.generate.stale"}

// MatrixSuppliers tells which modules can supply a set of matrices, so that a
// discovery for the matrices loads only those. Every type that a module defines
// starts with the module's name (Namer.NamespaceObject), and a module cannot
// expose the type of a dependency. So a matrix that starts with type T has
// suppliers only among the modules whose flattened name (flatName: lowercase
// letters and digits) prefixes T flattened.
//
// A matrix that starts with a core type, such as File, has no such prefix: any
// module can supply it with a collection of those items, whatever its name
// (a module named fi has the prefix of File and supplies none of them). So
// every module can supply it.
type MatrixSuppliers struct {
	roots []string // the flattened first types that need a module
	any   bool     // a matrix starts with a core type
	sdk   bool     // a matrix is one of the workspace SDKs'
}

// NewMatrixSuppliers reads the first types of matrices. coreType reports
// whether a type name is a type of the core API, not a module's.
func NewMatrixSuppliers(matrices []string, coreType func(name string) bool) MatrixSuppliers {
	var suppliers MatrixSuppliers
	for _, matrix := range matrices {
		if slices.Contains(workspaceSDKMatrices, matrix) {
			suppliers.sdk = true
			continue
		}
		root, _, _ := strings.Cut(matrix, ".")
		if coreType != nil && coreType(root) {
			suppliers.any = true
			continue
		}
		suppliers.roots = append(suppliers.roots, flatName(root))
	}
	return suppliers
}

// Any reports whether every module can supply the matrices: one of them starts
// with a core type.
func (s MatrixSuppliers) Any() bool { return s.any }

// None reports whether no module is needed: the matrices are the workspace
// SDKs'.
func (s MatrixSuppliers) None() bool { return !s.any && len(s.roots) == 0 }

// WorkspaceSDK reports whether one of the matrices is the workspace SDKs'.
func (s MatrixSuppliers) WorkspaceSDK() bool { return s.sdk }

// Can reports whether the module of the given name can supply one of the
// matrices that start with a module's type. It is false for a module no
// matrix's first type starts with, and for a name that flattens to nothing.
func (s MatrixSuppliers) Can(module string) bool {
	prefix := flatName(module)
	if prefix == "" {
		return false
	}
	return slices.ContainsFunc(s.roots, func(root string) bool { return strings.HasPrefix(root, prefix) })
}

// An unknown matrix can belong to a module whose schema failed to load.
func (a *Artifacts) missingMatrix(matrices []string) bool {
	if a.CompleteSchema {
		return false
	}
	paths := a.AllPaths
	if paths == nil {
		paths = a.PathIndex()
	}
	return slices.ContainsFunc(matrices, func(matrix string) bool {
		return !slices.ContainsFunc(paths, func(p artifact.Path) bool { return p.Matrix == matrix })
	})
}

func (a *Artifacts) IncludeMatrices(paths, matrices []string) (*Artifacts, error) {
	var patterns []string
	for _, path := range paths {
		patterns = append(patterns, IncludePatterns(path)...)
	}
	var matchErr error
	missing := a.missingMatrix(matrices)
	selected := a.filter(func(e *Artifact) bool {
		if missing && e.LoadFailure != nil || slices.Contains(matrices, e.MatrixName()) {
			return true
		}
		for _, p := range patterns {
			match, err := e.matchesPattern(p)
			if err != nil {
				matchErr = err
				return false
			}
			if match {
				return true
			}
		}
		return false
	})
	if len(matrices) == 1 && len(paths) == 0 {
		selected.Selector.Matrix = matrices[0]
	} else {
		selected.Selector.IncludeMatrices = slices.Clone(matrices)
		selected.Selector.Paths = patterns
	}
	return selected, matchErr
}
