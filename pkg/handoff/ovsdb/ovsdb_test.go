package ovsdb

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A member of a cluster. Its role is asked before and behind each read.
type server struct {
	name           string
	leader         atomic.Bool
	loses, silent  bool
	model, refusal string
	reads, bumps   atomic.Int32
	cluster        string
	index          atomic.Int64
	delay          time.Duration // of every answer about its role
	commits        bool          // another entry right before each read
}

func (s *server) serve(t *testing.T, l net.Listener) string {
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go s.talk(conn)
		}
	}()
	return l.Addr().String()
}

func (s *server) talk(conn net.Conn) {
	defer conn.Close()
	if s.silent {
		_, _ = conn.Read(make([]byte, 1))
		time.Sleep(10 * time.Second)
		return
	}
	dec, enc := json.NewDecoder(conn), json.NewEncoder(conn)
	for {
		var r struct {
			ID     any
			Method string
			Params []any
		}
		if dec.Decode(&r) != nil {
			return
		}
		if r.Method == "" {
			continue // the answer to our echo
		}
		var result any = []any{map[string]any{"rows": []any{map[string]any{"name": s.name, "n": 12345678901234567, "nb_cfg": 8}}}}
		if r.Params[0] == "_Server" {
			time.Sleep(s.delay)
			model := s.model
			if model == "" {
				model = "clustered"
			}
			var index any = []any{"set", []any{}}
			if n := s.index.Load(); n > 0 {
				index = n
			}
			result = []any{map[string]any{"rows": []any{map[string]any{
				"model": model, "connected": true, "leader": s.leader.Load(),
				"cid": []any{"uuid", s.cluster}, "index": index,
			}}}}
		} else {
			s.reads.Add(1)
			if op := r.Params[1].(map[string]any); op["op"] == "mutate" {
				s.bumps.Add(1)
				result = append([]any{map[string]any{"count": 1}}, result.([]any)...)
			}
			if s.commits {
				s.index.Add(1)
			}
			if s.loses {
				s.leader.Store(false)
			}
			if s.refusal != "" {
				result = []any{map[string]any{"error": s.refusal}}
			}
			_ = enc.Encode(map[string]any{"id": "echo", "method": "echo", "params": []any{}})
			// A cluster may finish it later. Answers about the server
			// itself overtake it.
			time.AfterFunc(5*time.Millisecond, func() {
				_ = json.NewEncoder(conn).Encode(map[string]any{"id": r.ID, "result": result, "error": nil})
			})
			continue
		}
		if enc.Encode(map[string]any{"id": r.ID, "result": result, "error": nil}) != nil {
			return
		}
	}
}

func cluster(t *testing.T, members ...*server) string {
	t.Helper()
	var all []string
	for _, m := range members {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		all = append(all, "tcp:"+m.serve(t, l))
	}
	return strings.Join(all, ",")
}

func lead(s *server) *server { s.leader.Store(true); return s }

func read(t *testing.T, remotes string, budget time.Duration) (string, time.Duration, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), budget)
	defer cancel()
	start := time.Now()
	rows, err := Read(ctx, remotes, Northbound, Select{Table: "T", Columns: []string{"name", "n"}})
	if err != nil {
		return "", time.Since(start), err
	}
	require.Equal(t, json.Number("12345678901234567"), rows[0][0]["n"])
	return rows[0][0]["name"].(string), time.Since(start), nil
}

func TestOnlyTheLeaderAnswers(t *testing.T) {
	follower, leader := &server{name: "a"}, lead(&server{name: "b"})
	remotes := cluster(t, follower, leader)
	name, _, err := read(t, remotes, time.Second)
	require.NoError(t, err)
	require.Equal(t, "b", name)
	require.Zero(t, follower.reads.Load(), "loaded a follower")
	require.True(t, strings.HasSuffix(Ordered(remotes), strings.Split(remotes, ",")[0]), "leader not first")
	// It moves. The remembered one must not be believed.
	leader.leader.Store(false)
	follower.leader.Store(true)
	name, _, err = read(t, remotes, time.Second)
	require.NoError(t, err)
	require.Equal(t, "a", name)
	// A single address is no exception.
	_, _, err = read(t, cluster(t, &server{name: "alone"}), 300*time.Millisecond)
	require.ErrorContains(t, err, "not the leader")
	name, _, err = read(t, cluster(t, &server{name: "alone", model: "standalone"}), time.Second)
	require.NoError(t, err)
	require.Equal(t, "alone", name)
	_, _, err = read(t, cluster(t, lead(&server{name: "copy", model: "relay"})), 300*time.Millisecond)
	require.Error(t, err)
}

func TestRowsFromBeforeALostLeadership(t *testing.T) {
	_, _, err := read(t, cluster(t, lead(&server{name: "old", loses: true})), 300*time.Millisecond)
	require.ErrorContains(t, err, "not the leader")
}

func TestADeadHostCostsNoRound(t *testing.T) {
	for _, order := range []string{"dead first", "dead leader"} {
		dead, live := &server{silent: true}, lead(&server{name: "live"})
		remotes := cluster(t, dead, &server{name: "follower"}, live)
		if order == "dead leader" {
			leaders.Store(remotes, strings.Split(remotes, ",")[0])
		}
		name, took, err := read(t, remotes, 2*time.Second)
		require.NoError(t, err)
		require.Equal(t, "live", name)
		require.Less(t, took, 500*time.Millisecond)
		_, took, err = read(t, remotes, 2*time.Second)
		require.NoError(t, err)
		require.Less(t, took, hedge, "did not remember the leader")
	}
}

func TestAdvance(t *testing.T) {
	follower, leader := &server{name: "a"}, lead(&server{name: "b"})
	seq, err := Advance(t.Context(), cluster(t, follower, leader))
	require.NoError(t, err)
	require.EqualValues(t, 8, seq)
	require.Zero(t, follower.bumps.Load())
	require.EqualValues(t, 1, leader.bumps.Load())
	_, err = Advance(t.Context(), cluster(t, lead(&server{refusal: "constraint violation"})))
	require.Error(t, err)
}

func TestAnUnchangedDatabaseIsNotReadAgain(t *testing.T) {
	member := func(cluster string, index int64) *server {
		s := lead(&server{name: "x", cluster: cluster})
		s.index.Store(index)
		return s
	}
	since := func(remotes string, last Version) ([][]Row, Version) {
		t.Helper()
		rows, version, err := ReadSince(t.Context(), remotes, Northbound, last, Select{Table: "T", Columns: []string{"name"}})
		require.NoError(t, err)
		return rows, version
	}
	s := member("one", 5)
	remotes := cluster(t, s)
	rows, first := since(remotes, Version{})
	require.NotNil(t, rows)
	rows, same := since(remotes, first)
	require.Nil(t, rows)
	require.Equal(t, first, same)
	require.EqualValues(t, 1, s.reads.Load())
	s.index.Store(6)
	rows, next := since(remotes, first)
	require.NotNil(t, rows)
	require.NotEqual(t, first, next)
	// Another leader of the same cluster has the same content. A follower or
	// a new cluster with an equal index proves nothing.
	other := member("one", 6)
	rows, _ = since(cluster(t, other), next)
	require.Nil(t, rows)
	rows, _ = since(cluster(t, member("two", 6)), next)
	require.NotNil(t, rows)
	other.leader.Store(false)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	_, _, err := ReadSince(ctx, cluster(t, other), Northbound, next, Select{Table: "T"})
	require.Error(t, err)
	require.EqualValues(t, 0, other.reads.Load(), "loaded a follower")
	// Rows are never labelled with an entry that came after them.
	busy := member("one", 9)
	busy.commits = true
	_, version := since(cluster(t, busy), Version{})
	require.Equal(t, Version{"one", "9"}, version)
	// Without a log every read is complete.
	for _, s := range []*server{member("one", 0), {name: "x", model: "standalone", cluster: "one"}} {
		remotes := cluster(t, s)
		_, version := since(remotes, Version{})
		rows, _ := since(remotes, version)
		require.NotNil(t, rows)
	}
}

func TestRepeatsUntilALeaderIsElected(t *testing.T) {
	s := &server{name: "a"}
	remotes := cluster(t, s)
	time.AfterFunc(250*time.Millisecond, func() { s.leader.Store(true) })
	name, _, err := read(t, remotes, 2*time.Second)
	require.NoError(t, err)
	require.Equal(t, "a", name)
	// A dead server must not hide the election.
	next := &server{name: "next"}
	remotes = cluster(t, &server{silent: true}, &server{name: "follower"}, next)
	time.AfterFunc(600*time.Millisecond, func() { next.leader.Store(true) })
	name, took, err := read(t, remotes, 4*time.Second)
	require.NoError(t, err)
	require.Equal(t, "next", name)
	require.Less(t, took, 2*time.Second)
	// The leader's own refusal is final.
	bad := lead(&server{refusal: "unknown table"})
	_, took, err = read(t, cluster(t, bad), 2*time.Second)
	var refused *Refused
	require.ErrorAs(t, err, &refused)
	require.Less(t, took, time.Second)
	require.EqualValues(t, 1, bad.reads.Load())
}

func TestASlowLeaderIsReached(t *testing.T) {
	name, took, err := read(t, cluster(t, lead(&server{name: "slow", delay: 700 * time.Millisecond})), 8*time.Second)
	require.NoError(t, err)
	require.Equal(t, "slow", name)
	require.Less(t, took, 4*time.Second)
}

func TestALateElectionBesideADeadHostIsSeen(t *testing.T) {
	// The followers are asked once per attempt, and each waits for the dead one.
	late := &server{name: "late"}
	remotes := cluster(t, &server{silent: true}, &server{name: "follower"}, late)
	time.AfterFunc(5500*time.Millisecond, func() { late.leader.Store(true) })
	name, took, err := read(t, remotes, limit)
	require.NoError(t, err)
	require.Equal(t, "late", name)
	require.Less(t, took, 7*time.Second)
}

func TestParse(t *testing.T) {
	const good = `[{"rows":[{"a":1}]},{"rows":[]}]`
	rows, err := Parse([]byte(good), 2)
	require.NoError(t, err)
	require.Len(t, rows[0], 1)
	for _, bad := range []string{
		good[:9], good + "{}", "[]", "null", `[{"rows":[]}]`, `[{"rows":[]},null]`, `[{"rows":[]},{}]`,
		`[{"rows":[]},{"rows":[]},{"rows":[]}]`, `[{"rows":[]},{"error":"x"}]`, `[{"rows":[]},{"rows":[]},{"error":"timed out"}]`,
	} {
		_, err := Parse([]byte(bad), 2)
		require.Error(t, err, bad)
	}
}

type authority struct {
	key  *ecdsa.PrivateKey
	cert *x509.Certificate
}

func issue(t *testing.T, by *authority) (*authority, []byte, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	// As written by ovs-pki: no names and no key usages.
	c := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "ovn"}, NotAfter: time.Now().Add(time.Hour)}
	self := &authority{key, c}
	if by == nil {
		c.IsCA, c.BasicConstraintsValid, by = true, true, self
	}
	der, err := x509.CreateCertificate(rand.Reader, c, by.cert, &key.PublicKey, by.key)
	require.NoError(t, err)
	self.cert, err = x509.ParseCertificate(der)
	require.NoError(t, err)
	raw, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	return self, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: raw})
}

func TestTLSRequiresTheConfiguredCA(t *testing.T) {
	ca, caPEM, _ := issue(t, nil)
	_, certPEM, keyPEM := issue(t, ca)
	other, _, _ := issue(t, nil)
	_, foreignCert, foreignKey := issue(t, other)
	dir := t.TempDir()
	k, c, a := keyFile, certFile, caFile
	t.Cleanup(func() { keyFile, certFile, caFile = k, c, a })
	keyFile, certFile, caFile = filepath.Join(dir, "key"), filepath.Join(dir, "cert"), filepath.Join(dir, "cacert")
	for name, raw := range map[string][]byte{keyFile: keyPEM, certFile: certPEM, caFile: caPEM} {
		require.NoError(t, os.WriteFile(name, raw, 0o600))
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)
	for _, trusted := range []bool{true, false} {
		cert, key := certPEM, keyPEM
		if !trusted {
			cert, key = foreignCert, foreignKey
		}
		pair, err := tls.X509KeyPair(cert, key)
		require.NoError(t, err)
		l, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
			MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pair},
			ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pool,
		})
		require.NoError(t, err)
		s := lead(&server{name: "tls"})
		name, _, err := read(t, "ssl:"+s.serve(t, l), 500*time.Millisecond)
		if trusted {
			require.NoError(t, err)
			require.Equal(t, "tls", name)
			continue
		}
		var unknown x509.UnknownAuthorityError
		require.True(t, errors.As(err, &unknown), "%v", err)
		require.Zero(t, s.reads.Load())
	}
}
