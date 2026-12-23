package core

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	bkcache "github.com/dagger/dagger/engine/snapshots"
	bkclient "github.com/dagger/dagger/internal/buildkit/client"
	"github.com/vektah/gqlparser/v2/ast"

	"github.com/dagger/dagger/dagql"
)

type RemoteGitMirror struct {
	foreignUninitialized bool
	RemoteURL            string
	// Blobless makes this a second mirror of the remote, a partial clone that
	// holds a commit's trees and only the file contents asked for by ID. Every
	// reader of the full mirror keeps reading complete objects.
	Blobless bool

	// backingMu is EnsureBackingSnapshot's lock; see backingSnapshotMu.
	backingMu sync.Mutex
	// useMu is held by a use of the mirror, from acquire to its release, and
	// by whatever releases the snapshot, so that no snapshot in use is
	// released. A use lasts as long as its fetch, so only another use and the
	// release wait for it. Taken before mu.
	useMu sync.Mutex
	// mu guards snapshot. A use doesn't keep it: a merge, an export, a lease
	// sync and a prune read the mirror under it while a fetch runs.
	mu       sync.Mutex
	snapshot bkcache.MutableRef
}

var _ dagql.PersistedObject = (*RemoteGitMirror)(nil)
var _ dagql.PersistedObjectDecoder = (*RemoteGitMirror)(nil)
var _ dagql.OnReleaser = (*RemoteGitMirror)(nil)

func NewRemoteGitMirror(remoteURL string) *RemoteGitMirror {
	return &RemoteGitMirror{RemoteURL: remoteURL}
}

func (*RemoteGitMirror) Type() *ast.Type {
	return &ast.Type{
		NamedType: "RemoteGitMirror",
		NonNull:   true,
	}
}

func (*RemoteGitMirror) TypeDescription() string {
	return "An internal persistent bare git mirror."
}

func (mirror *RemoteGitMirror) OnRelease(ctx context.Context) error {
	if mirror == nil {
		return nil
	}
	mirror.useMu.Lock()
	defer mirror.useMu.Unlock()
	mirror.mu.Lock()
	defer mirror.mu.Unlock()
	if mirror.snapshot == nil {
		return nil
	}
	err := mirror.snapshot.Release(ctx)
	mirror.snapshot = nil
	return err
}

func (mirror *RemoteGitMirror) PersistedSnapshotRefLinks() []dagql.PersistedSnapshotRefLink {
	if mirror == nil {
		return nil
	}
	mirror.mu.Lock()
	defer mirror.mu.Unlock()
	if mirror.snapshot == nil {
		return nil
	}
	return []dagql.PersistedSnapshotRefLink{{
		RefKey: mirror.snapshot.SnapshotID(),
		Role:   "bare_repo",
	}}
}

func (mirror *RemoteGitMirror) CacheUsageMayChange() bool {
	return true
}

func (mirror *RemoteGitMirror) CacheUsageIdentities() []string {
	if mirror == nil {
		return nil
	}
	mirror.mu.Lock()
	defer mirror.mu.Unlock()
	if mirror.snapshot == nil {
		return nil
	}
	return []string{mirror.snapshot.SnapshotID()}
}

func (mirror *RemoteGitMirror) CacheUsageSize(ctx context.Context, _ dagql.CacheUsageSizeProvider, identity string) (int64, bool, error) {
	if mirror == nil {
		return 0, false, nil
	}
	mirror.mu.Lock()
	snapshot := mirror.snapshot
	mirror.mu.Unlock()
	if snapshot == nil || snapshot.SnapshotID() != identity {
		return 0, false, nil
	}
	size, err := snapshot.Size(ctx)
	if err != nil {
		return 0, false, err
	}
	return size, true, nil
}

type persistedRemoteGitMirrorPayload struct {
	Form      string `json:"form"`
	RemoteURL string `json:"remoteURL"`
	Blobless  bool   `json:"blobless,omitempty"`
}

func (mirror *RemoteGitMirror) EncodePersistedObject(ctx context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	_ = ctx
	_ = enc
	if mirror == nil {
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("encode persisted remote git mirror: nil mirror")
	}
	mirror.mu.Lock()
	var links []dagql.PersistedSnapshotRefLink
	if mirror.snapshot != nil {
		links = []dagql.PersistedSnapshotRefLink{{
			RefKey: mirror.snapshot.SnapshotID(),
			Role:   "bare_repo",
		}}
	}
	mirror.mu.Unlock()
	payload, err := json.Marshal(persistedRemoteGitMirrorPayload{
		Form:      persistedBackingForm(mirror.foreignUninitialized, len(links) != 0),
		RemoteURL: mirror.RemoteURL,
		Blobless:  mirror.Blobless,
	})
	if err != nil {
		return dagql.PersistedObjectEncoding{}, err
	}
	return dagql.PersistedObjectEncoding{
		JSON:          payload,
		SnapshotLinks: links,
	}, nil
}

func (*RemoteGitMirror) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage) (dagql.Typed, error) {
	var persisted persistedRemoteGitMirrorPayload
	if err := json.Unmarshal(payload, &persisted); err != nil {
		return nil, fmt.Errorf("decode persisted remote git mirror payload: %w", err)
	}
	mirror := NewRemoteGitMirror(persisted.RemoteURL)
	mirror.Blobless = persisted.Blobless
	mirror.foreignUninitialized = persisted.Form == foreignUninitialized
	if persisted.Form == foreignUninitialized {
		if err := foreignFamilyCodec("RemoteGitMirror").ValidateForeign(dagql.PersistedPayloadVisit{Payload: payload}); err != nil {
			return nil, err
		}
		return mirror, nil
	}
	if dec.ResultID() == 0 {
		return mirror, nil
	}
	link, err := loadPersistedSnapshotLinkByResultID(ctx, dec, "remote git mirror", "bare_repo")
	if err != nil {
		return nil, err
	}
	query, err := persistedDecodeQuery(dec)
	if err != nil {
		return nil, err
	}
	ref, err := query.SnapshotManager().GetMutableBySnapshotID(
		ctx,
		link.RefKey,
		bkcache.NoUpdateLastUsed,
		bkcache.WithRecordType(bkclient.UsageRecordTypeGitCheckout),
		bkcache.WithDescription(fmt.Sprintf("git bare repo for %s", mirror.RemoteURL)),
	)
	if err != nil {
		return nil, fmt.Errorf("reopen persisted remote git mirror snapshot %q: %w", link.RefKey, err)
	}
	mirror.snapshot = ref
	return mirror, nil
}

func (mirror *RemoteGitMirror) EnsureCreated(ctx context.Context, query *Query) error {
	if mirror == nil {
		return fmt.Errorf("remote git mirror is nil")
	}
	mirror.mu.Lock()
	defer mirror.mu.Unlock()
	return mirror.ensureSnapshotLocked(ctx, query)
}

func (mirror *RemoteGitMirror) acquire(ctx context.Context, query *Query) (_ bkcache.MutableRef, release func(), err error) {
	if mirror == nil {
		return nil, nil, fmt.Errorf("remote git mirror is nil")
	}
	mirror.useMu.Lock()
	mirror.mu.Lock()
	defer mirror.mu.Unlock()
	if err := mirror.ensureSnapshotLocked(ctx, query); err != nil {
		mirror.useMu.Unlock()
		return nil, nil, err
	}
	return mirror.snapshot, mirror.useMu.Unlock, nil
}

func (mirror *RemoteGitMirror) ensureSnapshotLocked(ctx context.Context, query *Query) error {
	if mirror.snapshot != nil {
		return nil
	}
	ref, err := query.SnapshotManager().New(
		ctx,
		nil,
		nil,
		bkcache.WithRecordType(bkclient.UsageRecordTypeGitCheckout),
		bkcache.WithDescription(fmt.Sprintf("git bare repo for %s", mirror.RemoteURL)),
	)
	if err != nil {
		return err
	}
	mirror.snapshot = ref
	return nil
}
