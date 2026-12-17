package engine

import "net/http"

// SessionHTTP2Config keeps a stalled socket from blocking other requests on
// the same HTTP/2 connection. By default one stream can consume the entire
// connection window. Give each stream room in the connection window at every
// hop, including nested sessions. HTTP/2 allocates buffers as data arrives.
func SessionHTTP2Config() *http.HTTP2Config {
	const (
		maxStreams = 250 // net/http default
		window     = 256 << 10
	)
	return &http.HTTP2Config{
		MaxConcurrentStreams:          maxStreams,
		MaxReceiveBufferPerStream:     window,
		MaxReceiveBufferPerConnection: maxStreams * window,
	}
}
