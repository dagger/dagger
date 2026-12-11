// Package dagaddress parses and prints DAG addresses: URLs that select
// workspace artifacts.
//
//	dag://[<workspace>@<version>]#<Type>[.<field>...][&<dimension>=<key>...]
//	[dag[+<type>[+<type>...]]://][<workspace>@<version>:][<path>][?<dimension>=<key>&...]
//
// The scheme marks a workspace artifact address. Without it, the value is a
// relative address. In a relative address, ":" is accepted as a path
// separator for compatibility. In an absolute address, the first ":" after
// "@" ends the version, and later colons in the path are the old separator.
// Neither separator splits a key: the query is split off first.
package dagaddress

import (
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// Scheme is the URL scheme of a DAG address.
const Scheme = "dag"

var matrixName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(\.[A-Za-z_][A-Za-z0-9_]*)*$`)

type Pair struct {
	Dimension string
	Key       string
	HasKey    bool
	Absent    bool
}

// Address is a parsed DAG address.
type Address struct {
	// HasScheme reports whether the value started with "dag://" or "dag+type://".
	HasScheme bool
	// Types lists the "+<type>" segments of the scheme, in CLI case.
	Types []string
	// Absolute reports whether the value carried "<workspace>@<version>:".
	Absolute bool
	// Workspace is the Git address of the workspace, written as a Go import path.
	Workspace string
	// Version is the branch, tag, or commit of an absolute address.
	Version string
	// Path is the field path with "/" separators. It may be a pattern. Empty
	// selects all artifacts.
	Path string
	// Matrix names a collection item or module root type, followed by its local field path.
	Matrix string
	// Query lists the dimension selectors in input order.
	Query []Pair
}

// IsAddress reports whether value starts with the DAG scheme. It does not
// validate the rest of the value.
func IsAddress(value string) bool {
	scheme, _, ok := strings.Cut(value, "://")
	if !ok {
		return false
	}
	return scheme == Scheme || strings.HasPrefix(scheme, Scheme+"+")
}

// Parse parses value as a DAG address. A value with another URL scheme is an
// error: it is an external reference, not an artifact address.
func Parse(value string) (*Address, error) {
	addr := &Address{}
	// Query keys can contain URLs. Split the query before looking for a
	// scheme, so a key's "://" cannot change a relative address's meaning.
	rest := value
	var query string
	if i := strings.IndexAny(value, "?#"); i >= 0 {
		rest = value[:i]
		if value[i] == '#' {
			matrix, selectors, _ := strings.Cut(value[i+1:], "&")
			if !matrixName.MatchString(matrix) {
				return nil, fmt.Errorf("invalid matrix name %q", matrix)
			}
			addr.Matrix, query = matrix, selectors
		} else {
			query = value[i+1:]
		}
	}
	if scheme, after, ok := strings.Cut(rest, "://"); ok {
		if scheme != Scheme && !strings.HasPrefix(scheme, Scheme+"+") {
			return nil, fmt.Errorf("not a DAG address: %q", value)
		}
		addr.HasScheme = true
		for _, typ := range strings.Split(scheme, "+")[1:] {
			if typ == "" {
				return nil, fmt.Errorf("invalid DAG address %q: empty type in scheme", value)
			}
			addr.Types = append(addr.Types, typ)
		}
		rest = after
	}

	if query != "" {
		pairs, err := parseQuery(query)
		if err != nil {
			return nil, fmt.Errorf("invalid DAG address %q: %w", value, err)
		}
		addr.Query = pairs
	}

	if workspace, after, ok := strings.Cut(rest, "@"); ok {
		version, path, ok := strings.Cut(after, ":")
		if !ok && addr.Matrix != "" {
			version = after
		} else if !ok {
			return nil, fmt.Errorf("invalid DAG address %q: expected \"<workspace>@<version>:<path>\"; tree addresses are not supported here", value)
		}
		if workspace == "" || version == "" {
			return nil, fmt.Errorf("invalid DAG address %q: empty workspace or version", value)
		}
		addr.Absolute = true
		addr.Workspace = workspace
		addr.Version = version
		rest = path
	}
	if addr.Matrix != "" && rest != "" {
		return nil, fmt.Errorf("invalid DAG address %q: a matrix cannot have a field path before the fragment", value)
	}
	addr.Path = strings.ReplaceAll(rest, ":", "/")
	return addr, nil
}

func parseQuery(query string) ([]Pair, error) {
	if query == "" {
		return nil, nil
	}
	var pairs []Pair
	for _, raw := range strings.Split(query, "&") {
		if raw == "" {
			continue
		}
		name, key, hasKey := strings.Cut(raw, "=")
		dimension, err := url.PathUnescape(name)
		if err != nil {
			return nil, fmt.Errorf("dimension %q: %w", name, err)
		}

		dimension, absent := strings.CutPrefix(dimension, "!")
		if dimension == "" {
			return nil, fmt.Errorf("empty dimension in query %q", query)
		}
		pair := Pair{Dimension: dimension, HasKey: hasKey, Absent: absent}
		if hasKey {
			pair.Key, err = url.PathUnescape(key)
			if err != nil {
				return nil, fmt.Errorf("key %q: %w", key, err)
			}
		}
		if absent {
			if pair.Key != "" {
				return nil, fmt.Errorf("absent dimension %q cannot have a nonempty key", dimension)
			}
			pair.HasKey = false
		}
		pairs = append(pairs, pair)
	}
	return pairs, nil
}

type DimensionFilter struct {
	Dimension string
	Keys      []string
	Absent    bool
}

// ArtifactPath returns the path, or the type dimension key that holds it.
func (addr *Address) ArtifactPath(types ...string) string {
	if pair, ok := addr.TypeKey(types...); ok {
		return pair.Key
	}
	return addr.Path
}

// TypeKey returns the type dimension key of an address without a path. That
// key holds the artifact path. It matches "type:<Type>", and
// "artifact-<type>" for types and the type assertion. A collection can share
// the plain "<type>", so the plain name matches only for types: pass only
// types that cannot name a collection here. A printed address uses the plain
// name only when no collection has it, so its own type assertion is safe.
func (addr *Address) TypeKey(types ...string) (Pair, bool) {
	if addr.Path != "" || addr.Matrix != "" {
		return Pair{}, false
	}
	for _, plain := range []bool{false, true} {
		for _, pair := range addr.Query {
			if pair.Absent || !pair.HasKey {
				continue
			}
			if !plain && strings.HasPrefix(pair.Dimension, "type:") {
				return pair, true
			}
			for _, typ := range slices.Concat(types, addr.Types) {
				if !plain && pair.Dimension == "artifact-"+typ || plain && pair.Dimension == typ && slices.Contains(types, typ) {
					return pair, true
				}
			}
		}
	}
	return Pair{}, false
}

func (addr *Address) DimensionFilters() []DimensionFilter {
	var filters []DimensionFilter
	type group struct {
		dimension string
		absent    bool
	}
	index := map[group]int{}
	for _, pair := range addr.Query {
		key := group{dimension: pair.Dimension, absent: pair.Absent}
		i, ok := index[key]
		if !ok {
			i = len(filters)
			index[key] = i
			filters = append(filters, DimensionFilter{Dimension: pair.Dimension, Keys: []string{}, Absent: pair.Absent})
		}
		if pair.Absent || !pair.HasKey {
			filters[i].Keys = nil
		} else if filters[i].Keys != nil {
			filters[i].Keys = append(filters[i].Keys, pair.Key)
		}
	}
	return filters
}

// String prints the address with the scheme, in canonical form.
func (addr *Address) String() string {
	var b strings.Builder
	b.WriteString(Scheme)
	for _, typ := range addr.Types {
		b.WriteString("+")
		b.WriteString(typ)
	}
	b.WriteString("://")
	if addr.Absolute {
		b.WriteString(addr.Workspace)
		b.WriteString("@")
		b.WriteString(addr.Version)
		if addr.Matrix == "" {
			b.WriteString(":")
		}
	}
	if addr.Matrix != "" {
		b.WriteString("#")
		b.WriteString(addr.Matrix)
	} else {
		b.WriteString(addr.Path)
	}
	for i, pair := range addr.Query {
		if i == 0 && addr.Matrix == "" {
			b.WriteString("?")
		} else {
			b.WriteString("&")
		}
		if pair.Absent {
			b.WriteString("!")
		}
		b.WriteString(escape(pair.Dimension))
		if pair.HasKey {
			b.WriteString("=")
			b.WriteString(escape(pair.Key))
		}
	}
	return b.String()
}

// escape percent-encodes the characters that would split or end a query
// pair. "/" needs no escape.
func escape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c == 0x7f {
			fmt.Fprintf(&b, "%%%02X", c)
			continue
		}
		switch c {
		case '&', '=', '#', '+', '%', ' ', '?', '!':
			fmt.Fprintf(&b, "%%%02X", c)
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// SpanLabel displays a matrix row using its selector values. A singleton uses its matrix name.
func SpanLabel(value string) string {
	addr, err := Parse(value)
	if err != nil || addr.Matrix == "" {
		return value
	}
	var selectors []string
	for _, pair := range addr.Query {
		if !pair.HasKey {
			continue
		}
		key := pair.Key
		if key == "" || strings.ContainsAny(key, "\"\\") || strings.IndexFunc(key, func(r rune) bool {
			return unicode.IsSpace(r) || unicode.IsControl(r)
		}) >= 0 {
			key = strconv.Quote(key)
		}
		selectors = append(selectors, pair.Dimension+"="+key)
	}
	if len(selectors) == 0 {
		return addr.Matrix
	}
	return strings.Join(selectors, " ")
}
