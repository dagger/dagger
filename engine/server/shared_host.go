package server

import (
	"context"
	"net/url"
	"path/filepath"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/archive"
	"github.com/dagger/dagger/engine/engineutil"
)

// sharedHost is the host of a guest session's main client. The holder serves
// resources the guest selected. The guest's own client serves the rest, and
// in every share its terminal, its prompts and its standard streams. conn
// sends each call to one of the two.
type sharedHost struct {
	sess *daggerSession
	sc   *hostShare
	self *guestSession
	// guest identifies the session to the holder.
	guest engine.GuestCall
	conn  *grpc.ClientConn
}

func newSharedHost(sess *daggerSession, sc *hostShare, self *guestSession) (*sharedHost, error) {
	host := &sharedHost{sess: sess, sc: sc, self: self, guest: engine.GuestCall{
		Host:    self.hostname,
		HostID:  self.hostID,
		Session: sess.sessionID,
		Command: self.command,
	}}
	// The connection never dials: the interceptors send each call on the
	// connection of the client that serves it.
	conn, err := grpc.NewClient("passthrough:shared-context",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithUnaryInterceptor(func(ctx context.Context, method string, req, reply any, _ *grpc.ClientConn, _ grpc.UnaryInvoker, opts ...grpc.CallOption) error {
			ctx, caller, err := host.route(ctx, method, req)
			if err != nil {
				return err
			}
			return caller.Conn().Invoke(ctx, method, req, reply, opts...)
		}),
		grpc.WithStreamInterceptor(func(ctx context.Context, desc *grpc.StreamDesc, _ *grpc.ClientConn, method string, _ grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
			ctx, caller, err := host.route(ctx, method, nil)
			if err != nil {
				return nil, err
			}
			return caller.Conn().NewStream(ctx, desc, method, opts...)
		}),
	)
	if err != nil {
		return nil, err
	}
	host.conn = conn
	return host, nil
}

func (h *sharedHost) Conn() *grpc.ClientConn { return h.conn }

func (h *sharedHost) Supports(method string) bool {
	var caller engineutil.SessionCaller
	if h.self.routes.Allows(describeHostCall(context.Background(), method, nil, "").part, "") {
		caller, _ = h.sc.holderCaller()
	} else {
		caller, _ = h.sess.attachables.Lookup(h.sess.mainClientCallerID)
	}
	return caller != nil && caller.Supports(method)
}

// route returns the client that serves a call: the holder, or the guest's own
// client. A call for the holder carries the description of the guest, which
// the holder uses to approve the guest and to log the call.
func (h *sharedHost) route(ctx context.Context, method string, req any) (context.Context, engineutil.SessionCaller, error) {
	call := describeHostCall(ctx, method, req, h.self.userConfigPath)
	if !h.self.routes.Allows(call.part, call.provider) {
		caller, err := h.guestCaller(ctx)
		if err != nil {
			return nil, nil, status.Errorf(codes.Unavailable,
				"%s: this request is local to the guest of %s, but its client is not connected",
				strings.TrimPrefix(method, "/"), h.sc.id)
		}
		return ctx, caller, nil
	}
	// The holder approves guests by host ID: the guest proves it first.
	if err := h.self.prove(ctx, h); err != nil {
		return nil, nil, status.Errorf(codes.PermissionDenied, "shared host %s: %v", h.sc.id, err)
	}
	caller, err := h.sc.holderCaller()
	if err != nil {
		return nil, nil, err
	}
	guest := h.guest
	guest.Part, guest.Provider, guest.Detail = call.part, call.provider, archive.SanitizeTitle(call.detail)
	return guest.AppendToOutgoingContext(ctx), caller, nil
}

// guestCaller returns the attachables of the guest's own client. It waits for
// a client that still connects.
func (h *sharedHost) guestCaller(ctx context.Context) (engineutil.SessionCaller, error) {
	attachables, clientID := h.sess.attachables, h.sess.mainClientCallerID
	if caller, ok := attachables.Lookup(clientID); ok {
		return caller, nil
	}
	ctx, cancel := attachables.waitContext(ctx, defaultAttachablesWait, false)
	defer cancel()
	return attachables.Wait(ctx, clientID, false)
}

// hostCall says what a call uses of a host.
type hostCall struct {
	// part is the part of the host. It is "" for a call that stays with the
	// calling client in every share.
	part string
	// provider is the secret provider, for a request of one secret.
	provider string
	// detail is the text of the holder's log line. It is "" for a lookup
	// that is not worth a line.
	detail string
}

// describeHostCall classifies a call to a client's host services. req is nil
// for a stream. userConfigPath is the guest's user config file.
//
// A service that the function does not name stays with the calling client.
func describeHostCall(ctx context.Context, method string, req any, userConfigPath string) hostCall {
	service, name, _ := strings.Cut(strings.TrimPrefix(method, "/"), "/")
	md, _ := metadata.FromOutgoingContext(ctx)
	var id, host, checkout string
	if r, ok := req.(interface{ GetID() string }); ok {
		id = r.GetID()
	}
	if r, ok := req.(interface{ GetHost() string }); ok {
		host = r.GetHost()
	}
	if r, ok := req.(interface{ GetCheckoutPath() string }); ok {
		checkout = r.GetCheckoutPath()
	}
	files := hostCall{part: engine.HostPartFiles}
	switch service {
	case "moby.filesync.v1.FileSync":
		var opts engine.LocalImportOpts
		if name != "DiffCopy" || opts.FromGRPCMD(md) != nil {
			return files
		}
		switch {
		case opts.ReadSingleFileOnly && userConfigPath != "" && opts.Path == filepath.ToSlash(userConfigPath):
			return hostCall{part: engine.HostPartConfig, detail: "read " + opts.Path}
		case opts.StatPathOnly, opts.GetAbsPathOnly:
			return files
		case opts.GlobPattern != "", opts.SearchOpts != nil:
			files.detail = "search " + opts.Path
		default:
			files.detail = "read " + opts.Path
		}
		return files
	case "moby.filesync.v1.FileSend":
		var opts engine.LocalExportOpts
		if opts.FromGRPCMD(md) == nil {
			files.detail = "write " + opts.Path
		}
		return files

	case "moby.buildkit.secrets.v1.Secrets":
		provider, _, _ := strings.Cut(id, "://")
		return hostCall{part: engine.HostPartSecrets, provider: provider, detail: id}

	case "moby.filesync.v1.Auth":
		return hostCall{part: engine.HostPartDocker, detail: "credentials for " + host}
	case "dagger.store.BasicStore",
		"containerd.services.content.v1.Content",
		"containerd.services.images.v1.Images",
		"containerd.services.leases.v1.Leases":
		return hostCall{part: engine.HostPartDocker, detail: "image store"}

	case "moby.sshforward.v1.SSH":
		socket := ""
		if v := md.Get(engine.SocketURLEncodedKey); len(v) > 0 {
			socket, _ = url.QueryUnescape(v[0])
		}
		return hostCall{part: engine.HostPartNetwork, detail: strings.TrimSpace("socket " + socket)}
	case "dagger.h2c.TunnelListener":
		return hostCall{part: engine.HostPartNetwork, detail: "port tunnel"}

	case "dagger.git.Git":
		switch name {
		case "GetCredential":
			return hostCall{part: engine.HostPartGit, detail: "credential for " + host}
		case "GetConfig":
			// The configuration of a local checkout is a read of that checkout.
			if checkout != "" {
				return files
			}
			return hostCall{part: engine.HostPartGit, detail: "configuration"}
		case "PreparePushSSHAuth":
			// The result is a socket of the host that the push then opens.
			return hostCall{part: engine.HostPartNetwork, detail: "SSH agent for a push"}
		case "CheckoutState":
			// A lookup.
		case "ApplyBundle":
			files.detail = "write a Git repository"
		default:
			files.detail = strings.TrimSpace("read " + checkout)
		}
		return files
	}
	// The terminal, the prompts, the standard streams, and a service that
	// has no part.
	return hostCall{}
}
