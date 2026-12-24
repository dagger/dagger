package artifact

import (
	"slices"
	"strings"
)

// MatchKey says which artifact of one selection is which artifact of another:
// the module it belongs to, its path, and its keys in the collections it is in.
// The address an artifact is shown by does not say it: the shortest address that
// tells an artifact apart is made against the others of its own selection, so it
// has another address once a change adds one by the same name, and two have one
// address when a change removes one and adds the other.
func MatchKey(module string, path []string, coordinates []struct{ Dimension, Key string }) string {
	keys := make([]string, 0, len(coordinates))
	for _, c := range coordinates {
		if !IsStaticDimension(c.Dimension) {
			keys = append(keys, c.Dimension+"="+c.Key)
		}
	}
	slices.Sort(keys)
	return strings.Join(append([]string{module, strings.Join(path, "/")}, keys...), "\x00")
}
