package engineutil

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	contentapi "github.com/containerd/containerd/api/services/content/v1"
	imagesapi "github.com/containerd/containerd/api/services/images/v1"
	leasesapi "github.com/containerd/containerd/api/services/leases/v1"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/content"
	contentproxy "github.com/containerd/containerd/v2/core/content/proxy"
	"github.com/containerd/containerd/v2/core/diff"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/leases"
	leasesproxy "github.com/containerd/containerd/v2/core/leases/proxy"
	runc "github.com/containerd/go-runc"
	"github.com/dagger/dagger/dagql"
	imageexport "github.com/dagger/dagger/engine/engineutil/imageexport"
	serverresolver "github.com/dagger/dagger/engine/server/resolver"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	containerdsnapshot "github.com/dagger/dagger/engine/snapshots/containerd"
	enginetelemetry "github.com/dagger/dagger/engine/telemetry"
	"github.com/dagger/dagger/internal/buildkit/executor/oci"
	bkgw "github.com/dagger/dagger/internal/buildkit/frontend/gateway/client"
	"github.com/dagger/dagger/internal/buildkit/solver/pb"
	"github.com/dagger/dagger/internal/buildkit/util/entitlements"
	"github.com/dagger/dagger/internal/buildkit/util/network"
	"github.com/docker/docker/pkg/idtools"
	"github.com/hashicorp/go-multierror"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/session/git"
	"github.com/dagger/dagger/engine/session/h2c"
	"github.com/dagger/dagger/engine/session/pipe"
	"github.com/dagger/dagger/engine/session/store"
	"github.com/dagger/dagger/engine/session/terminal"
	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/util/gitutil"
)

type SessionCaller interface {
	Conn() *grpc.ClientConn
	Supports(method string) bool
}

// Opts combines server-scoped runtime dependencies with per-client session plumbing.
// Server-scoped fields are initialized once with NewOpts and shallow-copied for each client.
type Opts struct {
	ID               string
	Labels           map[string]string
	Platforms        []ocispecs.Platform
	NetworkProviders map[pb.NetMode]network.Provider
	Snapshotter      bkcache.Snapshotter
	LeaseManager     leases.Manager
	ContentStore     *containerdsnapshot.Store
	Applier          diff.Applier
	Differ           diff.Comparer
	IdentityMapping  *idtools.IdentityMapping

	ExecutorRoot    string
	TelemetryPubSub http.Handler
	SessionHandler  sessionHandler

	Runc                *runc.Runc
	DefaultCgroupParent string
	ProcessMode         oci.ProcessMode
	DNSConfig           *oci.DNSConfig
	ApparmorProfile     string
	SELinux             bool
	Entitlements        entitlements.Set
	// OOMScoreAdj is every exec's OOM score, set so that the kernel kills an
	// exec before the engine when memory runs out.
	OOMScoreAdj int

	// ParallelismSem, if set, limits how many container execs run at once.
	ParallelismSem *semaphore.Weighted

	HostMntNS  *os.File
	CleanMntNS *os.File

	Dialer               *net.Dialer
	GetClientCaller      func(context.Context, string) (SessionCaller, error)
	GetHostServiceCaller func(context.Context, string) (SessionCaller, error)
	GetMainClientCaller  func(context.Context) (SessionCaller, error)
	GetRegistryResolver  func(context.Context) (*serverresolver.Resolver, error)

	Interactive        bool
	InteractiveCommand []string

	// GracefulStop, when set, says how to stop an exec whose request was
	// cancelled. A zero deadline means SIGKILL at once, as without it.
	// Otherwise the exec gets SIGTERM, then SIGKILL at deadline or once force
	// is closed, whichever comes first. done reports that the exec's stop is
	// over.
	GracefulStop func() (deadline time.Time, force <-chan struct{}, done func())

	imageExportWriter *imageexport.Writer
	running           map[string]*execState
	runningMu         *sync.RWMutex
}

// Client is dagger's internal engine utility client
type Client struct {
	*Opts

	closeCtx context.Context
	cancel   context.CancelCauseFunc
	closeMu  sync.RWMutex
}

type sessionHandler interface {
	RegisterNestedClientTransportForExec(ctx context.Context, metadata *engine.ClientMetadata, parentClientID, attachablesClientID string, fromExecHelper bool) (*engine.NestedClientTransport, error)
	RegisterNestedCLITransportForExec(ctx context.Context, metadata *engine.ClientMetadata, parentClientID string) (*engine.NestedClientTransport, error)
	ExpectNestedExecAttachables(sessionID, attachablesClientID string) (fail func(error), done func(), err error)
	ServeHTTPToNestedClient(w http.ResponseWriter, r *http.Request, transport *engine.NestedClientTransport, metadata *engine.ClientMetadata, callerClientID string, inertAttachables bool, moduleContext dagql.AnyObjectResult, functionCall dagql.Typed)
	ServeHTTPToNewSession(w http.ResponseWriter, r *http.Request)
}

func NewOpts(opts Opts) (*Opts, error) {
	imageWriter, err := imageexport.NewWriter(imageexport.WriterOpt{
		Snapshotter:  opts.Snapshotter,
		ContentStore: opts.ContentStore,
		LeaseManager: opts.LeaseManager,
		Applier:      opts.Applier,
		Differ:       opts.Differ,
	})
	if err != nil {
		return nil, fmt.Errorf("create image writer: %w", err)
	}

	opts.imageExportWriter = imageWriter
	opts.running = make(map[string]*execState)
	opts.runningMu = &sync.RWMutex{}
	return &opts, nil
}

func NewClient(ctx context.Context, opts *Opts) (*Client, error) {
	if opts.imageExportWriter == nil {
		imageWriter, err := imageexport.NewWriter(imageexport.WriterOpt{
			Snapshotter:  opts.Snapshotter,
			ContentStore: opts.ContentStore,
			LeaseManager: opts.LeaseManager,
			Applier:      opts.Applier,
			Differ:       opts.Differ,
		})
		if err != nil {
			return nil, fmt.Errorf("create image writer: %w", err)
		}
		opts.imageExportWriter = imageWriter
	}
	if opts.running == nil {
		opts.running = make(map[string]*execState)
	}
	if opts.runningMu == nil {
		opts.runningMu = &sync.RWMutex{}
	}
	if opts.GetHostServiceCaller == nil {
		opts.GetHostServiceCaller = opts.GetClientCaller
	}

	// override the outer cancel, we will manage cancellation ourselves here
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	client := &Client{
		Opts:     opts,
		closeCtx: ctx,
		cancel:   cancel,
	}

	return client, nil
}

func (opts *Opts) Close() error {
	if opts == nil {
		return nil
	}
	var rerr error
	for _, provider := range opts.NetworkProviders {
		if err := provider.Close(); err != nil {
			rerr = multierror.Append(rerr, err)
		}
	}
	return rerr
}

func (c *Client) withClientCloseCancel(ctx context.Context) (context.Context, context.CancelCauseFunc, error) {
	c.closeMu.RLock()
	defer c.closeMu.RUnlock()
	select {
	case <-c.closeCtx.Done():
		return nil, nil, errors.New("client closed")
	default:
	}
	ctx, cancel := context.WithCancelCause(ctx)
	go func() {
		select {
		case <-c.closeCtx.Done():
			cancel(context.Cause(c.closeCtx))
		case <-ctx.Done():
		}
	}()
	return ctx, cancel, nil
}

func (c *Client) NewNetworkNamespace(ctx context.Context, hostname string) (Namespaced, error) {
	return c.newNetNS(ctx, hostname)
}

func RunInNetNS[T any](
	ctx context.Context,
	c *Client,
	ns Namespaced,
	fn func() (T, error),
) (T, error) {
	var zero T
	if c == nil {
		return zero, errors.New("client is nil")
	}
	if ns == nil {
		return zero, errors.New("namespace is nil")
	}

	c.runningMu.RLock()
	runState, ok := c.running[ns.NamespaceID()]
	c.runningMu.RUnlock()
	if !ok {
		return zero, fmt.Errorf("namespace for %s not found in running state", ns.NamespaceID())
	}

	return runInNetNS(ctx, runState, fn)
}

func (c *Client) GetSessionCaller(ctx context.Context) (_ SessionCaller, rerr error) {
	clientMetadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, err
	}

	slog.TraceContext(ctx, "getting session", "clientID", clientMetadata.ClientID)
	defer func() {
		slog.TraceContext(ctx, "got session", "clientID", clientMetadata.ClientID, "err", rerr)
	}()

	caller, err := c.GetClientCaller(ctx, clientMetadata.ClientID)
	if err != nil {
		return nil, err
	}
	if caller == nil {
		return nil, fmt.Errorf("session attachables for client %q not found", clientMetadata.ClientID)
	}
	return caller, nil
}

func (c *Client) ListenHostToContainer(
	ctx context.Context,
	hostListenAddr, proto, upstream string,
) (*h2c.ListenResponse, func() error, error) {
	ctx, cancel, err := c.withClientCloseCancel(ctx)
	if err != nil {
		return nil, nil, err
	}
	ctx, err = enginetelemetry.WithNetworkRecording(ctx)
	if err != nil {
		cancel(fmt.Errorf("listen host to container error: %w", err))
		return nil, nil, fmt.Errorf("create tunnel network recorders: %w", err)
	}

	clientCaller, err := c.GetSessionCaller(ctx)
	if err != nil {
		err = fmt.Errorf("failed to get requester session: %w", err)
		cancel(fmt.Errorf("listen host to container error: %w", err))
		return nil, nil, err
	}

	conn := clientCaller.Conn()

	tunnelClient := h2c.NewTunnelListenerClient(conn)

	listener, err := tunnelClient.Listen(ctx)
	if err != nil {
		err = fmt.Errorf("failed to listen: %w", err)
		cancel(fmt.Errorf("listen host to container error: %w", err))
		return nil, nil, err
	}

	err = listener.Send(&h2c.ListenRequest{
		Addr:       hostListenAddr,
		Protocol:   proto,
		CloseWrite: true,
	})
	if err != nil {
		err = fmt.Errorf("failed to send listen request: %w", err)
		cancel(fmt.Errorf("listen host to container error: %w", err))
		return nil, nil, err
	}

	listenRes, err := listener.Recv()
	if err != nil {
		err = fmt.Errorf("failed to receive listen response: %w", err)
		cancel(fmt.Errorf("listen host to container error: %w", err))
		return nil, nil, err
	}

	conns := map[string]net.Conn{}
	connsL := &sync.Mutex{}
	var sendL sync.Mutex
	closing := false
	send := func(req *h2c.ListenRequest) error {
		sendL.Lock()
		defer sendL.Unlock()
		if closing {
			return nil
		}
		return listener.Send(req)
	}

	wg := new(sync.WaitGroup)
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-ctx.Done()
		// Cancellation must close sockets before waiting for readers or
		// writers: either can be blocked on a peer that stopped making progress.
		connsL.Lock()
		for _, conn := range conns {
			conn.Close()
		}
		clear(conns)
		connsL.Unlock()
	}()
	go func() {
		defer wg.Done()
		defer cancel(errors.New("tunnel receive loop stopped"))
		for {
			res, err := listener.Recv()
			if err != nil {
				if ctx.Err() == nil && !errors.Is(err, io.EOF) {
					slog.WarnContext(ctx, "listener recv err", "err", err)
				}
				return
			}

			connID := res.GetConnId()
			if connID == "" {
				continue
			}

			connsL.Lock()
			conn, found := conns[connID]
			connsL.Unlock()

			if res.GetClose() {
				if found {
					conn.Close()
				}
				continue
			}

			if res.GetCloseWrite() {
				if cw, ok := conn.(interface{ CloseWrite() error }); ok {
					_ = cw.CloseWrite()
				}
				continue
			}

			if !found {
				// Only the initial, empty announcement opens a connection.
				// Data can still arrive after its upstream has closed; it must
				// not resurrect the retired socket.
				if len(res.Data) != 0 {
					continue
				}
				conn, err = c.Dialer.DialContext(ctx, proto, upstream)
				if err != nil {
					slog.WarnContext(ctx, "failed to dial", "proto", proto, "upstream", upstream, "err", err)
					err = send(&h2c.ListenRequest{ConnId: connID, Close: true})
					if err != nil {
						return
					}
					continue
				}

				connsL.Lock()
				if ctx.Err() != nil {
					connsL.Unlock()
					conn.Close()
					return
				}
				conns[connID] = conn
				connsL.Unlock()

				wg.Add(1)
				go func() {
					defer wg.Done()
					defer func() {
						conn.Close()
						connsL.Lock()
						if conns[connID] != conn {
							connsL.Unlock()
							return
						}
						delete(conns, connID)
						connsL.Unlock()

						err := send(&h2c.ListenRequest{ConnId: connID, Close: true})
						if err != nil {
							cancel(fmt.Errorf("send tunnel close: %w", err))
						}
					}()

					sendTunnelData(conn, connID, send, cancel)
				}()
			}

			if res.Data != nil {
				_, err = conn.Write(res.Data)
				if err != nil {
					// The reader retires this socket and notifies the listener.
					// One failed connection must not stop the whole tunnel.
					conn.Close()
				}
			}
		}
	}()

	return listenRes, sync.OnceValue(func() error {
		// EOF tells the host to close its listener. Its reply ends the
		// receive loop only after the port is free. Bound the wait in case
		// either side is blocked writing to an unresponsive peer.
		timer := time.AfterFunc(time.Second, func() {
			cancel(errors.New("timed out closing host listener"))
		})
		defer timer.Stop()
		sendL.Lock()
		closing = true
		_ = listener.CloseSend()
		sendL.Unlock()
		wg.Wait()
		return nil
	}), nil
}

// A read error ends only this connection. A send error breaks the shared stream.
func sendTunnelData(conn net.Conn, connID string, send func(*h2c.ListenRequest) error, cancel context.CancelCauseFunc) {
	data := make([]byte, 32*1024)
	for {
		n, readErr := conn.Read(data)
		if n > 0 {
			if err := send(&h2c.ListenRequest{ConnId: connID, Data: data[:n]}); err != nil {
				cancel(fmt.Errorf("send tunnel data: %w", err))
				return
			}
		}
		if readErr != nil {
			return
		}
	}
}

func (c *Client) GetCredential(ctx context.Context, protocol, host, path string) (*git.CredentialInfo, error) {
	md, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, err
	}
	caller, err := c.GetHostServiceCaller(ctx, md.ClientID)
	if err != nil {
		return nil, fmt.Errorf("failed to get client caller for %q: %w", md.ClientID, err)
	}

	response, err := git.NewGitClient(caller.Conn()).GetCredential(ctx, &git.GitCredentialRequest{
		Protocol: protocol,
		Host:     host,
		Path:     path,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to query credentials: %w", err)
	}

	switch result := response.Result.(type) {
	case *git.GitCredentialResponse_Credential:
		return result.Credential, nil
	case *git.GitCredentialResponse_Error:
		return nil, fmt.Errorf("git credential error: %s", result.Error.Message)
	default:
		return nil, fmt.Errorf("unexpected response type")
	}
}

func (c *Client) GetGitConfig(ctx context.Context, checkoutPath ...string) ([]*git.GitConfigEntry, error) {
	md, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, err
	}
	caller, err := c.GetHostServiceCaller(ctx, md.ClientID)
	if err != nil {
		return nil, fmt.Errorf("failed to get client caller for %q: %w", md.ClientID, err)
	}

	req := &git.GitConfigRequest{}
	if len(checkoutPath) > 0 {
		req.CheckoutPath = checkoutPath[0]
	}
	response, err := git.NewGitClient(caller.Conn()).GetConfig(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("failed to query git config: %w", err)
	}

	switch result := response.Result.(type) {
	case *git.GitConfigResponse_Config:
		return result.Config.Entries, nil
	case *git.GitConfigResponse_Error:
		// Git config is best-effort: it provides url.*.insteadOf mappings
		// but is not required for normal operation. Ignore errors from
		// missing git or failed config retrieval (e.g. broken .git
		// pointers inside containers with mounted worktrees).
		if result.Error.Type == git.NOT_FOUND || result.Error.Type == git.CONFIG_RETRIEVAL_FAILED {
			return []*git.GitConfigEntry{}, nil
		}

		return nil, fmt.Errorf("git config error: %s", result.Error.Message)
	default:
		return nil, fmt.Errorf("unexpected response type")
	}
}

// checkoutStateMethod and packCheckoutMethod are the RPCs' fully qualified
// names, used to detect clients too old to know about them.
const (
	checkoutStateMethod   = "/dagger.git.Git/CheckoutState"
	packCheckoutMethod    = "/dagger.git.Git/PackCheckout"
	packTreesMethod       = "/dagger.git.Git/PackTrees"
	packUncommittedMethod = "/dagger.git.Git/PackUncommitted"
)

// ErrGitPackUnsupported reports that the client cannot pack a checkout with
// its own git: either the client predates the PackCheckout RPC or it has no
// git binary. Callers may degrade to whatever git state the synced tree
// itself carries.
var ErrGitPackUnsupported = errors.New("client cannot pack git checkouts")

// ErrGitCheckoutStateChanged reports that a checkout moved while the engine
// was selecting or receiving its pack. The caller should read its state again
// and retry under the new cache key.
var ErrGitCheckoutStateChanged = errors.New("git checkout state changed")

// ErrGitUncommittedUnsupported reports that the client cannot provide a packed
// working-tree delta. Callers may fall back to syncing the checkout directory.
var ErrGitUncommittedUnsupported = errors.New("client cannot pack git worktrees")

// ErrGitCheckoutMetadataUnsupported reports that the client answers for the
// state of a checkout with its digest alone, because it predates
// CheckoutMetadata or the state is too large for a message. Callers may read the
// state from a pack of the checkout.
var ErrGitCheckoutMetadataUnsupported = errors.New("client cannot describe git checkouts")

// GitCheckoutState asks the client for a digest of a local checkout's current
// git state (HEAD, symbolic HEAD, branch and tag refs), resolved by the
// client's own git so every checkout layout works. The digest changes exactly
// when the checkout's refs move, making it the cache key for PackGitCheckout.
//
// A checkout that is not a git repository reports gitutil.ErrGitNoRepo.
func (c *Client) GitCheckoutState(ctx context.Context, checkoutPath string) (string, error) {
	dagql.MarkHostRead(ctx)
	response, err := c.gitCheckoutState(ctx, &git.CheckoutStateRequest{CheckoutPath: checkoutPath})
	if err != nil {
		return "", err
	}
	return response.GetStateDigest(), nil
}

// GitCheckoutMetadata asks the client for the git state of a local checkout that
// stateDigest, from GitCheckoutState, is the digest of: its HEAD, refs and
// remotes, without a pack of its objects. It reports ErrGitCheckoutStateChanged
// when the checkout has moved since, and ErrGitCheckoutMetadataUnsupported when
// the client only answers with the digest.
func (c *Client) GitCheckoutMetadata(ctx context.Context, checkoutPath, stateDigest string) (*git.CheckoutMetadata, error) {
	response, err := c.gitCheckoutState(ctx, &git.CheckoutStateRequest{
		CheckoutPath:        checkoutPath,
		WithMetadata:        true,
		ExpectedStateDigest: stateDigest,
	})
	if err != nil {
		return nil, err
	}
	if response.Metadata == nil {
		return nil, ErrGitCheckoutMetadataUnsupported
	}
	return response.Metadata, nil
}

func (c *Client) gitCheckoutState(ctx context.Context, req *git.CheckoutStateRequest) (*git.CheckoutStateResponse, error) {
	md, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, err
	}
	caller, err := c.GetHostServiceCaller(ctx, md.ClientID)
	if err != nil {
		return nil, fmt.Errorf("failed to get client caller for %q: %w", md.ClientID, err)
	}
	if !caller.Supports(checkoutStateMethod) {
		return nil, ErrGitPackUnsupported
	}

	response, err := git.NewGitClient(caller.Conn()).CheckoutState(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("failed to query git checkout state: %w", err)
	}
	if err := checkoutStateError(response); err != nil {
		return nil, err
	}
	return response, nil
}

// checkoutStateError is the error that a client's response reports.
func checkoutStateError(response *git.CheckoutStateResponse) error {
	switch result := response.Result.(type) {
	case *git.CheckoutStateResponse_StateDigest:
		return nil
	case *git.CheckoutStateResponse_Error:
		switch result.Error.Type {
		case git.NOT_A_REPO:
			return fmt.Errorf("%s: %w", result.Error.Message, gitutil.ErrGitNoRepo)
		case git.NOT_FOUND:
			return fmt.Errorf("%s: %w", result.Error.Message, ErrGitPackUnsupported)
		case git.CHECKOUT_STATE_MISMATCH:
			return fmt.Errorf("%s: %w", result.Error.Message, ErrGitCheckoutStateChanged)
		default:
			return errors.New(result.Error.Message)
		}
	default:
		return fmt.Errorf("unexpected response type")
	}
}

// GitCheckoutPack is a client checkout's repository, packed by the client's
// own git: a bundle of HEAD plus all branches and tags, with the metadata
// needed to reconstruct a standalone repository from it. A repository with no
// commits yet (unborn HEAD) has an empty HeadSHA and no BundlePath. The caller
// must call Close to release the owned bundle file.
//
// A pack RelativeToHaves leaves out every object reachable from the haves the
// request named, and has no BundlePath when that leaves nothing; Refs then
// lists the checkout's branch and tag refs, since the bundle may not carry
// them all.
//
// Shallow lists the commits at which the history of a shallow clone is cut:
// the bundle holds none of their parents. The pack of a shallow checkout is
// never relative to haves.
type GitCheckoutPack struct {
	HeadSHA           string
	HeadRef           string
	ObjectFormat      string
	StateDigest       string
	BundlePath        string
	Remotes           []*git.CheckoutRemote
	UpstreamRemote    string
	HasRemoteMetadata bool
	RelativeToHaves   bool
	Refs              []*git.CheckoutRef
	Shallow           []string
}

// Close releases the checkout bundle owned by pack.
func (pack *GitCheckoutPack) Close() error {
	if pack == nil || pack.BundlePath == "" {
		return nil
	}
	err := os.Remove(pack.BundlePath)
	pack.BundlePath = ""
	return err
}

// PackGitCheckout asks the client to pack a local checkout's repository with
// its own git. See GitCheckoutPack. haves are the ref targets of a
// reconstruction the caller already holds, which the pack may be relative to;
// a client that predates them sends a complete pack. A checkout that is not a
// git repository reports gitutil.ErrGitNoRepo.
//
// A checkout in another state than expectedStateDigest reports
// ErrGitCheckoutStateChanged. With earlier, the client's answer from
// GitCheckoutMetadata for the expected state, the client packs the checkout as it
// was then, whole, and that error means that its repository can't tell anymore.
func (c *Client) PackGitCheckout(ctx context.Context, checkoutPath, expectedStateDigest string, haves []string, earlier *git.CheckoutMetadata) (*GitCheckoutPack, error) {
	md, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, err
	}
	caller, err := c.GetHostServiceCaller(ctx, md.ClientID)
	if err != nil {
		return nil, fmt.Errorf("failed to get client caller for %q: %w", md.ClientID, err)
	}
	if !caller.Supports(packCheckoutMethod) {
		return nil, ErrGitPackUnsupported
	}

	req := &git.PackCheckoutRequest{CheckoutPath: checkoutPath, ExpectedStateDigest: expectedStateDigest, HaveShas: haves}
	if earlier != nil {
		if earlier.StateDigest != expectedStateDigest {
			return nil, fmt.Errorf("pack git checkout: described state %s is not the expected %s", earlier.StateDigest, expectedStateDigest)
		}
		req = git.EarlierCheckoutRequest(checkoutPath, earlier)
	}
	stream, err := git.NewGitClient(caller.Conn()).PackCheckout(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("failed to open pack stream: %w", err)
	}

	return receiveGitCheckoutPack(stream, expectedStateDigest)
}

// PackGitTrees asks the client to pack the trees of its checkout's HEAD and of
// the named commits, without any history. The pack's BundlePath is a raw pack
// of exactly those commits with their trees and blobs, none of their parents.
// The rest of the metadata is the checkout's own: HeadSHA, HeadRef and
// StateDigest, the commits at which its history is cut when it is a shallow
// clone (Shallow, sorted), and its tags (Refs). The two stand for the history
// the pack leaves out, which only the client can say. The client fetches what a
// partial clone lacks from its promisor remote, in one request.
//
// A client that predates the call, or has no git, reports
// ErrGitPackUnsupported. The caller must close the pack.
func (c *Client) PackGitTrees(ctx context.Context, checkoutPath, expectedStateDigest string, commits []string) (*GitCheckoutPack, error) {
	md, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, err
	}
	caller, err := c.GetHostServiceCaller(ctx, md.ClientID)
	if err != nil {
		return nil, fmt.Errorf("failed to get client caller for %q: %w", md.ClientID, err)
	}
	if !caller.Supports(packTreesMethod) {
		return nil, ErrGitPackUnsupported
	}

	stream, err := git.NewGitClient(caller.Conn()).PackTrees(ctx, &git.PackTreesRequest{
		CheckoutPath:        checkoutPath,
		ExpectedStateDigest: expectedStateDigest,
		CommitShas:          commits,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to open trees pack stream: %w", err)
	}
	pack, err := receiveGitCheckoutPack(stream, expectedStateDigest)
	if err != nil {
		return nil, err
	}
	if err := checkGitTreesPack(pack); err != nil {
		return nil, errors.Join(err, pack.Close())
	}
	return pack, nil
}

// checkGitTreesPack reports whether the metadata of pack says it is a plain
// pack of the trees of HEAD and of the commits asked for: no earlier state to
// build on, and no refs but the checkout's tags. It does not read the pack, so
// it cannot tell whether the pack holds objects beyond those commits; the
// receiver's closure check (reconstructGitTreesDir) shows only that what it
// needs is there.
func checkGitTreesPack(pack *GitCheckoutPack) error {
	switch {
	case pack.HeadSHA == "" || pack.BundlePath == "":
		return fmt.Errorf("trees pack has no commits")
	case pack.RelativeToHaves:
		return fmt.Errorf("trees pack is not a plain pack of trees")
	}
	for _, ref := range pack.Refs {
		if !strings.HasPrefix(ref.Name, "refs/tags/") {
			return fmt.Errorf("trees pack lists %q, which is not a tag", ref.Name)
		}
	}
	return nil
}

// gitCheckoutPackStream is the stream of messages a checkout pack arrives in:
// one metadata message, then the pack in chunks.
type gitCheckoutPackStream interface {
	Recv() (*git.PackCheckoutResponse, error)
}

// receiveGitCheckoutPack receives a whole checkout pack from stream, spooling
// the bundle to an owned file. It fails with ErrGitCheckoutStateChanged when
// the pack is of another state than expectedStateDigest.
func receiveGitCheckoutPack(stream gitCheckoutPackStream, expectedStateDigest string) (_ *GitCheckoutPack, rerr error) {
	var (
		pack  *GitCheckoutPack
		spool *gitPackSpool
	)
	defer func() {
		if rerr != nil && spool != nil {
			_ = spool.remove()
		}
	}()
	for {
		resp, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("failed to receive checkout pack: %w", err)
		}
		switch msg := resp.Msg.(type) {
		case *git.PackCheckoutResponse_Metadata:
			if pack != nil {
				return nil, fmt.Errorf("received more than one pack metadata message")
			}
			pack, err = gitCheckoutPackFromMetadata(msg.Metadata)
			if err != nil {
				return nil, err
			}
		case *git.PackCheckoutResponse_Chunk:
			if pack == nil {
				return nil, fmt.Errorf("received bundle data before pack metadata")
			}
			if spool == nil {
				spool, err = newGitPackSpool("dagger-checkout-pack-*", git.MaxGitPackBytes)
				if err != nil {
					return nil, fmt.Errorf("create checkout pack spool: %w", err)
				}
			}
			if err := spool.write(msg.Chunk); err != nil {
				return nil, fmt.Errorf("receive checkout pack: %w", err)
			}
		}
	}
	if pack == nil {
		return nil, fmt.Errorf("missing pack metadata message")
	}
	if pack.StateDigest == "" {
		return nil, fmt.Errorf("checkout pack is missing its state digest")
	}
	if expectedStateDigest != "" && pack.StateDigest != expectedStateDigest {
		return nil, fmt.Errorf("checkout pack state %s does not match expected %s: %w", pack.StateDigest, expectedStateDigest, ErrGitCheckoutStateChanged)
	}
	if pack.HeadSHA != "" && !pack.RelativeToHaves && (spool == nil || spool.size == 0) {
		return nil, fmt.Errorf("missing bundle for checkout at %s", pack.HeadSHA)
	}
	if spool != nil {
		path, err := spool.finish()
		if err != nil {
			return nil, fmt.Errorf("finish checkout pack spool: %w", err)
		}
		pack.BundlePath = path
	}
	return pack, nil
}

// gitCheckoutPackFromMetadata is the pack a client's metadata message
// describes, or the error it reports.
func gitCheckoutPackFromMetadata(md *git.PackCheckoutMetadata) (*GitCheckoutPack, error) {
	if errInfo := md.GetError(); errInfo != nil {
		switch errInfo.Type {
		case git.NOT_A_REPO:
			return nil, fmt.Errorf("%s: %w", errInfo.Message, gitutil.ErrGitNoRepo)
		case git.NOT_FOUND:
			return nil, fmt.Errorf("%s: %w", errInfo.Message, ErrGitPackUnsupported)
		case git.CHECKOUT_STATE_MISMATCH:
			return nil, fmt.Errorf("%s: %w", errInfo.Message, ErrGitCheckoutStateChanged)
		default:
			return nil, errors.New(errInfo.Message)
		}
	}
	return &GitCheckoutPack{
		HeadSHA:           md.HeadSha,
		HeadRef:           md.HeadRef,
		ObjectFormat:      md.ObjectFormat,
		StateDigest:       md.StateDigest,
		Remotes:           md.Remotes,
		UpstreamRemote:    md.UpstreamRemote,
		HasRemoteMetadata: md.HasRemoteMetadata,
		RelativeToHaves:   md.RelativeToHaves,
		Refs:              md.Refs,
		Shallow:           md.Shallow,
	}, nil
}

// GitUncommittedPack is a checkout's git-visible working-tree delta relative to
// HeadSHA. PatchPath names an owned binary git patch. NestedRepositories are
// omitted from the patch but retain their boundaries when it is materialized
// engine-side. The caller must call Close to release the patch file.
type GitUncommittedPack struct {
	HeadSHA            string
	NestedRepositories []string
	PatchPath          string
}

// Close releases the uncommitted patch owned by pack.
func (pack *GitUncommittedPack) Close() error {
	if pack == nil || pack.PatchPath == "" {
		return nil
	}
	err := os.Remove(pack.PatchPath)
	pack.PatchPath = ""
	return err
}

// PackGitUncommitted asks the client to stream the working-tree delta relative to
// expectedHeadSHA. Older clients and checkout states without a canonical HEAD
// report ErrGitUncommittedUnsupported so callers can retain the directory-sync
// fallback.
func (c *Client) PackGitUncommitted(ctx context.Context, checkoutPath, expectedHeadSHA string) (_ *GitUncommittedPack, rerr error) {
	dagql.MarkHostRead(ctx)
	md, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, err
	}
	caller, err := c.GetHostServiceCaller(ctx, md.ClientID)
	if err != nil {
		return nil, fmt.Errorf("failed to get client caller for %q: %w", md.ClientID, err)
	}
	if !caller.Supports(packUncommittedMethod) {
		return nil, ErrGitUncommittedUnsupported
	}

	stream, err := git.NewGitClient(caller.Conn()).PackUncommitted(ctx, &git.PackUncommittedRequest{
		CheckoutPath:    checkoutPath,
		ExpectedHeadSha: expectedHeadSHA,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to open uncommitted pack stream: %w", err)
	}

	var (
		pack  *GitUncommittedPack
		spool *gitPackSpool
	)
	defer func() {
		if rerr != nil && spool != nil {
			_ = spool.remove()
		}
	}()
	for {
		resp, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("failed to receive uncommitted pack: %w", err)
		}
		switch msg := resp.Msg.(type) {
		case *git.PackUncommittedResponse_Metadata:
			if pack != nil {
				return nil, fmt.Errorf("received more than one uncommitted metadata message")
			}
			if errInfo := msg.Metadata.GetError(); errInfo != nil {
				switch errInfo.Type {
				case git.NOT_A_REPO:
					return nil, fmt.Errorf("%s: %w", errInfo.Message, gitutil.ErrGitNoRepo)
				case git.NOT_FOUND, git.UNCOMMITTED_UNSUPPORTED:
					return nil, fmt.Errorf("%s: %w", errInfo.Message, ErrGitUncommittedUnsupported)
				default:
					return nil, errors.New(errInfo.Message)
				}
			}
			pack = &GitUncommittedPack{
				HeadSHA:            msg.Metadata.HeadSha,
				NestedRepositories: append([]string(nil), msg.Metadata.NestedRepositories...),
			}
		case *git.PackUncommittedResponse_Chunk:
			if pack == nil {
				return nil, fmt.Errorf("received uncommitted patch before metadata")
			}
			if spool == nil {
				spool, err = newGitPackSpool("dagger-uncommitted-pack-*", git.MaxGitPackBytes)
				if err != nil {
					return nil, fmt.Errorf("create uncommitted pack spool: %w", err)
				}
			}
			if err := spool.write(msg.Chunk); err != nil {
				return nil, fmt.Errorf("receive uncommitted pack: %w", err)
			}
		}
	}
	if pack == nil {
		return nil, fmt.Errorf("missing uncommitted pack metadata message")
	}
	if pack.HeadSHA != expectedHeadSHA {
		return nil, fmt.Errorf("uncommitted pack HEAD %s does not match expected %s", pack.HeadSHA, expectedHeadSHA)
	}
	if spool != nil {
		pack.PatchPath, err = spool.finish()
		if err != nil {
			return nil, fmt.Errorf("finish uncommitted pack spool: %w", err)
		}
	}
	return pack, nil
}

type gitPackSpool struct {
	file  *os.File
	path  string
	size  int64
	limit int64
}

func newGitPackSpool(pattern string, limit int64) (*gitPackSpool, error) {
	file, err := os.CreateTemp("", pattern)
	if err != nil {
		return nil, err
	}
	return &gitPackSpool{
		file:  file,
		path:  file.Name(),
		limit: limit,
	}, nil
}

func (spool *gitPackSpool) write(chunk []byte) error {
	if int64(len(chunk)) > spool.limit-spool.size {
		return fmt.Errorf("git pack exceeds limit %d", spool.limit)
	}
	n, err := spool.file.Write(chunk)
	spool.size += int64(n)
	if err != nil {
		return err
	}
	if n != len(chunk) {
		return io.ErrShortWrite
	}
	return nil
}

func (spool *gitPackSpool) finish() (string, error) {
	if spool.file == nil {
		return spool.path, nil
	}
	if err := spool.file.Close(); err != nil {
		return "", err
	}
	spool.file = nil
	return spool.path, nil
}

func (spool *gitPackSpool) remove() error {
	if spool.file != nil {
		_ = spool.file.Close()
		spool.file = nil
	}
	if spool.path == "" {
		return nil
	}
	err := os.Remove(spool.path)
	spool.path = ""
	return err
}

type TerminalClient struct {
	Stdin    io.ReadCloser
	Stdout   io.WriteCloser
	Stderr   io.WriteCloser
	ResizeCh chan bkgw.WinSize
	ErrCh    chan error
	Close    func(exitCode int) error
}

func (c *Client) OpenTerminal(
	ctx context.Context,
) (*TerminalClient, error) {
	caller, err := c.GetMainClientCaller(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get main client caller: %w", err)
	}
	terminalClient := terminal.NewTerminalClient(caller.Conn())

	term, err := terminalClient.Session(ctx)
	if err != nil {
		// NOTE: confusingly, this starting a stream doesn't actually wait for
		// the response, so the above call can succeed even if the client
		// terminal startup fails immediately
		return nil, fmt.Errorf("failed to open terminal: %w", err)
	}
	return newTerminalClient(ctx, term)
}

// terminalCloseTimeout bounds how long closing a terminal waits for the client
// to process the rest of the session. A variable so tests can shorten it.
var terminalCloseTimeout = 5 * time.Second

func newTerminalClient(ctx context.Context, term terminal.Terminal_SessionClient) (*TerminalClient, error) {
	var (
		stdoutR, stdoutW = io.Pipe()
		stderrR, stderrW = io.Pipe()
		stdinR, stdinW   = io.Pipe()
	)

	// A gRPC stream must not be sent on from several goroutines at once, and
	// the output forwarders and Close all send.
	var sendMu sync.Mutex
	send := func(req *terminal.SessionRequest) error {
		sendMu.Lock()
		defer sendMu.Unlock()
		return term.Send(req)
	}

	forwardFD := func(r io.ReadCloser, fn func([]byte) *terminal.SessionRequest) error {
		defer r.Close()
		b := make([]byte, 2048)
		for {
			n, err := r.Read(b)
			if err != nil {
				if errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe) {
					return nil
				}
				return fmt.Errorf("error reading fd: %w", err)
			}

			if err := send(fn(b[:n])); err != nil {
				return fmt.Errorf("error forwarding fd: %w", err)
			}
		}
	}

	var forwarders sync.WaitGroup
	forwarders.Add(2)
	go func() {
		defer forwarders.Done()
		forwardFD(stdoutR, func(stdout []byte) *terminal.SessionRequest {
			return &terminal.SessionRequest{
				Msg: &terminal.SessionRequest_Stdout{Stdout: stdout},
			}
		})
	}()
	go func() {
		defer forwarders.Done()
		forwardFD(stderrR, func(stderr []byte) *terminal.SessionRequest {
			return &terminal.SessionRequest{
				Msg: &terminal.SessionRequest_Stderr{Stderr: stderr},
			}
		})
	}()

	resizeCh := make(chan bkgw.WinSize, 1)

	// make sure we can handle *one* message before we start
	// we need to do this, so we don't end up returning an invalid terminal
	res, err := term.Recv()
	if err != nil {
		return nil, fmt.Errorf("failed to open terminal: %w", err)
	}

	switch msg := res.GetMsg().(type) {
	case *terminal.SessionResponse_Ready:
	case *terminal.SessionResponse_Resize:
		// FIXME: only here to handle the first message from olde clients that
		// don't sent a ready message
		resizeCh <- bkgw.WinSize{
			Rows: uint32(msg.Resize.Height),
			Cols: uint32(msg.Resize.Width),
		}
	default:
	}

	errCh := make(chan error, 1)
	recvDone := make(chan struct{})
	closing := make(chan struct{})
	go func() {
		defer close(recvDone)
		defer stdinW.Close()
		stdinDone := false
		defer close(errCh)
		defer close(resizeCh)
		for {
			res, err := term.Recv()
			if err != nil {
				if !errors.Is(err, io.EOF) {
					slog.WarnContext(ctx, "terminal recv err", "err", err)
					errCh <- err
				}
				return
			}
			switch msg := res.GetMsg().(type) {
			case *terminal.SessionResponse_Stdin:
				if stdinDone {
					break
				}
				if _, err := stdinW.Write(msg.Stdin); err != nil {
					// Stop forwarding input but keep receiving: the session
					// is over only when the client ends it. A closed pipe
					// just means the process no longer reads its input.
					stdinDone = true
					if !errors.Is(err, io.ErrClosedPipe) {
						slog.WarnContext(ctx, "failed to write stdin", "err", err)
						select {
						case errCh <- err:
						default:
						}
					}
				}
			case *terminal.SessionResponse_Resize:
				select {
				case resizeCh <- bkgw.WinSize{
					Rows: uint32(msg.Resize.Height),
					Cols: uint32(msg.Resize.Width),
				}:
				case <-closing:
					// nothing reads resizes once the session is closing
				}
			default:
			}
		}
	}()

	return &TerminalClient{
		Stdin:    stdinR,
		Stdout:   stdoutW,
		Stderr:   stderrW,
		ErrCh:    errCh,
		ResizeCh: resizeCh,
		Close: onceValueWithArg(func(exitCode int) error {
			close(closing)
			// Unblock a pending input write, so receiving the rest of the
			// session can't stall on input nothing reads anymore.
			stdinR.Close()

			// The client stops reading at the exit message, so send all
			// output first.
			stdoutW.Close()
			stderrW.Close()
			forwarders.Wait()

			err := send(&terminal.SessionRequest{
				Msg: &terminal.SessionRequest_Exit{Exit: int32(exitCode)},
			})
			term.CloseSend()
			if err != nil {
				return fmt.Errorf("failed to close terminal: %w", err)
			}
			// Sending only queues the output and the exit message. Wait for
			// the client to process them and end the session: as soon as this
			// returns, the terminal call can complete, and a client that sees
			// it complete shuts down and drops the session's unread messages.
			select {
			case <-recvDone:
			case <-time.After(terminalCloseTimeout):
				slog.WarnContext(ctx, "terminal client did not end the session", "timeout", terminalCloseTimeout)
			}
			return nil
		}),
	}, nil
}

func (c *Client) OpenPipe(
	ctx context.Context,
) (io.ReadWriteCloser, error) {
	caller, err := c.GetMainClientCaller(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get main client caller: %w", err)
	}

	// grpc service client
	pipeIOClient, err := pipe.NewPipeClient(caller.Conn()).IO(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to open pipe: %w", err)
	}
	// io.ReadWriter wrapper
	return &pipe.PipeIO{GRPC: pipeIOClient}, nil
}

func (c *Client) WriteImage(
	ctx context.Context,
	name string,
) (*ImageWriter, error) {
	md, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, err
	}
	caller, err := c.GetHostServiceCaller(ctx, md.ClientID)
	if err != nil {
		return nil, fmt.Errorf("failed to get client caller: %w", err)
	}

	if callerSupports(caller, &contentapi.Content_ServiceDesc) {
		return &ImageWriter{
			ContentStore: contentproxy.NewContentStore(contentapi.NewContentClient(caller.Conn())),
			ImagesStore:  containerd.NewImageStoreFromClient(imagesapi.NewImagesClient(caller.Conn())),
			LeaseManager: leasesproxy.NewLeaseManager(leasesapi.NewLeasesClient(caller.Conn())),
		}, nil
	}

	if callerSupports(caller, &store.BasicStore_serviceDesc) {
		loadClient := store.NewBasicStoreClient(caller.Conn())
		ctx = metadata.AppendToOutgoingContext(ctx, store.ImageTagKey, name)
		tarballWriter, err := loadClient.WriteTarball(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to open tarball pipe: %w", err)
		}
		return &ImageWriter{
			Tarball: &store.TarballWriter{
				SendF: tarballWriter.Send,
				CloseF: func() error {
					_, err := tarballWriter.CloseAndRecv()
					return err
				},
			},
		}, nil
	}

	return nil, fmt.Errorf("client has no supported api for loading image")
}

func (c *Client) ReadImage(
	ctx context.Context,
	name string,
) (*ImageReader, error) {
	dagql.MarkHostRead(ctx)
	md, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, err
	}
	caller, err := c.GetHostServiceCaller(ctx, md.ClientID)
	if err != nil {
		return nil, fmt.Errorf("failed to get client caller: %w", err)
	}

	if callerSupports(caller, &contentapi.Content_ServiceDesc) {
		return &ImageReader{
			ContentStore: contentproxy.NewContentStore(contentapi.NewContentClient(caller.Conn())),
			ImagesStore:  containerd.NewImageStoreFromClient(imagesapi.NewImagesClient(caller.Conn())),
			LeaseManager: leasesproxy.NewLeaseManager(leasesapi.NewLeasesClient(caller.Conn())),
		}, nil
	}

	if callerSupports(caller, &store.BasicStore_serviceDesc) {
		loadClient := store.NewBasicStoreClient(caller.Conn())
		ctx = metadata.AppendToOutgoingContext(ctx, store.ImageTagKey, name)
		tarballReader, err := loadClient.ReadTarball(ctx, &emptypb.Empty{})
		if err != nil {
			return nil, fmt.Errorf("failed to open tarball pipe: %w", err)
		}
		return &ImageReader{
			Tarball: &store.TarballReader{
				ReadF:  tarballReader.Recv,
				CloseF: tarballReader.CloseSend,
			},
		}, nil
	}

	return nil, fmt.Errorf("client has no supported api for loading image")
}

func callerSupports(caller SessionCaller, desc *grpc.ServiceDesc) bool {
	for _, method := range desc.Methods {
		if !caller.Supports(fmt.Sprintf("/%s/%s", desc.ServiceName, method.MethodName)) {
			return false
		}
	}
	for _, stream := range desc.Streams {
		if !caller.Supports(fmt.Sprintf("/%s/%s", desc.ServiceName, stream.StreamName)) {
			return false
		}
	}
	return true
}

type ImageWriter struct {
	Tarball io.WriteCloser

	ContentStore content.Store
	ImagesStore  images.Store
	LeaseManager leases.Manager
}

type ImageReader struct {
	Tarball io.ReadCloser

	ContentStore content.Store
	ImagesStore  images.Store
	LeaseManager leases.Manager
}

// like sync.OnceValue but accepts an arg
func onceValueWithArg[A any, R any](f func(A) R) func(A) R {
	var (
		once   sync.Once
		valid  bool
		p      any
		result R
	)
	g := func(a A) {
		defer func() {
			p = recover()
			if !valid {
				panic(p)
			}
		}()
		result = f(a)
		valid = true
	}
	return func(a A) R {
		once.Do(func() {
			g(a)
		})
		if !valid {
			panic(p)
		}
		return result
	}
}

func withOutgoingContext(ctx context.Context) context.Context {
	md, ok := metadata.FromIncomingContext(ctx)
	if ok {
		ctx = metadata.NewOutgoingContext(ctx, md)
	}
	return ctx
}
