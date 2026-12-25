package controller

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
)

// The alert on rejections needs the series before the first one.
func TestRejectionSeriesExist(t *testing.T) {
	require.Equal(t, 3, testutil.CollectAndCount(configRejected))
}
