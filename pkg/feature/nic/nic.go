// Package nic is the one check of an interface when a pod attaches.
package nic

import (
	"fmt"
	"strconv"

	netv1 "github.com/cloudyfolks-io/fabric/api/network/v1"
	"github.com/cloudyfolks-io/fabric/pkg/netapi"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

// Input is what the Subnet of the interface and the pod say.
type Input struct {
	Bandwidth        *netv1.Bandwidth
	Requested        netv1.Rates
	PublicIPv6       bool
	HasSecurityGroup bool
}

// Result is what applies to the interface.
type Result struct {
	Effective netv1.Rates
}

// Check returns what applies, or why the interface is refused.
func Check(Input) (Result, *netapi.Refusal) {
	return Result{}, &netapi.Refusal{Reason: netv1.ReasonNotProgrammed, Message: netapi.NotBuilt("nic.Check").Error()}
}

// Annotations are the annotations that carry the result to the daemon. A nil value removes one.
func Annotations(provider string, r Result) map[string]any {
	annotation := func(rate int32) any {
		if rate == 0 {
			return nil
		}
		return strconv.Itoa(int(rate))
	}
	return map[string]any{
		fmt.Sprintf(util.EffectiveIngressRateAnnotationTemplate, provider): annotation(r.Effective.Ingress),
		fmt.Sprintf(util.EffectiveEgressRateAnnotationTemplate, provider):  annotation(r.Effective.Egress),
	}
}
