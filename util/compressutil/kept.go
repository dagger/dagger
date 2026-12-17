package compressutil

import "weak"

// Kept keeps the idle items of one kind between uses, at most as many as its
// capacity, by weak pointers: the collector frees those that sit idle, as it
// would from a sync.Pool, and no more are kept than the capacity, whichever
// core gave them back. A sync.Pool keeps one item in a slot of each core's
// own, which no other core takes, and what it held before the last collection
// besides, so each core makes its own: on a 16-core engine filling the remote
// cache, 35 to 41 zstd encoders were alive at once, 284 to 333 MB of their
// history, and as many frame buffers and outputs, whether 4 frames could
// compress at once or 16.
type Kept[T any] struct {
	idle chan weak.Pointer[T]
}

// NewKept is a Kept of the given capacity.
func NewKept[T any](capacity int) *Kept[T] {
	return &Kept[T]{idle: make(chan weak.Pointer[T], capacity)}
}

// Get takes an idle item, or returns nil when none is left.
func (k *Kept[T]) Get() *T {
	for {
		select {
		case idle := <-k.idle:
			if v := idle.Value(); v != nil {
				return v
			}
		default:
			return nil
		}
	}
}

// Put keeps v idle, unless as many as the capacity are kept already. An item
// not kept is left to the collector.
func (k *Kept[T]) Put(v *T) {
	select {
	case k.idle <- weak.Make(v):
	default:
	}
}
