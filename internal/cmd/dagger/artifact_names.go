package daggercmd

import (
	"slices"
	"strings"

	"github.com/dagger/dagger/core/artifact"
	"github.com/dagger/dagger/core/dagaddress"
)

type artifactNamedPath struct {
	key        string
	module     string
	dimensions []string
}

// One index serves input resolution and output naming. Empty collections count.
type artifactNameIndex map[string][]artifactNamedPath

func newArtifactNameIndex(paths []artifactListPath) (artifactNameIndex, error) {
	index := artifactNameIndex{}
	for _, path := range paths {
		address, err := dagaddress.Parse(path.URI)
		if err != nil {
			return nil, err
		}
		for _, dimension := range path.Dimensions {
			if strings.HasPrefix(dimension, "type:") {
				candidate := artifactNamedPath{key: address.ArtifactPath(address.Types...), module: path.ModuleName, dimensions: path.Dimensions}
				if !slices.ContainsFunc(index[dimension], func(p artifactNamedPath) bool {
					return p.key == candidate.key && slices.Equal(p.dimensions, candidate.dimensions)
				}) {
					index[dimension] = append(index[dimension], candidate)
				}
			}
		}
	}
	return index, nil
}

func (index artifactNameIndex) candidates(dimension string, filters []dagaddress.Pair) []string {
	var modules []string
	for _, filter := range filters {
		if filter.Dimension == artifact.ModuleDimension && filter.HasKey {
			modules = append(modules, filter.Key)
		}
	}
	var candidates []string
	for _, path := range index[dimension] {
		if len(modules) > 0 && !slices.Contains(modules, path.module) {
			continue
		}
		if slices.ContainsFunc(filters, func(filter dagaddress.Pair) bool {
			return slices.Contains(path.dimensions, filter.Dimension) == filter.Absent
		}) {
			continue
		}
		candidates = append(candidates, path.key)
	}
	slices.Sort(candidates)
	return slices.Compact(candidates)
}

// candidatePaths is candidates with each path's collection dimensions.
func (index artifactNameIndex) candidatePaths(dimension string, filters []dagaddress.Pair) artifact.Paths {
	keys := index.candidates(dimension, filters)
	var paths artifact.Paths
	for _, path := range index[dimension] {
		if !slices.Contains(keys, path.key) || slices.ContainsFunc(filters, func(filter dagaddress.Pair) bool {
			return slices.Contains(path.dimensions, filter.Dimension) == filter.Absent
		}) {
			continue
		}
		candidate := artifact.Path{Type: dimension, Key: path.key, Module: path.module}
		for _, d := range path.dimensions {
			if !artifact.IsStaticDimension(d) {
				candidate.Dimensions = append(candidate.Dimensions, d)
			}
		}
		paths = append(paths, candidate)
	}
	return paths
}

func (index artifactNameIndex) short(dimension, key string, filters []dagaddress.Pair) string {
	return artifact.ShortTypeKey(index.candidates(dimension, filters), key)
}
