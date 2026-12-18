package mac

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	dagtel "github.com/dagger/otel-go"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func actionStateHash(parts ...string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(parts, "\x00"))))
}

func (p *Provider) actionStateScope(m machine) string {
	if !m.supportsActionCapture(p.host) || p.host == "" {
		return ""
	}
	catalog, err := openActionStateCatalog(m.Provider)
	if err != nil {
		return ""
	}
	storeID, err := catalog.actionStateStoreID()
	if err != nil {
		return ""
	}
	hostname, err := os.Hostname()
	if err != nil {
		return ""
	}
	return actionStateHash(p.host, hostname, strconv.Itoa(os.Geteuid()), m.Provider, string(catalog), storeID)
}

func (c snapshotCatalog) actionStateStoreID() (string, error) {
	const name = "scope-id"
	id, err := readBootstrapFile(string(c), name)
	if errors.Is(err, fs.ErrNotExist) {
		file, err := os.CreateTemp(string(c), "pending-scope-")
		if err != nil {
			return "", err
		}
		defer os.Remove(file.Name())
		if _, err := file.WriteString(rand.Text()); err != nil {
			return "", errors.Join(err, file.Close())
		}
		if err := errors.Join(file.Sync(), file.Close()); err != nil {
			return "", err
		}
		// Leave the first complete ID in place when clients resolve in parallel.
		if err := os.Link(file.Name(), filepath.Join(string(c), name)); err != nil && !errors.Is(err, fs.ErrExist) {
			return "", err
		}
		id, err = readBootstrapFile(string(c), name)
		if err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	}
	if !affinityID.MatchString(id) {
		return "", errors.New("invalid Mac action state catalog scope")
	}
	return id, nil
}

func (p *Provider) PinActionState(ctx context.Context, r *ActionStatePinRequest) (_ *ActionStatePinResponse, rerr error) {
	ctx, span := p.startRPC(ctx, "Pin Mac action state", dagtel.Internal())
	defer endSpan(span, &rerr)
	ctx, done, err := p.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	if r.GetEnvironment() == "" || !r.Root && r.State == "" {
		return nil, status.Error(codes.InvalidArgument, "specify a Mac environment and an action state or root access")
	}
	p.mu.Lock()
	m, ok := p.cacheMachines[r.Environment]
	p.mu.Unlock()
	if !ok {
		return nil, status.Error(codes.FailedPrecondition, "unknown Mac cache environment")
	}
	if r.Root && !m.allowsPrivateRoot() {
		return nil, actionRootDenied()
	}
	if r.State == "" {
		return &ActionStatePinResponse{}, nil
	}
	_, lock, err := lockCapturedActionState(ctx, m, r.Environment, r.State, true)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		_ = lock.Close()
		return nil, status.FromContextError(err).Err()
	}
	p.mu.Lock()
	_, pinned := p.actionStatePins[lock.Path()]
	if !pinned {
		p.actionStatePins[lock.Path()] = lock
	}
	p.mu.Unlock()
	if pinned {
		if err := lock.Close(); err != nil {
			return nil, err
		}
	}
	return &ActionStatePinResponse{}, nil
}
