package dagql

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/dagger/dagger/engine/snapshots"
	"github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
)

var _ snapshots.PackProvider = (*partContentProvider)(nil)

// PackOf returns the pack the offer stores blob in, if it does.
func (p *partContentProvider) PackOf(blob digest.Digest) (digest.Digest, bool) {
	id, ok := p.packs[blob]
	return id, ok
}

// OpenPack opens the whole pack that holds blob, with one request to blob's
// address, which is the pack's. A retry status renews it through the
// demand's renewal, as a blob's address is.
func (p *partContentProvider) OpenPack(ctx context.Context, blob digest.Digest) (io.ReadCloser, error) {
	layer, ok := p.layer(blob)
	if !ok {
		return nil, partContentError(ctx, ocispecs.Descriptor{Digest: blob}, "provider", fmt.Errorf("unknown supplied blob %s", blob))
	}
	desc := layer.Descriptor
	address, renewed, err := p.address(ctx, blob, "")
	if err != nil {
		return nil, partContentError(ctx, desc, "provider", err)
	}
	for {
		stream, resp, err := p.get(ctx, address, 0, -1) //nolint:bodyclose // The body is handed to the stream wrapper, which closes it in stream.close and its context AfterFunc.
		if err != nil {
			return nil, partContentError(ctx, desc, "provider", err)
		}
		if _, retry := renewalRetryStatuses[resp.StatusCode]; retry {
			stream.close()
			err := fmt.Errorf("pack address returned HTTP %d", resp.StatusCode)
			if renewed {
				return nil, partContentError(ctx, desc, "provider", err)
			}
			next, _, renewErr := p.address(ctx, blob, address)
			if renewErr != nil {
				return nil, partContentError(ctx, desc, "provider", errors.Join(err, renewErr))
			}
			address, renewed = next, true
			continue
		}
		if err := acceptPack(resp); err != nil {
			stream.close()
			return nil, partContentError(ctx, desc, "provider", err)
		}
		p.stats.usedStreams(1)
		return &packBody{p: p, ctx: ctx, blob: blob, address: address, renewed: renewed, end: -1, stream: stream}, nil
	}
}

// OpenPackRange opens size bytes of the pack that holds blob, from off, with
// one ranged request to blob's address, which is the pack's, renewed as
// OpenPack's is.
func (p *partContentProvider) OpenPackRange(ctx context.Context, blob digest.Digest, off, size int64) (io.ReadCloser, error) {
	layer, ok := p.layer(blob)
	if !ok {
		return nil, partContentError(ctx, ocispecs.Descriptor{Digest: blob}, "provider", fmt.Errorf("unknown supplied blob %s", blob))
	}
	desc := layer.Descriptor
	address, renewed, err := p.address(ctx, blob, "")
	if err != nil {
		return nil, partContentError(ctx, desc, "provider", err)
	}
	for {
		stream, resp, err := p.get(ctx, address, off, off+size-1) //nolint:bodyclose // The body is handed to the stream wrapper, which closes it in stream.close and its context AfterFunc.
		if err != nil {
			return nil, partContentError(ctx, desc, "provider", err)
		}
		if _, retry := renewalRetryStatuses[resp.StatusCode]; retry {
			stream.close()
			err := fmt.Errorf("pack address returned HTTP %d", resp.StatusCode)
			if renewed {
				return nil, partContentError(ctx, desc, "provider", err)
			}
			next, _, renewErr := p.address(ctx, blob, address)
			if renewErr != nil {
				return nil, partContentError(ctx, desc, "provider", errors.Join(err, renewErr))
			}
			address, renewed = next, true
			continue
		}
		if err := acceptPackRange(resp, off); err != nil {
			stream.close()
			return nil, partContentError(ctx, desc, "provider", err)
		}
		p.stats.usedStreams(1)
		return &packBody{p: p, ctx: ctx, blob: blob, address: address, renewed: renewed, next: off, end: off + size - 1, stream: stream}, nil
	}
}

// acceptPackRange checks a response to a request for a pack's range from
// off: a partial response from off. Any other answer is the provider's error,
// and the part is computed.
func acceptPackRange(resp *http.Response, off int64) error {
	switch resp.StatusCode {
	case http.StatusPartialContent:
		var start, end, total int64
		value := resp.Header.Get("Content-Range")
		if _, err := fmt.Sscanf(value, "bytes %d-%d/%d", &start, &end, &total); err != nil || start != off {
			return fmt.Errorf("content range %q does not start at %d", value, off)
		}
		return nil
	default:
		return fmt.Errorf("pack HTTP status %d", resp.StatusCode)
	}
}

// acceptPack checks a response to a request for a whole pack: the object, or
// a partial response that is all of it.
func acceptPack(resp *http.Response) error {
	switch resp.StatusCode {
	case http.StatusOK:
		return nil
	case http.StatusPartialContent:
		var start, end, total int64
		value := resp.Header.Get("Content-Range")
		if _, err := fmt.Sscanf(value, "bytes %d-%d/%d", &start, &end, &total); err != nil || start != 0 || end != total-1 {
			return fmt.Errorf("content range %q is not the whole pack", value)
		}
		return nil
	default:
		return fmt.Errorf("pack HTTP status %d", resp.StatusCode)
	}
}

// packResumesEmpty is how many resumes in a row a pack body makes that read no
// byte before it gives an early end up: containerd's maxRetry in
// core/remotes/docker/httpreadseeker.go, where the local pull's resume stops.
// A byte read starts the count again, whether the reader returns it with the
// early end or before it. The most resumes in all is snapshots.MaxPackResumes.
const packResumesEmpty = 3

// packBody is a pack's response, read under the idle bound. When the response
// ends early, with io.ErrUnexpectedEOF, which is what the HTTP client reports
// for a body that ended cleanly before its Content-Length, it asks for the rest
// from the byte where it broke, as containerd's registry fetcher does for a
// layer (httpReadSeeker), and carries on reading. Any other failure of the
// read, such as the idle bound, a reset or a canceled context, ends it as it is.
// Whether the resume reads what the pack holds is checked where the bytes are
// used: a pack's header against its ID, and each member against its digest.
type packBody struct {
	p       *partContentProvider
	ctx     context.Context
	blob    digest.Digest
	address string
	renewed bool
	// next is the pack's next byte to read, and end the last byte of the
	// request, or -1 for one that runs to the object's end.
	next, end int64
	stream    *partHTTPStream
	// idle counts the resumes since the last byte read, and resumes all of the
	// body's. err is the error the body ended with, once it has one, which
	// every later read returns.
	idle, resumes int
	err           error
}

func (b *packBody) Read(p []byte) (int, error) {
	if b.err != nil {
		return 0, b.err
	}
	for {
		n, err := b.stream.Read(p)
		b.next += int64(n)
		if n > 0 {
			b.idle = 0
		}
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			return n, err
		}
		if rerr := b.resume(err); rerr != nil {
			b.err = rerr
			return n, rerr
		}
		if n > 0 {
			return n, nil
		}
	}
}

// resume asks for the pack from the byte where the response broke, on the
// same address, which one retry status renews as a pack's open does. It returns
// cause, the early end, when a bound is spent, and an error that has the
// cause and the failed request's when the request fails.
func (b *packBody) resume(cause error) error {
	if b.idle >= packResumesEmpty || b.resumes >= snapshots.MaxPackResumes {
		b.p.source.countPackResume(false)
		return cause
	}
	b.stream.close()
	failed := func(err error) error {
		b.p.source.countPackResume(false)
		return fmt.Errorf("%w; resuming at byte %d: %w", cause, b.next, err)
	}
	for {
		stream, resp, err := b.p.get(b.ctx, b.address, b.next, b.end) //nolint:bodyclose // The body is handed to the stream wrapper, which closes it in stream.close and its context AfterFunc.
		if err != nil {
			return failed(err)
		}
		if _, retry := renewalRetryStatuses[resp.StatusCode]; retry {
			stream.close()
			err := fmt.Errorf("pack address returned HTTP %d", resp.StatusCode)
			if b.renewed {
				return failed(err)
			}
			next, _, renewErr := b.p.address(b.ctx, b.blob, b.address)
			if renewErr != nil {
				return failed(errors.Join(err, renewErr))
			}
			b.address, b.renewed = next, true
			continue
		}
		if err := acceptPackRange(resp, b.next); err != nil {
			stream.close()
			return failed(err)
		}
		b.stream = stream
		b.idle++
		b.resumes++
		b.p.stats.resumed()
		b.p.source.countPackResume(true)
		return nil
	}
}

// Resumes is how many times the body resumed.
func (b *packBody) Resumes() int { return b.resumes }

func (b *packBody) Close() error {
	b.stream.close()
	return nil
}

// PackOf and OpenPack pass the provider's packs through. The pack's bytes,
// and the time blocked reading them, count as the install's.
func (p *countingProvider) PackOf(blob digest.Digest) (digest.Digest, bool) {
	packs, ok := p.InfoReaderProvider.(snapshots.PackProvider)
	if !ok {
		return "", false
	}
	return packs.PackOf(blob)
}

func (p *countingProvider) OpenPack(ctx context.Context, blob digest.Digest) (io.ReadCloser, error) {
	packs, ok := p.InfoReaderProvider.(snapshots.PackProvider)
	if !ok {
		return nil, fmt.Errorf("blob %s is not in a pack", blob)
	}
	body, err := packs.OpenPack(ctx, blob)
	if err != nil {
		return nil, err
	}
	return &countingBody{ReadCloser: body, read: &p.read, readNS: &p.readNS}, nil
}

func (p *countingProvider) OpenPackRange(ctx context.Context, blob digest.Digest, off, size int64) (io.ReadCloser, error) {
	ranges, ok := p.InfoReaderProvider.(snapshots.PackRangeProvider)
	if !ok {
		return nil, snapshots.ErrNoPackRanges
	}
	body, err := ranges.OpenPackRange(ctx, blob, off, size)
	if err != nil {
		return nil, err
	}
	return &countingBody{ReadCloser: body, read: &p.read, readNS: &p.readNS}, nil
}

type countingBody struct {
	io.ReadCloser
	read   *atomic.Int64
	readNS *atomic.Int64
}

// Resumes is how many times the wrapped body resumed, if it counts them.
func (b *countingBody) Resumes() int {
	if r, ok := b.ReadCloser.(interface{ Resumes() int }); ok {
		return r.Resumes()
	}
	return 0
}

func (b *countingBody) Read(p []byte) (int, error) {
	start := time.Now()
	n, err := b.ReadCloser.Read(p)
	b.readNS.Add(int64(time.Since(start)))
	b.read.Add(int64(n))
	return n, err
}
