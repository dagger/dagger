package remotecache

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/remotecache/protocol"
	"github.com/dagger/dagger/engine/volumecopy"
)

const (
	// volumeIdleTimeout bounds how long a range of a copy's object goes
	// without a byte arriving: the blob store stopped sending it.
	volumeIdleTimeout = time.Minute
)

// VolumeGetter reads len(p) bytes of an object of a volume's copy, which
// address says where to download, from off. Its errors never name the address,
// which carries a signature.
type VolumeGetter func(ctx context.Context, address dagql.BlobAddress, off int64, p []byte) error

// volumeClient is the client that downloads the ranges of a copy's objects. It
// asks for HTTP/1.1 and keeps a connection for each range in flight, as the
// uploads' client does (uploadClient): one HTTP/2 connection carries far less
// than the many that a fill opens.
func volumeClient() *http.Client {
	client := uploadClient(volumeIdleTimeout)
	client.Transport.(*http.Transport).MaxIdleConnsPerHost = volumecopy.DefaultConnections
	return client
}

// getVolumeRange downloads a range of an object with one GET.
func getVolumeRange(client *http.Client, idle time.Duration) VolumeGetter {
	return func(ctx context.Context, address dagql.BlobAddress, off int64, p []byte) error {
		if len(p) == 0 {
			return nil
		}
		if address.ExpiresAtUnix != 0 && time.Now().Unix() >= address.ExpiresAtUnix {
			return errors.New("fetch: the address has expired")
		}
		ctx, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		stalled := time.AfterFunc(idle, func() { cancel(errFetchStalled) })
		defer stalled.Stop()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, address.URL, nil)
		if err != nil {
			return errors.New("fetch: invalid address")
		}
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", off, off+int64(len(p))-1))
		resp, err := client.Do(req)
		if err != nil {
			return fetchError(ctx, err)
		}
		defer resp.Body.Close()
		switch resp.StatusCode {
		case http.StatusPartialContent:
			var start, end, total int64
			if _, err := fmt.Sscanf(resp.Header.Get("Content-Range"), "bytes %d-%d/%d", &start, &end, &total); err != nil || start != off || end != off+int64(len(p))-1 {
				return errors.New("fetch: the response is not the range asked for")
			}
		case http.StatusOK:
			// A store that ignores a range sends the whole object, which is
			// the range asked for only when that is the whole object.
			if off != 0 || resp.ContentLength != int64(len(p)) {
				return errors.New("fetch: the store ignored the range")
			}
		default:
			return fmt.Errorf("fetch: %s", resp.Status)
		}
		if _, err := io.ReadFull(&idleBody{Reader: resp.Body, timer: stalled, idle: idle}, p); err != nil {
			return fetchError(ctx, err)
		}
		return nil
	}
}

// handleFillVolumes starts filling the engine's cache volumes from the copies
// the service sent, and answers at once: the fills go on in the background,
// and a step that mounts a volume meanwhile waits for it.
func (s *session) handleFillVolumes(env protocol.Envelope) {
	var req protocol.FillVolumes
	if err := env.Decode(&req); err != nil {
		_ = s.replyError(env, err)
		return
	}
	s.adapter.FillVolumes(req.Copies, s.cfg.getVolume)
	_ = s.reply(env, protocol.TypeFillingVolumes, protocol.FillingVolumes{})
}
