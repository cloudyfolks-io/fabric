package alloc

import (
	"math"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"
)

func prefixes(s ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(s))
	for i, v := range s {
		out[i] = netip.MustParsePrefix(v)
	}
	return out
}

func addresses(s ...string) map[netip.Addr]bool {
	out := map[netip.Addr]bool{}
	for _, v := range s {
		out[netip.MustParseAddr(v)] = true
	}
	return out
}

func TestVRF(t *testing.T) {
	for name, c := range map[string]struct {
		low, high uint32
		used      []uint32
		want      uint32
	}{
		"first of the range":   {low: 1000, high: 9999, want: 1000},
		"lowest free":          {low: 1000, high: 9999, used: []uint32{1000, 1002}, want: 1001},
		"used outside":         {low: 1000, high: 9999, used: []uint32{5, 20000}, want: 1000},
		"kernel tables":        {low: 252, high: 300, used: []uint32{252}, want: 256},
		"table zero":           {low: 0, high: 10, want: 1},
		"end of the id space":  {low: math.MaxUint32, high: math.MaxUint32, want: math.MaxUint32},
		"full":                 {low: 1000, high: 1001, used: []uint32{1000, 1001}},
		"only kernel tables":   {low: 253, high: 255},
		"empty range":          {low: 2, high: 1},
		"full at the id space": {low: math.MaxUint32, high: math.MaxUint32, used: []uint32{math.MaxUint32}},
	} {
		t.Run(name, func(t *testing.T) {
			used := map[uint32]bool{}
			for _, id := range c.used {
				used[id] = true
			}
			got, err := VRF(c.low, c.high, used)
			if c.want == 0 {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, c.want, got)
		})
	}
}

func TestConnectCIDR(t *testing.T) {
	for name, c := range map[string]struct {
		rng  string
		used []netip.Prefix
		want string
	}{
		"first":                   {rng: "100.96.0.0/16", want: "100.96.0.0/30"},
		"lowest free":             {rng: "100.96.0.0/16", used: prefixes("100.96.0.0/30", "100.96.0.8/30"), want: "100.96.0.4/30"},
		"unordered":               {rng: "100.96.0.0/16", used: prefixes("100.96.0.4/30", "100.96.0.0/30"), want: "100.96.0.8/30"},
		"link with a host part":   {rng: "100.96.0.0/16", used: prefixes("100.96.0.1/30"), want: "100.96.0.4/30"},
		"a larger range is taken": {rng: "100.96.0.0/16", used: prefixes("100.96.0.0/24"), want: "100.96.1.0/30"},
		"full":                    {rng: "100.96.0.0/29", used: prefixes("100.96.0.0/30", "100.96.0.4/30")},
		"range too small":         {rng: "100.96.0.0/31"},
		"IPv6 range":              {rng: "fd00::/64"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := ConnectCIDR(netip.MustParsePrefix(c.rng), c.used)
			if c.want == "" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, c.want, got.String())
		})
	}
}

func TestAddress(t *testing.T) {
	for name, c := range map[string]struct {
		rng  string
		used map[netip.Addr]bool
		want string
	}{
		"first host":            {rng: "100.67.0.0/16", want: "100.67.0.1"},
		"lowest free":           {rng: "100.67.0.0/16", used: addresses("100.67.0.1", "100.67.0.3"), want: "100.67.0.2"},
		"range with a host":     {rng: "100.67.0.9/24", want: "100.67.0.1"},
		"last host":             {rng: "192.0.2.0/30", used: addresses("192.0.2.1"), want: "192.0.2.2"},
		"never the broadcast":   {rng: "192.0.2.0/30", used: addresses("192.0.2.1", "192.0.2.2")},
		"no hosts in a /31":     {rng: "192.0.2.0/31"},
		"end of the space":      {rng: "255.255.255.252/30", used: addresses("255.255.255.253", "255.255.255.254")},
		"IPv6":                  {rng: "fd00::/64", used: addresses("fd00::1"), want: "fd00::2"},
		"invalid range refused": {},
	} {
		t.Run(name, func(t *testing.T) {
			var rng netip.Prefix
			if c.rng != "" {
				rng = netip.MustParsePrefix(c.rng)
			}
			got, err := Address(rng, c.used)
			if c.want == "" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, c.want, got.String())
		})
	}
}

func TestPrefix(t *testing.T) {
	for name, c := range map[string]struct {
		delegation string
		bits       int
		used       []netip.Prefix
		want       string
	}{
		"first":                  {delegation: "2001:db8::/48", bits: 64, want: "2001:db8::/64"},
		"lowest free":            {delegation: "2001:db8::/48", bits: 64, used: prefixes("2001:db8::/64", "2001:db8:0:2::/64"), want: "2001:db8:0:1::/64"},
		"after a larger one":     {delegation: "2001:db8::/32", bits: 64, used: prefixes("2001:db8::/33"), want: "2001:db8:8000::/64"},
		"after a smaller one":    {delegation: "2001:db8::/48", bits: 56, used: prefixes("2001:db8:0:1::/64"), want: "2001:db8:0:100::/56"},
		"nested used":            {delegation: "10.0.0.0/16", bits: 24, used: prefixes("10.0.0.128/25", "10.0.0.0/23"), want: "10.0.2.0/24"},
		"used outside":           {delegation: "10.1.0.0/16", bits: 24, used: prefixes("10.0.0.0/24", "10.2.0.0/24", "2001:db8::/64"), want: "10.1.0.0/24"},
		"the whole delegation":   {delegation: "2001:db8::/64", bits: 64, want: "2001:db8::/64"},
		"host part":              {delegation: "10.1.2.3/16", bits: 24, want: "10.1.0.0/24"},
		"used covers it":         {delegation: "10.1.0.0/16", bits: 24, used: prefixes("10.0.0.0/8")},
		"full":                   {delegation: "2001:db8::/63", bits: 64, used: prefixes("2001:db8::/64", "2001:db8:0:1::/64")},
		"full at the space":      {delegation: "255.255.255.0/24", bits: 25, used: prefixes("255.255.255.0/25", "255.255.255.128/25")},
		"longer than delegation": {delegation: "2001:db8::/64", bits: 48},
		"longer than an address": {delegation: "10.0.0.0/8", bits: 33},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := Prefix(netip.MustParsePrefix(c.delegation), c.bits, c.used)
			if c.want == "" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, c.want, got.String())
		})
	}
}

// Prefix never gives a range that overlaps a used one, and only refuses when none is free.
func FuzzPrefix(f *testing.F) {
	f.Add([]byte{0, 8, 16, 7})
	f.Add([]byte{255, 1, 3, 4, 128, 8, 0, 6})
	f.Fuzz(func(t *testing.T, data []byte) {
		delegation := netip.MustParsePrefix("10.0.0.0/24")
		var used []netip.Prefix
		for i := 0; i+1 < len(data); i += 2 {
			used = append(used, netip.PrefixFrom(netip.AddrFrom4([4]byte{10, 0, 0, data[i]}), 24+int(data[i+1]%9)).Masked())
		}
		free := func(p netip.Prefix) bool {
			for _, u := range used {
				if u.Overlaps(p) {
					return false
				}
			}
			return true
		}
		const bits, size = 28, 16
		var want netip.Prefix
		for host := 0; host < 256; host += size {
			if p := netip.PrefixFrom(netip.AddrFrom4([4]byte{10, 0, 0, byte(host)}), bits); free(p) {
				want = p
				break
			}
		}
		got, err := Prefix(delegation, bits, used)
		if !want.IsValid() {
			require.Error(t, err)
			return
		}
		require.NoError(t, err)
		require.Equal(t, want, got)
	})
}
