package controller

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// TestDBStatusEchoHasADeadline checks that the health echo of the OVN
// databases ends with the OVN timeout. The echo holds the read lock of the
// OVSDB client, which cannot drop a dead connection while a call holds it: an
// echo without a deadline kept the controller off the new raft leader for
// 113 s after a host cut in S1-B.
func TestDBStatusEchoHasADeadline(t *testing.T) {
	fc, err := newFakeControllerWithOptions(t, nil)
	require.NoError(t, err)
	c := fc.fakeController
	c.config.OvnTimeout = 1
	hasDeadline := func(ctx context.Context) error {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("the echo has no deadline")
			return nil
		}
		<-ctx.Done() // a dead server never answers
		return ctx.Err()
	}
	fc.mockOvnClient.EXPECT().Echo(gomock.Any()).DoAndReturn(hasDeadline)
	fc.mockOvnSbClient.EXPECT().Echo(gomock.Any()).DoAndReturn(hasDeadline)
	start := time.Now()
	c.dbStatus()
	require.Less(t, time.Since(start), 3*time.Second)
	require.Equal(t, 1, c.dbFailureCount)
}
