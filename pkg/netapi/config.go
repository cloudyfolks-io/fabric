package netapi

import (
	"fmt"
	"net/netip"
	"strconv"
	"strings"
)

// The ConfigMap with the configuration of the public API. Lists are separated by commas.
const (
	ConfigMapNamespace = "kube-system"
	ConfigMapName      = "fabric-network-config"

	ConfigReservedCIDRs       = "reserved-cidrs"
	ConfigRetainedSubnetCIDRs = "retained-subnet-cidrs"
	ConfigSubnetAllowedRanges = "subnet-allowed-ranges"
	ConfigPlatformCIDRs       = "platform-cidrs"
	ConfigPlatformNamespaces  = "platform-namespaces"
	ConfigPeeringRange        = "peering-range"
	ConfigVRFRange            = "vrf-range"
	ConfigReservedVRFs        = "reserved-vrf-ids"
	ConfigDefaultSubnetMTU    = "default-subnet-mtu"
	ConfigDefaultDNSServers   = "default-dns-servers"
	ConfigTransitCIDR         = "transit-cidr"
	ConfigXDSPort             = "xds-port"
	ConfigDryRun              = "dry-run"
)

const (
	defaultPeeringRange = "100.96.0.0/16"
	defaultTransitCIDR  = "100.112.0.0/16"
	defaultVRFFirst     = 1000
	// The highest table that FRR redistributes with table-direct.
	defaultVRFLast = 9999
	defaultXDSPort = 18000
)

// Config is the configuration of the public API.
type Config struct {
	// ReservedCIDRs are ranges no Network or ExternalNetwork may use. They include TransitCIDR and PeeringRange.
	ReservedCIDRs []string
	// RetainedSubnetCIDRs are exact ranges an existing router can keep on adoption.
	RetainedSubnetCIDRs []string
	// SubnetAllowedRanges limits the ranges of tenants. Empty means no limit.
	SubnetAllowedRanges []string
	PlatformCIDRs       []string
	// PlatformNamespaces may attach to any Subnet and use groups of each other.
	PlatformNamespaces []string
	PeeringRange       string
	VRFFirst           uint32
	VRFLast            uint32
	ReservedVRFs       []uint32
	DefaultSubnetMTU   int32
	DefaultDNSServers  []string
	// TransitCIDR is the range of the platform gateway.
	TransitCIDR string
	// XDSPort is where the gateway controller serves Envoy.
	XDSPort int32
	// DryRun makes the writers report what they would change and write nothing.
	DryRun bool
}

// DefaultConfig is the configuration without a ConfigMap.
func DefaultConfig() Config {
	return Config{
		ReservedCIDRs:      []string{defaultTransitCIDR, defaultPeeringRange},
		PlatformNamespaces: []string{ConfigMapNamespace},
		PeeringRange:       defaultPeeringRange,
		VRFFirst:           defaultVRFFirst,
		VRFLast:            defaultVRFLast,
		TransitCIDR:        defaultTransitCIDR,
		XDSPort:            defaultXDSPort,
	}
}

// ParseConfig reads the data of the ConfigMap over the defaults.
func ParseConfig(data map[string]string) (Config, error) {
	cfg := DefaultConfig()
	p := configParser{data: data}

	cfg.TransitCIDR = p.cidr(ConfigTransitCIDR, cfg.TransitCIDR)
	cfg.PeeringRange = p.cidr(ConfigPeeringRange, cfg.PeeringRange)
	cfg.ReservedCIDRs = append(p.cidrs(ConfigReservedCIDRs), cfg.TransitCIDR, cfg.PeeringRange)
	cfg.RetainedSubnetCIDRs = p.cidrs(ConfigRetainedSubnetCIDRs)
	cfg.SubnetAllowedRanges = p.cidrs(ConfigSubnetAllowedRanges)
	cfg.PlatformCIDRs = p.cidrs(ConfigPlatformCIDRs)
	if list := p.list(ConfigPlatformNamespaces); len(list) != 0 {
		cfg.PlatformNamespaces = list
	}
	if v := data[ConfigVRFRange]; v != "" {
		first, last, _ := strings.Cut(v, "-")
		cfg.VRFFirst, cfg.VRFLast = p.uint(ConfigVRFRange, first), p.uint(ConfigVRFRange, last)
		if p.err == nil && (cfg.VRFFirst == 0 || cfg.VRFFirst > cfg.VRFLast || cfg.VRFLast > defaultVRFLast) {
			p.fail(ConfigVRFRange, v)
		}
	}
	for _, v := range p.list(ConfigReservedVRFs) {
		cfg.ReservedVRFs = append(cfg.ReservedVRFs, p.uint(ConfigReservedVRFs, v))
	}
	if v := data[ConfigDefaultSubnetMTU]; v != "" {
		cfg.DefaultSubnetMTU = int32(p.uint(ConfigDefaultSubnetMTU, v)) // #nosec G115 -- bounded below
		if p.err == nil && (cfg.DefaultSubnetMTU < 576 || cfg.DefaultSubnetMTU > 9000) {
			p.fail(ConfigDefaultSubnetMTU, v)
		}
	}
	for _, v := range p.list(ConfigDefaultDNSServers) {
		if _, err := netip.ParseAddr(v); err != nil {
			p.fail(ConfigDefaultDNSServers, v)
		}
		cfg.DefaultDNSServers = append(cfg.DefaultDNSServers, v)
	}
	if v := data[ConfigXDSPort]; v != "" {
		port := p.uint(ConfigXDSPort, v)
		if p.err == nil && (port == 0 || port > 65535) {
			p.fail(ConfigXDSPort, v)
		}
		cfg.XDSPort = int32(port) // #nosec G115 -- checked above
	}
	if v := data[ConfigDryRun]; v != "" {
		dry, err := strconv.ParseBool(v)
		if err != nil {
			p.fail(ConfigDryRun, v)
		}
		cfg.DryRun = dry
	}

	if p.err != nil {
		return Config{}, p.err
	}
	return cfg, nil
}

type configParser struct {
	data map[string]string
	err  error
}

func (p *configParser) fail(key, value string) {
	if p.err == nil {
		p.err = fmt.Errorf("ConfigMap %s/%s: invalid %s %q", ConfigMapNamespace, ConfigMapName, key, value)
	}
}

func (p *configParser) list(key string) []string {
	var out []string
	for v := range strings.SplitSeq(p.data[key], ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func (p *configParser) checkCIDR(key, value string) string {
	prefix, err := netip.ParsePrefix(value)
	if err != nil || prefix.Masked() != prefix {
		p.fail(key, value)
	}
	return value
}

func (p *configParser) cidr(key, fallback string) string {
	if v := strings.TrimSpace(p.data[key]); v != "" {
		return p.checkCIDR(key, v)
	}
	return fallback
}

func (p *configParser) cidrs(key string) []string {
	out := p.list(key)
	for _, v := range out {
		p.checkCIDR(key, v)
	}
	return out
}

func (p *configParser) uint(key, value string) uint32 {
	n, err := strconv.ParseUint(strings.TrimSpace(value), 10, 32)
	if err != nil {
		p.fail(key, value)
	}
	return uint32(n)
}
