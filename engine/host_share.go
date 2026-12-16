package engine

import (
	"context"
	"slices"

	"google.golang.org/grpc/metadata"
)

// The parts of a host that a share can lend. A share can also name a
// secret provider ("op", "vault") to lend only the secrets of that provider.
const (
	HostPartFiles   = "files"
	HostPartSecrets = "secrets"
	HostPartNetwork = "network"
	HostPartGit     = "git"
	HostPartDocker  = "docker"

	// The consumer always reads its own user configuration.
	HostPartConfig = "config"
)

// HostParts lists the parts of a host that a share can lend.
var HostParts = []string{
	HostPartFiles, HostPartSecrets, HostPartNetwork, HostPartGit, HostPartDocker,
}

// HostResources names host services or individual secret providers.
// An empty list grants nothing. A provider name matches only a secret request.
type HostResources []string

func (r HostResources) Allows(part, provider string) bool {
	if part == "" || part == HostPartConfig {
		return false
	}
	return slices.Contains(r, part) ||
		(part == HostPartSecrets && provider != "" && slices.Contains(r, provider))
}

// HostAccess maps a proved host ID to the resources it may use.
type HostAccess map[string]HostResources

// GuestCall describes a call that a guest (a client that runs on a shared
// host) makes on the host of the holder (the client that shares). The
// engine sends it with the call. The holder uses it to approve the guest and
// to log what the guest uses.
type GuestCall struct {
	// Host and HostID are the host name and the stable host ID that the
	// guest declares.
	Host   string `json:"host"`
	HostID string `json:"host_id"`
	// Session is the guest's session, and Command its command line.
	Session string `json:"session"`
	Command string `json:"command,omitempty"`
	// Part is the part of the holder's host that the call uses. Detail says
	// what the call does there ("read /src/app"). It is empty for a lookup
	// that is not worth a log line.
	Part     string `json:"part"`
	Provider string `json:"provider,omitempty"`
	Detail   string `json:"detail,omitempty"`
}

const guestCallMetaKey = "X-Dagger-Guest-Call"

// AppendToOutgoingContext sends the description with the calls made with ctx.
func (c GuestCall) AppendToOutgoingContext(ctx context.Context) context.Context {
	return metadata.AppendToOutgoingContext(ctx, guestCallMetaKey, encodeMeta(guestCallMetaKey, c).Get(guestCallMetaKey)[0])
}

// GuestCallFromIncomingContext returns the description of a call that the
// engine makes for a guest. ok is false for the calls of the client's own
// session.
func GuestCallFromIncomingContext(ctx context.Context) (call GuestCall, ok bool, _ error) {
	md, _ := metadata.FromIncomingContext(ctx)
	if len(md.Get(guestCallMetaKey)) == 0 {
		return call, false, nil
	}
	if err := decodeMeta(md, guestCallMetaKey, &call); err != nil {
		return call, false, err
	}
	return call, true, nil
}
