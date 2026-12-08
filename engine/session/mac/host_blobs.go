package mac

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	casclient "github.com/bazelbuild/remote-apis-sdks/go/pkg/client"
	"github.com/bazelbuild/remote-apis-sdks/go/pkg/digest"
	"github.com/gofrs/flock"
	"go.opentelemetry.io/otel/trace"
	bspb "google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const (
	// MaxHostBlobSize bounds a single transfer. The engine sends archive chunks.
	MaxHostBlobSize   = 8 << 20
	hostBlobMaxBytes  = 1 << 30
	hostBlobMaxFiles  = 4096
	hostBlobDirectory = "mac-host-blobs-v1"
	hostBlobOptIn     = "DAGGER_EXPERIMENTAL_MAC_HOST_BLOBS"
)

var hostBlobDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)

type hostBlobStore struct {
	dir      string
	parallel chan struct{}
	maxBytes int64
	maxFiles int
}

type hostBlobLease struct {
	store       *hostBlobStore
	scope       string
	conn        *grpc.ClientConn
	cas         *casclient.Client
	allowOutput bool
	mu          sync.Mutex
	done        bool
	users       sync.WaitGroup
}

func (p *Provider) openHostBlobLease(ctx context.Context, r *LeaseRequest, g *guest) *hostBlobLease {
	if !p.hostBlobsEnabled || g.sharedContainer == nil || g.config.Provider != "cua" ||
		!slices.Equal(metadata.ValueFromIncomingContext(ctx, HostBlobsHeader), []string{"1"}) ||
		len(r.Secrets) != 0 || r.Root || r.CaptureMachine || len(r.Replay) != 0 || len(r.ServiceEndpoints) != 0 ||
		len(metadata.ValueFromIncomingContext(ctx, NestedMacAncestorHeader)) != 0 {
		return nil
	}
	p.hostBlobsOnce.Do(func() {
		dir, err := openPrivateMacDirectory(hostBlobDirectory)
		if err == nil {
			err = makePrivateCuaDir(dir)
		}
		if err != nil {
			p.hostBlobsErr = err
			return
		}
		p.hostBlobs = &hostBlobStore{dir: dir, parallel: make(chan struct{}, 8), maxBytes: hostBlobMaxBytes, maxFiles: hostBlobMaxFiles}
	})
	if p.hostBlobsErr != nil {
		trace.SpanFromContext(ctx).AddEvent("Mac host blob directory unavailable")
		return nil
	}
	// Input provenance is checked by the trusted Engine before it requests
	// this feature. The provider supplies the scope. Nothing in a Connect
	// message can select another provider's host, image, or trust domain.
	scope := sha256.Sum256([]byte(strings.Join([]string{p.host, g.config.Provider, g.config.TrustDomain, r.Environment, r.State}, "\x00")))
	conn, err := grpc.NewClient("unix:"+g.socket, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil
	}
	cas, err := casclient.NewClientFromConnection(ctx, "", conn, conn, casclient.StartupCapabilities(false))
	if err != nil {
		_ = conn.Close()
		return nil
	}
	return &hostBlobLease{store: p.hostBlobs, scope: hex.EncodeToString(scope[:]), conn: conn,
		cas: cas, allowOutput: r.NestedSessionToken == ""}
}

func (l *hostBlobLease) close() {
	l.mu.Lock()
	l.done = true
	l.mu.Unlock()
	_ = l.conn.Close()
	l.users.Wait()
}

func (l *hostBlobLease) transfer(ctx context.Context, md metadata.MD, stream Machines_ConnectServer) error {
	mode, hashes, sizes := md.Get(HostBlobHeader), md.Get(HostBlobDigestHeader), md.Get(HostBlobSizeHeader)
	if len(mode) != 1 || mode[0] != "seed" && mode[0] != "retain-input" && mode[0] != "retain-output" ||
		len(hashes) != 1 || !hostBlobDigest.MatchString(hashes[0]) || len(sizes) != 1 {
		return status.Error(codes.InvalidArgument, "invalid Mac host blob transfer request")
	}
	if mode[0] == "retain-output" && !l.allowOutput {
		return status.Error(codes.PermissionDenied, "this Mac lease cannot retain outputs")
	}
	size, err := strconv.ParseInt(sizes[0], 10, 64)
	if err != nil || size <= 0 || size > MaxHostBlobSize || strconv.FormatInt(size, 10) != sizes[0] {
		return status.Error(codes.InvalidArgument, "invalid Mac host blob size")
	}
	d := digest.Digest{Hash: hashes[0], Size: size}
	l.mu.Lock()
	if l.done {
		l.mu.Unlock()
		return status.Error(codes.NotFound, "released Mac host blob lease")
	}
	l.users.Add(1)
	l.mu.Unlock()
	defer l.users.Done()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	// A control request carries no data from the Engine. Wait for its end
	// before changing either cache.
	if err := waitForRelease(ctx, stream.Recv); err != nil {
		return err
	}
	select {
	case l.store.parallel <- struct{}{}:
		defer func() { <-l.store.parallel }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if mode[0] == "seed" {
		data, err := l.store.read(ctx, l.scope, d)
		if err != nil {
			return err
		}
		_, err = l.cas.WriteBlob(ctx, data)
		return err
	}
	// The Engine authorizes each digest. Output retention is limited to
	// leases without services, secrets, or a nested Engine session.
	return l.store.retain(ctx, l.scope, d, func() ([]byte, error) {
		return readMacCASBlob(ctx, l.conn, d)
	})
}

func readMacCASBlob(ctx context.Context, conn *grpc.ClientConn, d digest.Digest) ([]byte, error) {
	req := &bspb.ReadRequest{ResourceName: fmt.Sprintf("blobs/%s/%d", d.Hash, d.Size)}
	stream, err := bspb.NewByteStreamClient(conn).Read(ctx, req)
	if err != nil {
		return nil, err
	}
	data := make([]byte, 0, int(d.Size))
	for {
		chunk, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return data, nil
		}
		if err != nil {
			return nil, err
		}
		if len(chunk.Data) > cap(data)-len(data) {
			return nil, status.Error(codes.DataLoss, "VM returned more bytes than the Mac host blob size")
		}
		data = append(data, chunk.Data...)
	}
}

func (s *hostBlobStore) lock(ctx context.Context) (*flock.Flock, error) {
	lock := flock.New(filepath.Join(s.dir, "lock"))
	ok, err := lock.TryLockContext(ctx, 5*time.Millisecond)
	if !ok {
		return nil, errors.Join(errors.New("take Mac host blob cache lock"), err, ctx.Err(), lock.Close())
	}
	return lock, err
}

func (s *hostBlobStore) read(ctx context.Context, scope string, d digest.Digest) (_ []byte, retErr error) {
	lock, err := s.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { retErr = errors.Join(retErr, lock.Close()) }()
	return s.readLocked(scope, d)
}

func (s *hostBlobStore) readLocked(scope string, d digest.Digest) ([]byte, error) {
	path := filepath.Join(s.dir, hostBlobFilename(scope, d))
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, status.Error(codes.NotFound, "Mac host blob cache miss")
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, status.Error(codes.NotFound, "Mac host blob cache miss")
	}
	if info.Size() != d.Size {
		if err := os.Remove(path); err != nil {
			return nil, err
		}
		return nil, status.Error(codes.NotFound, "Mac host blob failed its size check")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(f, d.Size+1))
	if err = errors.Join(err, f.Close()); err != nil {
		return nil, err
	}
	if digest.NewFromBlob(data) != d {
		if err := os.Remove(path); err != nil {
			return nil, err
		}
		return nil, status.Error(codes.NotFound, "Mac host blob failed its integrity check")
	}
	now := time.Now()
	if err := os.Chtimes(path, now, now); err != nil {
		return nil, err
	}
	return data, nil
}

func (s *hostBlobStore) retain(ctx context.Context, scope string, d digest.Digest, fetch func() ([]byte, error)) (retErr error) {
	if _, err := s.read(ctx, scope, d); status.Code(err) != codes.NotFound {
		return err
	}
	data, err := fetch()
	if err != nil {
		return err
	}
	if digest.NewFromBlob(data) != d {
		return status.Error(codes.DataLoss, "Mac host blob failed its digest check")
	}
	lock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, lock.Close()) }()
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := s.readLocked(scope, d); status.Code(err) != codes.NotFound {
		return err
	}
	dest := filepath.Join(s.dir, hostBlobFilename(scope, d))
	if err := s.evict(d.Size); err != nil {
		return err
	}
	file, err := os.CreateTemp(s.dir, "partial-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Close(), ctx.Err()); err != nil {
		return err
	}
	return os.Rename(file.Name(), dest)
}

func hostBlobFilename(scope string, d digest.Digest) string {
	return scope + "-" + d.Hash + "-" + strconv.FormatInt(d.Size, 10)
}

func (s *hostBlobStore) evict(incoming int64) error {
	if incoming > s.maxBytes || s.maxFiles < 1 {
		return status.Error(codes.ResourceExhausted, "Mac host blob exceeds the cache limit")
	}
	list, err := os.ReadDir(s.dir)
	if err != nil {
		return err
	}
	type cacheFile struct {
		name string
		size int64
		used time.Time
	}
	var entries []cacheFile
	var total int64
	for _, entry := range list {
		name := entry.Name()
		if strings.HasPrefix(name, "partial-") {
			// The lock prevents a live writer from owning this file.
			if err := os.Remove(filepath.Join(s.dir, name)); err != nil {
				return err
			}
			continue
		}
		scope, key, _ := strings.Cut(name, "-")
		hash, rawSize, _ := strings.Cut(key, "-")
		if !hostBlobDigest.MatchString(scope) || !hostBlobDigest.MatchString(hash) || !entry.Type().IsRegular() {
			continue
		}
		size, err := strconv.ParseInt(rawSize, 10, 64)
		if err != nil || size <= 0 || size > MaxHostBlobSize {
			continue
		}
		entries = append(entries, cacheFile{name: name, size: size})
		total += size
	}
	if total+incoming <= s.maxBytes && len(entries)+1 <= s.maxFiles {
		return nil
	}
	// Leave room for the next inserts so steady cache churn does not require
	// sorting every entry for each blob. A large incoming blob still fits.
	byteTarget := max(incoming, s.maxBytes-s.maxBytes/10)
	fileTarget := s.maxFiles - s.maxFiles/10
	for i := range entries {
		info, err := os.Stat(filepath.Join(s.dir, entries[i].name))
		if err != nil {
			return err
		}
		entries[i].used = info.ModTime()
	}
	slices.SortFunc(entries, func(a, b cacheFile) int { return a.used.Compare(b.used) })
	for i, entry := range entries {
		if total+incoming <= byteTarget && len(entries)-i+1 <= fileTarget {
			return nil
		}
		if err := os.Remove(filepath.Join(s.dir, entry.name)); err != nil {
			return err
		}
		total -= entry.size
	}
	return nil
}
