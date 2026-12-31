package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/dagger/dagger/dagql"
	"github.com/vektah/gqlparser/v2/ast"
)

// CheckResult is what a check function returns to pass or fail with files to write.
type CheckResult struct {
	ExitCode int                                            `field:"true" doc:"The status of the check: 0 passes, anything else fails."`
	Message  string                                         `field:"true" doc:"What the check says of its run: why it failed, or a summary when it passed."`
	Changes  dagql.Nullable[dagql.ObjectResult[*Changeset]] `field:"true" doc:"The files the check gave to write, such as its reports or the fixes of what it found."`
}

func (*CheckResult) Type() *ast.Type {
	return &ast.Type{NamedType: "CheckResult", NonNull: true}
}

func (*CheckResult) TypeDescription() string {
	return "The outcome of a check, with the files it gave, whether it passed or failed."
}

// Failure is the error of a check with this outcome, or nil when it passed.
func (r *CheckResult) Failure() error {
	switch {
	case r.ExitCode == 0:
		return nil
	case r.Message != "":
		return errors.New(r.Message)
	default:
		return fmt.Errorf("check failed with exit code %d", r.ExitCode)
	}
}

func (r *CheckResult) Clone() *CheckResult {
	cp := *r
	return &cp
}

func (r *CheckResult) AttachDependencyResults(_ context.Context, _ dagql.AnyResult, attach func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	var owned []dagql.AnyResult
	if r.Changes.Valid {
		result, err := attach(r.Changes.Value)
		if err != nil {
			return nil, err
		}
		r.Changes.Value = result.(dagql.ObjectResult[*Changeset])
		owned = append(owned, result)
	}
	return owned, nil
}

type persistedCheckResult struct {
	ExitCode int    `json:"exitCode,omitempty"`
	Message  string `json:"message,omitempty"`
	Changes  uint64 `json:"changes,omitempty"`
}

var persistedCheckResultVisitor = persistedStructVisitor("", func(p *persistedCheckResult, w *persistedRefWalker) error {
	return w.child("changes", &p.Changes)
})

func (r *CheckResult) EncodePersistedObject(_ context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	payload := persistedCheckResult{ExitCode: r.ExitCode, Message: r.Message}
	var err error
	if r.Changes.Valid {
		if payload.Changes, err = encodePersistedObjectRef(enc, r.Changes.Value, "check result changes"); err != nil {
			return dagql.PersistedObjectEncoding{}, err
		}
	}
	return encodePersistedObjectPayload(payload)
}

func (*CheckResult) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, raw json.RawMessage) (dagql.Typed, error) {
	var payload persistedCheckResult
	if err := unmarshalPersistedPayload(raw, &payload); err != nil {
		return nil, fmt.Errorf("decode persisted check result: %w", err)
	}
	r := &CheckResult{ExitCode: payload.ExitCode, Message: payload.Message}
	if payload.Changes != 0 {
		changes, err := loadPersistedObjectResultByResultID[*Changeset](ctx, dec, payload.Changes, "check result changes")
		if err != nil {
			return nil, err
		}
		r.Changes = dagql.NonNull(changes)
	}
	return r, nil
}
