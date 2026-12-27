package protocol

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/opencontainers/go-digest"
)

// An entry's parts are what of its value a cache can hold and send one at a
// time: each is named by its address, and its bytes are a chain of layers.

// CacheID names a cache.
type CacheID string

// PartKey names a part of a value.
type PartKey string

// PartRead is a part of an entry that work read; Part is empty when it read
// the whole entry. Session and At are set on a read that counts (dagql's
// partReadScope): the session, and when. They are empty on the engine-wide
// report of the entry.
type PartRead struct {
	ResultID uint64
	Part     PartKey
	Session  string
	At       time.Time
}

// PersistedPartAddress is where in a value a part is: the part's key, and the
// path to the object that has it.
type PersistedPartAddress struct {
	OutputPath PersistedRefPath `json:"outputPath,omitempty"`
	Part       PartKey          `json:"part"`
}

// PersistedRefPathElem is one declared position: a field name or a list
// index relative to the enclosing owner.
type PersistedRefPathElem struct {
	Field   string `json:"field,omitempty"`
	Index   int    `json:"index,omitempty"`
	IsIndex bool   `json:"isIndex,omitempty"`
}

// PersistedRefPath is the declared position of a reference relative to its
// exact owner row, interpreted by codec family and envelope version.
type PersistedRefPath []PersistedRefPathElem

// Field appends a declared field position.
func (p PersistedRefPath) Field(name string) PersistedRefPath {
	cp := make(PersistedRefPath, len(p), len(p)+1)
	copy(cp, p)
	return append(cp, PersistedRefPathElem{Field: name})
}

// Index appends a declared list position.
func (p PersistedRefPath) Index(i int) PersistedRefPath {
	cp := make(PersistedRefPath, len(p), len(p)+1)
	copy(cp, p)
	return append(cp, PersistedRefPathElem{Index: i, IsIndex: true})
}

func (p PersistedRefPath) String() string {
	var sb strings.Builder
	for _, elem := range p {
		if elem.IsIndex {
			sb.WriteString("[" + strconv.Itoa(elem.Index) + "]")
			continue
		}
		if sb.Len() > 0 {
			sb.WriteString(".")
		}
		sb.WriteString(elem.Field)
	}
	return sb.String()
}

// CanonicalPath returns the key of a path: its JSON. A path with an element
// that is neither a field nor an index is an error.
func CanonicalPath(path PersistedRefPath) (string, error) {
	for _, elem := range path {
		if elem.IsIndex {
			if elem.Index < 0 || elem.Field != "" {
				return "", fmt.Errorf("invalid path index")
			}
		} else if elem.Field == "" || elem.Index != 0 {
			return "", fmt.Errorf("invalid path field")
		}
	}
	if path == nil {
		path = PersistedRefPath{}
	}
	data, err := json.Marshal(path)
	return string(data), err
}

// PartAddressKey returns the key of a part's address: its JSON. An address that
// has none, as it names no part or its path isn't one, is an error.
//
// Every call row of an engine's cache keys its parts, so the common address, a
// part of the value itself under a name of plain characters, is written out
// directly, as json.Marshal writes it: the encoder and the path's check cost a
// call row more than the rest of its parts' handling.
func PartAddressKey(address PersistedPartAddress) (string, error) {
	if address.Part == "" {
		return "", fmt.Errorf("part address: empty part")
	}
	if len(address.OutputPath) == 0 && plainJSONString(string(address.Part)) {
		return `{"part":"` + string(address.Part) + `"}`, nil
	}
	if _, err := CanonicalPath(address.OutputPath); err != nil {
		return "", err
	}
	data, err := json.Marshal(address)
	return string(data), err
}

// plainJSONString reports whether json.Marshal writes s as it is between
// quotes.
func plainJSONString(s string) bool {
	for i := 0; i < len(s); i++ {
		switch b := s[i]; {
		case b < 0x20 || b >= 0x7f:
			return false
		case b == '"' || b == '\\' || b == '<' || b == '>' || b == '&':
			return false
		}
	}
	return true
}

// BlobAddress is where to download a blob.
type BlobAddress struct {
	URL           string `json:"url"`
	ExpiresAtUnix int64  `json:"expiresAtUnix,omitempty"`
}

// OfferedChain is a chain of layers that a part can be taken from.
type OfferedChain struct {
	Layers     []ExportLayer                 `json:"layers"`
	Addresses  map[digest.Digest]BlobAddress `json:"addresses,omitempty"`
	RenewalKey string                        `json:"renewalKey,omitempty"`
	// Packs maps each layer stored in a pack, with other small blobs, to its
	// pack's ID; the layer's address is then the pack's. Unlike an address,
	// which renewal replaces, a pack is part of the offer's meaning: an offer
	// that moves a layer into or out of a pack replaces the one before it.
	Packs map[digest.Digest]digest.Digest `json:"packs,omitempty"`
}

// PersistedOfferOwner is what the offer of a part keeps alive.
type PersistedOfferOwner struct {
	DependencyIDs []uint64 `json:"dependencyIDs,omitempty"`
}

// PartValue describes what a part's bytes are.
type PartValue struct {
	// Kind is the kind of value, as the engines name it. Nothing here reads it
	// but to compare it with another.
	Kind string `json:"kind"`
	// Services are the entries of the services that the value binds, one for each
	// binding: in an Output by ordinal, and in a PartOffer by the engine's entry
	// numbers.
	Services []uint64 `json:"services,omitempty"`
	// Record is everything else of the value, which only an engine reads. It names a
	// service by its place in Services.
	Record json.RawMessage `json:"record"`
}

// PartOffer is the offer of one part of an entry, on its own.
type PartOffer struct {
	Address PersistedPartAddress `json:"address"`
	Value   PartValue            `json:"value"`
	Chain   OfferedChain         `json:"chain"`
	Owner   PersistedOfferOwner  `json:"owner"`
}
