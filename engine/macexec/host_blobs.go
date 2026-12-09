package macexec

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	rc "github.com/bazelbuild/remote-apis-sdks/go/pkg/client"
	"github.com/bazelbuild/remote-apis-sdks/go/pkg/digest"
	"github.com/bazelbuild/remote-apis-sdks/go/pkg/uploadinfo"
	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	cdc "github.com/buildbarn/go-cdc"
	"github.com/dagger/dagger/engine/session/mac"
	"go.opentelemetry.io/otel/attribute"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type verifiedHostBlobInputsKey struct{}

// WithVerifiedHostBlobInputs permits host caching of the input archive after
// the engine has checked its provenance for persistent reuse.
func WithVerifiedHostBlobInputs(ctx context.Context) context.Context {
	return context.WithValue(ctx, verifiedHostBlobInputsKey{}, true)
}

func hostBlobInputsVerified(ctx context.Context) bool {
	verified, _ := ctx.Value(verifiedHostBlobInputsKey{}).(bool)
	return verified
}

type macHostBlobs struct {
	client        mac.MachinesClient
	lease         string
	retainOutputs bool
}

type hostBlobChunk struct {
	digest digest.Digest
	offset int64
}

const hostBlobTimeout = 30 * time.Second

func hostBlobChunks(ctx context.Context, file *os.File, blob digest.Digest, params *repb.RepMaxCdcParams) ([]hostBlobChunk, error) {
	minSize := int(params.GetMinChunkSizeBytes())
	horizon := int(params.GetHorizonSizeBytes())
	if minSize < 1024 || minSize > mac.MaxHostBlobSize/2 || horizon < 0 || horizon > 8<<20 || blob.Size/int64(minSize) >= 100000 {
		return nil, errors.New("unsupported Mac host blob chunk sizes")
	}
	if blob.Size < 2*int64(minSize) {
		return []hostBlobChunk{{digest: blob}}, nil
	}
	chunker := cdc.NewRepMaxContentDefinedChunker(&cdc.FastContentDefinedChunkerGearTable, minSize, horizon)
	reader := chunker.NewChunkReader(bufio.NewReaderSize(workspaceReader{ctx, file}, chunker.GetMaximumPeekSizeBytes()))
	var chunks []hostBlobChunk
	var offset int64
	for {
		data, err := reader.ReadNextChunk()
		if errors.Is(err, io.EOF) {
			if offset != blob.Size {
				return nil, errors.New("Mac archive size changed while computing its chunks")
			}
			return chunks, nil
		}
		if err != nil {
			return nil, err
		}
		chunks = append(chunks, hostBlobChunk{digest.NewFromBlob(data), offset})
		offset += int64(len(data))
	}
}

func forEachHostBlobChunk(parent context.Context, chunks []hostBlobChunk, visit func(context.Context, hostBlobChunk) error) error {
	group, ctx := errgroup.WithContext(parent)
	group.SetLimit(8)
	seen := make(map[digest.Digest]struct{}, len(chunks))
	for _, chunk := range chunks {
		if ctx.Err() != nil {
			break
		}
		if _, ok := seen[chunk.digest]; ok {
			continue
		}
		seen[chunk.digest] = struct{}{}
		group.Go(func() error { return visit(ctx, chunk) })
	}
	if err := group.Wait(); err != nil {
		return err
	}
	return parent.Err()
}

// Seed restores standard REAPI chunks and registers the archive digest in the
// worker CAS. The SDK falls back to sending the complete archive on a cold miss.
func (cache *macHostBlobs) seed(ctx context.Context, cas *rc.Client, archive string, blob digest.Digest, params *repb.RepMaxCdcParams) (missing []hostBlobChunk, rerr error) {
	ctx, span := startMacSpan(ctx, "Seed Mac input archive")
	defer endMacSpan(span, &rerr)
	ctx, cancel := context.WithTimeout(ctx, hostBlobTimeout)
	defer cancel()
	file, err := os.Open(archive)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	chunks, err := hostBlobChunks(ctx, file, blob, params)
	if err != nil {
		return nil, err
	}
	var lock sync.Mutex
	var hits int
	var bytes int64
	err = forEachHostBlobChunk(ctx, chunks, func(ctx context.Context, chunk hostBlobChunk) error {
		err := cache.transfer(ctx, "seed", chunk.digest)
		lock.Lock()
		defer lock.Unlock()
		switch status.Code(err) {
		case codes.OK:
			hits++
			bytes += chunk.digest.Size
			return nil
		case codes.NotFound:
			missing = append(missing, chunk)
			return nil
		default:
			return err
		}
	})
	span.SetAttributes(attribute.Int("dagger.io/mac.host_blob.hits", hits), attribute.Int("dagger.io/mac.host_blob.misses", len(missing)), attribute.Int64("dagger.io/mac.host_blob.hit_bytes", bytes), attribute.Int64("dagger.io/mac.host_blob.logical_bytes", blob.Size))
	if err != nil {
		return nil, err
	}
	if hits == 0 || len(chunks) == 1 {
		return missing, nil
	}
	var uploaded atomic.Int64
	err = forEachHostBlobChunk(ctx, missing, func(ctx context.Context, chunk hostBlobChunk) error {
		data := make([]byte, chunk.digest.Size)
		if _, err := file.ReadAt(data, chunk.offset); err != nil {
			return err
		}
		entry := uploadinfo.EntryFromBlob(data)
		if entry.Digest != chunk.digest {
			return errors.New("Mac input chunk changed while uploading")
		}
		_, moved, err := cas.UploadIfMissing(ctx, entry)
		uploaded.Add(moved)
		return err
	})
	span.SetAttributes(attribute.Int64("dagger.io/mac.host_blob.chunk_upload_bytes", uploaded.Load()))
	if err != nil {
		return missing, err
	}
	ordered := make([]*repb.Digest, len(chunks))
	for i, chunk := range chunks {
		ordered[i] = chunk.digest.ToProto()
	}
	_, err = repb.NewContentAddressableStorageClient(cas.CASConnection()).SpliceBlob(ctx, &repb.SpliceBlobRequest{
		InstanceName: cas.InstanceName, BlobDigest: blob.ToProto(), ChunkDigests: ordered,
		DigestFunction: repb.DigestFunction_SHA256, ChunkingFunction: repb.ChunkingFunction_REP_MAX_CDC,
	})
	return missing, err
}

// Retain newly downloaded payloads while the worker CAS is still available.
// The provider cache is optional, so a missed retain does not fail the action.
func (cache *macHostBlobs) retainWorkspacePayloads(ctx context.Context, dir string, blobs map[digest.Digest]*rc.TreeOutput, params *repb.RepMaxCdcParams) {
	ctx, cancel := context.WithTimeout(ctx, hostBlobTimeout)
	defer cancel()
	var chunks []hostBlobChunk
	for dg, out := range blobs {
		if ctx.Err() != nil {
			return
		}
		if dg.Size == 0 {
			continue
		}
		file, err := os.Open(filepath.Join(dir, out.Path))
		if err != nil {
			continue
		}
		parts, err := hostBlobChunks(ctx, file, dg, params)
		if closeErr := file.Close(); err == nil && closeErr == nil {
			chunks = append(chunks, parts...)
		}
	}
	_ = cache.retain(ctx, "output", chunks)
}

func (cache *macHostBlobs) retain(ctx context.Context, kind string, chunks []hostBlobChunk) (rerr error) {
	if len(chunks) == 0 {
		return nil
	}
	ctx, span := startMacSpan(ctx, "Retain Mac "+kind+" blobs")
	defer endMacSpan(span, &rerr)
	ctx, cancel := context.WithTimeout(ctx, hostBlobTimeout)
	defer cancel()
	span.SetAttributes(attribute.Int("dagger.io/mac.host_blob.chunks", len(chunks)))
	return forEachHostBlobChunk(ctx, chunks, func(ctx context.Context, chunk hostBlobChunk) error {
		return cache.transfer(ctx, "retain-"+kind, chunk.digest)
	})
}

// The provider copies the blob through the active lease's worker connection.
func (cache *macHostBlobs) transfer(ctx context.Context, operation string, blob digest.Digest) error {
	ctx, cancel := context.WithCancel(metadata.AppendToOutgoingContext(ctx,
		mac.LeaseHeader, cache.lease,
		mac.HostBlobHeader, operation,
		mac.HostBlobDigestHeader, blob.Hash,
		mac.HostBlobSizeHeader, strconv.FormatInt(blob.Size, 10),
	))
	defer cancel()
	stream, err := cache.client.Connect(ctx)
	if err != nil {
		return err
	}
	if err := stream.CloseSend(); err != nil {
		return err
	}
	_, err = stream.Recv()
	switch {
	case errors.Is(err, io.EOF):
		return nil
	case err == nil:
		return errors.New("Mac host blob transfer returned unexpected data")
	default:
		return err
	}
}
