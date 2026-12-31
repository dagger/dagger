package core

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/dagger/dagger/dagql"
	"github.com/vektah/gqlparser/v2/ast"
)

// ObservedDirectory is a directory that a container can only mount, so that
// everything that reads it is a process of an exec, whose reads the engine can
// record. A result that stands for such reads is keyed on what was read, not
// on the whole directory, so the type has no way to read it other than the
// mount.
type ObservedDirectory struct {
	Directory dagql.ObjectResult[*Directory]
}

func init() {
	dagql.ObservedType((&ObservedDirectory{}).Type().Name())
	// An exec is what reads one, through its mount.
	dagql.ObservedRun((&Container{}).Type().Name(), "withExec", execNotRun)
}

func (*ObservedDirectory) Type() *ast.Type {
	return &ast.Type{NamedType: "ObservedDirectory", NonNull: true}
}

func (*ObservedDirectory) TypeDescription() string {
	return "A directory that can only be mounted, so that the engine can record what is read of it. " +
		"Its ID is opaque: don't make what a check does depend on its value."
}

func (dir *ObservedDirectory) AttachDependencyResults(_ context.Context, _ dagql.AnyResult, attach func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	res, err := attach(dir.Directory)
	if err != nil {
		return nil, fmt.Errorf("attach observed directory: %w", err)
	}
	attached, ok := res.(dagql.ObjectResult[*Directory])
	if !ok {
		return nil, fmt.Errorf("observed directory has unexpected type %T", res)
	}
	dir.Directory = attached
	return []dagql.AnyResult{attached}, nil
}

func (dir *ObservedDirectory) EncodePersistedObject(_ context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	id, err := encodePersistedObjectRef(enc, dir.Directory, "observed directory")
	if err != nil {
		return dagql.PersistedObjectEncoding{}, err
	}
	return encodePersistedObjectPayload(id)
}

func (*ObservedDirectory) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, raw json.RawMessage) (dagql.Typed, error) {
	var id uint64
	if err := json.Unmarshal(raw, &id); err != nil {
		return nil, err
	}
	dir, err := loadPersistedObjectResultByResultID[*Directory](ctx, dec, id, "observed directory")
	if err != nil {
		return nil, err
	}
	return &ObservedDirectory{Directory: dir}, nil
}
