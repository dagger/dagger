package dagql

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/dagger/dagger/engine/slog"
	"github.com/opencontainers/go-digest"
)

// What a call of a module function that returned the entry of another call
// reports of what the function read.
//
// The entry of a call that made it carries the records of the calls that made
// it, and goes with them to the remote cache (TransferredValue.Reads). A call
// that returned an entry another call made has a record of its own, which
// the engine doesn't send with the entry. The remote cache learns the call from
// the call's span (Observation.Call), and learns the record the same way: the
// span reports it as dagger.io/cache.call.reads, and the remote cache keeps it
// on the entry the call returned, apart from the entry's own, and sends it with
// the entry (TransferredValue.ReturnedReads).
// A call whose record is its entry's own (it made the entry, or its record is
// the one the call that did has, as a call answered by that record has)
// reports none: the entry carries it. So does a call whose request is its
// entry's recipe, which made an entry beside another of its recipe: the Cloud
// keeps no call for it.

// maxCallReadsBytes is the most a record may be, compressed, to be reported
// with its call. A record that is more is left out, and the span says what it
// would have taken (CacheDecision.CallReadsOmittedBytes): a span is exported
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

// encodeCallReads makes the attribute a call reports its record by: the
// record as a bundle carries it (TransferredRead, whose classes are digests, so
// that it means the same to any cache), compressed and base64 encoded. A call
// whose request is the recipe of the entry it returned reports none: the call
// that made an entry beside another entry of its recipe is that entry's, and
// the Cloud keeps nothing of a call whose request is its entry's recipe. A
// record that can't be written is left out with a log, and one that is larger
// than maxCallReadsBytes compressed is left out and returns what it was. It
// reads the cache, so the caller holds no lock.
func (c *Cache) encodeCallReads(report callReadReport) (payload string, omittedBytes int) {
	if recipe, err := report.entry.deriveRecipeDigest(c); err == nil && recipe == report.request {
		return "", 0
	}
	sent := c.transferredReads([]capturedRead{report.read}, map[*ReadPlan]json.RawMessage{})
	if len(sent) != 1 {
		return "", 0
	}
	raw, err := json.Marshal(sent[0])
	if err != nil {
		slog.Warn("a call's read record is not reported: it can't be written", "plan", sent[0].Plan, "err", err)
		return "", 0
	}
	codecs, err := recordJSONCodec()
	if err != nil {
		slog.Warn("a call's read record is not reported: it can't be compressed", "plan", sent[0].Plan, "err", err)
		return "", 0
	}
	packed := codecs.encoder.EncodeAll(raw, nil)
	if len(packed) > maxCallReadsBytes {
		return "", len(packed)
	}
	return base64.StdEncoding.EncodeToString(packed), 0
}

// decodeCallReads is encodeCallReads's inverse, as far as the record goes: the
// record is not checked (decodeTransferredRead).
func decodeCallReads(payload string) (TransferredRead, error) {
	packed, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return TransferredRead{}, fmt.Errorf("call reads: %w", err)
	}
	codecs, err := recordJSONCodec()
	if err != nil {
		return TransferredRead{}, err
	}
	raw, err := codecs.decoder.DecodeAll(packed, nil)
	if err != nil {
		return TransferredRead{}, fmt.Errorf("call reads: %w", err)
	}
	var read TransferredRead
	if err := json.Unmarshal(raw, &read); err != nil {
		return TransferredRead{}, fmt.Errorf("call reads: %w", err)
	}
	return read, nil
}

// checkedCallReads returns the record a call reported (encodeCallReads), or nil,
// with a log, for one that a store can't keep: its plan and its return, which only
// an engine makes again, aren't checked.
func checkedCallReads(key HolderKey, payload string) *TransferredRead {
	if payload == "" {
		return nil
	}
	read, err := decodeCallReads(payload)
	if err == nil {
		switch {
		case read.Base == "" || read.Plan == "":
			err = errors.New("it has no base or plan")
		case len(read.Steps) < len("[]") || read.Steps[0] != '[':
			err = errors.New("its steps are not a list")
		default:
			err = checkReadClasses(read)
		}
	}
	if err != nil {
		slog.Warn("a call's read record is left out: it can't be kept", "cache", key.Cache, "number", key.Number, "err", err)
		return nil
	}
	return &read
}
