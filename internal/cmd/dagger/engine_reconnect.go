package daggercmd

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"sync"

	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/client"
	"github.com/dagger/dagger/engine/slog"
	enginetel "github.com/dagger/dagger/engine/telemetry"
	"github.com/dagger/dagger/util/cleanups"
	"go.opentelemetry.io/otel"
)

// commandEngine is a command's engine connection. A reconnectable one may be
// closed while the command goes on and connected again later, as many times
// as the command likes: every session it opens connects under the command's
// span, so they all present that span and publish into one trace.
//
// `dagger agent` closes its session while idle (see agentParker), so that the
// engine can release everything the session held, and connects a new one
// when the user comes back.
type commandEngine struct {
	// ctx is the command's context, under its span.
	ctx context.Context
	// params are the command's resolved connection params. The LLM routing
	// configuration follows UpdateLLMConfig, so that a later session starts
	// with the configuration the last one had.
	params client.Params
	// reconnectable is set for a connection opened to be closed and
	// connected again; see engineSessionOpts.detachable.
	reconnectable bool

	// open opens a session; nil is openEngineSession. Tests replace it.
	open func(context.Context, client.Params, engineSessionOpts) (*engineSession, error)

	mu sync.Mutex
	// sess is the open session; nil while disconnected.
	sess *engineSession
	// endSess ends the context sess was opened with, once it has closed.
	endSess context.CancelCauseFunc
	// fixed is the session the command runs in when it did not open it (an
	// open session, see takeOpenSession), which it must not close.
	fixed *client.Client
	// resumable is whether the trace can be resumed from what the last
	// session closed early left, as decided before closing it.
	resumable bool
}

// noteResumable records, for a session about to be closed early, whether its
// trace can be resumed from what it leaves (see resumeServable): once closed,
// there is no engine to ask.
func (e *commandEngine) noteResumable(resumable bool) {
	e.mu.Lock()
	e.resumable = resumable
	e.mu.Unlock()
}

// Resumable reports what noteResumable recorded.
func (e *commandEngine) Resumable() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.resumable
}

// Client is the connected session's client, nil while disconnected.
func (e *commandEngine) Client() *client.Client {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.fixed != nil {
		return e.fixed
	}
	if e.sess == nil {
		return nil
	}
	return e.sess.Client
}

// Reconnectable reports whether the command may Disconnect and Connect again.
func (e *commandEngine) Reconnectable() bool {
	return e.reconnectable && e.fixed == nil
}

// errSessionClosed ends the context of a session the command closed.
var errSessionClosed = errors.New("engine session closed")

// Connect connects a session unless one is open, returning its client. ctx
// bounds the connection; the session itself belongs to the command.
func (e *commandEngine) Connect(ctx context.Context) (*client.Client, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.fixed != nil {
		return e.fixed, nil
	}
	if e.sess != nil {
		return e.sess.Client, nil
	}
	open := e.open
	if open == nil {
		open = openEngineSession
	}
	// Connect under the command's span, whoever asks. The context the session
	// is opened with lives as long as the session: its host services (git
	// credentials and SSH, tunnels, terminals, ...) keep it and run their
	// work under it, so it must not end with the connection attempt. The
	// asker bounds only the attempt.
	sessCtx, endSess := context.WithCancelCause(e.ctx)
	stop := context.AfterFunc(ctx, func() { endSess(context.Cause(ctx)) })
	sess, err := open(sessCtx, e.params, engineSessionOpts{detachable: e.reconnectable})
	if !stop() && err == nil {
		// The asker gave up just as the session came up, ending the
		// session's context with it: the session is of no use.
		Frontend.SetClient(nil)
		err = errors.Join(context.Cause(ctx), sess.close(e.ctx, nil))
	}
	if err != nil {
		endSess(err)
		return nil, err
	}
	e.sess = sess
	e.endSess = endSess
	return sess.Client, nil
}

// closeSession closes the open session, then ends its context.
func (e *commandEngine) closeSession(endCommand func()) error {
	sess, endSess := e.sess, e.endSess
	e.sess, e.endSess = nil, nil
	defer endSess(errSessionClosed)
	return sess.close(e.ctx, endCommand)
}

// Disconnect closes the open session, if any, while the command goes on.
func (e *commandEngine) Disconnect() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.Reconnectable() {
		return errors.New("this command's engine session cannot be closed while it runs")
	}
	if e.sess == nil {
		return nil
	}
	// Nothing may reach the closed session through the frontend.
	Frontend.SetClient(nil)
	return e.closeSession(nil)
}

// close ends the command's connection for good, ending the command with
// endCommand once the open session has its telemetry. Disconnected, the
// command ends without one: no engine stores the end of its span, which
// reaches Cloud directly when Cloud is configured (see localTelemetry); the
// engine's archive of the trace holds what the last session stored.
func (e *commandEngine) close(endCommand func()) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.sess == nil {
		endCommand()
		return nil
	}
	return e.closeSession(endCommand)
}

// UpdateLLMConfig replaces the open session's LLM routing configuration, and
// the configuration later sessions start with.
func (e *commandEngine) UpdateLLMConfig(ctx context.Context, cfg *engine.LLMConfig) error {
	sess := e.Client()
	if sess == nil {
		return errors.New("not connected to the engine")
	}
	if err := sess.UpdateLLMConfig(ctx, cfg); err != nil {
		return err
	}
	e.mu.Lock()
	e.params.LLMConfig = cfg
	e.mu.Unlock()
	return nil
}

// LLMModelConfig reads the open session's effective model configuration.
func (e *commandEngine) LLMModelConfig(ctx context.Context) (*engine.LLMConfig, error) {
	sess := e.Client()
	if sess == nil {
		return nil, errors.New("not connected to the engine")
	}
	return sess.LLMModelConfig(ctx)
}

// withEngineAccess makes ctx reach the command's current session for LLM
// configuration, whichever session that is when it is asked.
func (e *commandEngine) withEngineAccess(ctx context.Context) context.Context {
	ctx = context.WithValue(ctx, llmConfigUpdaterKey{}, llmConfigUpdater(e.UpdateLLMConfig))
	return context.WithValue(ctx, llmModelConfigKey{}, llmModelConfigReader(e.LLMModelConfig))
}

// canReconnectEngine reports whether this process can connect more than one
// session for a command. A nested client joins the session of the exec or
// CLI that started it, and a client ID pinned by the environment would name
// every session's main client the same; neither can start a session of its
// own later.
func canReconnectEngine() bool {
	return !client.NestedSession() && os.Getenv("DAGGER_SESSION_CLIENT_ID") == ""
}

// withReconnectableEngine is withEngine for a command that may close its
// engine session while it runs and connect another later (see
// commandEngine). Unless reconnectable is set and this process can
// reconnect, the connection is an ordinary one that is never closed early.
func withReconnectableEngine(
	ctx context.Context,
	params client.Params,
	reconnectable bool,
	fn func(context.Context, *commandEngine) error,
) error {
	params, err := engineClientParams(params)
	if err != nil {
		return err
	}
	if open := takeOpenSession(ctx); open != nil {
		return open.run(ctx, "", params, func(ctx context.Context, sess *client.Client) error {
			eng := &commandEngine{ctx: ctx, params: params, fixed: sess}
			return fn(eng.withEngineAccess(ctx), eng)
		})
	}
	reconnectable = reconnectable && canReconnectEngine()
	if reconnectable {
		// The token proves to the engine that a later session is this same
		// command, so that it continues the trace's archive (rather than a
		// nested session that inherited the trace taking it over).
		params.ArchiveContinuationToken = rand.Text()
	}
	var collectorSpans *enginetel.SpanQueueCounts
	// After the frontend has given the terminal back.
	defer func() { reportCollectorSpanDrops(os.Stderr, collectorSpans) }()
	return Frontend.Run(ctx, opts, func(ctx context.Context) (_ cleanups.CleanupF, rerr error) {
		var cleanup cleanups.Cleanups

		// As withEngineAction: telemetry first, ended after the command.
		ctx, endCommand, cleanupTelemetry, spans := initEngineTelemetry(ctx)
		collectorSpans = spans
		otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
			if opts.Debug {
				slog.Error("failed to emit telemetry", "error", err)
			}
			Frontend.SetTelemetryError(err)
		}))
		cleanup.Add("close telemetry", func() error {
			return cleanupTelemetry(rerr)
		})

		eng := &commandEngine{ctx: ctx, params: params, reconnectable: reconnectable}
		if _, err := eng.Connect(ctx); err != nil {
			return cleanup.Run, err
		}
		cleanup.Add("close dagger session", func() error {
			return eng.close(func() { endCommand(rerr) })
		})
		return cleanup.Run, fn(eng.withEngineAccess(ctx), eng)
	})
}
