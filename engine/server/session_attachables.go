package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/containerd/containerd/v2/defaults"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"

	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/engineutil"
	"github.com/dagger/dagger/engine/slog"
	enginetel "github.com/dagger/dagger/engine/telemetry"
)

type sessionAttachableManager struct {
	mu      sync.Mutex
	callers map[string]*sessionAttachableCaller
	waiters map[string][]chan struct{}
	// expected holds the clients whose attachables a running nested exec's
	// session helper will register. A non-nil error means it will not
	// register (any more). An exec's entry goes when the exec ends: waits
	// that know their attachables come from an exec's helper treat a missing
	// entry as the exec having ended (see Wait).
	expected map[string]*expectedAttachables
	// healthInterval is how often the engine checks that registered
	// attachables still answer.
	healthInterval time.Duration
	// registered holds every client ID that has registered attachables. A
	// registered client without an active caller has left, so lookups for it
	// fail at once instead of waiting.
	registered map[string]struct{}
}

type expectedAttachables struct {
	err error
}

// errExecEnded fails waits for a nested exec's attachables once the exec is
// over.
var errExecEnded = errors.New("the exec ended before its Dagger session helper connected")

// errHealthChecksFailed is why the engine closes a client's attachables
// connection when they fail its health checks.
var errHealthChecksFailed = errors.New("its health checks failed twice")

type sessionAttachableCaller struct {
	ctx       context.Context
	cancel    context.CancelCauseFunc
	conn      *grpc.ClientConn
	supported map[string]struct{}
	services  map[string]struct{}
}

func newSessionAttachableManager() *sessionAttachableManager {
	return &sessionAttachableManager{
		callers:        map[string]*sessionAttachableCaller{},
		waiters:        map[string][]chan struct{}{},
		expected:       map[string]*expectedAttachables{},
		registered:     map[string]struct{}{},
		healthInterval: 5 * time.Second,
	}
}

func (m *sessionAttachableManager) Register(ctx context.Context, clientID string, conn net.Conn, methodURLs []string) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(context.Canceled)

	// A nested exec's session helper exits once the engine closes its
	// connection, and /.init then reports only that it exited, with status 0.
	// Waits get why the engine closed it instead, kept before the connection
	// closes so that the helper's report can't come first.
	ctx, cc, err := attachableClientConn(ctx, conn, m.healthInterval, func(cause error) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if exp := m.expected[clientID]; exp != nil && exp.err == nil {
			exp.err = fmt.Errorf("the engine closed its connection to the Dagger session helper in this container: %w", cause)
		}
	})
	if err != nil {
		return err
	}

	caller := &sessionAttachableCaller{
		ctx:       ctx,
		cancel:    cancel,
		conn:      cc,
		supported: map[string]struct{}{},
		services:  map[string]struct{}{},
	}
	for _, methodURL := range methodURLs {
		methodURL = strings.ToLower(methodURL)
		caller.supported[methodURL] = struct{}{}
		// method URLs are "/<service>/<method>"
		if service, _, ok := strings.Cut(strings.TrimPrefix(methodURL, "/"), "/"); ok {
			caller.services[service] = struct{}{}
		}
	}

	m.mu.Lock()
	if existing, ok := m.callers[clientID]; ok && existing.active() {
		m.mu.Unlock()
		return fmt.Errorf("session attachables for client %q already exist", clientID)
	}
	m.callers[clientID] = caller
	m.registered[clientID] = struct{}{}
	m.wakeWaitersLocked(clientID)
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		if m.callers[clientID] == caller {
			delete(m.callers, clientID)
			m.wakeWaitersLocked(clientID)
		}
		m.mu.Unlock()
	}()

	<-caller.ctx.Done()
	conn.Close()
	return nil
}

// Close ends the attachables connection of clientID, if one is open, once it
// has told the client why.
func (m *sessionAttachableManager) Close(ctx context.Context, clientID string, cause error) {
	m.mu.Lock()
	caller := m.callers[clientID]
	m.mu.Unlock()
	if caller != nil {
		caller.tellClosing(ctx, cause.Error())
		caller.cancel(cause)
	}
}

// TellClosing tells every client with open attachables why the engine is
// about to close them.
func (m *sessionAttachableManager) TellClosing(ctx context.Context, reason string) {
	m.mu.Lock()
	callers := slices.Collect(maps.Values(m.callers))
	m.mu.Unlock()
	var wg sync.WaitGroup
	for _, caller := range callers {
		wg.Go(func() { caller.tellClosing(ctx, reason) })
	}
	wg.Wait()
}

func (m *sessionAttachableManager) Lookup(clientID string) (engineutil.SessionCaller, bool) {
	caller := m.lookup(clientID)
	if caller == nil {
		return nil, false
	}
	return caller, true
}

func (m *sessionAttachableManager) lookup(clientID string) *sessionAttachableCaller {
	m.mu.Lock()
	defer m.mu.Unlock()

	caller, ok := m.callers[clientID]
	if !ok || !caller.active() {
		return nil
	}
	return caller
}

// Expect marks clientID's attachables as coming from a nested exec's session
// helper, which starts alongside the exec's command rather than before it.
// fail records that the helper will not register them; done records that the
// exec has ended, and forgets clientID. Either wakes current waits with the
// error, and makes later ones fail at once.
func (m *sessionAttachableManager) Expect(clientID string) (fail func(error), done func()) {
	m.mu.Lock()
	exp := &expectedAttachables{}
	m.expected[clientID] = exp
	m.mu.Unlock()
	failLocked := func(err error) {
		if exp.err == nil {
			exp.err = err
			m.wakeWaitersLocked(clientID)
		}
	}
	fail = func(err error) {
		m.mu.Lock()
		defer m.mu.Unlock()
		failLocked(err)
	}
	done = func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		failLocked(errExecEnded)
		if m.expected[clientID] == exp {
			delete(m.expected, clientID)
		}
	}
	return fail, done
}

// waitContext bounds a wait for clientID's attachables by timeout (0 means
// none), unless they come from a nested exec's session helper: those waits
// last until the helper registers, fails, or the exec ends.
func (m *sessionAttachableManager) waitContext(ctx context.Context, timeout time.Duration, fromExecHelper bool) (context.Context, context.CancelFunc) {
	if fromExecHelper || timeout <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, timeout)
}

// Wait waits for clientID's attachables, or until ctx is done. fromExecHelper
// says that a nested exec's session helper registers them (see Expect): the
// wait then also ends when the helper fails or the exec ends, and fails at
// once if the exec has already ended.
func (m *sessionAttachableManager) Wait(ctx context.Context, clientID string, fromExecHelper bool) (engineutil.SessionCaller, error) {
	for {
		m.mu.Lock()
		if caller, ok := m.callers[clientID]; ok && caller.active() {
			m.mu.Unlock()
			return caller, nil
		}
		exp := m.expected[clientID]
		if exp != nil && exp.err != nil {
			m.mu.Unlock()
			return nil, fmt.Errorf("no session attachables for client %q: %w", clientID, exp.err)
		}
		if exp == nil && fromExecHelper {
			m.mu.Unlock()
			return nil, fmt.Errorf("no session attachables for client %q: %w", clientID, errExecEnded)
		}
		if _, ok := m.registered[clientID]; ok {
			m.mu.Unlock()
			return nil, fmt.Errorf("client %q has left the session: its session attachables connection ended", clientID)
		}

		waiter := make(chan struct{})
		m.waiters[clientID] = append(m.waiters[clientID], waiter)
		m.mu.Unlock()

		select {
		case <-ctx.Done():
			m.removeWaiter(clientID, waiter)
			if caller, ok := m.Lookup(clientID); ok {
				return caller, nil
			}
			return nil, fmt.Errorf("no active session attachables for client %q: %w", clientID, context.Cause(ctx))
		case <-waiter:
		}
	}
}

func (m *sessionAttachableManager) removeWaiter(clientID string, waiter chan struct{}) {
	m.mu.Lock()
	defer m.mu.Unlock()

	waiters := m.waiters[clientID]
	for i, candidate := range waiters {
		if candidate == waiter {
			waiters = append(waiters[:i], waiters[i+1:]...)
			break
		}
	}
	if len(waiters) == 0 {
		delete(m.waiters, clientID)
		return
	}
	m.waiters[clientID] = waiters
}

func (m *sessionAttachableManager) wakeWaitersLocked(clientID string) {
	waiters := m.waiters[clientID]
	delete(m.waiters, clientID)
	for _, waiter := range waiters {
		close(waiter)
	}
}

func (caller *sessionAttachableCaller) active() bool {
	select {
	case <-caller.ctx.Done():
		return false
	default:
		return true
	}
}

func (caller *sessionAttachableCaller) Supports(method string) bool {
	_, ok := caller.supported[strings.ToLower(method)]
	return ok
}

// Provides reports whether the caller serves the given gRPC service.
func (caller *sessionAttachableCaller) Provides(service string) bool {
	_, ok := caller.services[strings.ToLower(service)]
	return ok
}

func (caller *sessionAttachableCaller) Conn() *grpc.ClientConn {
	return caller.conn
}

// closeNotifyTimeout bounds how long the engine waits for a client to hear
// why its attachables are closing. A client that does not answer in time is
// closed all the same, and reports its session as lost.
const closeNotifyTimeout = 5 * time.Second

// tellClosing tells the client why the engine is about to close its
// attachables connection, so it does not report its session as lost. The
// reason rides on a health check, which the engine already sends on this
// connection.
func (caller *sessionAttachableCaller) tellClosing(ctx context.Context, reason string) {
	if !caller.active() {
		return
	}
	ctx = metadata.AppendToOutgoingContext(ctx, engine.SessionCloseReasonMetaKey, reason)
	ctx, cancel := context.WithTimeout(ctx, closeNotifyTimeout)
	defer cancel()
	if _, err := grpc_health_v1.NewHealthClient(caller.conn).Check(ctx, &grpc_health_v1.HealthCheckRequest{}); err != nil {
		slog.DebugContext(ctx, "failed to tell client why its attachables close", "error", err)
	}
}

// attachableClientConn makes a gRPC client of the attachables served on conn,
// and returns a context that ends with them. They end, after failHealth is
// called with why, when they fail its health checks (see
// monitorAttachableHealth).
func attachableClientConn(ctx context.Context, conn net.Conn, healthInterval time.Duration, failHealth func(error)) (context.Context, *grpc.ClientConn, error) {
	var dialCount int64
	dialer := grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
		if c := atomic.AddInt64(&dialCount, 1); c > 1 {
			return nil, fmt.Errorf("only one connection allowed")
		}
		return conn, nil
	})

	dialOpts := []grpc.DialOption{
		dialer,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(defaults.DefaultMaxRecvMsgSize)),
		grpc.WithDefaultCallOptions(grpc.MaxCallSendMsgSize(defaults.DefaultMaxSendMsgSize)),
		// Uploads from the client and exports to it use this connection.
		grpc.WithStatsHandler(enginetel.WorkloadTransferStatsHandler()),
	}

	cc, err := grpc.NewClient("passthrough:localhost", dialOpts...)
	if err != nil {
		return ctx, nil, fmt.Errorf("failed to create grpc client: %w", err)
	}
	cc.Connect()

	ctx, cancel := context.WithCancelCause(ctx)
	go monitorAttachableHealth(ctx, cc, cancel, healthInterval, failHealth)

	return ctx, cc, nil
}

// monitorAttachableHealth checks every interval that cc's attachables
// answer, and ends them when a check fails after another has, with fewer than
// five passing between them. It first calls failHealth with why, wrapping
// errHealthChecksFailed, before anything closes their connection.
func monitorAttachableHealth(ctx context.Context, cc *grpc.ClientConn, cancelConn func(error), interval time.Duration, failHealth func(error)) {
	cause := context.Canceled
	defer func() {
		cancelConn(cause)
		cc.Close()
	}()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	healthClient := grpc_health_v1.NewHealthClient(cc)

	failedBefore := false
	var firstFailure error
	consecutiveSuccessful := 0
	defaultHealthcheckDuration := 30 * time.Second
	lastHealthcheckDuration := time.Duration(0)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			healthcheckStart := time.Now()
			timeout := time.Duration(math.Max(float64(defaultHealthcheckDuration), float64(lastHealthcheckDuration)*1.5))

			checkCtx, cancel := context.WithCancelCause(ctx)
			checkCtx, _ = context.WithTimeoutCause(checkCtx, timeout, context.DeadlineExceeded)
			_, err := healthClient.Check(checkCtx, &grpc_health_v1.HealthCheckRequest{})
			cancel(context.Canceled)

			lastHealthcheckDuration = time.Since(healthcheckStart)

			if err != nil {
				select {
				case <-ctx.Done():
					slog.DebugContext(ctx, "context done, skipping healthcheck error")
					return
				default:
				}
				failure := fmt.Errorf("after %s (limit %s): %w",
					lastHealthcheckDuration.Round(time.Millisecond), timeout.Round(time.Millisecond), err)
				if failedBefore {
					slog.DebugContext(ctx, "healthcheck failed fatally",
						"timeout", timeout,
						"actualDuration", lastHealthcheckDuration,
						"error", err,
					)
					cause = fmt.Errorf("%w: first %w; then %w", errHealthChecksFailed, firstFailure, failure)
					failHealth(cause)
					return
				}

				failedBefore = true
				firstFailure = failure
				consecutiveSuccessful = 0
				slog.DebugContext(ctx, "healthcheck failed",
					"timeout", timeout,
					"actualDuration", lastHealthcheckDuration,
					"error", err,
				)
			} else {
				consecutiveSuccessful++

				if consecutiveSuccessful >= 5 && failedBefore {
					failedBefore = false
					slog.DebugContext(ctx, "reset healthcheck failure",
						"timeout", timeout,
						"actualDuration", lastHealthcheckDuration,
					)
				}
			}

			slog.TraceContext(ctx, "healthcheck completed",
				"timeout", timeout,
				"actualDuration", lastHealthcheckDuration,
			)
		}
	}
}
