package schema

import (
	"context"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
)

func macContainerDesktop(ctx context.Context, c dagql.ObjectResult[*core.MacContainer], _ struct{}) (res dagql.ObjectResult[*core.Service], _ error) {
	res, err := dagql.NewObjectResultForCurrentCall(ctx, dagql.CurrentDagqlServer(ctx), &core.Service{
		MacDesktop: c.Self().Machine.Self(), MacDesktopContainer: c,
	})
	if err != nil {
		return res, err
	}
	return core.BindMacSession(ctx, res, true)
}
