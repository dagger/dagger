//go:build !linux
// +build !linux

package snapshots

import "context"

type upperStamp struct{}

// StampUpper does nothing: there is no upper directory to look at.
func (sr *mutableRef) StampUpper(context.Context) error { return nil }

// UpperStatus reports UpperUnknown: there is no upper directory to look at.
func (sr *mutableRef) UpperStatus(context.Context) (UpperStatus, error) {
	return UpperUnknown, nil
}
