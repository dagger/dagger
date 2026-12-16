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
	const userConfig = "/home/guest/.config/dagger/config.toml"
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
			name: "the guest's user config file", ctx: read(engine.LocalImportOpts{Path: userConfig, ReadSingleFileOnly: true}),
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

func TestHostShareRoute(t *testing.T) {
	const guest = "X2FP7MZOX4FBVXKHD63OCCV6EE"
	const other = "AAAAAAAAAAAAAAAAAAAAAAAAAA"
	const holder = "BBBBBBBBBBBBBBBBBBBBBBBBBB"
	sc := &hostShare{
		id:    holder,
		parts: engine.HostResources{"secrets", "files", "docker"},
		holderMD: &engine.ClientMetadata{
			ClientStableID: holder, UserConfigPath: "/holder/config.toml",
			HostAccess: engine.HostAccess{guest: {"op", "files"}, other: {"secrets"}},
		},
	}
	for _, tc := range []struct {
		host  string
		parts engine.HostResources
		ok    bool
	}{
		{guest, engine.HostResources{"op"}, true},
		{guest, engine.HostResources{"files", "op"}, true},
		{guest, engine.HostResources{"env"}, false},
		{guest, engine.HostResources{"op", "docker"}, false},
		{guest, engine.HostResources{"secrets"}, false},
		{guest, engine.HostResources{"config"}, false},
		{guest, engine.HostResources{"unknown"}, false},
		{guest, nil, false},
		{other, engine.HostResources{"env"}, true},
		{other, engine.HostResources{"files"}, false},
		{holder, engine.HostResources{"files"}, false},
		{"unproved name", engine.HostResources{"files"}, false},
	} {
		err := sc.checkRoute(tc.host, tc.parts)
		require.Equal(t, tc.ok, err == nil, "%s %v: %v", tc.host, tc.parts, err)
	}

	// The consumer requests only op. The provider also grants files. This
	// must not switch the filesystem, its cache identity or the config.
	srv := &Server{hostShares: map[string]*hostShare{holder: sc}}
	md := &engine.ClientMetadata{ClientStableID: guest, SharedHost: holder, SharedHostParts: engine.HostResources{"op"}, UserConfigPath: "/guest/config.toml"}
	id, err := srv.applyHostShare(md)
	require.NoError(t, err)
	require.Equal(t, guest, id)
	require.Equal(t, guest, md.ClientStableID)
	require.Equal(t, "/guest/config.toml", md.UserConfigPath)
	md.SharedHostParts = engine.HostResources{"files"}
	id, err = srv.applyHostShare(md)
	require.NoError(t, err)
	require.Equal(t, guest, id)
	require.Equal(t, holder, md.ClientStableID)
	require.Equal(t, "/guest/config.toml", md.UserConfigPath)
	require.False(t, md.SharedHostParts.Allows(engine.HostPartConfig, ""))

	// A narrow offer cannot satisfy a request for all secret providers.
	sc.parts = engine.HostResources{"op"}
	sc.holderMD.HostAccess = nil
	require.NoError(t, sc.checkRoute(guest, engine.HostResources{"op"}))
	require.Error(t, sc.checkRoute(guest, engine.HostResources{"secrets"}))
	require.Error(t, sc.checkRoute(guest, engine.HostResources{"vault"}))
}
