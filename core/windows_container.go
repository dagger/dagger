package core

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/session/windowsvm"
	"github.com/vektah/gqlparser/v2/ast"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

// WindowsContainer is an immutable command recipe. Each evaluation gets a
// fresh workspace. A system step makes the entire recipe private.
type WindowsContainer struct {
	plan *windowsvm.Plan
}

func NewWindowsContainer(exclusive bool) *WindowsContainer {
	return &WindowsContainer{plan: &windowsvm.Plan{Exclusive: exclusive}}
}

func (*WindowsContainer) Type() *ast.Type {
	return &ast.Type{NamedType: "WindowsContainer", NonNull: true}
}
func (*WindowsContainer) TypeDescription() string {
	return "An experimental Windows workspace for trusted commands. Each evaluation runs the command sequence from the start."
}

func (c *WindowsContainer) WithCommand(args []string, system bool) (*WindowsContainer, error) {
	if len(args) == 0 || args[0] == "" {
		return nil, errors.New("specify a Windows executable")
	}
	for _, arg := range args {
		if strings.ContainsRune(arg, 0) {
			return nil, errors.New("Windows arguments cannot contain NUL")
		}
	}
	next := NewWindowsContainer(c.plan.Exclusive || system)
	next.plan.Commands = append(slices.Clip(c.plan.Commands), &windowsvm.Command{Args: slices.Clone(args), System: system})
	return next, nil
}

func (c *WindowsContainer) Stdout(ctx context.Context, socket *Socket) (string, error) {
	if len(c.plan.Commands) == 0 {
		return "", errors.New("run a Windows command before reading stdout")
	}
	dagql.DeclinePersistence(ctx)
	var result *windowsvm.Result
	err := lookupOnSocket(metadata.NewOutgoingContext(ctx, nil), socket, func(ctx context.Context, cc grpc.ClientConnInterface) error {
		var err error
		result, err = windowsvm.NewProviderClient(cc).Execute(ctx, c.plan)
		return err
	})
	if err != nil {
		return "", err
	}
	return string(result.Stdout), nil
}
