package schema

import (
	"context"
	"errors"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
)

func macContainerDesktop(ctx context.Context, c dagql.ObjectResult[*core.MacContainer], _ struct{}) (res dagql.ObjectResult[*core.Service], _ error) {
	if len(c.Self().Services) != 0 {
		return res, errors.New("Mac desktop does not yet support service bindings")
	}
	res, err := dagql.NewObjectResultForCurrentCall(ctx, dagql.CurrentDagqlServer(ctx), &core.Service{
		MacDesktop: c.Self().Machine.Self(), MacDesktopContainer: c,
	})
	if err != nil {
		return res, err
	}
	return core.BindMacSession(ctx, res, true)
}
