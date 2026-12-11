package macexec

import (
	"context"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"

	rc "github.com/bazelbuild/remote-apis-sdks/go/pkg/client"
	"github.com/bazelbuild/remote-apis-sdks/go/pkg/digest"
	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/dagger/dagger/engine/session/mac"
	"github.com/stretchr/testify/require"
	bspb "google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
)

func TestMacHostBlobSeed(t *testing.T) {
	data := make([]byte, 96*1024)
	generator := rand.NewChaCha8([32]byte{5})
	_, err := generator.Read(data)
	require.NoError(t, err)
	archive := filepath.Join(t.TempDir(), "input.tar")
	require.NoError(t, os.WriteFile(archive, data, 0600))
	blob := digest.NewFromBlob(data)
	params := &repb.RepMaxCdcParams{MinChunkSizeBytes: 4096, HorizonSizeBytes: 8192}
	file, err := os.Open(archive)
	require.NoError(t, err)
	chunks, err := hostBlobChunks(t.Context(), file, blob, params)
	require.NoError(t, err)
	require.NoError(t, file.Close())
	require.Greater(t, len(chunks), 2)

	for _, name := range []string{"cold", "full hit", "partial hit", "unavailable"} {
		t.Run(name, func(t *testing.T) {
			remote := &hostBlobTestCAS{
				splices: make(chan *repb.SpliceBlobRequest, 1),
				uploads: make(chan digest.Digest, len(chunks)),
			}
			conn := newHostBlobTestConnection(t, remote)
			cas, err := rc.NewClientFromConnection(t.Context(), "", conn, conn, rc.StartupCapabilities(false), rc.UseBatchOps(false))
			require.NoError(t, err)
			control := &hostBlobTestClient{lookup: func(hash string) error {
				if name == "unavailable" {
					return status.Error(codes.Unavailable, "cache is down")
				}
				if name == "cold" || name == "partial hit" && hash == chunks[1].digest.Hash {
					return status.Error(codes.NotFound, "missing host blob")
				}
				return io.EOF
			}}
			cache := &macHostBlobs{client: control, lease: "test-lease"}
			missing, err := cache.seed(t.Context(), cas, archive, blob, params)
			switch name {
			case "cold":
				require.NoError(t, err)
				require.ElementsMatch(t, chunks, missing)
				require.Empty(t, remote.splices)
				require.Empty(t, remote.uploads)
			case "full hit", "partial hit":
				require.NoError(t, err)
				require.Len(t, remote.splices, 1)
				request := <-remote.splices
				require.True(t, proto.Equal(blob.ToProto(), request.GetBlobDigest()))
				require.Equal(t, repb.ChunkingFunction_REP_MAX_CDC, request.GetChunkingFunction())
				for i, chunk := range chunks {
					require.True(t, proto.Equal(chunk.digest.ToProto(), request.GetChunkDigests()[i]))
				}
				if name == "full hit" {
					require.Empty(t, missing)
					require.Empty(t, remote.uploads)
				} else {
					require.Equal(t, []hostBlobChunk{chunks[1]}, missing)
					require.Len(t, remote.uploads, 1)
					require.Equal(t, chunks[1].digest, <-remote.uploads)
				}
			case "unavailable":
				require.Equal(t, codes.Unavailable, status.Code(err))
				require.Empty(t, missing)
				require.Empty(t, remote.splices)
				require.Empty(t, remote.uploads)
			}
		})
	}
}

func TestSeedWorkspacePayloads(t *testing.T) {
	dir := t.TempDir()
	files := make(map[digest.Digest]string)
	add := func(name string, n int) digest.Digest {
		data := make([]byte, n)
		dg := digest.NewFromBlob(data)
		files[dg] = filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(files[dg], data, 0600))
		return dg
	}
	add("small", 12)
	warm := add("already-in-worker", 4096)
	hit := add("on-host", 4097)
	miss := add("missing", 4098)
	remote := &hostBlobTestCAS{present: warm}
	conn := newHostBlobTestConnection(t, remote)
	cas, err := rc.NewClientFromConnection(t.Context(), "", conn, conn, rc.StartupCapabilities(false), rc.UseBatchOps(false))
	require.NoError(t, err)
	var seen []string
	control := &hostBlobTestClient{lookup: func(hash string) error {
		seen = append(seen, hash)
		if hash == hit.Hash {
			return io.EOF
		}
		return status.Error(codes.NotFound, "missing host blob")
	}}
	cache := &macHostBlobs{client: control, lease: "test-lease"}
	params := &repb.RepMaxCdcParams{MinChunkSizeBytes: 4096, HorizonSizeBytes: 8192}
	retain := cache.seedWorkspacePayloads(t.Context(), cas, files, params)
	require.ElementsMatch(t, []string{hit.Hash, miss.Hash}, seen)
	require.Equal(t, []hostBlobChunk{{digest: miss}}, retain)
}

func TestMacHostBlobChunkParameters(t *testing.T) {
	blob := digest.NewFromBlob([]byte("fixture"))
	for _, params := range []*repb.RepMaxCdcParams{
		{},
		{MinChunkSizeBytes: 4096, HorizonSizeBytes: 16 << 20},
		{MinChunkSizeBytes: 32 << 20, HorizonSizeBytes: 4096},
	} {
		_, err := hostBlobChunks(t.Context(), nil, blob, params)
		require.Error(t, err)
	}
	chunk, err := hostBlobChunks(t.Context(), nil, blob, &repb.RepMaxCdcParams{MinChunkSizeBytes: 4096})
	require.NoError(t, err)
	require.Equal(t, []hostBlobChunk{{digest: blob}}, chunk)
}

type hostBlobTestClient struct {
	mac.MachinesClient
	lookup func(string) error
}

func (c *hostBlobTestClient) Connect(ctx context.Context, _ ...grpc.CallOption) (mac.Machines_ConnectClient, error) {
	md, _ := metadata.FromOutgoingContext(ctx)
	if !slices.Equal(md.Get(mac.LeaseHeader), []string{"test-lease"}) || !slices.Equal(md.Get(mac.HostBlobHeader), []string{"seed"}) || len(md.Get(mac.HostBlobSizeHeader)) != 1 {
		return nil, status.Error(codes.InvalidArgument, "unexpected host blob metadata")
	}
	return &hostBlobTestStream{result: c.lookup(md.Get(mac.HostBlobDigestHeader)[0])}, nil
}

type hostBlobTestStream struct {
	mac.Machines_ConnectClient
	closed bool
	result error
}

func (s *hostBlobTestStream) CloseSend() error {
	s.closed = true
	return nil
}

func (s *hostBlobTestStream) Recv() (*mac.Bytes, error) {
	if !s.closed {
		return nil, status.Error(codes.InvalidArgument, "request was not half closed")
	}
	return nil, s.result
}

type hostBlobTestCAS struct {
	repb.UnimplementedContentAddressableStorageServer
	bspb.UnimplementedByteStreamServer
	present digest.Digest
	splices chan *repb.SpliceBlobRequest
	uploads chan digest.Digest
}

func (cas *hostBlobTestCAS) FindMissingBlobs(_ context.Context, in *repb.FindMissingBlobsRequest) (*repb.FindMissingBlobsResponse, error) {
	response := &repb.FindMissingBlobsResponse{}
	for _, dg := range in.GetBlobDigests() {
		if dg.Hash != cas.present.Hash {
			response.MissingBlobDigests = append(response.MissingBlobDigests, dg)
		}
	}
	return response, nil
}

func (cas *hostBlobTestCAS) SpliceBlob(_ context.Context, in *repb.SpliceBlobRequest) (*repb.SpliceBlobResponse, error) {
	cas.splices <- in
	return &repb.SpliceBlobResponse{BlobDigest: in.GetBlobDigest()}, nil
}

func (cas *hostBlobTestCAS) Write(stream bspb.ByteStream_WriteServer) error {
	var data []byte
	for {
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		data = append(data, req.GetData()...)
		if req.GetFinishWrite() {
			cas.uploads <- digest.NewFromBlob(data)
			return stream.SendAndClose(&bspb.WriteResponse{CommittedSize: int64(len(data))})
		}
	}
}

func newHostBlobTestConnection(t *testing.T, cas *hostBlobTestCAS) *grpc.ClientConn {
	t.Helper()
	listener := bufconn.Listen(1024 * 1024)
	server := grpc.NewServer()
	repb.RegisterContentAddressableStorageServer(server, cas)
	bspb.RegisterByteStreamServer(server, cas)
	go server.Serve(listener)
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient("passthrough:///test-cas", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
		return listener.DialContext(ctx)
	}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	return conn
}
