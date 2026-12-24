package resolver

import (
	"context"

	"github.com/containerd/containerd/v2/core/leases"
	cerrdefs "github.com/containerd/errdefs"
)

// ImagePullLeaseLabel marks the lease of an image pull in progress. A process
// that ends leaves it, for ReleaseLeasesAfterRestart to delete.
const ImagePullLeaseLabel = "dagger.io/image-pull"

// A pull owns its lease until the caller imports the image and releases it.
// Neither a fixed expiry nor an ambient caller lease can cover that lifetime.
func (r *Resolver) newPullLease(ctx context.Context) (context.Context, func(context.Context) error, error) {
	l, err := r.leaseManager.Create(ctx, leases.WithRandomID(), leases.WithLabels(map[string]string{
		ImagePullLeaseLabel: "true",
	}))
	if err != nil {
		return nil, nil, err
	}
	return leases.WithLease(ctx, l.ID), func(ctx context.Context) error {
		err := r.leaseManager.Delete(context.WithoutCancel(ctx), l)
		if cerrdefs.IsNotFound(err) {
			return nil
		}
		return err
	}, nil
}
