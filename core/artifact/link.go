package artifact

import (
	"slices"
	"strings"
)

func PathAbsentDimensions(paths Paths, target Path, typed bool) []string {
	var dimensions []string
	for _, candidate := range paths {
		if candidate.Module != target.Module || candidate.Key != target.Key || typed && candidate.Type != target.Type {
			continue
		}
		if slices.ContainsFunc(target.Dimensions, func(dimension string) bool {
			return canonicalCollectionDimension(dimension) && !slices.Contains(candidate.Dimensions, dimension)
		}) {
			continue
		}
		for _, dimension := range candidate.Dimensions {
			if canonicalCollectionDimension(dimension) && !slices.Contains(target.Dimensions, dimension) {
				dimensions = append(dimensions, dimension)
			}
		}
	}
	slices.Sort(dimensions)
	return slices.Compact(dimensions)
}

func PathPresenceDimensions(paths Paths, target Path, typed bool) []string {
	var dimensions []string
	for _, candidate := range paths {
		if candidate.Module != target.Module || candidate.Key != target.Key || typed && candidate.Type != target.Type {
			continue
		}
		for _, dimension := range target.Dimensions {
			if canonicalCollectionDimension(dimension) && !slices.Contains(candidate.Dimensions, dimension) {
				dimensions = append(dimensions, dimension)
			}
		}
	}
	slices.Sort(dimensions)
	return slices.Compact(dimensions)
}

func canonicalCollectionDimension(dimension string) bool {
	return !IsStaticDimension(dimension) && !strings.Contains(dimension, "/")
}

func PathNeedsModule(paths Paths, target Path, typed bool) bool {
	return slices.ContainsFunc(paths, func(candidate Path) bool {
		return candidate.Module != target.Module && candidate.Key == target.Key &&
			(!typed || candidate.Type == target.Type)
	})
}
