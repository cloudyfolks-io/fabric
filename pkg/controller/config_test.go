package controller

import (
	"testing"
	"time"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"

	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

func TestLeaderElectionConfigurationFlags(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		expected LeaderElectionConfiguration
	}{
		{
			name: "defaults",
			expected: LeaderElectionConfiguration{
				LeaseDuration: 30 * time.Second,
				RenewDeadline: 20 * time.Second,
				RetryPeriod:   6 * time.Second,
			},
		},
		{
			name: "custom durations",
			args: []string{
				"--leader-elect-lease-duration=1m",
				"--leader-elect-renew-deadline=40s",
				"--leader-elect-retry-period=10s",
			},
			expected: LeaderElectionConfiguration{
				LeaseDuration: time.Minute,
				RenewDeadline: 40 * time.Second,
				RetryPeriod:   10 * time.Second,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := defaultLeaderElectionConfiguration()
			flagSet := pflag.NewFlagSet(tt.name, pflag.ContinueOnError)
			config.addFlags(flagSet)

			require.NoError(t, flagSet.Parse(tt.args))
			require.Equal(t, tt.expected, config)
			require.NoError(t, config.validate())
		})
	}
}

func TestLeaderElectionConfigurationValidation(t *testing.T) {
	tests := []struct {
		name        string
		config      LeaderElectionConfiguration
		errorString string
	}{
		{
			name: "lease duration must be positive",
			config: LeaderElectionConfiguration{
				RenewDeadline: time.Second,
				RetryPeriod:   time.Millisecond,
			},
			errorString: "--leader-elect-lease-duration must be greater than zero",
		},
		{
			name: "renew deadline must be positive",
			config: LeaderElectionConfiguration{
				LeaseDuration: time.Second,
				RetryPeriod:   time.Millisecond,
			},
			errorString: "--leader-elect-renew-deadline must be greater than zero",
		},
		{
			name: "retry period must be positive",
			config: LeaderElectionConfiguration{
				LeaseDuration: time.Second,
				RenewDeadline: time.Millisecond,
			},
			errorString: "--leader-elect-retry-period must be greater than zero",
		},
		{
			name: "lease duration must exceed renew deadline",
			config: LeaderElectionConfiguration{
				LeaseDuration: 20 * time.Second,
				RenewDeadline: 20 * time.Second,
				RetryPeriod:   time.Second,
			},
			errorString: "--leader-elect-lease-duration must be greater than --leader-elect-renew-deadline",
		},
		{
			name: "renew deadline must allow retry jitter",
			config: LeaderElectionConfiguration{
				LeaseDuration: 30 * time.Second,
				RenewDeadline: 12 * time.Second,
				RetryPeriod:   10 * time.Second,
			},
			errorString: "--leader-elect-renew-deadline must be greater than --leader-elect-retry-period multiplied by 1.2",
		},
		{
			name: "a leader that cannot renew must stop before the lease expires",
			config: LeaderElectionConfiguration{
				LeaseDuration: 30 * time.Second,
				RenewDeadline: 25 * time.Second,
				RetryPeriod:   5 * time.Second,
			},
			errorString: "--leader-elect-lease-duration must be greater than --leader-elect-renew-deadline plus --leader-elect-retry-period",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.EqualError(t, tt.config.validate(), tt.errorString)
		})
	}
}

func TestCheckGatewaysInCIDR(t *testing.T) {
	tests := []struct {
		name     string
		gateways string
		cidrs    string
		wantErr  bool
	}{
		{"default pod range", "10.16.0.1", "10.16.0.0/16", false},
		{"custom pod range with its first address", "172.20.0.1", "172.20.0.0/16", false},
		{"custom pod range with the default gateway", "10.16.0.1", "172.20.0.0/16", true},
		{"custom join range", "100.65.0.1", "100.65.0.0/16", false},
		{"dual stack", "10.16.0.1,fd00:10:16::1", "10.16.0.0/16,fd00:10:16::/112", false},
		{"dual stack with one gateway outside", "10.16.0.1,fd00:10:17::1", "10.16.0.0/16,fd00:10:16::/112", true},
		{"dual stack with one gateway missing", "10.16.0.1", "10.16.0.0/16,fd00:10:16::/112", true},
		{"dual stack with an empty gateway", "10.16.0.1,", "10.16.0.0/16,fd00:10:16::/112", true},
		{"wrong family", "fd00:10:16::1", "10.16.0.0/16", true},
		{"not an address", "gateway", "10.16.0.0/16", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkGatewaysInCIDR("--default-gateway", tt.gateways, "--default-cidr", tt.cidrs)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// TestComputedGatewaysPassTheCheck covers the chart default: an empty gateway
// becomes the first address of a custom CIDR and is accepted.
func TestComputedGatewaysPassTheCheck(t *testing.T) {
	for _, cidr := range []string{"172.20.0.0/16", "100.65.0.0/16", "10.200.0.0/16,fd00:200::/112"} {
		gw, err := util.GetGwByCidr(cidr)
		require.NoError(t, err)
		require.NoError(t, checkGatewaysInCIDR("--default-gateway", gw, "--default-cidr", cidr))
	}
}

func TestValidateTunnelBFD(t *testing.T) {
	require.NoError(t, validateTunnelBFD(ovs.TunnelBFDTimers{}))
	require.NoError(t, validateTunnelBFD(ovs.TunnelBFDTimers{MinRx: 300, MinTx: 300, Mult: 3}))
	require.NoError(t, validateTunnelBFD(ovs.TunnelBFDTimers{MinRx: 60000, MinTx: 1, Mult: 255}))
	require.ErrorContains(t, validateTunnelBFD(ovs.TunnelBFDTimers{MinRx: -1}), "--tunnel-bfd-min-rx")
	require.ErrorContains(t, validateTunnelBFD(ovs.TunnelBFDTimers{MinTx: 60001}), "--tunnel-bfd-min-tx")
	require.ErrorContains(t, validateTunnelBFD(ovs.TunnelBFDTimers{Mult: 256}), "--tunnel-bfd-mult")
}
