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

// Check returns what applies, or why the interface is refused. Each direction takes the
// request, else the default of the Subnet, and never more than its maximum.
func Check(in Input) (Result, *netapi.Refusal) {
	if in.PublicIPv6 && !in.HasSecurityGroup {
		return Result{}, &netapi.Refusal{Reason: netv1.ReasonSecurityGroupRequired, Message: "a Subnet with a public IPv6 range takes only interfaces with a security group"}
	}
	var def, limit netv1.Rates
	if in.Bandwidth != nil {
		def, limit = in.Bandwidth.Default, in.Bandwidth.Max
	}
	ingress, refusal := effective("ingress", in.Requested.Ingress, def.Ingress, limit.Ingress)
	if refusal != nil {
		return Result{}, refusal
	}
	egress, refusal := effective("egress", in.Requested.Egress, def.Egress, limit.Egress)
	if refusal != nil {
		return Result{}, refusal
	}
	return Result{Effective: netv1.Rates{Ingress: ingress, Egress: egress}}, nil
}

func effective(direction string, requested, def, limit int32) (int32, *netapi.Refusal) {
	if limit > 0 && requested > limit {
		return 0, &netapi.Refusal{
			Reason:  netv1.ReasonBandwidthExceeded,
			Message: fmt.Sprintf("the %s rate %d Mbit/s is above the maximum %d of the Subnet", direction, requested, limit),
		}
	}
	rate := requested
	if rate == 0 {
		rate = def
	}
	if limit > 0 && (rate == 0 || rate > limit) {
		rate = limit
	}
	return rate, nil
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
