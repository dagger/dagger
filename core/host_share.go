package core

import (
	"github.com/vektah/gqlparser/v2/ast"
)

// GuestSession is a session that runs on a shared host
// (Query.shareHost): a client started it with the ID of the share.
type GuestSession struct {
	SessionID string `field:"true" doc:"The ID of the session."`
	ClientID  string `field:"true" doc:"The ID of the session's main client."`
	Command   string `field:"true" doc:"The command line that started the session."`
	Hostname  string `field:"true" doc:"The hostname of the client that started the session."`
	StartedAt string `field:"true" doc:"When the session started, in RFC3339 format."`
	Attached  bool   `field:"true" doc:"A client is connected to the session."`
	Running   bool   `field:"true" doc:"The session has requests in flight."`
}

func (GuestSession) Type() *ast.Type {
	return &ast.Type{
		NamedType: "GuestSession",
		NonNull:   true,
	}
}

func (GuestSession) TypeDescription() string {
	return "A session that runs on a shared host."
}
