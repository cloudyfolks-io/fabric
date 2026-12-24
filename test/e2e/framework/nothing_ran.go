package framework

import (
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/ginkgo/v2/types"
)

// Ginkgo calls a suite a success when all of its tests skip themselves, also
// with --fail-on-empty, which only looks at the filters.
var _ = ginkgo.ReportAfterSuite("At least one test ran", func(report ginkgo.Report) {
	if nothingRan(report) {
		ginkgo.Fail("no test ran: all of them were skipped")
	}
})

func nothingRan(report ginkgo.Report) bool {
	tests := report.SpecReports.WithLeafNodeType(types.NodeTypeIt)
	return len(tests) == tests.CountWithState(types.SpecStateSkipped|types.SpecStatePending)
}
