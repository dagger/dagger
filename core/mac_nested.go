package core

import (
	"context"
	"crypto/rand"
	"errors"
	"sync/atomic"

	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/macexec"
)

type macNestedSession struct {
	token, clientID string
	queried         atomic.Bool
	close           func()
}

func startMacNestedSession(ctx context.Context) (context.Context, *macNestedSession, error) {
	query, err := CurrentQuery(ctx)
	if err != nil {
		return nil, nil, err
	}
	parent, ok := engine.ClientScopeFromContext(ctx)
	if !ok {
		return nil, nil, errors.New("Mac nested client requires a held parent client scope")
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
		ClientHostname: "mac", ClientStableID: rand.Text(),
		AllowedLLMModules: parentMD.AllowedLLMModules, UseRecipeIDsByDefault: parentMD.UseRecipeIDsByDefault,
		EngineWork: IsEngineWork(ctx),
	}
	dial, closeSession, err := bk.StartNativeNestedClient(ctx, md, func() { session.queried.Store(true) })
	if err != nil {
		return nil, nil, err
	}
	session.close = closeSession
	return macexec.WithNestedSessionDialer(ctx, dial), session, nil
}
