package mac

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gofrs/flock"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const durableVMNamePrefix = "dagger-state-"
const durableStateIdleTime = 30 * 24 * time.Hour

type snapshotRecord struct {
	Environment  string
	Persistent   bool
	Allocation   *lumeAllocation
	RequiresRoot bool
}

type durableState struct {
	ID           string
	Ready        bool
	Environment  string `json:",omitempty"`
	RequiresRoot bool   `json:",omitempty"`
}

type snapshotCatalog string

func (m machine) stableRevision(host string) bool {
	return host != "" && m.Revision != "" && m.MacOSBuild != "" && (m.XcodeVersion == "" || m.XcodeBuild != "")
}

func (p *Provider) permitsDurablePreparation(m machine, r *Preparation) bool {
	if !m.CacheSystemSnapshots || r.Command.CacheKey == "" || !m.stableRevision(p.host) {
		return false
	}
	return r.Parent == "" || p.snapshotRecord(r.Parent).Persistent
}

func (p *Provider) snapshotRecord(id string) snapshotRecord {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.snapshots[id]
}

func (p *Provider) recordSnapshot(id string, record snapshotRecord) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.snapshots[id] = record
}

func openSnapshotCatalog() (snapshotCatalog, error) {
	dir, err := openPrivateMacDirectory("mac-snapshots-v1")
	return snapshotCatalog(dir), err
}

func openPrivateMacDirectory(name string) (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(cache, "dagger", name)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return "", fmt.Errorf("use a private directory for the Mac provider: %s", dir)
	}
	return dir, nil
}

func (c snapshotCatalog) lock(name string) *flock.Flock {
	// Never unlink a lock file while another process might hold its inode.
	// A fixed number of lock paths keeps the catalog bounded. Use separate
	// groups because preparing a recipe can also lock its parent snapshot.
	kind := "state"
	if strings.HasPrefix(name, "recipe-") {
		kind = "recipe"
	}
	digest := sha256.Sum256([]byte(name))
	return flock.New(filepath.Join(string(c), fmt.Sprintf("%s-%02x.lock", kind, digest[0])))
}

func lockSnapshot(ctx context.Context, lock *flock.Flock, readOnly bool) error {
	try := lock.TryLockContext
	if readOnly {
		try = lock.TryRLockContext
	}
	if ok, err := try(ctx, 100*time.Millisecond); !ok {
		return errors.Join(errors.New("take Mac snapshot lock"), err, ctx.Err())
	} else {
		return err
	}
}

func (c snapshotCatalog) path(key string) string {
	return filepath.Join(string(c), key+".json")
}

func (c snapshotCatalog) read(key string) (durableState, error) {
	var state durableState
	data, err := os.ReadFile(c.path(key))
	if errors.Is(err, os.ErrNotExist) {
		return durableState{}, actionStateUnavailable()
	}
	if err != nil {
		return state, err
	}
	if err := json.Unmarshal(data, &state); err != nil {
		return durableState{}, actionStateUnavailable()
	}
	id, valid := strings.CutPrefix(state.ID, durableVMNamePrefix)
	if !valid || !affinityID.MatchString(strings.ToUpper(id)) {
		return durableState{}, actionStateUnavailable()
	}
	return state, nil
}

func (c snapshotCatalog) write(key string, state durableState) error {
	file, err := os.CreateTemp(string(c), "pending-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if err := json.NewEncoder(file).Encode(state); err != nil {
		return errors.Join(err, file.Close())
	}
	if err := errors.Join(file.Sync(), file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), c.path(key))
}

// prepareDurable serializes construction of each recipe across clients. A
// recorded VM name is the result identity. Recreating a missing VM therefore
// changes the key used by all dependent preparations and tenant actions.
func (p *Provider) prepareDurable(ctx context.Context, m machine, parent string, r *Preparation, data []byte) (_ *State, rerr error) {
	catalog, err := openSnapshotCatalog()
	if err != nil {
		return nil, err
	}
	p.collectSnapshots.Do(func() { catalog.collect(ctx, time.Now().Add(-durableStateIdleTime)) })
	key := fmt.Sprintf("recipe-%x", sha256.Sum256(data))
	lock := catalog.lock(key)
	if err := lockSnapshot(ctx, lock, false); err != nil {
		return nil, err
	}
	defer func() { rerr = errors.Join(rerr, lock.Close()) }()
	previous, err := catalog.read(key)
	switch {
	case err == nil:
		if previous.Ready {
			err := requireStoppedVM(ctx, previous.ID)
			if err == nil {
				now := time.Now()
				if err := os.Chtimes(catalog.path(key), now, now); err != nil {
					return nil, err
				}
				p.recordSnapshot(previous.ID, snapshotRecord{Environment: r.Environment, Persistent: true, RequiresRoot: m.actionStateRoot})
				trace.SpanFromContext(ctx).SetAttributes(attribute.Bool("dagger.mac.snapshot_reused", true))
				return &State{Id: previous.ID, Persistent: true}, nil
			}
			if code := status.Code(err); code != codes.NotFound && code != codes.FailedPrecondition {
				return nil, err
			}
		}
		if err := catalog.evict(ctx, key, previous); err != nil {
			return nil, err
		}
	case status.Code(err) != codes.NotFound:
		return nil, fmt.Errorf("read Mac snapshot catalog: %w", err)
	}

	state := durableState{ID: durableVMNamePrefix + rand.Text()}
	exists, err := vmExists(ctx, state.ID)
	if err != nil {
		return nil, err
	}
	if exists {
		return nil, errors.New("generated Lume snapshot name already exists")
	}
	// Journal before cloning. A later client can clean up the incomplete
	// allocation if this process stops before committing the snapshot.
	if err := catalog.write(key, state); err != nil {
		return nil, err
	}
	if _, err := p.capture(ctx, m, parent, r, state.ID); err != nil {
		// Capture attempts cleanup. Keep the journal if disposal also failed.
		return nil, err
	}
	state.Ready = true
	if err := catalog.write(key, state); err != nil {
		return nil, errors.Join(err, catalog.evict(ctx, key, state))
	}
	p.recordSnapshot(state.ID, snapshotRecord{Environment: r.Environment, Persistent: true, RequiresRoot: m.actionStateRoot})
	return &State{Id: state.ID, Persistent: true}, nil
}

func (c snapshotCatalog) evict(ctx context.Context, key string, state durableState) (rerr error) {
	lock := c.lock(state.ID)
	if err := lockSnapshot(ctx, lock, false); err != nil {
		return err
	}
	defer func() { rerr = errors.Join(rerr, lock.Close()) }()
	return c.removeState(ctx, key, state)
}

func (c snapshotCatalog) removeState(ctx context.Context, key string, state durableState) error {
	if err := (&guest{vm: state.ID}).dispose(ctx); err != nil {
		return err
	}
	return os.Remove(c.path(key))
}

func (c snapshotCatalog) collect(ctx context.Context, before time.Time) {
	entries, err := os.ReadDir(string(c))
	if err != nil {
		return
	}
	for _, entry := range entries {
		if ctx.Err() != nil {
			return
		}
		key, manifest := strings.CutSuffix(entry.Name(), ".json")
		if !manifest || !strings.HasPrefix(key, "recipe-") {
			continue
		}
		lock := c.lock(key)
		ok, err := lock.TryLock()
		if err != nil || !ok {
			continue
		}
		info, err := os.Stat(c.path(key))
		if err == nil && info.ModTime().Before(before) {
			if state, err := c.read(key); err == nil {
				stateLock := c.lock(state.ID)
				if ok, err := stateLock.TryLock(); err == nil && ok {
					_ = c.removeState(ctx, key, state)
					_ = stateLock.Close()
				}
			}
		}
		_ = lock.Close()
	}
}

func (p *Provider) bootFromState(ctx context.Context, m machine, parent, name string, onCloned func() error) (*guest, error) {
	if !p.snapshotRecord(parent).Persistent {
		return m.boot(ctx, parent, name, onCloned)
	}
	catalog, err := openSnapshotCatalog()
	if err != nil {
		return nil, err
	}
	lock := catalog.lock(parent)
	if err := lockSnapshot(ctx, lock, true); err != nil {
		return nil, err
	}
	g, err := m.boot(ctx, parent, name, onCloned)
	if unlockErr := lock.Close(); unlockErr != nil {
		if g != nil {
			return nil, errors.Join(unlockErr, g.dispose(ctx))
		}
		return nil, errors.Join(err, unlockErr)
	}
	return g, err
}
