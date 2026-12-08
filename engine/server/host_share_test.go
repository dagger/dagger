package server

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/session/git"
	"github.com/dagger/dagger/internal/buildkit/session/auth"
	"github.com/dagger/dagger/internal/buildkit/session/secrets"
)

// The classification of a host call decides which host serves it, and what
// the holder logs.
func TestDescribeHostCall(t *testing.T) {
	const userConfig = "/home/holder/.config/dagger/config.toml"
	read := func(opts engine.LocalImportOpts) context.Context {
		return opts.AppendToOutgoingContext(t.Context())
	}
	for _, tc := range []struct {
		name   string
		ctx    context.Context
		method string
		req    any
		want   hostCall
	}{
		{
			name: "directory read", ctx: read(engine.LocalImportOpts{Path: "/src/app"}),
			method: "/moby.filesync.v1.FileSync/DiffCopy",
			want:   hostCall{part: engine.HostPartFiles, detail: "read /src/app"},
		},
		{
			name: "path lookup has no log line", ctx: read(engine.LocalImportOpts{Path: "/src/app", StatPathOnly: true}),
			method: "/moby.filesync.v1.FileSync/DiffCopy",
			want:   hostCall{part: engine.HostPartFiles},
		},
		{
			name: "the holder's user config file", ctx: read(engine.LocalImportOpts{Path: userConfig, ReadSingleFileOnly: true}),
			method: "/moby.filesync.v1.FileSync/DiffCopy",
			want:   hostCall{part: engine.HostPartConfig, detail: "read " + userConfig},
		},
		{
			name: "another single file", ctx: read(engine.LocalImportOpts{Path: "/home/holder/.ssh/id_ed25519", ReadSingleFileOnly: true}),
			method: "/moby.filesync.v1.FileSync/DiffCopy",
			want:   hostCall{part: engine.HostPartFiles, detail: "read /home/holder/.ssh/id_ed25519"},
		},
		{
			name:   "file write",
			ctx:    engine.LocalExportOpts{Path: "/out"}.AppendToOutgoingContext(t.Context()),
			method: "/moby.filesync.v1.FileSend/DiffCopy",
			want:   hostCall{part: engine.HostPartFiles, detail: "write /out"},
		},
		{
			name:   "secret",
			method: "/moby.buildkit.secrets.v1.Secrets/GetSecret", req: &secrets.GetSecretRequest{ID: "op://vault/item/field"},
			want: hostCall{part: engine.HostPartSecrets, provider: "op", detail: "op://vault/item/field"},
		},
		{
			name:   "registry credentials",
			method: "/moby.filesync.v1.Auth/Credentials", req: &auth.CredentialsRequest{Host: "ghcr.io"},
			want: hostCall{part: engine.HostPartDocker, detail: "credentials for ghcr.io"},
		},
		{
			name:   "containerd image store",
			method: "/containerd.services.content.v1.Content/Write",
			want:   hostCall{part: engine.HostPartDocker, detail: "image store"},
		},
		{
			name:   "Git credential",
			method: "/dagger.git.Git/GetCredential", req: &git.GitCredentialRequest{Host: "github.com"},
			want: hostCall{part: engine.HostPartGit, detail: "credential for github.com"},
		},
		{
			name:   "Git configuration of a checkout is a file read",
			method: "/dagger.git.Git/GetConfig", req: &git.GitConfigRequest{CheckoutPath: "/src/app"},
			want: hostCall{part: engine.HostPartFiles},
		},
		{
			name:   "SSH agent of a push is a socket",
			method: "/dagger.git.Git/PreparePushSSHAuth",
			want:   hostCall{part: engine.HostPartNetwork, detail: "SSH agent for a push"},
		},
		{name: "terminal stays with the guest", method: "/dagger.terminal.Terminal/Session"},
		{name: "prompt stays with the guest", method: "/dagger.prompt.Prompt/PromptBool"},
		{name: "standard streams stay with the guest", method: "/dagger.pipe.Pipe/IO"},
		{name: "unknown service stays with the guest", method: "/dagger.future.Service/Do"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := tc.ctx
			if ctx == nil {
				ctx = t.Context()
			}
			require.Equal(t, tc.want, describeHostCall(ctx, tc.method, tc.req, userConfig))
		})
	}
}

func TestHostShareLends(t *testing.T) {
	whole := &hostShare{}
	partial := &hostShare{parts: map[string]bool{"op": true, engine.HostPartDocker: true}}
	none := &hostShare{parts: map[string]bool{}}
	for _, tc := range []struct {
		part, provider       string
		whole, partial, none bool
	}{
		{engine.HostPartFiles, "", true, false, false},
		{engine.HostPartDocker, "", true, true, false},
		{engine.HostPartSecrets, "op", true, true, false},
		{engine.HostPartSecrets, "env", true, false, false},
		// Every share lends the holder's user config file.
		{engine.HostPartConfig, "", true, true, true},
		// No share lends what has no part.
		{"", "", false, false, false},
	} {
		require.Equal(t, tc.whole, whole.lends(tc.part, tc.provider), "whole: %s %s", tc.part, tc.provider)
		require.Equal(t, tc.partial, partial.lends(tc.part, tc.provider), "partial: %s %s", tc.part, tc.provider)
		require.Equal(t, tc.none, none.lends(tc.part, tc.provider), "none: %s %s", tc.part, tc.provider)
	}
}
