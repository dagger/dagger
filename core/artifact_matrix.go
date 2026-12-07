package core

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/dagger/dagger/core/artifact"
	"github.com/dagger/dagger/core/dagaddress"
	"github.com/vektah/gqlparser/v2/ast"
)

const ArtifactMatrixVersion = "v1.0.0-beta.32"

type ArtifactMatrix struct{ artifact.Matrix }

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
		if node.LegacyBatchDimension != nil {
			path = append(path, node.LegacyBatchDimension.ItemType)
			break
		}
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
		if d := node.LegacyBatchDimension; d != nil {
			for _, key := range slices.Backward(node.LegacyBatchKeys) {
				keys = append(keys, &ArtifactDimensionKey{Dimension: d.CollectionType, Key: node.filterKey(key, true)})
			}
		}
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
