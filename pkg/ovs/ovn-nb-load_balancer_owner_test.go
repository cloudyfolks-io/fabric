package ovs

import (
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	ovsclient "github.com/cloudyfolks-io/fabric/pkg/ovsdb/client"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func (suite *OvnClientTestSuite) testLoadBalancerVipOwnership() {
	t := suite.T()
	t.Parallel()

	nb := suite.ovnNBClient
	const (
		vip      = "192.0.2.10:443"
		backendA = "198.51.100.10:443"
		backendB = "198.51.100.20:443"
		ownerA   = "tenant/slr-a"
		ownerB   = "tenant/slr-b"
	)
	claim := func(owner string, check bool, backends ...string) LoadBalancerVipClaim {
		c := LoadBalancerVipClaim{Owner: owner, UID: "uid-" + owner, Backends: backends, HealthCheck: check}
		if check {
			c.IPPortMappings = map[string]string{}
			for _, backend := range backends {
				c.IPPortMappings[backendIP(backend)] = "lsp-" + backendIP(backend) + ":198.51.100.2"
			}
			c.HealthCheckExternalIDs = map[string]string{"subnet": "tenant-subnet"}
		}
		return c
	}
	row := func(t *testing.T, name string) *ovnnb.LoadBalancer {
		lb, err := nb.GetLoadBalancer(name, false)
		require.NoError(t, err)
		return lb
	}
	check := func(t *testing.T, name, vip string) *ovnnb.LoadBalancerHealthCheck {
		_, lbhc, err := nb.GetLoadBalancerHealthCheck(name, vip, true)
		require.NoError(t, err)
		return lbhc
	}
	release := func(t *testing.T, name, vip, owner string) bool {
		released, err := nb.LoadBalancerReleaseVip(name, vip, owner, "uid-"+owner)
		require.NoError(t, err)
		return released
	}

	t.Run("backends of every user are merged, not overwritten", func(t *testing.T) {
		lb := "owner-merge"
		require.NoError(t, nb.CreateLoadBalancer(lb, "tcp"))
		require.NoError(t, nb.LoadBalancerClaimVip(lb, vip, claim(ownerA, false, backendA)))
		require.NoError(t, nb.LoadBalancerClaimVip(lb, vip, claim(ownerB, false, backendB)))
		require.Equal(t, backendA+","+backendB, row(t, lb).Vips[vip])

		// A changes its own backends and keeps B's.
		require.NoError(t, nb.LoadBalancerClaimVip(lb, vip, claim(ownerA, false, "198.51.100.11:443")))
		require.Equal(t, "198.51.100.11:443,"+backendB, row(t, lb).Vips[vip])

		// Repeating a claim changes nothing.
		before := row(t, lb)
		require.NoError(t, nb.LoadBalancerClaimVip(lb, vip, claim(ownerB, false, backendB)))
		after := row(t, lb)
		require.Equal(t, before.Vips, after.Vips)
		require.Equal(t, before.ExternalIDs, after.ExternalIDs)
	})

	t.Run("a shared frontend stays until its last user leaves", func(t *testing.T) {
		lb := "owner-shared-frontend"
		require.NoError(t, nb.CreateLoadBalancer(lb, "tcp"))
		require.NoError(t, nb.LoadBalancerClaimVip(lb, vip, claim(ownerA, true, backendA)))
		require.NoError(t, nb.LoadBalancerClaimVip(lb, vip, claim(ownerB, true, backendB)))
		require.NoError(t, nb.SetLoadBalancerVIPExternalTrafficLocal(lb, vip, "node-1"))

		require.True(t, release(t, lb, vip, ownerB))
		current := row(t, lb)
		require.Equal(t, backendA, current.Vips[vip], "the remaining user keeps the frontend")
		require.NotNil(t, check(t, lb, vip), "the remaining user keeps its check")
		require.Equal(t, map[string]string{"198.51.100.10": "lsp-198.51.100.10:198.51.100.2"}, current.IPPortMappings)
		owners := LoadBalancerVipOwners(current)[vip]
		require.Len(t, owners, 1)
		require.Equal(t, ownerA, owners[0].Owner)
		require.False(t, release(t, lb, vip, ownerB), "a second release finds no record")

		require.True(t, release(t, lb, vip, ownerA))
		current = row(t, lb)
		require.Empty(t, current.Vips)
		require.Empty(t, current.IPPortMappings)
		require.Empty(t, current.HealthCheck)
		require.Nil(t, check(t, lb, vip))
		require.Empty(t, LoadBalancerVipOwners(current))
		require.NotContains(t, current.ExternalIDs, localExternalVIPKeyPrefix+vip)
		require.Equal(t, map[string]string{"vendor": util.VendorTag}, current.ExternalIDs, "unrelated external_ids stay")
	})

	t.Run("a release is scoped to the protocol row it names", func(t *testing.T) {
		const dns = "192.0.2.9:53"
		tcp, udp := "owner-proto-tcp", "owner-proto-udp"
		require.NoError(t, nb.CreateLoadBalancer(tcp, "tcp"))
		require.NoError(t, nb.CreateLoadBalancer(udp, "udp"))
		require.NoError(t, nb.LoadBalancerClaimVip(tcp, dns, claim(ownerA, true, "198.51.100.10:53")))
		require.NoError(t, nb.LoadBalancerClaimVip(udp, dns, claim(ownerB, true, "198.51.100.20:53")))

		require.False(t, release(t, udp, dns, ownerA), "A holds nothing on the UDP row")
		require.Equal(t, "198.51.100.20:53", row(t, udp).Vips[dns])
		require.NotNil(t, check(t, udp, dns))

		require.True(t, release(t, tcp, dns, ownerA))
		require.Empty(t, row(t, tcp).Vips)
		require.Nil(t, check(t, tcp, dns))
		require.Equal(t, "198.51.100.20:53", row(t, udp).Vips[dns], "the UDP user is untouched")
		require.NotNil(t, check(t, udp, dns))
		require.Equal(t, map[string]string{"198.51.100.20": "lsp-198.51.100.20:198.51.100.2"}, row(t, udp).IPPortMappings)
	})

	t.Run("rows without an ownership record are left alone", func(t *testing.T) {
		lb := "owner-unowned"
		require.NoError(t, nb.CreateLoadBalancer(lb, "tcp"))
		require.NoError(t, nb.LoadBalancerAddVip(lb, vip, backendA))
		require.NoError(t, nb.LoadBalancerAddHealthCheck(lb, vip, false, map[string]string{"198.51.100.10": "lsp-198.51.100.10:198.51.100.2"}, map[string]string{"subnet": "tenant-subnet"}))
		before := row(t, lb)

		require.False(t, release(t, lb, vip, ownerA))
		after := row(t, lb)
		require.Equal(t, before.Vips, after.Vips)
		require.Equal(t, before.IPPortMappings, after.IPPortMappings)
		require.Equal(t, before.HealthCheck, after.HealthCheck)
		require.NotNil(t, check(t, lb, vip))

		// A user on another frontend of the same row comes and goes.
		const other = "192.0.2.10:8443"
		require.NoError(t, nb.LoadBalancerClaimVip(lb, other, claim(ownerB, true, "198.51.100.10:8443")))
		require.True(t, release(t, lb, other, ownerB))
		after = row(t, lb)
		require.Equal(t, before.Vips, after.Vips)
		require.Equal(t, before.IPPortMappings, after.IPPortMappings, "the unowned frontend still uses the backend")
		require.Equal(t, before.HealthCheck, after.HealthCheck)

		// A user that opted out takes the frontend over but not the check.
		require.NoError(t, nb.LoadBalancerClaimVip(lb, vip, claim(ownerA, false, backendB)))
		require.Equal(t, backendB, row(t, lb).Vips[vip])
		require.NotNil(t, check(t, lb, vip), "an unowned check is not deleted on opt-out")
		require.True(t, release(t, lb, vip, ownerA))
		require.Empty(t, row(t, lb).Vips)
		historical := check(t, lb, vip)
		require.NotNil(t, historical, "an unowned check is not deleted with the last user")
		require.NotContains(t, historical.ExternalIDs, LoadBalancerHealthCheckManagedKey)
		require.Equal(t, before.IPPortMappings, row(t, lb).IPPortMappings, "unowned mappings stay")
	})

	t.Run("duplicate checks left by v1.2.7 do not block the frontend", func(t *testing.T) {
		lb := "owner-duplicate-checks"
		require.NoError(t, nb.CreateLoadBalancer(lb, "tcp"))
		require.NoError(t, nb.LoadBalancerAddVip(lb, vip, backendA))
		for range 2 {
			duplicate := &ovnnb.LoadBalancerHealthCheck{
				UUID:        ovsclient.NamedUUID(),
				Vip:         vip,
				ExternalIDs: map[string]string{"switch_lb_subnet": "tenant-subnet"},
			}
			require.NoError(t, nb.CreateLoadBalancerHealthCheck(lb, vip, duplicate))
		}
		require.Len(t, row(t, lb).HealthCheck, 2)
		_, _, err := nb.GetLoadBalancerHealthCheck(lb, vip, true)
		require.ErrorContains(t, err, "more than one health check")

		// An opt-out user and its release work and leave the unowned checks.
		require.NoError(t, nb.LoadBalancerClaimVip(lb, vip, claim(ownerB, false, backendB)))
		require.Len(t, row(t, lb).HealthCheck, 2)
		require.True(t, release(t, lb, vip, ownerB))
		require.Len(t, row(t, lb).HealthCheck, 2, "unowned checks stay")

		// A user that wants the check keeps one and detaches the duplicate.
		require.NoError(t, nb.LoadBalancerClaimVip(lb, vip, claim(ownerA, true, backendA)))
		require.NoError(t, nb.LoadBalancerClaimVip(lb, vip, claim(ownerB, true, backendB)))
		current := row(t, lb)
		require.Equal(t, backendA+","+backendB, current.Vips[vip])
		require.Len(t, current.HealthCheck, 1)
		kept := check(t, lb, vip)
		require.NotNil(t, kept)
		require.Equal(t, current.UUID, kept.ExternalIDs[LoadBalancerHealthCheckManagedKey])

		require.True(t, release(t, lb, vip, ownerA))
		require.NotNil(t, check(t, lb, vip), "the remaining user keeps the check")
		require.True(t, release(t, lb, vip, ownerB))
		current = row(t, lb)
		require.Empty(t, current.Vips)
		require.Empty(t, current.HealthCheck)
	})

	t.Run("duplicate checks are detached so v1.2.7 can delete the frontend", func(t *testing.T) {
		lb := "owner-duplicate-gc"
		const single = "192.0.2.10:8443"
		require.NoError(t, nb.CreateLoadBalancer(lb, "tcp"))
		require.NoError(t, nb.LoadBalancerAddVip(lb, vip, backendA))
		require.NoError(t, nb.LoadBalancerAddVip(lb, single, backendA))
		// An opt-out user does not touch the unowned duplicates.
		require.NoError(t, nb.LoadBalancerClaimVip(lb, vip, claim(ownerB, false, backendB)))
		for range 2 {
			require.NoError(t, nb.CreateLoadBalancerHealthCheck(lb, vip, &ovnnb.LoadBalancerHealthCheck{
				UUID: ovsclient.NamedUUID(), Vip: vip, ExternalIDs: map[string]string{"switch_lb_subnet": "tenant-subnet"},
			}))
		}
		require.NoError(t, nb.AddLoadBalancerHealthCheck(lb, single, map[string]string{"switch_lb_subnet": "tenant-subnet"}))
		kept := check(t, lb, single)
		require.Len(t, row(t, lb).HealthCheck, 3)
		require.ErrorContains(t, nb.LoadBalancerDeleteVip(lb, vip, true), "more than one health check",
			"the call that makes v1.2.7's startup GC exit")

		detached, err := nb.LoadBalancerDetachDuplicateHealthChecks(lb)
		require.NoError(t, err)
		require.Equal(t, 1, detached)
		require.Len(t, row(t, lb).HealthCheck, 2)
		require.NotNil(t, check(t, lb, vip), "one check of the frontend stays")
		require.Equal(t, kept.UUID, check(t, lb, single).UUID, "a frontend with one check is untouched")
		require.Equal(t, backendB, row(t, lb).Vips[vip], "the frontend and its record stay")

		// What v1.2.7's startup GC does with the frontend now succeeds.
		require.NoError(t, nb.LoadBalancerDeleteVip(lb, vip, true))
		detached, err = nb.LoadBalancerDetachDuplicateHealthChecks(lb)
		require.NoError(t, err)
		require.Zero(t, detached)
		detached, err = nb.LoadBalancerDetachDuplicateHealthChecks("owner-no-such-row")
		require.NoError(t, err)
		require.Zero(t, detached)
	})

	t.Run("a record of another UID is not released", func(t *testing.T) {
		lb := "owner-uid"
		require.NoError(t, nb.CreateLoadBalancer(lb, "tcp"))
		require.NoError(t, nb.LoadBalancerClaimVip(lb, vip, claim(ownerA, true, backendA)))
		released, err := nb.LoadBalancerReleaseVip(lb, vip, ownerA, "uid-of-a-deleted-predecessor")
		require.NoError(t, err)
		require.False(t, released)
		released, err = nb.LoadBalancerReleaseVip(lb, vip, ownerA, "")
		require.NoError(t, err)
		require.False(t, released)
		require.Equal(t, backendA, row(t, lb).Vips[vip])
		require.NotNil(t, check(t, lb, vip))

		require.ErrorContains(t, nb.LoadBalancerClaimVip(lb, vip, LoadBalancerVipClaim{Owner: ownerA, Backends: []string{backendA}}), "UID")
		require.ErrorContains(t, nb.LoadBalancerClaimVip(lb, vip, claim(ownerA, false)), "no backends")
	})

	t.Run("the check follows the users that want it", func(t *testing.T) {
		lb := "owner-check"
		require.NoError(t, nb.CreateLoadBalancer(lb, "tcp"))
		require.NoError(t, nb.LoadBalancerClaimVip(lb, vip, claim(ownerA, true, backendA)))
		created := check(t, lb, vip)
		require.NotNil(t, created)
		require.Equal(t, row(t, lb).UUID, created.ExternalIDs[LoadBalancerHealthCheckManagedKey])
		require.Equal(t, "tenant-subnet", created.ExternalIDs["subnet"])

		// B opts out on the shared frontend: forwarding for B, check for A.
		require.NoError(t, nb.LoadBalancerClaimVip(lb, vip, claim(ownerB, false, backendB)))
		current := row(t, lb)
		require.Equal(t, backendA+","+backendB, current.Vips[vip])
		require.NotNil(t, check(t, lb, vip))
		require.Equal(t, map[string]string{"198.51.100.10": "lsp-198.51.100.10:198.51.100.2"}, current.IPPortMappings)

		// A opts out as well: nobody wants the check any more.
		require.NoError(t, nb.LoadBalancerClaimVip(lb, vip, claim(ownerA, false, backendA)))
		current = row(t, lb)
		require.Equal(t, backendA+","+backendB, current.Vips[vip], "opt-out keeps forwarding")
		require.Nil(t, check(t, lb, vip))
		require.Empty(t, current.HealthCheck)
		require.Empty(t, current.IPPortMappings)

		// Opt in again.
		require.NoError(t, nb.LoadBalancerClaimVip(lb, vip, claim(ownerB, true, backendB)))
		require.NotNil(t, check(t, lb, vip))
		require.Equal(t, map[string]string{"198.51.100.20": "lsp-198.51.100.20:198.51.100.2"}, row(t, lb).IPPortMappings)
	})

	t.Run("an existing check becomes owned only when a user asks for it", func(t *testing.T) {
		lb := "owner-claim-check"
		require.NoError(t, nb.CreateLoadBalancer(lb, "tcp"))
		require.NoError(t, nb.LoadBalancerAddVip(lb, vip, backendA))
		require.NoError(t, nb.AddLoadBalancerHealthCheck(lb, vip, map[string]string{"subnet": "tenant-subnet"}))
		historical := check(t, lb, vip)

		require.NoError(t, nb.LoadBalancerClaimVip(lb, vip, claim(ownerA, true, backendA)))
		claimed := check(t, lb, vip)
		require.Equal(t, historical.UUID, claimed.UUID, "the existing check is reused")
		require.Equal(t, row(t, lb).UUID, claimed.ExternalIDs[LoadBalancerHealthCheckManagedKey])
		require.Len(t, row(t, lb).HealthCheck, 1)

		require.NoError(t, nb.LoadBalancerClaimVip(lb, vip, claim(ownerA, false, backendA)))
		require.Nil(t, check(t, lb, vip))
	})

	t.Run("a check managed for another row that still uses it is not taken over", func(t *testing.T) {
		first, second := "owner-shared-check-a", "owner-shared-check-b"
		require.NoError(t, nb.CreateLoadBalancer(first, "tcp"))
		require.NoError(t, nb.CreateLoadBalancer(second, "tcp"))
		require.NoError(t, nb.LoadBalancerAddVip(first, vip, backendA))
		require.NoError(t, nb.LoadBalancerAddVip(second, vip, backendB))
		require.NoError(t, nb.AddLoadBalancerHealthCheck(first, vip, map[string]string{"subnet": "tenant-subnet"}))
		shared := check(t, first, vip)
		require.NotNil(t, shared)
		ops, err := nb.LoadBalancerUpdateHealthCheckOp(second, []string{shared.UUID}, "insert")
		require.NoError(t, err)
		require.NoError(t, nb.Transact("lbhc-share", ops))

		require.NoError(t, nb.LoadBalancerClaimVip(first, vip, claim(ownerA, true, backendA)))
		firstUUID := row(t, first).UUID
		require.Equal(t, firstUUID, check(t, first, vip).ExternalIDs[LoadBalancerHealthCheckManagedKey])

		// The second row's user wants a check too, but the row that manages it
		// still references it: the marker must not move between the rows.
		require.NoError(t, nb.LoadBalancerClaimVip(second, vip, claim(ownerB, true, backendB)))
		require.Equal(t, firstUUID, check(t, second, vip).ExternalIDs[LoadBalancerHealthCheckManagedKey])
		require.NoError(t, nb.LoadBalancerClaimVip(first, vip, claim(ownerA, true, backendA)))
		require.Equal(t, firstUUID, check(t, first, vip).ExternalIDs[LoadBalancerHealthCheckManagedKey])

		// The managing row's last user leaves: the check leaves that row and
		// stays for the row that still references it.
		require.True(t, release(t, first, vip, ownerA))
		require.Empty(t, row(t, first).HealthCheck)
		require.Equal(t, []string{shared.UUID}, row(t, second).HealthCheck)

		// Now nothing else references it, so the second row's user takes it over.
		require.NoError(t, nb.LoadBalancerClaimVip(second, vip, claim(ownerB, true, backendB)))
		secondUUID := row(t, second).UUID
		require.Equal(t, secondUUID, check(t, second, vip).ExternalIDs[LoadBalancerHealthCheckManagedKey])
		require.True(t, release(t, second, vip, ownerB))
		require.Empty(t, row(t, second).HealthCheck)
		remaining, err := nb.ListLoadBalancerHealthChecks(func(lbhc *ovnnb.LoadBalancerHealthCheck) bool {
			return lbhc.UUID == shared.UUID
		})
		require.NoError(t, err)
		require.Empty(t, remaining, "an unreferenced check is removed with its last reference")
	})

	t.Run("a mapping stays while another frontend uses the backend", func(t *testing.T) {
		lb := "owner-mapping"
		const other = "192.0.2.10:8443"
		require.NoError(t, nb.CreateLoadBalancer(lb, "tcp"))
		require.NoError(t, nb.LoadBalancerClaimVip(lb, vip, claim(ownerA, true, backendA)))
		require.NoError(t, nb.LoadBalancerClaimVip(lb, other, claim(ownerB, true, "198.51.100.10:8443")))
		mapping := map[string]string{"198.51.100.10": "lsp-198.51.100.10:198.51.100.2"}

		require.True(t, release(t, lb, other, ownerB))
		require.Equal(t, mapping, row(t, lb).IPPortMappings)
		require.NotNil(t, check(t, lb, vip))
		require.Nil(t, check(t, lb, other))

		// A replaces its backend: the old mapping goes, the new one comes.
		require.NoError(t, nb.LoadBalancerClaimVip(lb, vip, claim(ownerA, true, backendB)))
		require.Equal(t, map[string]string{"198.51.100.20": "lsp-198.51.100.20:198.51.100.2"}, row(t, lb).IPPortMappings)
	})

	t.Run("records survive in the database and parse back", func(t *testing.T) {
		lb := "owner-records"
		const v6 = "[fd00::10]:443"
		require.NoError(t, nb.CreateLoadBalancer(lb, "tcp"))
		require.NoError(t, nb.LoadBalancerClaimVip(lb, v6, claim(ownerA, true, "[fd00:1::a]:443", "[fd00:1::b]:443")))
		require.NoError(t, nb.LoadBalancerClaimVip(lb, vip, claim(ownerB, false, backendB)))

		owners := LoadBalancerVipOwners(row(t, lb))
		require.Equal(t, map[string][]LoadBalancerVipOwner{
			v6:  {{Owner: ownerA, UID: "uid-" + ownerA, Backends: []string{"[fd00:1::a]:443", "[fd00:1::b]:443"}, HealthCheck: true, Mappings: true}},
			vip: {{Owner: ownerB, UID: "uid-" + ownerB, Backends: []string{backendB}}},
		}, owners)
		require.True(t, release(t, lb, v6, ownerA))
		require.Empty(t, row(t, lb).IPPortMappings)
		require.Equal(t, map[string]string{vip: backendB}, row(t, lb).Vips)
	})

	t.Run("a restarted controller works from the records in the database", func(t *testing.T) {
		schema := ovnnb.Schema()
		dbModel, err := ovnnb.FullDatabaseModel()
		require.NoError(t, err)
		_, sock := newOVSDBServer(t, "nb-owner-restart", dbModel, schema)
		connect := func() *OVNNbClient {
			client, err := newOvnNbClient(t, "unix:"+sock, 10)
			require.NoError(t, err)
			return client
		}
		lb := "owner-restart"

		before := connect()
		require.NoError(t, before.CreateLoadBalancer(lb, "tcp"))
		require.NoError(t, before.LoadBalancerClaimVip(lb, vip, claim(ownerA, true, backendA)))
		require.NoError(t, before.LoadBalancerClaimVip(lb, vip, claim(ownerB, true, backendB)))
		before.Close()

		// The new process has no memory of who programmed what.
		after := connect()
		defer after.Close()
		current, err := after.GetLoadBalancer(lb, false)
		require.NoError(t, err)
		require.Len(t, LoadBalancerVipOwners(current)[vip], 2)

		// Resync of A changes nothing; B was deleted while the controller was down.
		require.NoError(t, after.LoadBalancerClaimVip(lb, vip, claim(ownerA, true, backendA)))
		resynced, err := after.GetLoadBalancer(lb, false)
		require.NoError(t, err)
		require.Equal(t, current, resynced)

		released, err := after.LoadBalancerReleaseVip(lb, vip, ownerB, "uid-"+ownerB)
		require.NoError(t, err)
		require.True(t, released)
		current, err = after.GetLoadBalancer(lb, false)
		require.NoError(t, err)
		require.Equal(t, backendA, current.Vips[vip])
		require.Len(t, current.HealthCheck, 1)

		released, err = after.LoadBalancerReleaseVip(lb, vip, ownerA, "uid-"+ownerA)
		require.NoError(t, err)
		require.True(t, released)
		current, err = after.GetLoadBalancer(lb, false)
		require.NoError(t, err)
		require.Empty(t, current.Vips)
		require.Empty(t, current.HealthCheck)
		require.Empty(t, current.IPPortMappings)
		require.Empty(t, LoadBalancerVipOwners(current))
	})

	t.Run("concurrent users of one frontend all end up in it", func(t *testing.T) {
		lb := "owner-concurrent"
		require.NoError(t, nb.CreateLoadBalancer(lb, "tcp"))
		const users = 8
		var wg sync.WaitGroup
		errs := make([]error, users)
		for i := range users {
			wg.Go(func() {
				errs[i] = nb.LoadBalancerClaimVip(lb, vip, claim(fmt.Sprintf("tenant/slr-%d", i), false, fmt.Sprintf("198.51.100.%d:443", 10+i)))
			})
		}
		wg.Wait()
		for _, err := range errs {
			require.NoError(t, err)
		}
		current := row(t, lb)
		require.Len(t, LoadBalancerVipOwners(current)[vip], users)
		require.Equal(t, "198.51.100.10:443,198.51.100.11:443,198.51.100.12:443,198.51.100.13:443,198.51.100.14:443,198.51.100.15:443,198.51.100.16:443,198.51.100.17:443", current.Vips[vip])
	})
}
