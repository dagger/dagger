package client

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/adrg/xdg"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/internal/buildkit/session/filesync"
	fstypes "github.com/dagger/dagger/internal/fsutil/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type identityStream struct {
	canceledDiffCopyStream
	paths []string
	data  []byte
}

func (s *identityStream) RecvMsg(v any) error {
	v.(*fstypes.Packet).Type = fstypes.PACKET_FIN
	return nil
}
func (s *identityStream) SendMsg(v any) error {
	switch msg := v.(type) {
	case *fstypes.Packet:
		if msg.Stat != nil {
			s.paths = append(s.paths, msg.Stat.Path)
		}
	case *filesync.BytesMessage:
		s.data = msg.Data
	}
	return nil
}

func TestFileSyncProtectsIdentity(t *testing.T) {
	root := t.TempDir()
	old := xdg.StateHome
	xdg.StateHome = root
	t.Cleanup(func() { xdg.StateHome = old })
	dir := filepath.Join(root, "dagger")
	require.NoError(t, os.Mkdir(dir, 0700))
	local := filepath.Join(dir, "identity")
	ci := filepath.Join(dir, "ci.pem")
	t.Setenv("DAGGER_IDENTITY", ci)
	for _, name := range []string{local, ci, filepath.Join(dir, ".identity-staging")} {
		require.NoError(t, os.WriteFile(name, []byte("private"), 0600))
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "public"), []byte("normal"), 0600))
	require.NoError(t, os.Symlink(ci, filepath.Join(dir, "sym")))
	require.NoError(t, os.Link(local, filepath.Join(dir, "hard")))
	f, err := NewFilesyncer()
	require.NoError(t, err)
	source := f.AsSource()
	read := func(opts engine.LocalImportOpts) (*identityStream, error) {
		s := &identityStream{}
		s.ctx = metadata.NewIncomingContext(t.Context(), opts.ToGRPCMD())
		return s, source.DiffCopy(s)
	}
	for _, file := range []string{"identity", "ci.pem", "sym", "hard", ".identity-staging"} {
		name := filepath.Join(dir, file)
		_, err := read(engine.LocalImportOpts{Path: name, ReadSingleFileOnly: true, MaxFileSize: 128})
		require.Equal(t, codes.PermissionDenied, status.Code(err), file)
		_, err = read(engine.LocalImportOpts{Path: name, StatPathOnly: true})
		require.Equal(t, codes.NotFound, status.Code(err), file)
		for _, atomic := range []bool{true, false} {
			opts := engine.LocalExportOpts{Path: name, IsFileStream: true, ReplaceAtomically: atomic}
			err = f.AsTarget().DiffCopy(&fileSendStream{ctx: metadata.NewIncomingContext(t.Context(), opts.ToGRPCMD())})
			require.Equal(t, codes.PermissionDenied, status.Code(err), file)
		}
	}
	got, err := source.FindUp(t.Context(), &filesync.FindUpRequest{Start: dir, Names: []string{"ci.pem", "public"}})
	require.NoError(t, err)
	require.NotContains(t, got.Found, "ci.pem")
	require.Contains(t, got.Found, "public")
	s, err := read(engine.LocalImportOpts{Path: dir})
	require.NoError(t, err)
	require.Equal(t, []string{"public"}, s.paths)
	s, err = read(engine.LocalImportOpts{Path: dir, GlobPattern: "**"})
	require.NoError(t, err)
	require.JSONEq(t, `["public"]`, string(s.data))
	_, err = read(engine.LocalImportOpts{Path: dir, SearchOpts: &engine.LocalSearchOpts{Pattern: "private"}})
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	s, err = read(engine.LocalImportOpts{Path: filepath.Join(dir, "public"), ReadSingleFileOnly: true, MaxFileSize: 128})
	require.NoError(t, err)
	require.Equal(t, "normal", string(s.data))
	for _, opts := range []engine.LocalExportOpts{
		{Path: dir, IsFileStream: true, AllowParentDirPath: true, FileOriginalName: "identity"},
		{Path: dir, IsFileStream: true, RemovePaths: []string{"ci.pem"}},
		{Path: root},
	} {
		err = f.AsTarget().DiffCopy(&fileSendStream{ctx: metadata.NewIncomingContext(context.Background(), opts.ToGRPCMD())})
		require.Equal(t, codes.PermissionDenied, status.Code(err))
	}
	for _, key := range []string{local, ci} {
		data, err := os.ReadFile(key)
		require.NoError(t, err)
		require.Equal(t, "private", string(data))
	}
}

func TestFileSyncProtectsIdentityThroughSymlinkParent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix path resolution")
	}
	root := t.TempDir()
	dir := filepath.Join(root, "secrets")
	child := filepath.Join(dir, "child")
	require.NoError(t, os.MkdirAll(child, 0700))
	link := filepath.Join(root, "mount")
	require.NoError(t, os.Symlink(child, link))
	key := filepath.Join(dir, "ci.pem")
	require.NoError(t, os.WriteFile(key, []byte("private"), 0600))
	alias := filepath.Join(root, "alias")
	require.NoError(t, os.Link(key, alias))

	// filepath.Join would remove the parent component before following mount.
	t.Setenv("DAGGER_IDENTITY", link+"/../ci.pem")
	f, err := NewFilesyncer()
	require.NoError(t, err)
	for _, path := range []string{key, alias} {
		opts := engine.LocalImportOpts{Path: path, ReadSingleFileOnly: true, MaxFileSize: 128}
		stream := &identityStream{}
		stream.ctx = metadata.NewIncomingContext(t.Context(), opts.ToGRPCMD())
		err := f.AsSource().DiffCopy(stream)
		require.Equal(t, codes.PermissionDenied, status.Code(err), path)
		require.Empty(t, stream.data)
	}
	keys := protectedIdentities()
	require.True(t, keys.overlaps(dir))
	require.False(t, keys.protected(filepath.Join(root, "ci.pem")))
}
