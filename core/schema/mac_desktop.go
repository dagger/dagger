package schema

import (
	"context"
	"errors"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
)

func macDesktop(_ context.Context, m dagql.ObjectResult[*core.Mac], _ struct{}) (*core.Service, error) {
	return &core.Service{MacDesktop: m.Self()}, nil
}

func tenantDesktop(ctx context.Context, t dagql.ObjectResult[*core.MacTenant], _ struct{}) (res dagql.ObjectResult[*core.Service], _ error) {
	tenant := t.Self()
	if tenant.Affinity == "" {
		return res, errors.New("Mac tenant desktop requires an exclusive tenant")
	}
	if len(tenant.Secrets) > 0 {
		return res, errors.New("Mac desktop cannot share an exclusive lease with secret variables")
	}
	res, err := dagql.NewObjectResultForCurrentCall(ctx, dagql.CurrentDagqlServer(ctx), &core.Service{
		MacDesktop: tenant.Machine.Self(), MacDesktopAffinity: tenant.Affinity,
	})
	if err != nil {
		return res, err
	}
	return core.BindMacSession(ctx, res, true)
}
