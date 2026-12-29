package collector

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

func fixture() Config {
	return Config{
		Speakers:  []string{"100.65.0.11", "100.65.0.12", "100.65.0.13"},
		Receivers: []string{"100.65.0.21", "100.65.0.22", "100.65.0.23"},
		LocalASN:  65000, PeerASN: 65001,
	}
}

func TestValidate(t *testing.T) {
	const cidr = "100.65.0.1/16"
	if err := fixture().Validate(cidr, 3); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "100.65.0.1", "100.65.0.0", "100.65.255.255", "100.65.0.11", "100.65.0.21", "100.65.0.12/16", "100.66.0.12", "::ffff:100.65.0.12", "100.65.0.12\nfoo"} {
		c := fixture()
		c.Receivers[1] = bad
		if c.Validate(cidr, 3) == nil {
			t.Errorf("accepted receiver %q", bad)
		}
	}
	for _, asn := range []uint32{0, 23456, 65535, 4294967295, 65000} {
		c := fixture()
		c.PeerASN = asn
		if c.Validate(cidr, 3) == nil {
			t.Errorf("accepted AS %d", asn)
		}
	}
	if fixture().Validate(cidr, 2) == nil || fixture().Validate("bad", 3) == nil {
		t.Error("accepted gateway count mismatch or malformed CIDR")
	}
}

// Relevant fields from FRR 10.7.0. The second peer is intentionally idle.
const (
	ribJSON = `{"routerId":"100.65.0.21","localAS":65000,"vrfName":"default","tableVersion":7,
        "routes":{"192.0.2.38/32":[{"valid":true,"bestpath":true,"pathFrom":"external",
        "network":"192.0.2.38/32","peerId":"100.65.0.11","path":"65001",
        "nexthops":[{"ip":"100.65.1.131","afi":"ipv4","used":true}]}]}}`
	summaryJSON = `{"ipv4Unicast":{"routerId":"100.65.0.21","as":65000,"vrfName":"default","tableVersion":7,
        "peers":{"100.65.0.11":{"localAs":65000,"remoteAs":65001,"state":"Established"},
                 "100.65.0.12":{"localAs":65000,"remoteAs":65001,"state":"Idle"},
                 "100.65.0.13":{"localAs":65000,"remoteAs":65001,"state":"Established"}}}}`
	bfdJSON = `[{"local":"100.65.0.21","peer":"100.65.0.11","vrf":"default","multihop":false,"status":"up"},
                {"local":"100.65.0.21","peer":"100.65.0.13","vrf":"default","multihop":false,"status":"up"}]`
)

func TestFailClosed(t *testing.T) {
	const network = "192.0.2.38/32"
	for _, test := range []string{
		"wrong receiver", "wrong local AS", "foreign peer", "foreign AS", "changed table", "missing table", "other VRF",
		"BGP down", "BFD missing", "BFD down", "BFD wrong receiver", "multihop", "ambiguous BFD", "two paths",
		"foreign origin", "recursive AS", "invalid", "not best", "stale", "removed", "damped", "suppressed", "history",
		"non-host prefix", "wrong prefix", "ambiguous next hop", "inactive next hop", "IPv6 next hop",
	} {
		t.Run(test, func(t *testing.T) {
			var r rib
			var s summary
			var sessions []session
			for raw, out := range map[string]any{ribJSON: &r, summaryJSON: &s, bfdJSON: &sessions} {
				if err := json.Unmarshal([]byte(raw), out); err != nil {
					t.Fatal(err)
				}
			}
			path := &r.Routes[network][0]
			peers := s.IPv4Unicast.Peers
			peer := peers[path.PeerID]
			switch test {
			case "wrong receiver":
				s.IPv4Unicast.RouterID = "100.65.0.22"
			case "wrong local AS":
				r.LocalAS++
			case "foreign peer":
				path.PeerID = "100.65.0.99"
			case "foreign AS":
				peer.RemoteAS++
				peers[path.PeerID] = peer
			case "changed table":
				(*r.TableVersion)++
			case "missing table":
				r.TableVersion = nil
			case "other VRF":
				r.VRFName = "other"
			case "BGP down":
				peer.State = "Idle"
				peers[path.PeerID] = peer
			case "BFD missing":
				sessions = []session{}
			case "BFD down":
				sessions[0].Status = "down"
			case "BFD wrong receiver":
				sessions[0].Local = "100.65.0.22"
			case "multihop":
				sessions[0].Multihop = true
			case "ambiguous BFD":
				sessions = append(sessions, sessions[0])
			case "two paths":
				r.Routes[network] = append(r.Routes[network], *path)
			case "foreign origin":
				path.PathFrom = "internal"
			case "recursive AS":
				path.Path = "65001 65002"
			case "invalid":
				path.Valid = false
			case "not best":
				path.Bestpath = false
			case "stale":
				path.Stale = true
			case "removed":
				path.Removed = true
			case "damped":
				path.Damped = true
			case "suppressed":
				path.Suppressed = true
			case "history":
				path.History = true
			case "non-host prefix":
				path.Network = "192.0.2.0/24"
				r.Routes[path.Network] = r.Routes[network]
				delete(r.Routes, network)
			case "wrong prefix":
				path.Network = "192.0.2.39/32"
			case "ambiguous next hop":
				path.Nexthops = append(path.Nexthops, path.Nexthops[0])
			case "inactive next hop":
				path.Nexthops[0].Used = false
			case "IPv6 next hop":
				path.Nexthops[0].IP = "::1"
			}
			paths, err := fixture().selectPaths("100.65.0.21", r, s, sessions)
			if test == "two paths" && len(paths) == 1 && paths["192.0.2.38"] == (Path{}) {
				return // nobody to forward to, but not the same as no path
			}
			if len(paths) != 0 {
				t.Fatalf("accepted unsafe routes %v, %v", paths, err)
			}
		})
	}
}

type exchange struct{ command, reply string }

// Use short relative socket names on systems with a small sockaddr_un.
func serve(t *testing.T, name string, commands ...exchange) {
	t.Helper()
	l, err := net.Listen("unix", name+".vty")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	t.Cleanup(func() { l.Close(); <-done })
	go func() {
		defer close(done)
		conn, err := l.Accept()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		defer l.Close()
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		r := bufio.NewReader(conn)
		for _, cmd := range commands {
			got, err := r.ReadString(0)
			if err != nil || got != cmd.command+"\x00" {
				t.Errorf("%s unexpected command %q: %v", name, got, err)
				return
			}
			if _, err = io.WriteString(conn, cmd.reply+"\x00\x00"); err != nil {
				t.Error(err)
				return
			}
			if _, err = io.WriteString(conn, "\x00\x00"); err != nil {
				t.Error(err)
				return
			}
		}
	}()
}

func TestRead(t *testing.T) {
	t.Chdir(t.TempDir())
	serve(t, "bgpd", exchange{"enable", ""}, exchange{"show bgp ipv4 unicast json", ribJSON}, exchange{"show bgp summary json", summaryJSON})
	serve(t, "bfdd", exchange{"enable", ""}, exchange{"show bfd peers json", bfdJSON})
	paths, err := fixture().Read(t.Context(), ".", 0)
	if err != nil || len(paths) != 1 || paths["192.0.2.38"] != (Path{NextHop: "100.65.1.131", Peer: "100.65.0.11"}) {
		t.Fatalf("unexpected paths %v, %v", paths, err)
	}
	if paths, err = fixture().Read(t.Context(), ".", 0); err == nil || paths != nil {
		t.Fatalf("reused old snapshot %v, %v", paths, err)
	}
}

func TestRetryChangedTable(t *testing.T) {
	// A withdrawal happened between the first RIB and summary. A retry must
	// not retain the old prefix, even when the new table has no routes.
	const empty = `{"routerId":"100.65.0.21","localAS":65000,"vrfName":"default","tableVersion":8,"routes":{}}`
	newSummary := strings.Replace(summaryJSON, `"tableVersion":7`, `"tableVersion":8`, 1)
	for name, snapshots := range map[string][]string{
		"withdrawal":       {ribJSON, empty},
		"continuous churn": {ribJSON, ribJSON, ribJSON},
	} {
		t.Run(name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			bgp := []exchange{{"enable", ""}}
			bfd := []exchange{{"enable", ""}}
			for _, snapshot := range snapshots {
				bgp = append(bgp, exchange{"show bgp ipv4 unicast json", snapshot}, exchange{"show bgp summary json", newSummary})
				bfd = append(bfd, exchange{"show bfd peers json", bfdJSON})
			}
			serve(t, "bgpd", bgp...)
			serve(t, "bfdd", bfd...)
			paths, err := fixture().Read(t.Context(), ".", 0)
			if name == "withdrawal" {
				if err != nil || paths == nil || len(paths) != 0 {
					t.Fatalf("withdrawn route survived a retry: %v, %v", paths, err)
				}
			} else if !errors.Is(err, errTableChanged) || paths != nil {
				t.Fatalf("unexpected result after three inconsistent samples: %v, %v", paths, err)
			}
		})
	}
}

func TestDisconnectedCollectorCannotElect(t *testing.T) {
	for _, test := range []struct{ name, peers, bfd string }{
		{"no BFD", summaryJSON, "[]"},
		{"local BFD only", summaryJSON, strings.Replace(bfdJSON, "100.65.0.13", "100.65.0.12", 1)},
		{"one BFD down", summaryJSON, strings.Replace(bfdJSON, "up", "down", 1)},
		{"one BGP down", strings.Replace(summaryJSON, "Established", "Idle", 1), bfdJSON},
		{"all BGP down", strings.ReplaceAll(summaryJSON, "Established", "Idle"), bfdJSON},
		{"BFD up for idle peer", summaryJSON, strings.Replace(bfdJSON, "100.65.0.11", "100.65.0.12", 1)},
		{"foreign BFD", summaryJSON, strings.Replace(bfdJSON, "100.65.0.11", "100.65.0.99", 1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			serve(t, "bgpd", exchange{"enable", ""}, exchange{"show bgp ipv4 unicast json", ribJSON}, exchange{"show bgp summary json", test.peers})
			serve(t, "bfdd", exchange{"enable", ""}, exchange{"show bfd peers json", test.bfd})
			if paths, err := fixture().Read(t.Context(), ".", 0); err == nil || paths != nil {
				t.Fatalf("disconnected collector was eligible: %v, %v", paths, err)
			}
		})
	}
}

func TestStrictMajority(t *testing.T) {
	var r rib
	var s summary
	var sessions []session
	for raw, out := range map[string]any{ribJSON: &r, summaryJSON: &s, bfdJSON: &sessions} {
		if err := json.Unmarshal([]byte(raw), out); err != nil {
			t.Fatal(err)
		}
	}
	config := fixture()
	config.Speakers = append(config.Speakers, "100.65.0.14")
	peers := s.IPv4Unicast.Peers
	peers["100.65.0.14"] = peers["100.65.0.11"]
	// BGP is up for three peers, with only two matching BFD sessions.
	if paths, err := config.selectPaths(config.Receivers[0], r, s, sessions); err == nil || paths != nil {
		t.Fatal("two of four peers cannot elect")
	}
	third := sessions[0]
	third.Peer = "100.65.0.14"
	sessions = append(sessions, third)
	if paths, err := config.selectPaths(config.Receivers[0], r, s, sessions); err != nil || len(paths) != 1 {
		t.Fatalf("three of four peers must elect: %v, %v", paths, err)
	}
	// With the other three sessions healthy, withdraw only the failed peer's routes.
	sessions[0].Peer = "100.65.0.12"
	peers["100.65.0.12"] = peers["100.65.0.11"]
	if paths, err := config.selectPaths(config.Receivers[0], r, s, sessions); err != nil || len(paths) != 0 {
		t.Fatalf("unhealthy path survived a healthy majority: %v, %v", paths, err)
	}
}

func TestUnusableReply(t *testing.T) {
	for name, response := range map[string]string{
		"malformed":       "{\x00\x00\x00\x00",
		"truncated":       "{}\x00\x00\x00",
		"non-zero status": "{}\x00\x00\x00\x02",
		"wrong framing":   "{}\x00\x00a\x00",
		"oversized":       strings.Repeat(" ", maxReply) + "{}\x00\x00\x00\x00",
	} {
		t.Run(name, func(t *testing.T) {
			reader, writer := net.Pipe()
			defer reader.Close()
			go func() {
				defer writer.Close()
				_, _ = bufio.NewReader(writer).ReadString(0)
				_, _ = io.WriteString(writer, response)
			}()
			v := vty{Conn: reader}
			if err := v.show("show bgp summary json", &summary{}); err == nil {
				t.Error("malformed response accepted")
			}
		})
	}
}

func TestBlockedSocket(t *testing.T) {
	t.Chdir(t.TempDir())
	l, err := net.Listen("unix", "bgpd.vty")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
	defer cancel()
	if paths, err := fixture().Read(ctx, ".", 0); err == nil || paths != nil {
		t.Fatal("unresponsive VTY served a snapshot")
	}
}
