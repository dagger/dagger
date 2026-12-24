package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/vektah/gqlparser/v2/ast"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
)

// ArtifactChangeKind says how an artifact differs between two selections.
type ArtifactChangeKind string

var ArtifactChangeKinds = dagql.NewEnum[ArtifactChangeKind]()

var (
	ArtifactModified     = ArtifactChangeKinds.Register("MODIFIED", "Something the artifact is made from differs from the baseline.")
	ArtifactAdded        = ArtifactChangeKinds.Register("ADDED", "The baseline selection does not have the artifact.")
	ArtifactRemoved      = ArtifactChangeKinds.Register("REMOVED", "Only the baseline selection has the artifact.")
	ArtifactUncomparable = ArtifactChangeKinds.Register("UNCOMPARABLE", "The two could not be compared, so the artifact counts as affected.")
)

func (ArtifactChangeKind) Type() *ast.Type {
	return &ast.Type{NamedType: "ArtifactChangeKind", NonNull: true}
}
func (ArtifactChangeKind) TypeDescription() string {
	return "How an artifact differs between two artifact selections."
}
func (ArtifactChangeKind) Decoder() dagql.InputDecoder { return ArtifactChangeKinds }
func (k ArtifactChangeKind) ToLiteral() call.Literal   { return ArtifactChangeKinds.Literal(k) }

// ArtifactChange is one artifact that a comparison lists.
type ArtifactChange struct {
	Kind     ArtifactChangeKind `field:"true" doc:"How this artifact changed relative to the baseline selection." doNotCache:"simple field selection"`
	Artifact *Artifact
	// Reason says why the artifact is listed. It is worked out only when asked,
	// as saying why can read what changed.
	Reason func(context.Context) (string, error)
}

func (*ArtifactChange) Type() *ast.Type {
	return &ast.Type{NamedType: "ArtifactChange", NonNull: true}
}
func (*ArtifactChange) TypeDescription() string {
	return "One affected or removed artifact from an artifact comparison."
}

var _ dagql.HasDependencyResults = (*ArtifactChange)(nil)

func (c *ArtifactChange) AttachDependencyResults(ctx context.Context, self dagql.AnyResult, attach func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	return c.Artifact.AttachDependencyResults(ctx, self, attach)
}

// ArtifactChanges is the result of comparing two artifact selections. Only the
// session that made a comparison is served it.
type ArtifactChanges struct {
	// Affected are the artifacts of the compared selection that are modified,
	// added or uncomparable, and Removed those only the baseline has.
	Affected *Artifacts
	Removed  *Artifacts
	// Unchanged counts the artifacts of the compared selection whose inputs
	// match the baseline.
	Unchanged int
	// Items lists every affected and removed artifact. Each entry's artifact is
	// one of Affected or Removed.
	Items []*ArtifactChange
}

var _ dagql.HasDependencyResults = (*ArtifactChanges)(nil)

func (*ArtifactChanges) Type() *ast.Type {
	return &ast.Type{NamedType: "ArtifactChanges", NonNull: true}
}
func (*ArtifactChanges) TypeDescription() string {
	return "The result of comparing two artifact selections."
}

func (c *ArtifactChanges) AttachDependencyResults(ctx context.Context, _ dagql.AnyResult, attach func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	var owned []dagql.AnyResult
	for _, selection := range slices.DeleteFunc([]*Artifacts{c.Affected, c.Removed}, func(s *Artifacts) bool { return s == nil }) {
		deps, err := selection.AttachDependencyResults(ctx, nil, attach)
		if err != nil {
			return nil, err
		}
		owned = append(owned, deps...)
	}
	return owned, nil
}

// persistedArtifactChanges stores a comparison, or one of its entries. A
// restored one is bound to a session that is gone, so nothing is served it. It
// is stored all the same, as what is kept of its selections refers to it.
type persistedArtifactChanges struct {
	Affected, Removed persistedArtifacts
	Unchanged         int
	// Kinds are those of the entries: of Affected, then of Removed.
	Kinds []ArtifactChangeKind
}

var (
	_ dagql.PersistedObject        = (*ArtifactChanges)(nil)
	_ dagql.PersistedObjectDecoder = (*ArtifactChanges)(nil)
	_ dagql.PersistedObject        = (*ArtifactChange)(nil)
	_ dagql.PersistedObjectDecoder = (*ArtifactChange)(nil)
)

func encodeArtifactChanges(enc *dagql.PersistEncodeContext, affected, removed []*Artifact, c *ArtifactChanges, kinds []ArtifactChangeKind) (dagql.PersistedObjectEncoding, error) {
	payload := persistedArtifactChanges{Kinds: kinds}
	selections := [2]*Artifacts{{Entries: affected}, {Entries: removed}}
	if c != nil {
		payload.Unchanged = c.Unchanged
		selections = [2]*Artifacts{c.Affected, c.Removed}
	}
	for i, into := range []*persistedArtifacts{&payload.Affected, &payload.Removed} {
		s := selections[i]
		if s == nil {
			continue
		}
		var err error
		*into, err = persistArtifacts(enc, s.Entries, s.CollectionRoots, s.Selector, s.AllDimensions, s.AllPaths, s.CompleteSchema)
		if err != nil {
			return dagql.PersistedObjectEncoding{}, err
		}
	}
	return encodePersistedObjectPayload(payload)
}

// decodeArtifactChanges restores a comparison. Its entries have no reasons,
// which are worked out from what only the session that compared held.
func decodeArtifactChanges(ctx context.Context, dec *dagql.PersistDecodeContext, raw json.RawMessage) (*ArtifactChanges, error) {
	var payload persistedArtifactChanges
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}
	result := &ArtifactChanges{Unchanged: payload.Unchanged, Items: []*ArtifactChange{}}
	var err error
	if result.Affected, err = loadArtifacts(ctx, dec, payload.Affected); err != nil {
		return nil, err
	}
	if result.Removed, err = loadArtifacts(ctx, dec, payload.Removed); err != nil {
		return nil, err
	}
	entries := slices.Concat(result.Affected.Entries, result.Removed.Entries)
	if len(entries) != len(payload.Kinds) {
		return nil, fmt.Errorf("persisted comparison has %d entries and %d kinds", len(entries), len(payload.Kinds))
	}
	for i, entry := range entries {
		result.Items = append(result.Items, &ArtifactChange{
			Kind:     payload.Kinds[i],
			Artifact: entry.Clone(),
			Reason: func(context.Context) (string, error) {
				return "", errors.New("the reason was not kept with the comparison")
			},
		})
	}
	return result, nil
}

func (c *ArtifactChanges) EncodePersistedObject(_ context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	kinds := make([]ArtifactChangeKind, len(c.Items))
	for i, item := range c.Items {
		kinds[i] = item.Kind
	}
	return encodeArtifactChanges(enc, nil, nil, c, kinds)
}

func (*ArtifactChanges) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, raw json.RawMessage) (dagql.Typed, error) {
	return decodeArtifactChanges(ctx, dec, raw)
}

func (c *ArtifactChange) EncodePersistedObject(_ context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	return encodeArtifactChanges(enc, []*Artifact{c.Artifact}, nil, nil, []ArtifactChangeKind{c.Kind})
}

func (*ArtifactChange) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, raw json.RawMessage) (dagql.Typed, error) {
	result, err := decodeArtifactChanges(ctx, dec, raw)
	if err != nil {
		return nil, err
	}
	if len(result.Items) != 1 {
		return nil, fmt.Errorf("invalid persisted comparison entry count: %d", len(result.Items))
	}
	return result.Items[0], nil
}
