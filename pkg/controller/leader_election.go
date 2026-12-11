package controller

import (
	"context"
	"fmt"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
)

// LeaderElectionIdentity returns the identity of this process in the
// fabric-controller Lease: the pod name and a random suffix. A container that
// restarts in the same pod gets a new identity, so it never takes a Lease
// record written by its previous process as its own and waits for the Lease
// to expire like any other candidate.
func LeaderElectionIdentity(podName string) string {
	return fmt.Sprintf("%s_%s", podName, uuid.NewUUID())
}

// NewLeaderElector returns the elector of the fabric-controller Lease.
//
// ReleaseOnCancel stays off. client-go checks leadership in release() against
// the record it observed last, not against the record it has just read, so a
// leader that lost the Lease while the API server was slow overwrites the
// record of the new holder with an empty one when it gives up. A third
// process then takes the Lease while the new holder still runs as leader, and
// two controllers allocate addresses from two in-memory IPAMs. ReleaseLease
// gives the Lease up on a clean shutdown instead.
func NewLeaderElector(lock resourcelock.Interface, config LeaderElectionConfiguration, name string, callbacks leaderelection.LeaderCallbacks) (*leaderelection.LeaderElector, error) {
	return leaderelection.NewLeaderElector(leaderelection.LeaderElectionConfig{
		Lock:            lock,
		LeaseDuration:   config.LeaseDuration,
		RenewDeadline:   config.RenewDeadline,
		RetryPeriod:     config.RetryPeriod,
		Callbacks:       callbacks,
		ReleaseOnCancel: false,
		Name:            name,
	})
}

// ReleaseLease gives up the Lease when the current record names this process
// as its holder, so the next candidate does not wait for the Lease to expire.
// It reads the record first and writes it with the resource version it read,
// so it never clears a record that another candidate has taken. It reports
// whether it released the Lease.
func ReleaseLease(ctx context.Context, lock resourcelock.Interface) (bool, error) {
	record, _, err := lock.Get(ctx)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("failed to get lease %s: %w", lock.Describe(), err)
	}
	if record.HolderIdentity != lock.Identity() {
		return false, nil
	}

	now := metav1.Now()
	released := resourcelock.LeaderElectionRecord{
		LeaderTransitions:    record.LeaderTransitions,
		LeaseDurationSeconds: 1,
		RenewTime:            now,
		AcquireTime:          now,
	}
	if err := lock.Update(ctx, released); err != nil {
		return false, fmt.Errorf("failed to release lease %s: %w", lock.Describe(), err)
	}
	return true, nil
}
