package engineutil

import (
	"testing"

	"github.com/dagger/dagger/engine/session/git"
	"github.com/dagger/dagger/util/gitutil"
	"github.com/stretchr/testify/require"
)

func TestCheckoutStateError(t *testing.T) {
	require.NoError(t, checkoutStateError(&git.CheckoutStateResponse{
		Result: &git.CheckoutStateResponse_StateDigest{StateDigest: "state"},
	}))
	require.Error(t, checkoutStateError(&git.CheckoutStateResponse{}))

	for reported, want := range map[git.ErrorInfo_ErrorType]error{
		git.NOT_A_REPO:              gitutil.ErrGitNoRepo,
		git.NOT_FOUND:               ErrGitPackUnsupported,
		git.CHECKOUT_STATE_MISMATCH: ErrGitCheckoutStateChanged,
	} {
		err := checkoutStateError(&git.CheckoutStateResponse{
			Result: &git.CheckoutStateResponse_Error{Error: &git.ErrorInfo{Type: reported, Message: "why"}},
		})
		require.ErrorIs(t, err, want)
		require.ErrorContains(t, err, "why")
	}
}
