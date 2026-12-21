package schema

import (
	"context"
	"errors"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
)

func macContainerDesktop(ctx context.Context, c dagql.ObjectResult[*core.MacContainer], _ struct{}) (res dagql.ObjectResult[*core.Service], _ error) {
	// Desktop returns a port on the default client's loopback interface.
	// A socket provider can run on a different host.
	if c.Self().Machine.Self().Provider.Self() != nil {
		return res, errors.New("the Mac desktop requires the default client provider")
	}
	if len(c.Self().Services) != 0 {
		return res, errors.New("the Mac desktop does not yet support service bindings")
	}
	res, err := dagql.NewObjectResultForCurrentCall(ctx, dagql.CurrentDagqlServer(ctx), &core.Service{
		MacDesktop: c.Self().Machine.Self(), MacDesktopContainer: c,
	})
	if err != nil {
		return res, err
	}
	return core.BindMacSession(ctx, res, true)
}
