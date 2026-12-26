package controller

import (
	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

var (
	configRejected = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "fabric_gateway_config_rejected_total",
		Help: "Configurations that were not built (translate, snapshot) or that an Envoy refused (nack).",
	}, []string{"reason"})
	configBuilt = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "fabric_gateway_config_built_timestamp_seconds",
		Help: "When the configuration of Envoy was last built from the objects of the cluster.",
	})
)

func init() {
	metrics.Registry.MustRegister(configRejected, configBuilt)
	// An alert on the increase misses the first rejection when its series does not exist before.
	for _, reason := range []string{"translate", "snapshot", "nack"} {
		configRejected.WithLabelValues(reason)
	}
}
