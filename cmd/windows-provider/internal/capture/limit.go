// Package capture bounds the data copied across the guest boundary.
package capture

import "bytes"

const MaxOutput = 1 << 20

type Buffer struct {
	buf      bytes.Buffer
	limit    int
	Overflow bool
}

func New(limit int) *Buffer { return &Buffer{limit: limit} }

// Drain the pipe even on overflow so a verbose process can exit normally.
func (b *Buffer) Write(p []byte) (int, error) {
	n := len(p)
	if left := b.limit - b.buf.Len(); n > left {
		b.Overflow = true
		p = p[:left]
	}
	_, _ = b.buf.Write(p)
	return n, nil
}

func (b *Buffer) Bytes() []byte  { return b.buf.Bytes() }
func (b *Buffer) String() string { return b.buf.String() }
