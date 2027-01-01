package dagql

import "sync"

// receiverStandIns holds the fields given StandsForReceiver.
var receiverStandIns sync.Map // of receiverStandIn

// receiverStandIn is such a field, by what a recorded call of it says: the name,
// and the type of its result, which is that of its receiver.
type receiverStandIn struct{ typeName, field string }

// StandsForReceiver marks a field of the engine's own whose result is the one it
// is called on, but for what the field copies onto it. A resolver makes such a
// call on the result of another and returns it as its own. So in a session's
// spans the result stands for the one it was made on, whose pending work shows
// under the same call, and no error path names the call. All of it is read from
// the recorded call, so it holds for a cache hit and after a restart.
//
// The field has to return the type that it is a field of.
func (field Field[T]) StandsForReceiver() Field[T] {
	var receiver T
	receiverStandIns.Store(receiverStandIn{receiver.Type().Name(), field.Spec.Name}, struct{}{})
	return field
}

// standsForReceiver is whether frame is a call of a field given
// StandsForReceiver.
func standsForReceiver(frame *ResultCall) bool {
	if frame == nil || frame.Receiver == nil || frame.Module != nil || frame.Type == nil {
		return false
	}
	_, ok := receiverStandIns.Load(receiverStandIn{frame.Type.NamedType, frame.Field})
	return ok
}

// stoodFor is the ID of the result that shared stands for in a session's spans,
// or 0.
func stoodFor(shared *sharedResult) sharedResultID {
	frame := shared.loadResultCall()
	if !standsForReceiver(frame) {
		return 0
	}
	return sharedResultID(frame.Receiver.ResultID)
}
