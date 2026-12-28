package frr

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"

	fabricv1 "github.com/cloudyfolks-io/fabric/pkg/apis/fabric/v1"
	"github.com/cloudyfolks-io/fabric/pkg/util"
)

const (
	outRouteMap   = "KUBE-OVN-OUT"
	noFibRouteMap = "KUBE-OVN-NO-FIB"
	advPrefixList = "KUBE-OVN-ADVERTISE"
	nhRouteMap    = "KUBE-OVN-NH-"
	bfdProfile    = "KUBE-OVN-BFD"
)

// BFD timer ranges that FRR accepts.
const (
	bfdMinDetectMultiplier = 2
	bfdMaxDetectMultiplier = 255
	bfdMinIntervalMs       = 10
	bfdMaxIntervalMs       = 60000
)

// BfdTimers are the timers of the BFD profile of the peers with BFD. A zero
// field keeps the FRR default.
type BfdTimers struct {
	DetectMultiplier   uint32
	ReceiveIntervalMs  uint32
	TransmitIntervalMs uint32
}

func (t BfdTimers) isSet() bool {
	return t != BfdTimers{}
}

type VpcAdvertisement struct {
	VpcName string
	TableID uint32
	LrpIP   string
}

type Neighbor struct {
	Address  string
	ASN      uint32
	BFD      bool
	Password string
}

type RenderInput struct {
	NodeName        string
	RouterID        string
	LocalASN        uint32
	Neighbors       []Neighbor
	AdvertiseFilter []string
	HoldTime        int64
	KeepaliveTime   int64
	ConnectTime     int64
	EbgpMultiHop    bool
	GracefulRestart bool
	Bfd             BfdTimers
	Vpcs            []VpcAdvertisement
	HostTables      []uint32
	ServiceVIP      string
}

func BuildRenderInput(conf *fabricv1.BgpConf, nodeName, routerID string, vpcs []VpcAdvertisement) RenderInput {
	input := RenderInput{
		NodeName:        nodeName,
		RouterID:        routerID,
		LocalASN:        conf.Spec.LocalASN,
		AdvertiseFilter: conf.Spec.AdvertiseFilter,
		EbgpMultiHop:    conf.Spec.EbgpMultiHop,
		GracefulRestart: conf.Spec.GracefulRestart,
		Vpcs:            vpcs,
	}
	if bfd := conf.Spec.BFD; bfd != nil {
		input.Bfd = BfdTimers{
			DetectMultiplier:   bfd.DetectMultiplier,
			ReceiveIntervalMs:  bfd.ReceiveIntervalMs,
			TransmitIntervalMs: bfd.TransmitIntervalMs,
		}
	}
	if len(conf.Spec.RedistributeTables) > 0 {
		input.HostTables = slices.Compact(slices.Sorted(slices.Values(conf.Spec.RedistributeTables)))
	}
	if conf.Spec.HoldTime.Duration > 0 {
		input.HoldTime = int64(conf.Spec.HoldTime.Seconds())
	}
	if conf.Spec.KeepaliveTime.Duration > 0 {
		input.KeepaliveTime = int64(conf.Spec.KeepaliveTime.Seconds())
	}
	if conf.Spec.ConnectTime.Duration > 0 {
		input.ConnectTime = int64(conf.Spec.ConnectTime.Seconds())
	}
	if input.HoldTime > 0 && input.KeepaliveTime == 0 {
		input.KeepaliveTime = max(input.HoldTime/3, 1)
	}
	if input.KeepaliveTime > 0 && input.HoldTime == 0 {
		input.HoldTime = input.KeepaliveTime * 3
	}
	// A peer replaces the neighbours entry of its address: two entries gave
	// two remote-as lines, and a reload could keep the ASN of peerASN.
	peered := make(map[string]bool, len(conf.Spec.Peers))
	for _, n := range conf.Spec.Peers {
		peered[n.Address] = true
	}
	for _, addr := range conf.Spec.Neighbours {
		if peered[addr] {
			continue
		}
		input.Neighbors = append(input.Neighbors, Neighbor{
			Address:  addr,
			ASN:      conf.Spec.PeerASN,
			Password: conf.Spec.Password,
		})
	}
	for _, n := range conf.Spec.Peers {
		asn := n.ASN
		if asn == 0 {
			asn = conf.Spec.PeerASN
		}
		input.Neighbors = append(input.Neighbors, Neighbor{
			Address:  n.Address,
			ASN:      asn,
			BFD:      n.BFD,
			Password: conf.Spec.Password,
		})
	}
	return input
}

func ValidateRenderInput(input RenderInput) error {
	if input.RouterID != "" {
		addr, err := netip.ParseAddr(input.RouterID)
		if err != nil || !addr.Is4() {
			return fmt.Errorf("router id %q is not an IPv4 address", input.RouterID)
		}
	}
	for _, n := range input.Neighbors {
		addr, err := netip.ParseAddr(n.Address)
		if err != nil {
			return fmt.Errorf("neighbor address %q is not a valid IP address", n.Address)
		}
		if !addr.Is4() {
			return fmt.Errorf("neighbor address %q is IPv6: dynamic routing supports IPv4 only", n.Address)
		}
		if n.ASN == 0 {
			return fmt.Errorf("neighbor %s has no ASN: set peers[].asn or peerASN", n.Address)
		}
		if err := validatePassword(n.Password); err != nil {
			return fmt.Errorf("neighbor %s password %w", n.Address, err)
		}
	}
	if err := validateBfdTimers(input.Bfd); err != nil {
		return err
	}
	for _, entry := range input.AdvertiseFilter {
		if err := validateFilterEntry(entry); err != nil {
			return err
		}
	}
	for _, vpc := range input.Vpcs {
		if vpc.TableID == 0 || vpc.TableID > util.MaxTableDirectID {
			return fmt.Errorf("vpc %s table id %d is outside the table-direct range 1-%d", vpc.VpcName, vpc.TableID, util.MaxTableDirectID)
		}
		addr, err := netip.ParseAddr(vpc.LrpIP)
		if err != nil {
			return fmt.Errorf("vpc %s lrp address %q is not a valid IP address", vpc.VpcName, vpc.LrpIP)
		}
		if !addr.Is4() {
			return fmt.Errorf("vpc %s lrp address %q is IPv6: dynamic routing supports IPv4 only", vpc.VpcName, vpc.LrpIP)
		}
	}
	vpcTables := make(map[uint32]string, len(input.Vpcs))
	for _, vpc := range input.Vpcs {
		vpcTables[vpc.TableID] = vpc.VpcName
	}
	if input.ServiceVIP != "" {
		ip, err := netip.ParseAddr(input.ServiceVIP)
		if err != nil || !ip.Is4() || !ip.IsGlobalUnicast() || !slices.Contains(input.HostTables, 198) {
			return errors.New("handoff requires a registered IPv4 Service and host table 198")
		}
	}
	for _, table := range input.HostTables {
		if table == 0 || table > util.MaxTableDirectID {
			return fmt.Errorf("host table id %d is outside the table-direct range 1-%d", table, util.MaxTableDirectID)
		}
		if table >= util.ReservedRoutingTableIDStart && table <= util.ReservedRoutingTableIDEnd {
			return fmt.Errorf("host table id %d is reserved by the kernel", table)
		}
		if vpc, ok := vpcTables[table]; ok {
			return fmt.Errorf("host table id %d is the vrf table of vpc %s", table, vpc)
		}
	}
	return nil
}

// tcpMD5MaxKeyLen is TCP_MD5SIG_MAXKEYLEN of Linux: the kernel refuses a
// longer TCP-MD5 key and the session never comes up.
const tcpMD5MaxKeyLen = 80

// validatePassword checks that FRR takes the password as one word of
// "neighbor X password WORD": a space would split it into extra tokens and
// the reload would fail, a control character could inject a line.
func validatePassword(password string) error {
	if strings.ContainsFunc(password, unicode.IsControl) {
		return errors.New("contains control characters")
	}
	if strings.ContainsFunc(password, unicode.IsSpace) {
		return errors.New("contains white space")
	}
	if len(password) > tcpMD5MaxKeyLen {
		return fmt.Errorf("is longer than %d bytes", tcpMD5MaxKeyLen)
	}
	return nil
}

func validateBfdTimers(t BfdTimers) error {
	if t.DetectMultiplier != 0 && (t.DetectMultiplier < bfdMinDetectMultiplier || t.DetectMultiplier > bfdMaxDetectMultiplier) {
		return fmt.Errorf("bfd detect multiplier %d is outside %d-%d", t.DetectMultiplier, bfdMinDetectMultiplier, bfdMaxDetectMultiplier)
	}
	for name, v := range map[string]uint32{"receive": t.ReceiveIntervalMs, "transmit": t.TransmitIntervalMs} {
		if v != 0 && (v < bfdMinIntervalMs || v > bfdMaxIntervalMs) {
			return fmt.Errorf("bfd %s interval %d ms is outside %d-%d", name, v, bfdMinIntervalMs, bfdMaxIntervalMs)
		}
	}
	return nil
}

// usesBfdProfile reports whether the peers with BFD use the profile with
// the configured timers instead of the FRR defaults.
func usesBfdProfile(input RenderInput) bool {
	return input.Bfd.isSet() && slices.ContainsFunc(input.Neighbors, func(n Neighbor) bool { return n.BFD })
}

func renderBfdProfile(b *strings.Builder, t BfdTimers) {
	b.WriteString("bfd\n")
	fmt.Fprintf(b, " profile %s\n", bfdProfile)
	if t.DetectMultiplier != 0 {
		fmt.Fprintf(b, "  detect-multiplier %d\n", t.DetectMultiplier)
	}
	if t.ReceiveIntervalMs != 0 {
		fmt.Fprintf(b, "  receive-interval %d\n", t.ReceiveIntervalMs)
	}
	if t.TransmitIntervalMs != 0 {
		fmt.Fprintf(b, "  transmit-interval %d\n", t.TransmitIntervalMs)
	}
	b.WriteString(" exit\n !\nexit\n!\n")
}

func validateFilterEntry(entry string) error {
	if strings.ContainsFunc(entry, unicode.IsControl) {
		return fmt.Errorf("advertise filter entry %q contains control characters", entry)
	}
	fields := strings.Fields(entry)
	if len(fields) == 0 || len(fields)%2 == 0 {
		return fmt.Errorf("advertise filter entry %q must be a prefix optionally followed by ge/le bounds", entry)
	}
	prefix, err := netip.ParsePrefix(fields[0])
	if err != nil {
		return fmt.Errorf("advertise filter entry %q: %w", entry, err)
	}
	if !prefix.Addr().Is4() {
		return fmt.Errorf("advertise filter entry %q is IPv6: dynamic routing supports IPv4 only", entry)
	}
	for i := 1; i < len(fields); i += 2 {
		if fields[i] != "ge" && fields[i] != "le" {
			return fmt.Errorf("advertise filter entry %q: expected ge or le, got %q", entry, fields[i])
		}
		if length, err := strconv.Atoi(fields[i+1]); err != nil || length < 0 || length > 32 {
			return fmt.Errorf("advertise filter entry %q: invalid prefix length %q", entry, fields[i+1])
		}
	}
	return nil
}

func Render(input RenderInput) string {
	vpcs := make([]VpcAdvertisement, len(input.Vpcs))
	copy(vpcs, input.Vpcs)
	sort.Slice(vpcs, func(i, j int) bool { return vpcs[i].VpcName < vpcs[j].VpcName })

	var b strings.Builder
	b.WriteString("frr defaults traditional\n")
	fmt.Fprintf(&b, "hostname %s\n", input.NodeName)
	b.WriteString("!\n")

	if input.LocalASN == 0 {
		fmt.Fprintf(&b, "route-map %s deny 10\nexit\n!\n", noFibRouteMap)
		fmt.Fprintf(&b, "ip protocol bgp route-map %s\n", noFibRouteMap)
		return b.String()
	}

	withProfile := usesBfdProfile(input)
	if withProfile {
		renderBfdProfile(&b, input.Bfd)
	}

	// Table 198 is solely a kube-vip signal. A generic outbound pool
	// filter would also allow another public host route to displace a VPC.
	if input.ServiceVIP != "" {
		fmt.Fprintf(&b, "ip prefix-list FABRIC-VIP seq 5 permit %s/32\n", input.ServiceVIP)
		b.WriteString("route-map FABRIC-VIP permit 10\n match ip address prefix-list FABRIC-VIP\nexit\n!\n")
	}
	fmt.Fprintf(&b, "router bgp %d\n", input.LocalASN)
	if input.RouterID != "" {
		fmt.Fprintf(&b, " bgp router-id %s\n", input.RouterID)
	}
	b.WriteString(" no bgp ebgp-requires-policy\n")
	if input.GracefulRestart {
		b.WriteString(" bgp graceful-restart\n")
	}
	for _, n := range input.Neighbors {
		fmt.Fprintf(&b, " neighbor %s remote-as %d\n", n.Address, n.ASN)
		if n.Password != "" {
			fmt.Fprintf(&b, " neighbor %s password %s\n", n.Address, n.Password)
		}
		if input.EbgpMultiHop {
			fmt.Fprintf(&b, " neighbor %s ebgp-multihop\n", n.Address)
		}
		if input.HoldTime > 0 && input.KeepaliveTime > 0 {
			fmt.Fprintf(&b, " neighbor %s timers %d %d\n", n.Address, input.KeepaliveTime, input.HoldTime)
		}
		if input.ConnectTime > 0 {
			fmt.Fprintf(&b, " neighbor %s timers connect %d\n", n.Address, input.ConnectTime)
		}
		switch {
		case n.BFD && withProfile:
			fmt.Fprintf(&b, " neighbor %s bfd profile %s\n", n.Address, bfdProfile)
		case n.BFD:
			fmt.Fprintf(&b, " neighbor %s bfd\n", n.Address)
		}
	}
	b.WriteString(" address-family ipv4 unicast\n")
	for _, n := range input.Neighbors {
		fmt.Fprintf(&b, "  neighbor %s activate\n", n.Address)
		fmt.Fprintf(&b, "  neighbor %s route-map %s out\n", n.Address, outRouteMap)
	}
	for _, vpc := range vpcs {
		fmt.Fprintf(&b, "  redistribute table-direct %d route-map %s%s\n", vpc.TableID, nhRouteMap, vpc.VpcName)
	}
	hostTables := slices.Clone(input.HostTables)
	slices.Sort(hostTables)
	for _, table := range slices.Compact(hostTables) {
		if table == 198 && input.ServiceVIP != "" {
			b.WriteString("  redistribute table-direct 198 route-map FABRIC-VIP\n")
			continue
		}
		fmt.Fprintf(&b, "  redistribute table-direct %d\n", table)
	}
	b.WriteString(" exit-address-family\n")
	b.WriteString("!\n")

	for _, vpc := range vpcs {
		fmt.Fprintf(&b, "route-map %s%s permit 10\n", nhRouteMap, vpc.VpcName)
		fmt.Fprintf(&b, " set ip next-hop %s\n", vpc.LrpIP)
		b.WriteString("exit\n!\n")
	}

	if len(input.AdvertiseFilter) > 0 {
		for i, entry := range input.AdvertiseFilter {
			fmt.Fprintf(&b, "ip prefix-list %s seq %d permit %s\n", advPrefixList, (i+1)*5, entry)
		}
		fmt.Fprintf(&b, "route-map %s permit 10\n", outRouteMap)
		fmt.Fprintf(&b, " match ip address prefix-list %s\n", advPrefixList)
		b.WriteString("exit\n!\n")
	} else {
		fmt.Fprintf(&b, "route-map %s permit 10\n", outRouteMap)
		b.WriteString("exit\n!\n")
	}

	fmt.Fprintf(&b, "route-map %s deny 10\n", noFibRouteMap)
	b.WriteString("exit\n!\n")
	fmt.Fprintf(&b, "ip protocol bgp route-map %s\n", noFibRouteMap)

	return b.String()
}
