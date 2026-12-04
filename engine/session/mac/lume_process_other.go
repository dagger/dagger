//go:build !unix

package mac

import (
	"errors"
	"os/exec"
)

var errSharedLumeGateway = errors.New("shared Lume gateways require a Unix host")

func detachSharedGateway(*exec.Cmd) error { return errSharedLumeGateway }
func sharedGatewayExited(int) bool        { return false }
func killSharedGateway(int) error         { return errSharedLumeGateway }
