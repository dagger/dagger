package dagql

import (
	"encoding/json"

	"github.com/opencontainers/go-digest"

	"github.com/dagger/dagger/engine/remotecache/protocol"
	"github.com/dagger/dagger/engine/slog"
)

// What a call of a module function that returned the entry of another call
// reports of what the function read.
//
// The entry of a call that made it carries the records of the calls that made
// it, and goes with them to the remote cache (TransferredValue.Reads). A call
// that returned an entry another call made has records of its own, which
// the engine doesn't send with the entry. The remote cache learns the call from
// the call's span (CacheDecision.ExtraDigests), and learns the records the same
// way: the span reports them as dagger.io/cache.call.reads, and the remote cache
// keeps them on the entry the call returned, apart from the entry's own, and sends
// them with the entry (TransferredValue.ReturnedReads).
// A call whose record is its entry's own (it made the entry, or its record is
// the one the call that did has, as a call answered by that record has)
// reports none: the entry carries it. So does a call whose request is its
// entry's recipe, which made an entry beside another of its recipe: the Cloud
// keeps no call for it.

// maxCallReadsBytes is the most the records of a call may be, compressed, to be reported
// with it. If they are more, those that matter least are left out, and the span says what
// they would all have taken (CacheDecision.CallReadsOmittedBytes): a span is exported
// whole, and one record's classes can be long.
const maxCallReadsBytes = 16 << 10

// callReadReport is the record a call reports with itself, copied as an
// export copies a record, with what says whether the Cloud can keep it.
type callReadReport struct {
	read capturedRead
	// request is the call's request digest, and entry the call frame of the
	// entry it returned.
	request digest.Digest
	entry   *ResultCall
}

// encodeCallReads makes the attribute a call reports its records by, the most useful first:
// each as a bundle carries it (TransferredRead, whose classes are digests, so
// that it means the same to any cache), compressed and base64 encoded. A call
// whose request is the recipe of the entry it returned reports none: the call
// that made an entry beside another entry of its recipe is that entry's, and
// the Cloud keeps nothing of a call whose request is its entry's recipe. A
// record that can't be written is left out with a log, and so are the last ones, as long as
// they are larger than maxCallReadsBytes compressed, of which it returns what all were. It
// reads the cache, so the caller holds no lock.
func (c *Cache) encodeCallReads(reports []*callReadReport) (payload string, omittedBytes int) {
	var sent []TransferredRead
	for _, report := range reports {
		if recipe, err := report.entry.deriveRecipeDigest(c); err == nil && recipe == report.request {
			continue
		}
		sent = append(sent, c.transferredReads([]capturedRead{report.read}, map[*ReadPlan]json.RawMessage{})...)
	}
	for ; len(sent) > 0; sent = sent[:len(sent)-1] {
		payload, packedBytes, err := protocol.EncodeCallReads(sent)
		if err != nil {
			slog.Warn("a call's read records are not reported: they can't be encoded", "plan", sent[0].Plan, "err", err)
			return "", omittedBytes
		}
		if packedBytes <= maxCallReadsBytes {
			return payload, omittedBytes
		}
		if omittedBytes == 0 {
			omittedBytes = packedBytes
		}
	}
	return "", omittedBytes
}
