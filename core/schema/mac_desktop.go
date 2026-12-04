package schema

import (
	"context"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
)

func macDesktop(_ context.Context, m dagql.ObjectResult[*core.Mac], _ struct{}) (*core.Service, error) {
	return &core.Service{MacDesktop: m.Self()}, nil
}
