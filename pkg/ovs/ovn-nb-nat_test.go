package ovs

import (
	"testing"

	"github.com/stretchr/testify/require"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	ovsclient "github.com/cloudyfolks-io/fabric/pkg/ovsdb/client"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
)

func newNat(natType, externalIP, logicalIP string, options ...func(nat *ovnnb.NAT)) *ovnnb.NAT {
	nat := &ovnnb.NAT{
		UUID:       ovsclient.NamedUUID(),
		Type:       natType,
		ExternalIP: externalIP,
		LogicalIP:  logicalIP,
	}

	for _, option := range options {
		option(nat)
	}

	return nat
}

func (suite *OvnClientTestSuite) testCreateNats() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	lrName := "test-create-nats-lr"
	externalIPs := []string{"192.168.30.254", "192.168.30.253"}
	logicalIPs := []string{"10.250.0.4", "10.250.0.5"}
	nats := make([]*ovnnb.NAT, 0, 5)

	err := nbClient.CreateLogicalRouter(lrName)
	require.NoError(t, err)

	for _, logicalIP := range logicalIPs {
		nat, err := nbClient.newNat(lrName, "snat", externalIPs[0], logicalIP, "", "")
		require.NoError(t, err)

		nats = append(nats, nat)
	}

	for _, externalIP := range externalIPs {
		nat, err := nbClient.newNat(lrName, "dnat_and_snat", externalIP, logicalIPs[0], "", "")
		require.NoError(t, err)

		nats = append(nats, nat)
	}

	err = nbClient.CreateNats(lrName, append(nats, nil)...)
	require.NoError(t, err)

	lr, err := nbClient.GetLogicalRouter(lrName, false)
	require.NoError(t, err)

	for _, logicalIP := range logicalIPs {
		nat, err := nbClient.GetNat(lrName, "snat", externalIPs[0], logicalIP, false)
		require.NoError(t, err)

		require.Contains(t, lr.Nat, nat.UUID)
	}

	for _, externalIP := range externalIPs {
		nat, err := nbClient.GetNat(lrName, "dnat_and_snat", externalIP, logicalIPs[0], false)
		require.NoError(t, err)

		require.Contains(t, lr.Nat, nat.UUID)
	}

	nilNats := make([]*ovnnb.NAT, 0)
	err = nbClient.CreateNats(lrName, nilNats...)
	require.Error(t, err)

	err = nbClient.CreateNats(lrName)
	require.ErrorContains(t, err, "nats is empty")

	failedNbClient := suite.failedOvnNBClient
	err = failedNbClient.CreateNats(lrName, nats...)
	require.Error(t, err)
}

func (suite *OvnClientTestSuite) testEnsureSnat() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	failedNbClient := suite.failedOvnNBClient
	lrName := "test-ensure-snat-lr"
	externalIP := "192.168.30.254"
	logicalIP := "10.250.0.4"
	natType := ovnnb.NATTypeSNAT

	err := nbClient.CreateLogicalRouter(lrName)
	require.NoError(t, err)

	t.Run("create snat", func(t *testing.T) {
		err = nbClient.EnsureSnat(lrName, externalIP, logicalIP)
		require.NoError(t, err)

		lr, err := nbClient.GetLogicalRouter(lrName, false)
		require.NoError(t, err)

		nat, err := nbClient.GetNat(lrName, natType, externalIP, logicalIP, false)
		require.NoError(t, err)

		require.Contains(t, lr.Nat, nat.UUID)
	})

	t.Run("create snat with different external ip", func(t *testing.T) {
		externalIP := "192.168.30.253"
		err = nbClient.EnsureSnat(lrName, externalIP, logicalIP)
		require.NoError(t, err)

		nat, err := nbClient.GetNat(lrName, natType, externalIP, logicalIP, false)
		require.NoError(t, err)
		require.Equal(t, externalIP, nat.ExternalIP)
	})

	t.Run("failed client ensure snat", func(t *testing.T) {
		err = failedNbClient.EnsureSnat(lrName, externalIP, logicalIP)
		require.Error(t, err)
	})

	t.Run("ensure invalid snat with empty external ip", func(t *testing.T) {
		err = nbClient.EnsureSnat(lrName, "", logicalIP)
		require.Error(t, err)
	})

	t.Run("ensure invalid snat with empty logical ip", func(t *testing.T) {
		err = nbClient.EnsureSnat(lrName, externalIP, "")
		require.Error(t, err)
	})

	t.Run("ensure snat with empty lrName", func(t *testing.T) {
		externalIP := "192.168.30.253"
		err = nbClient.EnsureSnat("", externalIP, logicalIP)
		require.ErrorContains(t, err, "the logical router name is required")
	})
}

func (suite *OvnClientTestSuite) testUpdateDnatAndSnat() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	failedNbClient := suite.failedOvnNBClient
	lrName := "test-update-dnat-and-snat-lr"
	lspName := "test-update-dnat-and-snat-lrp"
	externalIP := "192.168.30.214"
	logicalIP := "10.250.0.14"
	natType := ovnnb.NATTypeDNATAndSNAT
	externalMac := "00:00:00:08:0a:de"

	err := nbClient.CreateLogicalRouter(lrName)
	require.NoError(t, err)

	t.Run("create dnat_and_snat", func(t *testing.T) {
		t.Run("distributed gw", func(t *testing.T) {
			err = nbClient.UpdateDnatAndSnat(lrName, externalIP, logicalIP, lspName, externalMac, fabricv1.GWDistributedType)
			require.NoError(t, err)

			lr, err := nbClient.GetLogicalRouter(lrName, false)
			require.NoError(t, err)

			nat, err := nbClient.GetNat(lrName, natType, externalIP, "", false)
			require.NoError(t, err)
			require.Equal(t, lspName, *nat.LogicalPort)
			require.Equal(t, externalMac, *nat.ExternalMAC)
			require.Equal(t, "true", nat.Options["stateless"])

			require.Contains(t, lr.Nat, nat.UUID)
		})

		t.Run("centralized gw", func(t *testing.T) {
			externalIP := "192.168.30.250"

			err = nbClient.UpdateDnatAndSnat(lrName, externalIP, logicalIP, lspName, externalMac, fabricv1.GWCentralizedType)
			require.NoError(t, err)

			lr, err := nbClient.GetLogicalRouter(lrName, false)
			require.NoError(t, err)

			nat, err := nbClient.GetNat(lrName, natType, externalIP, "", false)
			require.NoError(t, err)
			require.Empty(t, nat.Options["stateless"])

			require.Contains(t, lr.Nat, nat.UUID)
		})

		t.Run("update existing dnat and snat with centralized gw", func(t *testing.T) {
			externalIP := "192.168.30.250"

			err = nbClient.UpdateDnatAndSnat(lrName, externalIP, logicalIP, lspName, externalMac, fabricv1.GWCentralizedType)
			require.NoError(t, err)
		})
	})

	t.Run("update dnat_and_snat in distributed gw case", func(t *testing.T) {
		lspName := "test-update-dnat-and-snat-lrp-1"
		externalMac := "00:00:00:08:0a:ff"

		err = nbClient.UpdateDnatAndSnat(lrName, externalIP, logicalIP, lspName, externalMac, fabricv1.GWDistributedType)
		require.NoError(t, err)

		lr, err := nbClient.GetLogicalRouter(lrName, false)
		require.NoError(t, err)

		nat, err := nbClient.GetNat(lrName, natType, externalIP, "", false)
		require.NoError(t, err)
		require.Equal(t, lspName, *nat.LogicalPort)
		require.Equal(t, externalMac, *nat.ExternalMAC)
		require.Equal(t, "true", nat.Options["stateless"])

		require.Contains(t, lr.Nat, nat.UUID)
	})

	t.Run("fail dnat_and_snat", func(t *testing.T) {
		lspName := "test-update-dnat-and-snat-lrp-1"
		externalMac := "00:00:00:08:0a:ff"
		err = failedNbClient.UpdateDnatAndSnat(lrName, externalIP, logicalIP, lspName, externalMac, fabricv1.GWDistributedType)
		require.Error(t, err)

		err = nbClient.UpdateDnatAndSnat(lrName, "", logicalIP, lspName, externalMac, fabricv1.GWDistributedType)
		require.Error(t, err)

		err = nbClient.UpdateDnatAndSnat(lrName, externalIP, "", lspName, externalMac, fabricv1.GWDistributedType)
		require.Error(t, err)
	})
}

func (suite *OvnClientTestSuite) testUpdateNat() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	failedNbClient := suite.failedOvnNBClient

	lrName := "test-update-nat-lr"
	externalIP := "192.168.30.254"
	logicalIP := "10.250.0.4"
	natType := "snat"

	err := nbClient.CreateLogicalRouter(lrName)
	require.NoError(t, err)
	err = nbClient.EnsureSnat(lrName, externalIP, logicalIP)
	require.NoError(t, err)
	nat, err := nbClient.GetNat(lrName, natType, externalIP, logicalIP, false)
	require.NoError(t, err)

	t.Run("update nat", func(t *testing.T) {
		externalMac := "00:00:00:08:0a:de"

		nat.ExternalMAC = &externalMac
		err = nbClient.UpdateNat(nat, &nat.ExternalMAC)
		require.Nil(t, err)

		err = nbClient.UpdateNat(nat, &externalMac)
		require.Error(t, err)
	})

	t.Run("failed to update nil nat", func(t *testing.T) {
		lspName := "test-update-nat-lsp"
		externalMac := "00:00:00:08:0a:de"
		err = failedNbClient.UpdateNat(nil, &lspName, &externalMac)
		require.Error(t, err)
	})

	t.Run("failed to update nat", func(t *testing.T) {
		lspName := "test-update-nat-lsp"
		externalMac := "00:00:00:08:0a:de"
		err = failedNbClient.UpdateNat(nat, &lspName, &externalMac)
		require.Error(t, err)

		t.Run("empty lrName", func(t *testing.T) {
			lspName := "test-update-dnat-and-snat-lrp-1"
			externalMac := "00:00:00:08:0a:ff"

			err = nbClient.UpdateDnatAndSnat("", externalIP, logicalIP, lspName, externalMac, fabricv1.GWDistributedType)
			require.ErrorContains(t, err, "the logical router name is required")
		})
	})

	t.Run("update nil nat", func(t *testing.T) {
		err := nbClient.UpdateNat(nil)
		require.ErrorContains(t, err, "nat is nil")
	})

	t.Run("update nat fields", func(t *testing.T) {
		err := nbClient.AddNat(lrName, natType, externalIP, logicalIP, "", "", "", nil)
		require.NoError(t, err)

		nat, err := nbClient.GetNat(lrName, natType, externalIP, logicalIP, false)
		require.NoError(t, err)
		require.NotNil(t, nat)

		newExternalIP := "192.168.30.253"
		nat.ExternalIP = newExternalIP
		err = nbClient.UpdateNat(nat, &nat.ExternalIP)
		require.NoError(t, err)

		updatedNat, err := nbClient.GetNat(lrName, natType, newExternalIP, logicalIP, false)
		require.NoError(t, err)
		require.Equal(t, newExternalIP, updatedNat.ExternalIP)
	})
}

func (suite *OvnClientTestSuite) testDeleteNat() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	failedNbClient := suite.failedOvnNBClient
	lrName := "test-del-nat-lr"
	externalIP := "192.168.30.254"
	logicalIP := "10.250.0.4"

	err := nbClient.CreateLogicalRouter(lrName)
	require.NoError(t, err)

	prepareFunc := func() {
		nats := make([]*ovnnb.NAT, 0)

		nat, err := nbClient.newNat(lrName, "snat", externalIP, logicalIP, "", "")
		require.NoError(t, err)
		nats = append(nats, nat)

		nat, err = nbClient.newNat(lrName, "dnat_and_snat", externalIP, logicalIP, "", "")
		require.NoError(t, err)
		nats = append(nats, nat)

		err = nbClient.CreateNats(lrName, nats...)
		require.NoError(t, err)
	}

	prepareFunc()

	t.Run("delete snat from logical router", func(t *testing.T) {
		err = nbClient.DeleteNat(lrName, "snat", externalIP, logicalIP)
		require.NoError(t, err)

		lr, err := nbClient.GetLogicalRouter(lrName, false)
		require.NoError(t, err)
		require.Len(t, lr.Nat, 1)

		nat := &ovnnb.NAT{UUID: lr.Nat[0]}
		err = nbClient.GetEntityInfo(nat)
		require.NoError(t, err)
		require.Equal(t, "dnat_and_snat", nat.Type)
	})

	t.Run("delete dnat_and_snat from logical router", func(t *testing.T) {
		err = nbClient.DeleteNat(lrName, "dnat_and_snat", externalIP, logicalIP)
		require.NoError(t, err)

		lr, err := nbClient.GetLogicalRouter(lrName, false)
		require.NoError(t, err)
		require.Empty(t, lr.Nat)
	})

	t.Run("failed client delete dnat_and_snat from logical router", func(t *testing.T) {
		err = failedNbClient.DeleteNat(lrName, "dnat_and_snat", externalIP, logicalIP)
		require.Error(t, err)
	})

	t.Run("failed client delete invalid nat from logical router", func(t *testing.T) {
		err = failedNbClient.DeleteNat(lrName, "dnat", externalIP, logicalIP)
		require.Error(t, err)

		err = failedNbClient.DeleteNat(lrName, "dnat_and_snat", "", logicalIP)
		require.Error(t, err)
		err = failedNbClient.DeleteNat(lrName, "dnat_and_snat", externalIP, "")
		require.Error(t, err)
		err = failedNbClient.DeleteNat("", "dnat_and_snat", externalIP, logicalIP)
		require.Error(t, err)
	})

	t.Run("delete nat with empty logical router", func(t *testing.T) {
		err := nbClient.DeleteNat("", "dnat_and_snat", "", "")
		require.ErrorContains(t, err, "the logical router name is required")
	})
}

func (suite *OvnClientTestSuite) testDeleteNatIsIdempotent() {
	t := suite.T()
	t.Parallel()
	nbClient := suite.ovnNBClient
	lrName := "test-lr-nat-del-idempotent"
	eip := "192.168.31.100"
	logicalIP := "10.16.0.42"

	require.NoError(t, nbClient.CreateLogicalRouter(lrName))
	defer func() { _ = nbClient.DeleteLogicalRouter(lrName) }()

	require.NoError(t, nbClient.DeleteNat(lrName, ovnnb.NATTypeDNATAndSNAT, eip, logicalIP))

	require.NoError(t, nbClient.AddNat(lrName, ovnnb.NATTypeDNATAndSNAT, eip, logicalIP, "00:00:00:cc:cc:cc", "pod-c.ns", "", nil))
	require.NoError(t, nbClient.DeleteNat(lrName, ovnnb.NATTypeDNATAndSNAT, eip, logicalIP))
	require.NoError(t, nbClient.DeleteNat(lrName, ovnnb.NATTypeDNATAndSNAT, eip, logicalIP))
}

func (suite *OvnClientTestSuite) testAddNatDeleteAndCreateOnSwap() {
	t := suite.T()
	t.Parallel()
	nbClient := suite.ovnNBClient
	lrName := "test-lr-nat-swap-delete-create"
	eip := "192.168.32.100"
	podA := "10.16.0.20"
	podB := "10.16.0.21"
	macA := "00:00:00:aa:aa:01"
	macB := "00:00:00:bb:bb:02"
	portA := "pod-a-swap.ns"
	portB := "pod-b-swap.ns"

	require.NoError(t, nbClient.CreateLogicalRouter(lrName))
	defer func() { _ = nbClient.DeleteLogicalRouter(lrName) }()

	require.NoError(t, nbClient.AddNat(lrName, ovnnb.NATTypeDNATAndSNAT, eip, podA, macA, portA, "", nil))
	natA, err := nbClient.GetNat(lrName, ovnnb.NATTypeDNATAndSNAT, eip, "", false)
	require.NoError(t, err)
	require.Equal(t, podA, natA.LogicalIP)
	uuidA := natA.UUID

	require.NoError(t, nbClient.AddNat(lrName, ovnnb.NATTypeDNATAndSNAT, eip, podB, macB, portB, "", nil))
	natB, err := nbClient.GetNat(lrName, ovnnb.NATTypeDNATAndSNAT, eip, "", false)
	require.NoError(t, err)
	require.Equal(t, podB, natB.LogicalIP, "LogicalIP must reflect B (no leftover A)")
	require.NotNil(t, natB.LogicalPort)
	require.Equal(t, portB, *natB.LogicalPort, "LogicalPort must reflect B")
	require.NotNil(t, natB.ExternalMAC)
	require.Equal(t, macB, *natB.ExternalMAC, "ExternalMAC must reflect B")
	require.NotEqual(t, uuidA, natB.UUID, "must create a fresh row (UUID changed)")

	require.NoError(t, nbClient.AddNat(lrName, ovnnb.NATTypeDNATAndSNAT, eip, podB, macB, portB, "", nil))
	natB2, err := nbClient.GetNat(lrName, ovnnb.NATTypeDNATAndSNAT, eip, "", false)
	require.NoError(t, err)
	require.Equal(t, podB, natB2.LogicalIP)
	require.Equal(t, portB, *natB2.LogicalPort)
}

func (suite *OvnClientTestSuite) testGetNatTupleMatchForDnatAndSnat() {
	t := suite.T()
	t.Parallel()
	nbClient := suite.ovnNBClient
	lrName := "test-lr-nat-tuple"
	eip := "192.168.33.100"
	logicalIP := "10.16.0.30"
	otherIP := "10.16.0.31"

	require.NoError(t, nbClient.CreateLogicalRouter(lrName))
	defer func() { _ = nbClient.DeleteLogicalRouter(lrName) }()

	require.NoError(t, nbClient.AddNat(lrName, ovnnb.NATTypeDNATAndSNAT, eip, logicalIP, "00:00:00:cc:cc:01", "pod-c.ns", "", nil))

	nat, err := nbClient.GetNat(lrName, ovnnb.NATTypeDNATAndSNAT, eip, logicalIP, true)
	require.NoError(t, err)
	require.NotNil(t, nat)
	require.Equal(t, logicalIP, nat.LogicalIP)

	nat, err = nbClient.GetNat(lrName, ovnnb.NATTypeDNATAndSNAT, eip, otherIP, true)
	require.NoError(t, err)
	require.Nil(t, nat, "tuple mismatch must return nil")

	_, err = nbClient.GetNat(lrName, ovnnb.NATTypeDNATAndSNAT, eip, otherIP, false)
	require.Error(t, err)

	nat, err = nbClient.GetNat(lrName, ovnnb.NATTypeDNATAndSNAT, eip, "", true)
	require.NoError(t, err)
	require.NotNil(t, nat)
	require.Equal(t, logicalIP, nat.LogicalIP)
}

func (suite *OvnClientTestSuite) testDeleteNatStaleLogicalIPSkipped() {
	t := suite.T()
	t.Parallel()
	nbClient := suite.ovnNBClient
	lrName := "test-lr-nat-stale-delete"
	eip := "192.168.34.100"
	livePodIP := "10.16.0.40"
	stalePodIP := "10.16.0.41"

	require.NoError(t, nbClient.CreateLogicalRouter(lrName))
	defer func() { _ = nbClient.DeleteLogicalRouter(lrName) }()

	require.NoError(t, nbClient.AddNat(lrName, ovnnb.NATTypeDNATAndSNAT, eip, livePodIP, "00:00:00:dd:dd:01", "live-pod.ns", "", nil))

	require.NoError(t, nbClient.DeleteNat(lrName, ovnnb.NATTypeDNATAndSNAT, eip, stalePodIP),
		"stale DeleteNat with mismatched logicalIP must succeed as no-op")

	nat, err := nbClient.GetNat(lrName, ovnnb.NATTypeDNATAndSNAT, eip, livePodIP, false)
	require.NoError(t, err)
	require.NotNil(t, nat)
	require.Equal(t, livePodIP, nat.LogicalIP, "live row must survive stale delete")

	require.NoError(t, nbClient.DeleteNat(lrName, ovnnb.NATTypeDNATAndSNAT, eip, livePodIP))
	nat, err = nbClient.GetNat(lrName, ovnnb.NATTypeDNATAndSNAT, eip, "", true)
	require.NoError(t, err)
	require.Nil(t, nat)
}

func (suite *OvnClientTestSuite) testDeleteNats() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	failedNbClient := suite.failedOvnNBClient
	lrName := "test-del-nats-lr"
	externalIPs := []string{"192.168.30.254", "192.168.30.253"}
	logicalIPs := []string{"10.250.0.4", "10.250.0.5"}

	err := nbClient.CreateLogicalRouter(lrName)
	require.NoError(t, err)

	prepareFunc := func() {
		nats := make([]*ovnnb.NAT, 0)

		for _, logicalIP := range logicalIPs {
			nat, err := nbClient.newNat(lrName, "snat", externalIPs[0], logicalIP, "", "")
			require.NoError(t, err)
			nats = append(nats, nat)
		}

		for _, externalIP := range externalIPs {
			nat, err := nbClient.newNat(lrName, "dnat_and_snat", externalIP, logicalIPs[0], "", "")
			require.NoError(t, err)
			nats = append(nats, nat)
		}

		err = nbClient.CreateNats(lrName, nats...)
		require.NoError(t, err)
	}

	t.Run("delete nats from logical router", func(t *testing.T) {
		prepareFunc()

		lr, err := nbClient.GetLogicalRouter(lrName, false)
		require.NoError(t, err)
		require.Len(t, lr.Nat, 4)

		err = nbClient.DeleteNats(lrName, "", "")
		require.NoError(t, err)

		lr, err = nbClient.GetLogicalRouter(lrName, false)
		require.NoError(t, err)
		require.Empty(t, lr.Nat)
	})

	t.Run("delete snat or dnat_and_snat from logical router", func(t *testing.T) {
		prepareFunc()

		lr, err := nbClient.GetLogicalRouter(lrName, false)
		require.NoError(t, err)
		require.Len(t, lr.Nat, 4)

		err = nbClient.DeleteNats(lrName, "snat", "")
		require.NoError(t, err)

		lr, err = nbClient.GetLogicalRouter(lrName, false)
		require.NoError(t, err)
		require.Len(t, lr.Nat, 2)

		err = nbClient.DeleteNats(lrName, "dnat_and_snat", "")
		require.NoError(t, err)

		lr, err = nbClient.GetLogicalRouter(lrName, false)
		require.NoError(t, err)
		require.Empty(t, lr.Nat)
	})

	t.Run("delete nat with same logical ip from logical router", func(t *testing.T) {
		prepareFunc()

		lr, err := nbClient.GetLogicalRouter(lrName, false)
		require.NoError(t, err)
		require.Len(t, lr.Nat, 4)

		err = nbClient.DeleteNats(lrName, "", logicalIPs[0])
		require.NoError(t, err)

		lr, err = nbClient.GetLogicalRouter(lrName, false)
		require.NoError(t, err)
		require.Len(t, lr.Nat, 1)

		err = nbClient.DeleteNats(lrName, "", "")
		require.NoError(t, err)

		lr, err = nbClient.GetLogicalRouter(lrName, false)
		require.NoError(t, err)
		require.Empty(t, lr.Nat)
	})

	t.Run("delete snat with same logical ip from logical router", func(t *testing.T) {
		prepareFunc()

		lr, err := nbClient.GetLogicalRouter(lrName, false)
		require.NoError(t, err)
		require.Len(t, lr.Nat, 4)

		err = nbClient.DeleteNats(lrName, "snat", logicalIPs[0])
		require.NoError(t, err)

		lr, err = nbClient.GetLogicalRouter(lrName, false)
		require.NoError(t, err)
		require.Len(t, lr.Nat, 3)

		err = nbClient.DeleteNats(lrName, "", "")
		require.NoError(t, err)

		lr, err = nbClient.GetLogicalRouter(lrName, false)
		require.NoError(t, err)
		require.Empty(t, lr.Nat)
	})

	t.Run("delete dnat_and_snat with same logical ip from logical router", func(t *testing.T) {
		prepareFunc()

		lr, err := nbClient.GetLogicalRouter(lrName, false)
		require.NoError(t, err)
		require.Len(t, lr.Nat, 4)

		err = nbClient.DeleteNats(lrName, "dnat_and_snat", logicalIPs[0])
		require.NoError(t, err)

		lr, err = nbClient.GetLogicalRouter(lrName, false)
		require.NoError(t, err)
		require.Len(t, lr.Nat, 2)
	})

	t.Run("failed client delete snat or dnat_and_snat from logical router", func(t *testing.T) {
		err = failedNbClient.DeleteNats(lrName, "snat", "")
		require.Error(t, err)
	})

	t.Run("failed client delete invalid dnat from logical router", func(t *testing.T) {
		err = failedNbClient.DeleteNats(lrName, "dnat", "")
		require.Error(t, err)
	})

	t.Run("delete nat with non-exist logical router", func(t *testing.T) {
		err := nbClient.DeleteNats("non-exist-lrName", "dnat_and_snat", logicalIPs[0])
		require.ErrorContains(t, err, "not found logical router")
	})
}

func (suite *OvnClientTestSuite) testGetNat() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	failedNbClient := suite.failedOvnNBClient

	lrName := "test_get_nat_lr"

	err := nbClient.CreateLogicalRouter(lrName)
	require.NoError(t, err)

	t.Run("empty logical router returns no nats without scanning cache", func(t *testing.T) {
		emptyLR := "test_get_nat_empty_lr"
		require.NoError(t, nbClient.CreateLogicalRouter(emptyLR))
		nats, err := nbClient.ListNats(emptyLR, "", "", nil)
		require.NoError(t, err)
		require.Empty(t, nats)
	})

	t.Run("snat", func(t *testing.T) {
		t.Parallel()
		natType := "snat"
		externalIP := "192.168.30.254"
		logicalIP := "10.250.0.4"

		err := nbClient.AddNat(lrName, natType, externalIP, logicalIP, "", "", "", nil)
		require.NoError(t, err)

		t.Run("found nat", func(t *testing.T) {
			_, err := nbClient.GetNat(lrName, natType, externalIP, logicalIP, false)
			require.NoError(t, err)
		})

		t.Run("logical ip is different", func(t *testing.T) {
			_, err := nbClient.GetNat(lrName, natType, externalIP, "10.250.0.171", false)
			require.ErrorContains(t, err, "not found")
		})

		t.Run("logical router name is different", func(t *testing.T) {
			_, err := nbClient.GetNat(lrName+"x", natType, externalIP, logicalIP, false)
			require.ErrorContains(t, err, "not found")
		})
	})

	t.Run("dnat_and_snat", func(t *testing.T) {
		t.Parallel()
		natType := "dnat_and_snat"
		externalIP := "192.168.30.254"
		logicalIP := "10.250.0.4"

		err := nbClient.AddNat(lrName, natType, externalIP, logicalIP, "", "", "", nil)
		require.NoError(t, err)

		t.Run("found nat", func(t *testing.T) {
			_, err := nbClient.GetNat(lrName, natType, externalIP, logicalIP, false)
			require.NoError(t, err)
		})

		t.Run("external ip is different", func(t *testing.T) {
			_, err := nbClient.GetNat(lrName, natType, "192.168.30.255", logicalIP, false)
			require.ErrorContains(t, err, "not found")
		})
	})

	t.Run("failed to add invalid dnat", func(t *testing.T) {
		t.Parallel()
		natType := "dnat"
		externalIP := "192.168.30.254"
		logicalIP := "10.250.0.4"
		err := nbClient.AddNat(lrName, natType, externalIP, logicalIP, "", "", "", nil)
		require.Error(t, err)
	})

	t.Run("add snat with options", func(t *testing.T) {
		t.Parallel()
		natType := "snat"
		externalIP := "192.168.30.250"
		logicalIP := "10.250.0.10"
		options := map[string]string{"k1": "v1"}
		err := nbClient.AddNat(lrName, natType, externalIP, logicalIP, "", "", "", options)
		require.Nil(t, err)
	})

	t.Run("failed client get snat", func(t *testing.T) {
		t.Parallel()
		natType := "snat"
		externalIP := "192.168.30.254"
		logicalIP := "10.250.0.4"

		err := failedNbClient.AddNat(lrName, natType, externalIP, logicalIP, "", "", "", nil)
		require.Error(t, err)

		_, err = failedNbClient.GetNat(lrName, natType, externalIP, logicalIP, false)
		require.Error(t, err)
	})
}

func (suite *OvnClientTestSuite) testNewNat() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	failedNbClient := suite.failedOvnNBClient

	lrName := "test-new-nat-lr"
	natType := "snat"
	externalIP := "192.168.30.254"
	logicalIP := "10.250.0.4"

	err := nbClient.CreateLogicalRouter(lrName)
	require.NoError(t, err)

	t.Run("new snat rule", func(t *testing.T) {
		t.Parallel()

		expect := &ovnnb.NAT{
			Type:       natType,
			ExternalIP: externalIP,
			LogicalIP:  logicalIP,
		}

		nat, err := nbClient.newNat(lrName, natType, externalIP, logicalIP, "", "")
		require.NoError(t, err)
		expect.UUID = nat.UUID
		require.Equal(t, expect, nat)

		err = nbClient.CreateNats(lrName, nat)
		require.NoError(t, err)
		nat, err = nbClient.newNat(lrName, natType, externalIP, logicalIP, "", "")
		require.NoError(t, err)
		require.Nil(t, nat)
	})

	t.Run("fail to new snat rule", func(t *testing.T) {
		t.Parallel()

		_, err := failedNbClient.newNat(lrName, natType, externalIP, logicalIP, "", "")
		require.Error(t, err)

		natType := "dnat"
		_, err = failedNbClient.newNat(lrName, natType, externalIP, logicalIP, "", "")
		require.Error(t, err)

		_, err = failedNbClient.newNat("", natType, externalIP, logicalIP, "", "")
		require.Error(t, err)
		_, err = failedNbClient.newNat(lrName, "", externalIP, logicalIP, "", "")
		require.Error(t, err)
		_, err = failedNbClient.newNat(lrName, natType, "", logicalIP, "", "")
		require.Error(t, err)
		_, err = failedNbClient.newNat(lrName, natType, externalIP, "", "", "")
		require.Error(t, err)
	})

	t.Run("fail to new snat rule", func(t *testing.T) {
		t.Parallel()

		_, err := failedNbClient.newNat(lrName, natType, externalIP, logicalIP, "", "")
		require.Error(t, err)

		natType := "dnat"
		_, err = failedNbClient.newNat(lrName, natType, externalIP, logicalIP, "", "")
		require.Error(t, err)

		_, err = failedNbClient.newNat("", natType, externalIP, logicalIP, "", "")
		require.Error(t, err)
		_, err = failedNbClient.newNat(lrName, "", externalIP, logicalIP, "", "")
		require.Error(t, err)
		_, err = failedNbClient.newNat(lrName, natType, "", logicalIP, "", "")
		require.Error(t, err)
		_, err = failedNbClient.newNat(lrName, natType, externalIP, "", "", "")
		require.Error(t, err)
	})

	t.Run("new stateless dnat_and_snat rule", func(t *testing.T) {
		t.Parallel()

		lspName := "test-new-nat-lsp"
		externalMac := "00:00:00:f7:82:60"
		natType := "dnat_and_snat"

		expect := &ovnnb.NAT{
			Type:        natType,
			ExternalIP:  externalIP,
			LogicalIP:   logicalIP,
			LogicalPort: &lspName,
			ExternalMAC: &externalMac,
		}

		options := func(nat *ovnnb.NAT) {
			nat.LogicalPort = &lspName
			nat.ExternalMAC = &externalMac
		}

		nat, err := nbClient.newNat(lrName, natType, externalIP, logicalIP, "", "", options)
		require.NoError(t, err)
		expect.UUID = nat.UUID
		require.Equal(t, expect, nat)
	})

	t.Run("natType ovnnb.NATTypeDNAT", func(t *testing.T) {
		t.Parallel()
		nat, err := nbClient.newNat(lrName, ovnnb.NATTypeDNAT, externalIP, logicalIP, "", "")
		require.ErrorContains(t, err, "does not support dnat for now")
		require.Nil(t, nat)
	})

	t.Run("natType empty", func(t *testing.T) {
		t.Parallel()
		nat, err := nbClient.newNat(lrName, "", externalIP, logicalIP, "", "")
		require.ErrorContains(t, err, "nat type must be one of [ snat, dnat_and_snat ]")
		require.Nil(t, nat)
	})

	t.Run("natType ovnnb.NATTypeSNAT with empty logicalIP", func(t *testing.T) {
		t.Parallel()
		nat, err := nbClient.newNat(lrName, ovnnb.NATTypeSNAT, externalIP, "", "", "")
		require.ErrorContains(t, err, "logical ip is required")
		require.Nil(t, nat)
	})

	t.Run("natType ovnnb.NATTypeDNATAndSNAT with empty externalIP", func(t *testing.T) {
		t.Parallel()
		nat, err := nbClient.newNat(lrName, ovnnb.NATTypeDNATAndSNAT, "", logicalIP, "", "")
		require.ErrorContains(t, err, "external ip is required")
		require.Nil(t, nat)
	})
}

func (suite *OvnClientTestSuite) testNatFilter() {
	t := suite.T()
	t.Parallel()

	externalIPs := []string{"192.168.30.254", "192.168.30.253"}
	logicalIPs := []string{"10.250.0.4", "10.250.0.5"}

	nats := make([]*ovnnb.NAT, 0)

	for _, logicalIP := range logicalIPs {
		nat := newNat("snat", externalIPs[0], logicalIP)
		nat.ExternalIDs = map[string]string{"k1": "v1"}
		nats = append(nats, nat)
	}

	for _, externalIP := range externalIPs {
		nat := newNat("dnat_and_snat", externalIP, logicalIPs[0])
		nat.ExternalIDs = map[string]string{"k1": "v1"}
		nats = append(nats, nat)
	}

	for range 3 {
		nat := newNat("snat", externalIPs[0], logicalIPs[0])
		nat.ExternalIDs = map[string]string{"k1": "v2"}
		nats = append(nats, nat)
	}

	t.Run("include all nat", func(t *testing.T) {
		filterFunc := natFilter("", "", nil)
		count := 0
		for _, nat := range nats {
			if filterFunc(nat) {
				count++
			}
		}
		require.Equal(t, count, 7)
	})

	t.Run("include all nat with external ids", func(t *testing.T) {
		filterFunc := natFilter("", "", map[string]string{"k1": "v1"})
		count := 0
		for _, nat := range nats {
			if filterFunc(nat) {
				count++
			}
		}
		require.Equal(t, count, 4)
	})

	t.Run("include snat", func(t *testing.T) {
		filterFunc := natFilter("snat", "", nil)
		count := 0
		for _, nat := range nats {
			if filterFunc(nat) {
				count++
			}
		}
		require.Equal(t, count, 5)
	})

	t.Run("include snat with external ids", func(t *testing.T) {
		filterFunc := natFilter("snat", "", map[string]string{"k1": "v1"})
		count := 0
		for _, nat := range nats {
			if filterFunc(nat) {
				count++
			}
		}
		require.Equal(t, count, 2)
	})

	t.Run("include dnat_and_snat", func(t *testing.T) {
		filterFunc := natFilter("dnat_and_snat", "", nil)
		count := 0
		for _, nat := range nats {
			if filterFunc(nat) {
				count++
			}
		}
		require.Equal(t, count, 2)
	})

	t.Run("include dnat_and_snat with external ids", func(t *testing.T) {
		filterFunc := natFilter("dnat_and_snat", "", map[string]string{"k1": "v1"})
		count := 0
		for _, nat := range nats {
			if filterFunc(nat) {
				count++
			}
		}
		require.Equal(t, count, 2)
	})

	t.Run("include all nat with same logical ip", func(t *testing.T) {
		filterFunc := natFilter("", logicalIPs[0], map[string]string{"k1": "v1"})
		count := 0
		for _, nat := range nats {
			if filterFunc(nat) {
				count++
			}
		}
		require.Equal(t, count, 3)
	})

	t.Run("include snat with same logical ip", func(t *testing.T) {
		filterFunc := natFilter("snat", logicalIPs[0], map[string]string{"k1": "v1"})
		count := 0
		for _, nat := range nats {
			if filterFunc(nat) {
				count++
			}
		}
		require.Equal(t, count, 1)
	})

	t.Run("include dnat_and_snat with same logical ip", func(t *testing.T) {
		filterFunc := natFilter("dnat_and_snat", logicalIPs[0], map[string]string{"k1": "v1"})
		count := 0
		for _, nat := range nats {
			if filterFunc(nat) {
				count++
			}
		}
		require.Equal(t, count, 2)
	})

	t.Run("result should exclude nat when externalIDs's length is not equal", func(t *testing.T) {
		t.Parallel()

		nat := newNat("snat", externalIPs[0], logicalIPs[0])
		filterFunc := natFilter("", "", map[string]string{
			"k1":  "v1",
			"key": "value",
		})

		require.False(t, filterFunc(nat))
	})

	t.Run("exclude nat with empty external id value", func(t *testing.T) {
		filterFunc := natFilter("", "", map[string]string{"k1": ""})
		count := 0
		for _, nat := range nats {
			if filterFunc(nat) {
				count++
			}
		}
		require.Equal(t, count, 7)
	})
}

func (suite *OvnClientTestSuite) testAddNat() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	lrName := "test-add-nat-lport-mac-lr"
	natType := "dnat_and_snat"
	externalIP := "192.168.30.254"
	logicalIP := "10.250.0.4"
	logicalPort := "test-logical-port"
	externalMac := "00:00:00:f7:82:60"
	options := map[string]string{"staleless": "true"}

	err := nbClient.CreateLogicalRouter(lrName)
	require.NoError(t, err)

	err = nbClient.CreateLogicalRouter(lrName + "1")
	require.NoError(t, err)

	t.Run("add nat with logical port and mac", func(t *testing.T) {
		err := nbClient.AddNat(lrName, natType, externalIP, logicalIP, externalMac, logicalPort, "", nil)
		require.NoError(t, err)

		nat, err := nbClient.GetNat(lrName, natType, externalIP, logicalIP, false)
		require.NoError(t, err)
		require.Equal(t, logicalPort, *nat.LogicalPort)
		require.Equal(t, externalMac, *nat.ExternalMAC)
	})

	t.Run("add nat with options", func(t *testing.T) {
		err := nbClient.AddNat(lrName+"1", natType, externalIP, logicalIP, externalMac, logicalPort, "", options)
		require.NoError(t, err)

		nat, err := nbClient.GetNat(lrName+"1", natType, externalIP, logicalIP, false)
		require.NoError(t, err)
		require.Equal(t, options, nat.Options)
	})

	t.Run("add nat with empty lrName", func(t *testing.T) {
		err := nbClient.AddNat("", natType, externalIP, logicalIP, externalMac, logicalPort, "", options)
		require.ErrorContains(t, err, "the logical router name is required")
	})

	t.Run("add dnat_and_snat with gateway port", func(t *testing.T) {
		lrName := lrName + "-dnat-and-snat-gw"
		require.NoError(t, nbClient.CreateLogicalRouter(lrName))
		gatewayPort := createTestGatewayPort(t, nbClient, lrName)

		err := nbClient.AddNat(lrName, natType, externalIP, logicalIP, externalMac, logicalPort, gatewayPort, nil)
		require.NoError(t, err)

		nat, err := nbClient.GetNat(lrName, natType, externalIP, logicalIP, false)
		require.NoError(t, err)
		require.NotNil(t, nat.GatewayPort)
		require.Equal(t, gatewayPort, *nat.GatewayPort)
	})

	t.Run("add snat with gateway port", func(t *testing.T) {
		lrName := lrName + "-snat-gw"
		require.NoError(t, nbClient.CreateLogicalRouter(lrName))
		gatewayPort := createTestGatewayPort(t, nbClient, lrName)

		err := nbClient.AddNat(lrName, "snat", externalIP, logicalIP, "", "", gatewayPort, nil)
		require.NoError(t, err)

		nat, err := nbClient.GetNat(lrName, "snat", externalIP, logicalIP, false)
		require.NoError(t, err)
		require.NotNil(t, nat.GatewayPort)
		require.Equal(t, gatewayPort, *nat.GatewayPort)
	})

	t.Run("add existing snat sets gateway port", func(t *testing.T) {
		lrName := lrName + "-snat-existing"
		require.NoError(t, nbClient.CreateLogicalRouter(lrName))
		gatewayPort := createTestGatewayPort(t, nbClient, lrName)

		require.NoError(t, nbClient.AddNat(lrName, "snat", externalIP, logicalIP, "", "", "", nil))
		nat, err := nbClient.GetNat(lrName, "snat", externalIP, logicalIP, false)
		require.NoError(t, err)
		require.Nil(t, nat.GatewayPort)

		require.NoError(t, nbClient.AddNat(lrName, "snat", externalIP, logicalIP, "", "", gatewayPort, nil))
		nat, err = nbClient.GetNat(lrName, "snat", externalIP, logicalIP, false)
		require.NoError(t, err)
		require.NotNil(t, nat.GatewayPort)
		require.Equal(t, gatewayPort, *nat.GatewayPort)
	})
}

func createTestGatewayPort(t *testing.T, nbClient *OVNNbClient, lrName string) string {
	t.Helper()
	lrpName := lrName + "-transit"
	require.NoError(t, nbClient.CreateLogicalRouterPort(lrName, lrpName, "", []string{"172.16.0.1/24"}))
	lrp, err := nbClient.GetLogicalRouterPort(lrpName, false)
	require.NoError(t, err)
	return lrp.UUID
}

func (suite *OvnClientTestSuite) testEnsureNatGatewayPort() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	lrName := "test-ensure-nat-gateway-port-lr"
	natType := "snat"
	externalIP := "192.168.30.254"
	logicalIP := "10.250.0.0/24"

	require.NoError(t, nbClient.CreateLogicalRouter(lrName))
	gatewayPort := createTestGatewayPort(t, nbClient, lrName)

	t.Run("missing nat is left alone", func(t *testing.T) {
		require.NoError(t, nbClient.EnsureNatGatewayPort(lrName, natType, externalIP, logicalIP, gatewayPort))
	})

	require.NoError(t, nbClient.AddNat(lrName, natType, externalIP, logicalIP, "", "", "", nil))

	t.Run("empty gateway port is a no-op", func(t *testing.T) {
		require.NoError(t, nbClient.EnsureNatGatewayPort(lrName, natType, externalIP, logicalIP, ""))
		nat, err := nbClient.GetNat(lrName, natType, externalIP, logicalIP, false)
		require.NoError(t, err)
		require.Nil(t, nat.GatewayPort)
	})

	t.Run("gateway port is set and kept", func(t *testing.T) {
		require.NoError(t, nbClient.EnsureNatGatewayPort(lrName, natType, externalIP, logicalIP, gatewayPort))
		nat, err := nbClient.GetNat(lrName, natType, externalIP, logicalIP, false)
		require.NoError(t, err)
		require.NotNil(t, nat.GatewayPort)
		require.Equal(t, gatewayPort, *nat.GatewayPort)

		require.NoError(t, nbClient.EnsureNatGatewayPort(lrName, natType, externalIP, logicalIP, gatewayPort))
		nat, err = nbClient.GetNat(lrName, natType, externalIP, logicalIP, false)
		require.NoError(t, err)
		require.Equal(t, gatewayPort, *nat.GatewayPort)
	})

	t.Run("failed client", func(t *testing.T) {
		err := suite.failedOvnNBClient.EnsureNatGatewayPort(lrName, natType, externalIP, logicalIP, gatewayPort)
		require.Error(t, err)
	})
}

func (suite *OvnClientTestSuite) testEnsureNatCentralized() {
	t := suite.T()
	t.Setenv("FABRIC_HANDOFF_TRANSIT_SWITCH", "")

	nbClient := suite.ovnNBClient
	lrName := "test-ensure-nat-centralized-lr"
	externalIP := "192.168.31.10"
	logicalIP := "10.251.0.10"
	lspName := "test-ensure-nat-centralized-lsp"
	externalMac := "00:00:00:0a:0b:0c"

	require.NoError(t, nbClient.CreateLogicalRouter(lrName))

	t.Run("missing nat is left alone", func(t *testing.T) {
		require.NoError(t, nbClient.EnsureNatCentralized(lrName, externalIP, logicalIP))
	})

	gatewayPort := createTestGatewayPort(t, nbClient, lrName)
	options := map[string]string{"stateless": "true", "other": "keep"}
	require.NoError(t, nbClient.AddNat(lrName, ovnnb.NATTypeDNATAndSNAT, externalIP, logicalIP, externalMac, lspName, gatewayPort, options))

	t.Run("distributed nat becomes centralized", func(t *testing.T) {
		nat, err := nbClient.GetNat(lrName, ovnnb.NATTypeDNATAndSNAT, externalIP, logicalIP, false)
		require.NoError(t, err)
		require.NotNil(t, nat.LogicalPort)
		require.NotNil(t, nat.ExternalMAC)

		require.NoError(t, nbClient.EnsureNatCentralized(lrName, externalIP, logicalIP))
		nat, err = nbClient.GetNat(lrName, ovnnb.NATTypeDNATAndSNAT, externalIP, logicalIP, false)
		require.NoError(t, err)
		require.Nil(t, nat.LogicalPort)
		require.Nil(t, nat.ExternalMAC)
		require.Equal(t, options, nat.Options)
		t.Setenv("FABRIC_HANDOFF_TRANSIT_SWITCH", "transit")
		require.NoError(t, nbClient.EnsureNatCentralized(lrName, externalIP, logicalIP))
		nat, err = nbClient.GetNat(lrName, ovnnb.NATTypeDNATAndSNAT, externalIP, logicalIP, false)
		require.NoError(t, err)
		require.Equal(t, map[string]string{"other": "keep"}, nat.Options)
		require.Equal(t, externalIP, nat.ExternalIP)
		require.Equal(t, logicalIP, nat.LogicalIP)

		require.NoError(t, nbClient.EnsureNatCentralized(lrName, externalIP, logicalIP))
	})

	t.Run("failed client", func(t *testing.T) {
		require.Error(t, suite.failedOvnNBClient.EnsureNatCentralized(lrName, externalIP, logicalIP))
	})
}

func (suite *OvnClientTestSuite) testGetNATByUUID() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	lrName := "test-get-nat-by-uuid-lr"
	natType := "snat"
	externalIP := "192.168.30.254"
	logicalIP := "10.250.0.4"

	err := nbClient.CreateLogicalRouter(lrName)
	require.NoError(t, err)

	t.Run("get existing nat by uuid", func(t *testing.T) {
		err := nbClient.AddNat(lrName, natType, externalIP, logicalIP, "", "", "", nil)
		require.NoError(t, err)

		originalNat, err := nbClient.GetNat(lrName, natType, externalIP, logicalIP, false)
		require.NoError(t, err)

		nat, err := nbClient.GetNATByUUID(originalNat.UUID)
		require.NoError(t, err)
		require.Equal(t, originalNat.UUID, nat.UUID)
		require.Equal(t, originalNat.Type, nat.Type)
		require.Equal(t, originalNat.ExternalIP, nat.ExternalIP)
		require.Equal(t, originalNat.LogicalIP, nat.LogicalIP)
	})

	t.Run("get nat with invalid uuid", func(t *testing.T) {
		nat, err := nbClient.GetNATByUUID("invalid-uuid")
		require.Error(t, err)
		require.Nil(t, nat)
	})

	t.Run("get nat with empty uuid", func(t *testing.T) {
		nat, err := nbClient.GetNATByUUID("")
		require.Error(t, err)
		require.Nil(t, nat)
	})
}

func (suite *OvnClientTestSuite) testGetNatValidations() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	lrName := "test-get-nat-validations-lr"
	externalIP := "192.168.30.254"
	logicalIP := "10.250.0.4"

	err := nbClient.CreateLogicalRouter(lrName)
	require.NoError(t, err)

	t.Run("get nat with dnat type", func(t *testing.T) {
		nat, err := nbClient.GetNat(lrName, "dnat", externalIP, logicalIP, false)
		require.ErrorContains(t, err, "does not support dnat for now")
		require.Nil(t, nat)
	})

	t.Run("get nat with invalid type", func(t *testing.T) {
		nat, err := nbClient.GetNat(lrName, "invalid-type", externalIP, logicalIP, false)
		require.ErrorContains(t, err, "nat type must be one of [ snat, dnat_and_snat ]")
		require.Nil(t, nat)
	})

	t.Run("get snat with empty logical ip", func(t *testing.T) {
		nat, err := nbClient.GetNat(lrName, "snat", externalIP, "", false)
		require.ErrorContains(t, err, "logical ip is required when nat type is snat")
		require.Nil(t, nat)
	})

	t.Run("get dnat_and_snat with empty external ip", func(t *testing.T) {
		nat, err := nbClient.GetNat(lrName, "dnat_and_snat", "", logicalIP, false)
		require.ErrorContains(t, err, "external ip is required when nat type is dnat_and_snat")
		require.Nil(t, nat)
	})

	t.Run("get nat with ignore not found flag", func(t *testing.T) {
		nat, err := nbClient.GetNat(lrName, "snat", externalIP, logicalIP, true)
		require.NoError(t, err)
		require.Nil(t, nat)
	})

	t.Run("get nat with multiple matches", func(t *testing.T) {
		nat1, err := nbClient.newNat(lrName, "snat", externalIP, logicalIP, "", "")
		require.NoError(t, err)
		nat2, err := nbClient.newNat(lrName, "snat", externalIP, logicalIP, "", "")
		require.NoError(t, err)

		err = nbClient.CreateNats(lrName, nat1, nat2)
		require.NoError(t, err)

		nat, err := nbClient.GetNat(lrName, "snat", externalIP, logicalIP, false)
		require.ErrorContains(t, err, "more than one nat")
		require.Nil(t, nat)
	})

	t.Run("get nat without type filter", func(t *testing.T) {
		err := nbClient.DeleteNats(lrName, "", "")
		require.NoError(t, err)

		nat1, err := nbClient.newNat(lrName, "snat", externalIP, logicalIP, "", "")
		require.NoError(t, err)

		err = nbClient.CreateNats(lrName, nat1)
		require.NoError(t, err)

		nat, err := nbClient.GetNat(lrName, "", externalIP, logicalIP, false)
		require.ErrorContains(t, err, "nat type must be one of [ snat, dnat_and_snat ]")
		require.Nil(t, nat)
	})
}
