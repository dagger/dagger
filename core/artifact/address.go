package artifact

import (
	"encoding/binary"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/dagger/dagger/core/artifact/flattening"
	"github.com/dagger/dagger/core/dagaddress"
)

type AddressRow struct {
	Type        string
	Coordinates []flattening.Coordinate
}

type AddressIndex struct {
	mu       sync.Mutex
	complete bool
	types    map[string]*addressType
}

type addressType struct {
	rows             []map[string]uint32
	values           map[string]uint32
	full             map[string]int
	dimensions       map[string]struct{}
	projections      map[string][]uint64
	withoutDimension map[string][]uint64
}

func NewAddressIndex(rows []AddressRow, complete bool) *AddressIndex {
	index := &AddressIndex{complete: complete, types: make(map[string]*addressType)}
	for _, row := range rows {
		if row.Type == "" {
			index.complete = false
			continue
		}
		group := index.types[row.Type]
		if group == nil {
			group = &addressType{
				values:      make(map[string]uint32),
				full:        make(map[string]int),
				dimensions:  make(map[string]struct{}),
				projections: make(map[string][]uint64),
			}
			index.types[row.Type] = group
		}
		coordinates, valid := addressCoordinates(row.Coordinates)
		if !valid {
			index.complete = false
			continue
		}
		rowID := len(group.rows)
		values := make(map[string]uint32, len(coordinates))
		for _, coordinate := range coordinates {
			valueID, exists := group.values[coordinate.Key]
			if !exists {
				valueID = uint32(len(group.values) + 1)
				group.values[coordinate.Key] = valueID
			}
			values[coordinate.Dimension] = valueID
			group.dimensions[coordinate.Dimension] = struct{}{}
		}
		group.rows = append(group.rows, values)
		signature := addressSignature(coordinates)
		if _, exists := group.full[signature]; exists {
			group.full[signature] = 0
		} else {
			group.full[signature] = rowID + 1
		}
	}
	return index
}

func (index *AddressIndex) Selectors(target AddressRow) ([]dagaddress.Pair, bool) {
	if index == nil {
		return nil, false
	}
	index.mu.Lock()
	defer index.mu.Unlock()
	if !index.complete {
		return nil, false
	}
	group := index.types[target.Type]
	if group == nil {
		return nil, false
	}
	coordinates, valid := addressCoordinates(target.Coordinates)
	if !valid {
		return nil, false
	}
	rowID := group.full[addressSignature(coordinates)] - 1
	if rowID < 0 {
		return nil, false
	}
	if len(group.rows) == 1 {
		return []dagaddress.Pair{}, true
	}
	sortBySearchOrder(coordinates, target.Coordinates)
	present := make([]string, len(coordinates))
	for i, coordinate := range coordinates {
		present[i] = coordinate.Dimension
		if group.unique([]string{coordinate.Dimension}, rowID) {
			return []dagaddress.Pair{{Dimension: coordinate.Dimension, Key: coordinate.Key, HasKey: true}}, true
		}
	}
	absent := slices.DeleteFunc(slices.Sorted(maps.Keys(group.dimensions)), func(id string) bool {
		_, exists := group.rows[rowID][id]
		return exists
	})
	var chosen []string
	freePresent, freeAbsent := present, absent
	requiredPresent, requiredAbsent := 0, 0
	requiredKnown := false
	findRequired := func() {
		required := group.requiredDimensions(rowID)
		chosen = slices.Sorted(maps.Keys(required))
		freePresent = slices.DeleteFunc(slices.Clone(present), func(id string) bool { return required[id] })
		freeAbsent = slices.DeleteFunc(slices.Clone(absent), func(id string) bool { return required[id] })
		requiredPresent = len(present) - len(freePresent)
		requiredAbsent = len(absent) - len(freeAbsent)
		requiredKnown = true
	}
	if !group.unique(present, rowID) {
		findRequired()
	}
	var choose func(candidates []string, start, remaining int, done func() bool) bool
	choose = func(candidates []string, start, remaining int, done func() bool) bool {
		if remaining == 0 {
			return done()
		}
		for i := start; i <= len(candidates)-remaining; i++ {
			chosen = append(chosen, candidates[i])
			if choose(candidates, i+1, remaining-1, done) {
				return true
			}
			chosen = chosen[:len(chosen)-1]
		}
		return false
	}
	for size := max(1, len(chosen)); size <= len(present)+len(absent); size++ {
		if size == 3 && !requiredKnown {
			findRequired()
			size = max(size, len(chosen))
		}
		for missing := max(requiredAbsent, size-len(present)); missing <= min(size-requiredPresent, len(absent)); missing++ {
			found := choose(freePresent, 0, size-missing-requiredPresent, func() bool {
				return choose(freeAbsent, 0, missing-requiredAbsent, func() bool { return group.unique(chosen, rowID) })
			})
			if found {
				selectors := make([]dagaddress.Pair, 0, size)
				for _, coordinate := range target.Coordinates {
					if slices.Contains(chosen, coordinate.Dimension) {
						selectors = append(selectors, dagaddress.Pair{Dimension: coordinate.Dimension, Key: coordinate.Key, HasKey: true})
					}
				}
				for _, id := range absent {
					if slices.Contains(chosen, id) {
						selectors = append(selectors, dagaddress.Pair{Dimension: id, Absent: true})
					}
				}
				return selectors, true
			}
		}
	}
	return nil, false
}

// sortBySearchOrder orders coordinates as the selector search tries them:
// collection dimensions first, deepest first in the target's order, then
// name, then module.
func sortBySearchOrder(coordinates, targetOrder []flattening.Coordinate) {
	depth := make(map[string]int, len(targetOrder))
	for i, coordinate := range targetOrder {
		if !flattening.IsStaticDimension(coordinate.Dimension) {
			depth[coordinate.Dimension] = i
		}
	}
	priority := func(dimension string) int {
		switch dimension {
		case flattening.ModuleDimension:
			return 2
		case flattening.NameDimension:
			return 1
		default:
			return 0
		}
	}
	slices.SortStableFunc(coordinates, func(a, b flattening.Coordinate) int {
		if difference := priority(a.Dimension) - priority(b.Dimension); difference != 0 {
			return difference
		}
		if priority(a.Dimension) == 0 {
			if difference := depth[b.Dimension] - depth[a.Dimension]; difference != 0 {
				return difference
			}
		}
		return strings.Compare(a.Dimension, b.Dimension)
	})
}

func (group *addressType) requiredDimensions(rowID int) map[string]bool {
	if group.withoutDimension == nil {
		dimensions := slices.Sorted(maps.Keys(group.dimensions))
		group.withoutDimension = make(map[string][]uint64, len(dimensions))
		for i, dimension := range dimensions {
			others := slices.Delete(slices.Clone(dimensions), i, i+1)
			group.withoutDimension[dimension] = group.uniqueRows(others)
		}
	}
	required := map[string]bool{}
	for dimension, bits := range group.withoutDimension {
		if bits[rowID/64]&(uint64(1)<<(rowID%64)) == 0 {
			required[dimension] = true
		}
	}
	return required
}

func (group *addressType) unique(dimensions []string, rowID int) bool {
	bits := group.uniqueRows(dimensions)
	return bits[rowID/64]&(uint64(1)<<(rowID%64)) != 0
}

func (group *addressType) uniqueRows(dimensions []string) []uint64 {
	dimensions = slices.Sorted(slices.Values(dimensions))
	var encoded []byte
	for _, dimension := range dimensions {
		encoded = addressAppend(encoded, dimension)
	}
	projection := string(encoded)
	bits, exists := group.projections[projection]
	if !exists {
		matches := make(map[string]int, len(group.rows))
		encoded = make([]byte, 4*len(dimensions))
		for candidate, row := range group.rows {
			for i, dimension := range dimensions {
				binary.LittleEndian.PutUint32(encoded[4*i:], row[dimension])
			}
			key := string(encoded)
			if _, exists := matches[key]; exists {
				matches[key] = 0
			} else {
				matches[key] = candidate + 1
			}
		}
		bits = make([]uint64, (len(group.rows)+63)/64)
		for _, candidate := range matches {
			if candidate != 0 {
				candidate--
				bits[candidate/64] |= uint64(1) << (candidate % 64)
			}
		}
		group.projections[projection] = bits
	}
	return bits
}

func addressCoordinates(coordinates []flattening.Coordinate) ([]flattening.Coordinate, bool) {
	coordinates = slices.Clone(coordinates)
	slices.SortFunc(coordinates, func(a, b flattening.Coordinate) int {
		return strings.Compare(a.Dimension, b.Dimension)
	})
	for i, coordinate := range coordinates {
		if coordinate.Dimension == "" || i > 0 && coordinates[i-1].Dimension == coordinate.Dimension {
			return nil, false
		}
	}
	return coordinates, true
}

func addressSignature(coordinates []flattening.Coordinate) string {
	var encoded []byte
	for _, coordinate := range coordinates {
		encoded = addressAppend(encoded, coordinate.Dimension)
		encoded = addressAppend(encoded, coordinate.Key)
	}
	return string(encoded)
}

func addressAppend(encoded []byte, value string) []byte {
	encoded = binary.AppendUvarint(encoded, uint64(len(value)))
	return append(encoded, value...)
}
