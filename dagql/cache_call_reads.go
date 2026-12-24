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
// the entry doesn't carry, since another call's entry would give a check that
// never made the call the record. The remote cache learns the call from the
// call's span (RemoteHolding.Call), and learns the record the same way: the
// span reports it as dagger.io/cache.call.reads, and the remote cache keeps it
// with the call it keeps, to send it with the call (TransferredCall.Reads).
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
	entry   entryFrame
}

// encodeCallReads makes the attribute a call reports its record by: the
// record as a bundle carries it (TransferredRead, whose classes are digests, so
// that it means the same to any cache), compressed and base64 encoded. A call
// whose request is the recipe of the entry it returned reports none: the call
// that made an entry beside another entry of its recipe is that entry's, and
// the Cloud keeps no call whose request is its entry's recipe (newKeptCall),
// which the record would go with. A record that can't be written is left out
// with a log, and one that is larger than maxCallReadsBytes compressed is left
// out and returns what it was. It reads the cache, so the caller holds no
// lock.
func (c *Cache) encodeCallReads(report callReadReport) (payload string, omittedBytes int) {
	if recipe, err := report.entry.recipeDigest(c); err == nil && recipe == report.request {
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
	enc, _, err := storedBodyCodec()
	if err != nil {
		slog.Warn("a call's read record is not reported: it can't be compressed", "plan", sent[0].Plan, "err", err)
		return "", 0
	}
	packed := enc.EncodeAll(raw, nil)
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
	_, dec, err := storedBodyCodec()
	if err != nil {
		return TransferredRead{}, err
	}
	raw, err := dec.DecodeAll(packed, nil)
	if err != nil {
		return TransferredRead{}, fmt.Errorf("call reads: %w", err)
	}
	var read TransferredRead
	if err := json.Unmarshal(raw, &read); err != nil {
		return TransferredRead{}, fmt.Errorf("call reads: %w", err)
	}
	return read, nil
}

// prepareCallReads makes the record a span reported with a call
// (RemoteHolding.Reads) as the Cloud keeps it, before the cache's lock is
// taken. The Cloud keeps it as the engine sent it, and does not make its plan
// or its return again (as it doesn't when it keeps those of a bundle's
// entries): an engine that is sent the record checks them when it indexes it.
// What the Cloud needs of it it checks, that the record names a function, a
// plan and its steps, and has classes of digests. A record that is not so is
// left out with a log, and the holding and its call are kept: what a function
// read is a cache of what it does. It returns nil when there is none to keep.
func prepareCallReads(key HolderKey, payload string) *preparedKeptRead {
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
	if err == nil {
		var prepared *preparedKeptRead
		if prepared, err = prepareKeptRead(read, map[digest.Digest][]byte{}); err == nil {
			return prepared
		}
	}
	slog.Warn("a call's read record is left out: it can't be kept", "cache", key.Cache, "number", key.Number, "err", err)
	return nil
}
