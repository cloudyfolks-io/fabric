package controller

import (
	"testing"

	"github.com/stretchr/testify/require"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
)

// Fails under -race when a reader takes a subnet from the IPAM map without its lock.
func TestIPAMSubnetReadsAreLocked(t *testing.T) {
	c := newFakeController(t).fakeController
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 100 {
			require.NoError(t, c.ipam.AddOrUpdateSubnet("other", "10.1.0.0/24", "10.1.0.1", nil))
			c.ipam.DeleteSubnet("other")
		}
	}()

	subnet := &fabricv1.Subnet{}
	subnet.Name = "other"
	for range 100 {
		c.exportSubnetIPAMInfo(subnet)
		c.exportSubnetIPAssignedInfo(subnet)
		_, err := c.checkIPOwnerExists(&fabricv1.IP{Spec: fabricv1.IPSpec{Subnet: "missing"}})
		require.NoError(t, err)
	}
	<-done
}
