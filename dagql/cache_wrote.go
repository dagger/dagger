package dagql

import (
	"context"
	"log/slog"
	"slices"
	"strings"

	"github.com/opencontainers/go-digest"

	"github.com/dagger/dagger/engine/remotecache/protocol"
)

// Two runs of a step that can differ are two values, which nothing joins: what
// is computed over one finds nothing computed over the other. A step that runs
// a command often writes the same bytes each time all the same. Its Wrote says
// so: a digest of each output that the command wrote, by the content of its
// layer, and of each that it left as its inputs had it (protocol.Row.Wrote).
// Beside its own term, an entry whose Wrote is known has the term of
// protocol.WroteSelf over its call's inputs, which makes it equal to every
// entry of the step over equal inputs that wrote the same.
//
// An engine knows what a step wrote once it has run it and exported every
// output that it wrote, since a layer's hash is taken as the layer is made
// (snapshots.SnapshotManager.LayerHash). Its export then says so, and another
// cache learns it with the record.
//
// A step that writes a mounted regular file has no Wrote. An export of a File
// makes a layer of a copy of the file alone (snapshots.ImmutableRef
// .ExportFileChain), so the layer of the step's own output is never made and
// has no hash. Its runs stay apart, which finds less than it could and nothing
// wrong.

// StepOutputs are the outputs of a step that ran here, by their parts: those
// that its command wrote, and those that it left as its inputs had them.
type StepOutputs struct {
	Written   []PartKey
	Unchanged []PartKey
}

// StepOutputsHolder is a value that may be the one a step which runs a command
// made.
type StepOutputsHolder interface {
	// StepOutputs reports whether call is that step, and the outputs that its
	// run here gave, which are nil where the step hasn't run here.
	StepOutputs(call *ResultCall) (*StepOutputs, bool)
}

// wroteOutput is one output of a step, as its Wrote counts it: its part, and
// the hash of the layer that the command wrote, or "" for one it left as its
// inputs had it.
type wroteOutput struct {
	part  PartKey
	layer digest.Digest
}

// wroteDigest is the Wrote of a step with outputs, in any order.
func wroteDigest(outputs []wroteOutput) digest.Digest {
	slices.SortFunc(outputs, func(a, b wroteOutput) int { return strings.Compare(string(a.part), string(b.part)) })
	var encoded strings.Builder
	for _, output := range outputs {
		encoded.WriteString(string(output.part))
		encoded.WriteByte(0)
		encoded.WriteString(output.layer.String())
		encoded.WriteByte(0)
	}
	return digest.FromString(encoded.String())
}

// Why an export doesn't say what a step wrote.
const (
	wroteSaid        = "said"
	wroteRanNotHere  = "ranElsewhere"
	wroteNoOutput    = "outputIncomplete"
	wroteNoLayerHash = "outputWithoutLayerHash"
	wroteFailed      = "failed"
)

// stepWrote is the Wrote of a step that ran here with outputs step, whose
// record holds outputs, or "" and why.
func (c *Cache) stepWrote(ctx context.Context, step *StepOutputs, outputs []CapturedCodecOutput) (digest.Digest, string) {
	if step == nil {
		return "", wroteRanNotHere
	}
	wrote := make([]wroteOutput, 0, len(step.Written)+len(step.Unchanged))
	for _, part := range step.Unchanged {
		wrote = append(wrote, wroteOutput{part: part})
	}
	for _, part := range step.Written {
		i := slices.IndexFunc(outputs, func(output CapturedCodecOutput) bool {
			return len(output.Address.OutputPath) == 0 && output.Address.Part == part
		})
		if i < 0 || outputs[i].SnapshotID == "" || c.snapshotManager == nil {
			return "", wroteNoOutput
		}
		layer, known, err := c.snapshotManager.LayerHash(ctx, outputs[i].SnapshotID)
		if err != nil {
			slog.Warn("could not read the hash of a command's output layer", "part", part, "snapshot", outputs[i].SnapshotID, "error", err)
			return "", wroteFailed
		}
		if !known {
			return "", wroteNoLayerHash
		}
		wrote = append(wrote, wroteOutput{part: part, layer: layer})
	}
	return wroteDigest(wrote), wroteSaid
}

// sayWrote gives each value of an export's bundle whose step ran here its
// Wrote, once the content of every output that the step wrote has a hash, and
// teaches the entry the term that Wrote makes. values are the bundle's values
// of rows, in their order. It runs once the export's chains are open, which is
// when their layers have their hashes. A step's outputs can go in different
// exports, so it is the export that hashes the last of them that says it.
func (c *Cache) sayWrote(ctx context.Context, rows []*capturedTransferRow, values []TransferredValue) {
	type taught struct {
		row  *capturedTransferRow
		call frameTerm
		self digest.Digest
	}
	var terms []taught
	counts := map[string]int{}
	for i, row := range rows {
		// A held row without a copy of its record has none of its outputs
		// in the bundle.
		if !row.copied || row.frame == nil || !row.frame.canDiffer() {
			continue
		}
		holder, ok := UnwrapAs[StepOutputsHolder](row.version.payload.self)
		if !ok {
			continue
		}
		step, ok := holder.StepOutputs(row.frame)
		if !ok {
			continue
		}
		wrote, why := c.stepWrote(ctx, step, row.outputs)
		counts[why]++
		if wrote == "" {
			continue
		}
		values[i].Wrote = wrote
		term, err := c.frameTermOf(row.frame)
		if err != nil {
			slog.Warn("could not derive the term of what a command wrote", "result", row.shared.id, "error", err)
			continue
		}
		terms = append(terms, taught{row: row, call: term, self: protocol.WroteSelf(term.self, wrote)})
	}
	if len(counts) > 0 {
		slog.Info("remote cache export: what commands wrote",
			wroteSaid, counts[wroteSaid],
			wroteRanNotHere, counts[wroteRanNotHere],
			wroteNoOutput, counts[wroteNoOutput],
			wroteNoLayerHash, counts[wroteNoLayerHash],
			wroteFailed, counts[wroteFailed])
	}
	if len(terms) == 0 {
		return
	}
	provenance := make([][]egraphInputProvenanceKind, len(terms))
	for i, term := range terms {
		kinds, err := c.inputProvenanceForRefs(term.call.inputRefs)
		if err != nil {
			slog.Warn("could not derive the inputs of what a command wrote", "result", term.row.shared.id, "error", err)
			terms[i].self = ""
			continue
		}
		provenance[i] = kinds
	}
	c.egraphMu.Lock()
	defer c.egraphMu.Unlock()
	for i, term := range terms {
		res := term.row.shared
		// An entry that has been replaced since its capture holds another
		// run's value.
		if term.self == "" || c.resultsByID[res.id] != res || res.replacements != term.row.replacements {
			continue
		}
		c.teachGraphLocked(ctx, res, graphCall("", nil, term.self, term.call.inputs, provenance[i], false))
	}
}
