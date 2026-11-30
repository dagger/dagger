package dagui

import (
	"fmt"
	"strings"

	"github.com/dagger/dagger/dagql/call/callpbv1"
)

// dagql selects an element of a list with an "nth" frame: a call with the
// list call's Field (and arguments), Nth set to the element's 1-based index,
// and the list call as its receiver. Read as an ordinary selector, it repeats
// the list's field (.__evaluationItems.__evaluationItems), so a receiver
// chain renders it as an index on the selector it indexes instead:
// .__evaluationItems[26].

// Selector is one selector of a receiver chain as it renders.
type Selector struct {
	// Call is the call whose field and arguments the selector shows: for an
	// nth frame, the list call it indexes.
	Call *callpbv1.Call
	// Nth are the 1-based indexes the selector selects, outermost list
	// first: none for a plain call, one for an element of a list, more for
	// an element of a nested list.
	Nth []int64
	// Receiver is the digest the chain continues from, past the list call:
	// "" when the selector is the start of its chain.
	Receiver string
}

// SelectorOf returns how call renders as one selector of a receiver chain,
// merging nth frames into the list call they index. An nth frame whose list
// call isn't known keeps its own field and arguments, with its index.
func (db *DB) SelectorOf(call *callpbv1.Call) Selector {
	sel := Selector{Call: call}
	if call == nil {
		return sel
	}
	for sel.Call.Nth != 0 {
		list := db.NthList(sel.Call)
		if list == nil {
			break
		}
		sel.Nth = append([]int64{sel.Call.Nth}, sel.Nth...)
		sel.Call = list
	}
	if sel.Call.Nth != 0 {
		// an nth frame carrying its list call's selector itself
		sel.Nth = append([]int64{sel.Call.Nth}, sel.Nth...)
	}
	sel.Receiver = sel.Call.ReceiverDigest
	return sel
}

// NthList returns the list call that call, an nth frame, selects an element
// of: its receiver, when that's a list-typed call of the same field. It
// returns nil for any other call, or when the receiver isn't known.
func (db *DB) NthList(call *callpbv1.Call) *callpbv1.Call {
	if call == nil || call.Nth == 0 || call.ReceiverDigest == "" {
		return nil
	}
	list := db.Call(call.ReceiverDigest)
	if list == nil || list.Field != call.Field || list.Type.GetElem() == nil {
		// not a list: an nth frame carrying its list call's selector on an
		// element that has the same field, as children(...)#1 on
		// children(...)#2 -- the receiver is an element, not the list
		return nil
	}
	return list
}

// Indexed reports whether the selector selects an element of a list.
func (sel Selector) Indexed() bool {
	return len(sel.Nth) > 0
}

// Index renders the selector's indexes, as [26], or "" for none. Indexes are
// 1-based, matching dagql's own #26 in recipe dumps.
func (sel Selector) Index() string {
	var b strings.Builder
	for _, nth := range sel.Nth {
		fmt.Fprintf(&b, "[%d]", nth)
	}
	return b.String()
}

// Label is the selector's field and indexes, without arguments, as
// __evaluationItems[26].
func (sel Selector) Label() string {
	if sel.Call == nil {
		return ""
	}
	return sel.Call.Field + sel.Index()
}
