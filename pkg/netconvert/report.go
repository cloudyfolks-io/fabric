package netconvert

import (
	"fmt"
	"slices"
	"strings"
)

// ReportFile holds the Report of a plan.
const ReportFile = "report.json"

// Finding is one thing about one old object.
type Finding struct {
	Object string `json:"object"` // group/kind namespace/name
	Reason string `json:"reason"`
}

// Report says what a conversion makes and what it does not. The converter of the region
// reads it as it is.
type Report struct {
	Converted map[string]int `json:"converted"`
	// Skipped is what stays as it is, and what a person should know.
	Skipped []Finding `json:"skipped,omitempty"`
	// Blocked is what the public API cannot express. Apply refuses a plan with such a finding.
	Blocked []Finding `json:"blocked,omitempty"`
}

func ref(kind, name string) string {
	return "fabric.cloudyfolks.io/" + kind + " " + name
}

func (c *converter) block(object, format string, args ...any) {
	if slices.Contains(c.mapping.Accept, object) {
		c.skip(object, "accepted: "+format, args...)
		return
	}
	c.report.Blocked = append(c.report.Blocked, Finding{Object: object, Reason: fmt.Sprintf(format, args...)})
}

func (c *converter) skip(object, format string, args ...any) {
	c.report.Skipped = append(c.report.Skipped, Finding{Object: object, Reason: fmt.Sprintf(format, args...)})
}

func sortFindings(findings []Finding) {
	slices.SortFunc(findings, func(a, b Finding) int {
		if n := strings.Compare(a.Object, b.Object); n != 0 {
			return n
		}
		return strings.Compare(a.Reason, b.Reason)
	})
}
