package dagql

import (
	"sync/atomic"
	"unsafe"

	"github.com/dagger/dagger/dagql/call"
)

// The memory a call frame holds, which the cache counts in its estimate so
// that what the estimate says follows what the frames take.
//
// A frame's memory is its spine, the frame's own struct and slices, which each
// frame has, and its nodes, its type, strings, receiver, module and arguments,
// which a clone or a decode allocates once and which every fork of the frame
// shares. The nodes have a record of their own (frameNodes), made when the
// frame is, and every fork of the frame points at the same record.
//   - A clone counts the nodes it allocates as it allocates them (cloneWith),
//     and a decode of a saved frame is counted by one walk before the frame is
//     used (sealBytes), so the numbers are on the frame before it is published
//     and counting it under the graph lock reads numbers and walks nothing.
//   - A fork records only its spine, and the digest strings it added, when it
//     is made (fork), so that a list's N elements count N spines and not N
//     copies of the DAG they share with the list's frame. A fork of a fork
//     points at the same record, so the record's lifetime does not depend on the
//     chain of spines that replaced one another.
//   - The cache counts a frame's spine while a result holds the frame, and the
//     record's bytes while a held frame points at it. Each frame has a count of
//     the results that hold it, and each record a count of the held frames that
//     point at it: the cache's total adds the bytes when a count goes from 0 to
//     1 and takes them away when it goes from 1 to 0 (hold, unhold). Each is a
//     few integer operations under the graph lock, with no copy and no walk, and
//     the record points at no frame, so a spine that is replaced is released as
//     it is replaced.
//
// A registered result holds exactly the frame it stores, and the cache keeps
// that true where it registers a result (putResultLocked), unregisters one
// (deleteResultLocked) and changes a registered result's frame
// (storeResultCallLocked), which does nothing when the frame is the one the
// result holds. Nothing else stores a frame in a registered result.

// frameNodes is the memory of the nodes that a clone or a decode of a frame
// allocated, everything but the frame's spine, with the count of the held frames
// that use them: the frame the clone or decode made and the forks of it.
type frameNodes struct {
	// bytes is what the nodes take, and extras the part of it that is the strings
	// of the extra digests the frame had. They don't change.
	bytes, extras int64
	// holders is how many frames that are held (they have a holder) point at the
	// record. It changes under the graph lock.
	holders atomic.Int32
}

const (
	resultCallBytes        = int64(unsafe.Sizeof(ResultCall{}))
	resultCallTypeBytes    = int64(unsafe.Sizeof(ResultCallType{}))
	resultCallRefBytes     = int64(unsafe.Sizeof(ResultCallRef{}))
	resultCallModuleBytes  = int64(unsafe.Sizeof(ResultCallModule{}))
	resultCallArgBytes     = int64(unsafe.Sizeof(ResultCallArg{}))
	resultCallLiteralBytes = int64(unsafe.Sizeof(ResultCallLiteral{}))
	frameNodesBytes        = int64(unsafe.Sizeof(frameNodes{}))
	extraDigestBytes       = int64(unsafe.Sizeof(call.ExtraDigest{}))
	pointerBytes           = int64(unsafe.Sizeof(uintptr(0)))
	stringHeaderBytes      = int64(unsafe.Sizeof(""))

	// resultCallDigestMemoBytes and resultCallModuleIDsMemoBytes are what the
	// memos a frame makes once it is used take, as an average for each spine, and
	// not what each memo takes where it exists. The digest memos are the recipe
	// digest (a string of 24 bytes, the digest being "xxh3:" and 16 hex digits)
	// and the content-preferred digest for telemetry (an object of 24 bytes behind
	// which is a string of 24), 72 bytes on a spine that has both. The module-ID
	// memo is an object of 32, and keeps the backing array of the IDs it holds
	// (8 bytes each, or 16 in a block the allocator shares). In a reachability profile of an
	// engine at rest, 70,791 charged spines held 2,107,392 bytes of digest memos
	// (29.8 a spine: 37,287 telemetry memo objects, and 13,234 recipe-digest
	// strings, which are not one for each spine that has one, since a frame can be
	// given a digest string that exists) and 1,283,840 bytes of module-ID memos
	// (18.1 a spine: 36,360 memos of 32, and 120,320 bytes of IDs). The memos are
	// filled in outside the graph lock
	// by whichever caller asks first, while a frame is held and let go of under it,
	// so a memo made in between would change what the last holder gives back:
	// counting each memo where it is made would need an atomic word of its own on
	// the frame.
	resultCallDigestMemoBytes    = 30
	resultCallModuleIDsMemoBytes = 18
	resultCallMemoBytes          = resultCallDigestMemoBytes + resultCallModuleIDsMemoBytes
)

// nodeBytes returns what the frame holds in itself: its struct, its strings, its
// type, its slices, and its module's struct and strings. It counts none of what
// its refs and arguments point to, which are nodes of their own.
func (frame *ResultCall) nodeBytes() int64 {
	n := resultCallBytes + resultCallMemoBytes +
		int64(len(frame.Field)+len(frame.SyntheticOp)+len(frame.View))
	for typ := frame.Type; typ != nil; typ = typ.Elem {
		n += resultCallTypeBytes + int64(len(typ.NamedType))
	}
	n += int64(cap(frame.EffectIDs)) * stringHeaderBytes
	for _, id := range frame.EffectIDs {
		n += int64(len(id))
	}
	n += int64(cap(frame.ExtraDigests)) * extraDigestBytes
	n += extraDigestStringBytes(frame.ExtraDigests)
	if mod := frame.Module; mod != nil {
		n += resultCallModuleBytes + int64(len(mod.Name)+len(mod.Ref)+len(mod.Pin))
	}
	n += int64(cap(frame.Args)+cap(frame.ImplicitInputs)) * pointerBytes
	return n
}

func extraDigestStringBytes(extras []call.ExtraDigest) int64 {
	var n int64
	for _, extra := range extras {
		n += int64(len(extra.Digest) + len(extra.Label))
	}
	return n
}

// nodeBytes returns what the argument holds in itself: its struct and its name.
func (arg *ResultCallArg) nodeBytes() int64 {
	return resultCallArgBytes + int64(len(arg.Name))
}

// nodeBytes returns what the literal holds in itself: its struct, its strings
// and bytes, and its slices.
func (lit *ResultCallLiteral) nodeBytes() int64 {
	return resultCallLiteralBytes +
		int64(len(lit.StringValue)+cap(lit.BytesValue)+len(lit.EnumValue)+
			len(lit.DigestedStringValue)+len(lit.DigestedStringDigest)) +
		int64(cap(lit.ListItems)+cap(lit.ObjectFields))*pointerBytes
}

// spineBytes returns the bytes a fork of a frame allocates: the frame and its
// four slices. It shares the type, the receiver, the module, the arguments and
// the strings with the frame it was forked from.
func (frame *ResultCall) spineBytes() int64 {
	return resultCallBytes + resultCallMemoBytes +
		int64(cap(frame.EffectIDs))*stringHeaderBytes +
		int64(cap(frame.ExtraDigests))*extraDigestBytes +
		int64(cap(frame.Args))*pointerBytes +
		int64(cap(frame.ImplicitInputs))*pointerBytes
}

// forkBytes returns the bytes a fork counts for itself: its spine, and the
// strings of the extra digests it refers to that the nodes it shares don't
// count, the digests teaches added. A frame with no record of its nodes, which
// no clone or decode made, counts its spine alone.
func (frame *ResultCall) forkBytes() int64 {
	n := frame.spineBytes()
	if nodes := frame.nodes; nodes != nil {
		n += max(0, extraDigestStringBytes(frame.ExtraDigests)-nodes.extras)
	}
	return n
}

// recordBytes records the memory of a frame that has all its nodes of its own,
// total bytes: its spine is its own, and the rest is the record of its nodes,
// with the record's own struct.
func (frame *ResultCall) recordBytes(total int64) {
	spine := frame.spineBytes()
	frame.ownBytes.Store(spine)
	frame.nodes = &frameNodes{bytes: total - spine + frameNodesBytes, extras: extraDigestStringBytes(frame.ExtraDigests)}
}

// totalBytes returns the bytes of the frame and of its nodes, the memory a
// result that is the only holder of both frees.
func (frame *ResultCall) totalBytes() int64 {
	n := frame.chargedBytes()
	if nodes := frame.nodes; nodes != nil {
		n += nodes.bytes
	}
	return n
}

// measureResultCall returns the bytes frame holds: the frame, what its
// receiver, module and arguments hold, and the frames its refs embed, each
// once. It is the walk that counts a frame no clone or fork made, and the
// reference the counts of the clone and the fork are checked against.
func measureResultCall(frame *ResultCall) int64 {
	var m resultCallMeasure
	m.frame(frame)
	return m.bytes
}

// sealBytes records the bytes the frame holds with one walk, as a frame with
// nodes of its own. A frame that is decoded or changed after its clone is
// sealed before it is published, and before a fork of it is made.
func (frame *ResultCall) sealBytes() {
	if frame != nil {
		frame.recordBytes(measureResultCall(frame))
	}
}

type resultCallMeasure struct {
	bytes int64
	// seen holds the embedded frames counted so far, made when the first is
	// met, since only a ref's Call can be shared inside a frame.
	seen map[*ResultCall]struct{}
}

func (m *resultCallMeasure) frame(frame *ResultCall) {
	if frame == nil {
		return
	}
	m.bytes += frame.nodeBytes()
	m.ref(frame.Receiver)
	if mod := frame.Module; mod != nil {
		m.ref(mod.ResultRef)
	}
	m.args(frame.Args)
	m.args(frame.ImplicitInputs)
}

func (m *resultCallMeasure) ref(ref *ResultCallRef) {
	if ref == nil {
		return
	}
	m.bytes += resultCallRefBytes
	if ref.Call == nil {
		return
	}
	if m.seen == nil {
		m.seen = map[*ResultCall]struct{}{}
	}
	if _, counted := m.seen[ref.Call]; counted {
		return
	}
	m.seen[ref.Call] = struct{}{}
	m.frame(ref.Call)
}

func (m *resultCallMeasure) args(args []*ResultCallArg) {
	for _, arg := range args {
		if arg == nil {
			continue
		}
		m.bytes += arg.nodeBytes()
		m.literal(arg.Value)
	}
}

func (m *resultCallMeasure) literal(lit *ResultCallLiteral) {
	if lit == nil {
		return
	}
	m.bytes += lit.nodeBytes()
	m.ref(lit.ResultRef)
	for _, item := range lit.ListItems {
		m.literal(item)
	}
	for _, field := range lit.ObjectFields {
		if field == nil {
			continue
		}
		m.bytes += field.nodeBytes()
		m.literal(field.Value)
	}
}

// chargedBytes returns the bytes the frame counts for itself: its spine when its
// creator recorded it with a record of its nodes, and else, for a frame made
// some other way, the walk of it, all of its memory. frame must not change after
// its first use. It never sets the frame's record, which is set before the
// frame is published.
func (frame *ResultCall) chargedBytes() int64 {
	if n := frame.ownBytes.Load(); n != 0 {
		return n
	}
	n := measureResultCall(frame)
	frame.ownBytes.Store(n)
	return n
}

// hold counts one more holder of frame, and returns the bytes that adds to the
// cache's total: the frame's spine when it is the first holder, and the bytes of
// its nodes when it is the first held frame that points at them. It is for a
// result that was registered with the frame or took it as its own.
func (frame *ResultCall) hold() int64 {
	if frame == nil || frame.holders.Add(1) != 1 {
		return 0
	}
	n := frame.chargedBytes()
	if nodes := frame.nodes; nodes != nil && nodes.holders.Add(1) == 1 {
		n += nodes.bytes
	}
	return n
}

// unhold counts one holder fewer, and returns the bytes that takes out of the
// cache's total: the frame's spine when it was the last holder, and the bytes of
// its nodes when it was the last held frame that pointed at them.
func (frame *ResultCall) unhold() int64 {
	if frame == nil || frame.holders.Add(-1) != 0 {
		return 0
	}
	n := frame.chargedBytes()
	if nodes := frame.nodes; nodes != nil && nodes.holders.Add(-1) == 0 {
		n += nodes.bytes
	}
	return n
}
