package framework

import (
	"testing"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/ginkgo/v2/types"
	"github.com/stretchr/testify/require"
)

func TestReleaseBranchSkipsNoTest(t *testing.T) {
	for _, branch := range []string{"", "main", "release-1.2", "release-1.13"} {
		t.Setenv("E2E_BRANCH", branch)
		f := &Framework{}
		f.parseEnv()
		require.False(t, f.VersionPriorTo(1, 18), "branch %q", branch)
	}
}

func TestNothingRan(t *testing.T) {
	report := func(states ...types.SpecState) ginkgo.Report {
		out := ginkgo.Report{SpecReports: types.SpecReports{{LeafNodeType: types.NodeTypeBeforeSuite, State: types.SpecStatePassed}}}
		for _, state := range states {
			out.SpecReports = append(out.SpecReports, types.SpecReport{LeafNodeType: types.NodeTypeIt, State: state})
		}
		return out
	}
	require.True(t, nothingRan(report()))
	require.True(t, nothingRan(report(types.SpecStateSkipped, types.SpecStatePending)))
	require.False(t, nothingRan(report(types.SpecStateSkipped, types.SpecStatePassed)))
	require.False(t, nothingRan(report(types.SpecStateSkipped, types.SpecStateFailed)))
}
