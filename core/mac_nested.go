package core

import (
	"context"
	"crypto/rand"
	"errors"
	"net"
	"sync/atomic"

	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/macexec"
)

type macNestedSession struct {
	token, clientID string
	used            atomic.Bool
	close           func()
}

func startMacNestedSession(ctx context.Context) (context.Context, *macNestedSession, error) {
	dial, session, err := startNativeSession(ctx, "mac")
	if err != nil {
		return nil, nil, err
	}
	return macexec.WithNestedSessionDialer(ctx, dial), session, nil
}

func startNativeSession(ctx context.Context, hostname string) (func(context.Context) (net.Conn, error), *macNestedSession, error) {
	query, err := CurrentQuery(ctx)
	if err != nil {
		return nil, nil, err
	}
	parent, ok := engine.ClientScopeFromContext(ctx)
	if !ok {
		return nil, nil, errors.New("a nested VM client requires a held parent client scope")
	}
	parentMD, err := parent.Metadata()
	if err != nil {
		return nil, nil, err
	}
	bk, err := query.Engine(ctx)
	if err != nil {
		return nil, nil, err
	}
	session := &macNestedSession{token: rand.Text(), clientID: rand.Text()}
	md := &engine.ClientMetadata{
		ClientID: session.clientID, ClientSecretToken: session.token,
		SessionID: parent.SessionID(), ClientVersion: engine.Version,
		ClientHostname: hostname, ClientStableID: rand.Text(),
		AllowedLLMModules: parentMD.AllowedLLMModules, UseRecipeIDsByDefault: parentMD.UseRecipeIDsByDefault,
		EngineWork: IsEngineWork(ctx),
	}
	dial, closeSession, err := bk.StartNativeNestedClient(ctx, md, func() { session.used.Store(true) })
	if err != nil {
		return nil, nil, err
	}
	session.close = closeSession
	return dial, session, nil
}
