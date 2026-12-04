package schema

import (
	"context"
	"errors"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
)

func macDesktop(ctx context.Context, m dagql.ObjectResult[*core.Mac], _ struct{}) (dagql.ObjectResult[*core.Service], error) {
	res, err := dagql.NewObjectResultForCurrentCall(ctx, dagql.CurrentDagqlServer(ctx), &core.Service{MacDesktop: m.Self()})
	if err != nil {
		return res, err
	}
	return core.BindMacSession(ctx, res, true)
}

func tenantDesktop(ctx context.Context, t dagql.ObjectResult[*core.MacTenant], _ struct{}) (res dagql.ObjectResult[*core.Service], _ error) {
	tenant := t.Self()
	if tenant.Affinity == "" {
		return res, errors.New("create an exclusive Mac tenant to use its desktop")
	}
	if len(tenant.Secrets) > 0 {
		return res, errors.New("desktop requires an exclusive Mac tenant without secret variables")
	}
	res, err := dagql.NewObjectResultForCurrentCall(ctx, dagql.CurrentDagqlServer(ctx), &core.Service{
		MacDesktop: tenant.Machine.Self(), MacDesktopAffinity: tenant.Affinity,
	})
	if err != nil {
		return res, err
	}
	return core.BindMacSession(ctx, res, true)
}
