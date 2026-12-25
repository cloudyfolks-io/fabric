package netapi

// HealthCheckSourceKey is the IPAM key of the address of a Subnet record that health checks
// come from, those of Services and of LoadBalancers. The annotation
// util.HealthCheckSourceAnnotation of the record is the durable claim.
func HealthCheckSourceKey(record string) string { return "Subnet//" + record }
