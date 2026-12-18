package mac

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type macFileStageStream struct {
	Machines_StageFileServer
	ctx      context.Context
	requests []*StageFileRequest
}

func (s *macFileStageStream) Context() context.Context { return s.ctx }

func (s *macFileStageStream) Recv() (*StageFileRequest, error) {
	if len(s.requests) == 0 {
		return nil, io.EOF
	}
	req := s.requests[0]
	s.requests = s.requests[1:]
	return req, nil
}

func (s *macFileStageStream) SendAndClose(*StageFileResponse) error { return nil }

func TestStageMacFileArchive(t *testing.T) {
	dir := t.TempDir()
	p := newProvider(t.Context(), "stage-test", filepath.Join(dir, "missing.toml"), false, dir)
	t.Cleanup(func() { require.NoError(t, p.Close()) })
	m := machine{Provider: "ssh"}
	p.machines["first"] = m
	p.machines["other"] = m
	archive := []byte("archive contents")
	digest := fmt.Sprintf("%x", sha256.Sum256(archive))
	operation := &Command{FileDigest: digest, FileHome: true}
	require.Equal(t, codes.FailedPrecondition, status.Code(p.checkOperation(m, "first", operation)))

	stage := func(data []byte) error {
		return p.StageFile(&macFileStageStream{
			ctx: t.Context(),
			requests: []*StageFileRequest{
				{Environment: "first", Digest: digest, Data: data[:1]},
				{Data: data[1:]},
			},
		})
	}
	require.Equal(t, codes.InvalidArgument, status.Code(stage([]byte("different contents"))))
	require.Empty(t, p.stagedMacFile("first", digest))
	require.NoError(t, stage(archive))
	require.NoError(t, p.checkOperation(m, "first", operation))
	require.Equal(t, codes.FailedPrecondition, status.Code(p.checkOperation(m, "other", operation)))
	require.Equal(t, codes.InvalidArgument, status.Code(p.checkOperation(m, "first", &Command{
		FileDigest: digest,
		Root:       true,
	})))
	require.ErrorContains(t, p.checkOperation(m, "first", &Command{Args: []string{"command"}}), "requires allowSystem")

	file := p.stagedMacFile("first", digest)
	stored, err := os.ReadFile(file)
	require.NoError(t, err)
	require.Equal(t, archive, stored)
	require.NoError(t, stage(archive))
	require.Equal(t, file, p.stagedMacFile("first", digest))

	require.NoError(t, p.Close())
	_, err = os.Stat(file)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestStageMacFileArchiveConcurrently(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	p := newProvider(t.Context(), "stage-test", filepath.Join(dir, "missing.toml"), false, dir)
	t.Cleanup(func() { require.NoError(t, p.Close()) })
	p.machines["environment"] = machine{Provider: "ssh"}
	archive := []byte("archive contents")
	digest := fmt.Sprintf("%x", sha256.Sum256(archive))

	const uploads = 8
	start := make(chan struct{})
	results := make(chan error, uploads)
	for range uploads {
		go func() {
			<-start
			results <- p.StageFile(&macFileStageStream{
				ctx: t.Context(),
				requests: []*StageFileRequest{
					{Environment: "environment", Digest: digest},
					{Data: archive},
				},
			})
		}()
	}
	close(start)
	for range uploads {
		require.NoError(t, <-results)
	}
	files, err := filepath.Glob(filepath.Join(dir, "dagger-mac-files-*"))
	require.NoError(t, err)
	require.Equal(t, []string{p.stagedMacFile("environment", digest)}, files)

	require.NoError(t, p.Close())
	files, err = filepath.Glob(filepath.Join(dir, "dagger-mac-files-*"))
	require.NoError(t, err)
	require.Empty(t, files)
}
