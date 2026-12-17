package dagql

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dagger/dagger/engine/snapshots"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
)

const packResumeURL = "https://fixed.invalid/resume/pack"

// packBodyFixture is the bytes of one pack behind the test transport, and the
// provider of an offer that stores one blob in it.
type packBodyFixture struct {
	transport *contentTestTransport
	source    *PartContentSource
	provider  *partContentProvider
	blob      digest.Digest
	data      []byte
}

// newPackBodyFixture serves size bytes at packResumeURL, whose responses fault
// changes. The bytes are no valid pack: the provider's bodies don't read what
// they carry.
func newPackBodyFixture(t *testing.T, size int, fault contentTestFault) packBodyFixture {
	t.Helper()
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(i % 251)
	}
	blob := digest.FromString("a member of the pack")
	desc := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageLayer, Digest: blob, Size: 1}
	transport := newContentTestTransport()
	transport.serve(packResumeURL, data)
	fault.stallAfter = -1
	transport.fault(packResumeURL, fault)
	offer := PersistedPartOffer{Chain: OfferedChain{
		Layers:    []snapshots.ExportLayer{{Descriptor: desc}},
		Addresses: map[digest.Digest]BlobAddress{blob: {URL: packResumeURL}},
		Packs:     map[digest.Digest]digest.Digest{blob: digest.FromString("the pack")},
	}}
	source := NewPartContentSource(transport)
	provider, ok := source.Provider(t.Context(), offer, &PartDemandState{}).(*partContentProvider)
	require.True(t, ok)
	provider.stats = &partInstallStats{}
	return packBodyFixture{transport: transport, source: source, provider: provider, blob: blob, data: data}
}

// cutAfter ends the responses numbered in cuts, from 1, after that many bytes.
func cutAfter(cuts map[int]int64) func(n int, start, length int64) (int64, bool) {
	return func(n int, start, length int64) (int64, bool) {
		after, ok := cuts[n]
		return after, ok
	}
}

// resumesOf is how many times body resumed.
func resumesOf(t *testing.T, body io.ReadCloser) int {
	t.Helper()
	r, ok := body.(interface{ Resumes() int })
	require.True(t, ok, "a pack's body counts its resumes")
	return r.Resumes()
}

// A response that a real HTTP server ends before its Content-Length, as the
// response of an object store does that closes the connection part-way, ends
// the client's read with io.ErrUnexpectedEOF, and the body resumes it: the
// early end that the other tests fake is the one net/http reports.
func TestPackBodyResumesAResponseARealServerCutShort(t *testing.T) {
	t.Parallel()
	data := make([]byte, 100<<10)
	for i := range data {
		data[i] = byte(i % 251)
	}
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var start, end int64
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		part := data[start : end+1]
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
		w.Header().Set("Content-Length", strconv.Itoa(len(part)))
		w.WriteHeader(http.StatusPartialContent)
		if requests.Add(1) == 1 {
			// Less than the declared length: the server closes the connection.
			part = part[:len(part)/2]
		}
		_, _ = w.Write(part)
	}))
	defer server.Close()
	blob := digest.FromString("a member of the pack")
	desc := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageLayer, Digest: blob, Size: 1}
	offer := PersistedPartOffer{Chain: OfferedChain{
		Layers:    []snapshots.ExportLayer{{Descriptor: desc}},
		Addresses: map[digest.Digest]BlobAddress{blob: {URL: server.URL + "/pack"}},
		Packs:     map[digest.Digest]digest.Digest{blob: digest.FromString("the pack")},
	}}
	source := NewPartContentSource(nil)
	provider, ok := source.Provider(t.Context(), offer, &PartDemandState{}).(*partContentProvider)
	require.True(t, ok)
	provider.stats = &partInstallStats{}
	body, err := provider.OpenPackRange(t.Context(), blob, 0, int64(len(data)))
	require.NoError(t, err)
	got, err := io.ReadAll(body)
	require.NoError(t, err)
	require.Equal(t, data, got)
	require.Equal(t, 1, resumesOf(t, body))
	require.EqualValues(t, 2, requests.Load())
	require.NoError(t, body.Close())
}

// A range of a pack whose response ends early is read to its end by asking for
// the rest from the byte where the response broke, each time it breaks.
func TestPackBodyResumesFromTheByteItBroke(t *testing.T) {
	t.Parallel()
	f := newPackBodyFixture(t, 1000, contentTestFault{earlyEnd: cutAfter(map[int]int64{1: 300, 2: 200})})
	body, err := f.provider.OpenPackRange(t.Context(), f.blob, 100, 600)
	require.NoError(t, err)
	got, err := io.ReadAll(body)
	require.NoError(t, err)
	require.Equal(t, f.data[100:700], got, "the range's bytes, once each, in order")
	require.Equal(t, 2, resumesOf(t, body))
	require.Equal(t, []string{"bytes=100-699", "bytes=400-699", "bytes=600-699"}, f.transport.ranges, "each resume asks for the rest of the range")
	require.EqualValues(t, 2, f.provider.stats.resumes.Load())
	require.EqualValues(t, 3, f.provider.stats.requests.Load(), "the resumes are requests too")
	require.Equal(t, map[string]uint64{"resumed": 2}, f.source.PackReads())
	require.NoError(t, body.Close())
	require.Zero(t, f.transport.open.Load(), "every response is closed")
}

// A whole pack, which has no end to ask for, resumes with an open range.
func TestPackBodyResumesAWholePack(t *testing.T) {
	t.Parallel()
	f := newPackBodyFixture(t, 500, contentTestFault{earlyEnd: cutAfter(map[int]int64{1: 120})})
	body, err := f.provider.OpenPack(t.Context(), f.blob)
	require.NoError(t, err)
	got, err := io.ReadAll(body)
	require.NoError(t, err)
	require.Equal(t, f.data, got)
	require.Equal(t, []string{"bytes=0-", "bytes=120-"}, f.transport.ranges)
	require.Equal(t, 1, resumesOf(t, body))
	require.NoError(t, body.Close())
	require.Zero(t, f.transport.open.Load())
}

// A body gives the early end up once it has resumed three times in a row
// without reading a byte, as containerd's fetcher does, and says so.
func TestPackBodyGivesUpAfterThreeResumesThatReadNothing(t *testing.T) {
	t.Parallel()
	f := newPackBodyFixture(t, 1000, contentTestFault{earlyEnd: func(int, int64, int64) (int64, bool) { return 0, true }})
	body, err := f.provider.OpenPackRange(t.Context(), f.blob, 0, 1000)
	require.NoError(t, err)
	got, err := io.ReadAll(body)
	require.Empty(t, got)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.Equal(t, 3, resumesOf(t, body), "the request, then three resumes: the fourth empty end is the error")
	require.EqualValues(t, 4, f.transport.count(packResumeURL))
	_, err = body.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.ErrUnexpectedEOF, "a later read has the same error")
	require.Equal(t, map[string]uint64{"resumed": 3, "resume_gave_up": 1}, f.source.PackReads(), "the early end is given up once, however often the body is read")
	require.NoError(t, body.Close())
	require.Zero(t, f.transport.open.Load())
}

// A body counts the resumes since the last byte it read, whether the reader
// returns that byte with the early end, as a TLS connection does when the
// close arrives with the last bytes, or before it: after bytes and then three
// empty ends, it gives up with the fourth resume that would have served the
// rest unasked.
func TestPackBodyGivesUpAfterThreeEmptyResumesHoweverTheEarlyEndComes(t *testing.T) {
	t.Parallel()
	for name, together := range map[string]bool{"the error after the bytes": false, "the error with the bytes": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newPackBodyFixture(t, 1000, contentTestFault{
				errWithData: together,
				earlyEnd: func(n int, _, _ int64) (int64, bool) {
					switch n {
					case 1:
						return 50, true
					case 2, 3, 4:
						return 0, true
					}
					return 0, false
				},
			})
			body, err := f.provider.OpenPackRange(t.Context(), f.blob, 0, 1000)
			require.NoError(t, err)
			got, err := io.ReadAll(body)
			require.Equal(t, f.data[:50], got)
			require.ErrorIs(t, err, io.ErrUnexpectedEOF)
			require.EqualValues(t, 4, f.transport.count(packResumeURL), "the request, and three resumes: no fourth, which would have served the rest")
			require.Equal(t, 3, resumesOf(t, body))
			require.Equal(t, map[string]uint64{"resumed": 3, "resume_gave_up": 1}, f.source.PackReads())
			require.NoError(t, body.Close())
			require.Zero(t, f.transport.open.Load())
		})
	}
}

// A resume that reads a byte starts the count of resumes in a row again, so a
// response that keeps breaking while it moves is read to its end.
func TestPackBodyResumesThatReadStartTheCountAgain(t *testing.T) {
	t.Parallel()
	f := newPackBodyFixture(t, 100, contentTestFault{earlyEnd: func(int, int64, int64) (int64, bool) { return 7, true }})
	body, err := f.provider.OpenPackRange(t.Context(), f.blob, 0, 100)
	require.NoError(t, err)
	got, err := io.ReadAll(body)
	require.NoError(t, err)
	require.Equal(t, f.data, got)
	require.Equal(t, 14, resumesOf(t, body), "7 bytes at a time: 15 requests")
	require.Equal(t, map[string]uint64{"resumed": 14}, f.source.PackReads())
	require.NoError(t, body.Close())
}

// A body resumes no more than snapshots.MaxPackResumes times in all, however
// much each reads.
func TestPackBodyStopsAtItsMostResumes(t *testing.T) {
	t.Parallel()
	const size = 5 * 1000
	f := newPackBodyFixture(t, size, contentTestFault{earlyEnd: func(int, int64, int64) (int64, bool) { return 5, true }})
	body, err := f.provider.OpenPackRange(t.Context(), f.blob, 0, size)
	require.NoError(t, err)
	got, err := io.ReadAll(body)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.Len(t, got, 5*(snapshots.MaxPackResumes+1), "every request of the body read its 5 bytes")
	require.Equal(t, snapshots.MaxPackResumes, resumesOf(t, body))
	require.EqualValues(t, snapshots.MaxPackResumes+1, f.transport.count(packResumeURL))
	require.Equal(t, map[string]uint64{"resumed": snapshots.MaxPackResumes, "resume_gave_up": 1}, f.source.PackReads())
	require.NoError(t, body.Close())
}

// A resume whose answer is not the rest of the range from the byte asked for
// is an error that has the early end and the answer, and the body asks no more.
func TestPackBodyDoesNotResumeFromAnotherAnswer(t *testing.T) {
	t.Parallel()
	for name, status := range map[string]int{"a whole object": 200, "a server error": 500} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newPackBodyFixture(t, 200, contentTestFault{earlyEnd: cutAfter(map[int]int64{1: 50}), statusAt: map[int]int{2: status}})
			body, err := f.provider.OpenPackRange(t.Context(), f.blob, 0, 200)
			require.NoError(t, err)
			got, err := io.ReadAll(body)
			require.Equal(t, f.data[:50], got)
			require.ErrorIs(t, err, io.ErrUnexpectedEOF)
			require.ErrorContains(t, err, "resuming at byte 50")
			require.ErrorContains(t, err, "pack HTTP status")
			require.EqualValues(t, 2, f.transport.count(packResumeURL))
			require.Zero(t, resumesOf(t, body))
			require.Equal(t, map[string]uint64{"resume_gave_up": 1}, f.source.PackReads())
			require.NoError(t, body.Close())
			require.Zero(t, f.transport.open.Load())
		})
	}
}

// Only an early end resumes: a read that fails another way, here a canceled
// context, ends with its error and asks for nothing more.
func TestPackBodyDoesNotResumeOtherErrors(t *testing.T) {
	t.Parallel()
	f := newPackBodyFixture(t, 1000, contentTestFault{})
	f.transport.fault(packResumeURL, contentTestFault{stallAfter: 100})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	body, err := f.provider.OpenPackRange(ctx, f.blob, 0, 1000)
	require.NoError(t, err)
	read := make(chan error, 1)
	go func() {
		_, err := io.ReadAll(body)
		read <- err
	}()
	require.Eventually(t, func() bool { return f.transport.served.Load() == 100 }, 10*time.Second, time.Millisecond)
	cancel()
	err = <-read
	require.Error(t, err)
	require.NotErrorIs(t, err, io.ErrUnexpectedEOF)
	require.EqualValues(t, 1, f.transport.count(packResumeURL))
	require.Zero(t, resumesOf(t, body))
	require.Empty(t, f.source.PackReads())
	require.NoError(t, body.Close())
}

// An address that expired while the pack was read is renewed once by the
// resume, as the open of a pack renews it, and the rest is read from the new
// address; the renewed address that is refused too is an error.
func TestPackBodyResumeRenewsItsAddressOnce(t *testing.T) {
	t.Parallel()
	const renewedURL = "https://renewed.invalid/resume/pack"
	for name, tc := range map[string]struct {
		refuseRenewed bool
	}{
		"the renewed address serves":     {},
		"the renewed address is refused": {refuseRenewed: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newPackBodyFixture(t, 400, contentTestFault{earlyEnd: cutAfter(map[int]int64{1: 150}), statusAt: map[int]int{2: 403}})
			f.transport.serve(renewedURL, f.data)
			renewedFault := contentTestFault{stallAfter: -1}
			if tc.refuseRenewed {
				renewedFault.statusAt = map[int]int{1: 403}
			}
			f.transport.fault(renewedURL, renewedFault)
			f.provider.renewalKey = "key"
			bridge := attachTestBridge(t, f.source)
			taken := renewalConsumer(t, bridge, func(request *RenewalRequest) RenewalReply {
				addresses := map[digest.Digest]BlobAddress{}
				for _, layer := range request.Layers {
					addresses[layer.Descriptor.Digest] = BlobAddress{URL: renewedURL}
				}
				return RenewalReply{ID: request.ID, Chain: request.Chain, Addresses: addresses}
			})
			f.provider.demand = &PartDemandState{target: PersistedPartAddress{Part: "snapshot"}}
			body, err := f.provider.OpenPackRange(t.Context(), f.blob, 0, 400)
			require.NoError(t, err)
			got, err := io.ReadAll(body)
			if tc.refuseRenewed {
				require.ErrorIs(t, err, io.ErrUnexpectedEOF)
				require.ErrorContains(t, err, "pack address returned HTTP 403")
				require.Equal(t, f.data[:150], got)
				require.Equal(t, map[string]uint64{"resume_gave_up": 1}, f.source.PackReads())
			} else {
				require.NoError(t, err)
				require.Equal(t, f.data, got)
				require.Equal(t, map[string]uint64{"resumed": 1}, f.source.PackReads())
			}
			require.Len(t, taken(), 1, "one renewal")
			require.EqualValues(t, 2, f.transport.count(packResumeURL), "the pack's request, and the resume the address refused")
			require.EqualValues(t, 1, f.transport.count(renewedURL))
			require.NoError(t, body.Close())
			require.Zero(t, f.transport.open.Load())
		})
	}
}
