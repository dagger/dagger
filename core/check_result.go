package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/dagger/dagger/dagql"
	"github.com/vektah/gqlparser/v2/ast"
)

// CheckResult is what a check function returns to pass or fail with a report.
type CheckResult struct {
	ExitCode int                                            `field:"true" doc:"The status of the check: 0 passes, anything else fails."`
	Message  string                                         `field:"true" doc:"Why the check failed."`
	Report   dagql.Nullable[dagql.ObjectResult[*Directory]] `field:"true" doc:"The reports of the check, one subdirectory for each name."`
	Changes  dagql.Nullable[dagql.ObjectResult[*Changeset]] `field:"true" doc:"The changes that would fix the check."`
}

func (*CheckResult) Type() *ast.Type {
	return &ast.Type{NamedType: "CheckResult", NonNull: true}
}

func (*CheckResult) TypeDescription() string {
	return "The outcome of a check, with what it produced whether it passed or failed."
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
	if r.Report.Valid {
		result, err := attach(r.Report.Value)
		if err != nil {
			return nil, err
		}
		r.Report.Value = result.(dagql.ObjectResult[*Directory])
		owned = append(owned, result)
	}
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
	Report   uint64 `json:"report,omitempty"`
	Changes  uint64 `json:"changes,omitempty"`
}

var persistedCheckResultVisitor = persistedStructVisitor("", func(p *persistedCheckResult, w *persistedRefWalker) error {
	if err := w.child("report", &p.Report); err != nil {
		return err
	}
	return w.child("changes", &p.Changes)
})

func (r *CheckResult) EncodePersistedObject(_ context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	payload := persistedCheckResult{ExitCode: r.ExitCode, Message: r.Message}
	var err error
	if r.Report.Valid {
		if payload.Report, err = encodePersistedObjectRef(enc, r.Report.Value, "check result report"); err != nil {
			return dagql.PersistedObjectEncoding{}, err
		}
	}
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
	if payload.Report != 0 {
		report, err := loadPersistedObjectResultByResultID[*Directory](ctx, dec, payload.Report, "check result report")
		if err != nil {
			return nil, err
		}
		r.Report = dagql.NonNull(report)
	}
	if payload.Changes != 0 {
		changes, err := loadPersistedObjectResultByResultID[*Changeset](ctx, dec, payload.Changes, "check result changes")
		if err != nil {
			return nil, err
		}
		r.Changes = dagql.NonNull(changes)
	}
	return r, nil
}
