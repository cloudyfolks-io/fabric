// Package ovsdb reads the OVN databases for the gateway handoff. Each read is
// one transaction over its own connection, answered by the cluster leader.
//
// The OVN command line tools try the servers of a cluster one after another
// and wait a full second for a host that lost power. The databases usually
// run on the gateways, so that second is missing exactly during a failover.
package ovsdb

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	Northbound = "OVN_Northbound"
	Southbound = "OVN_Southbound"

	limit = 8 * time.Second        // for callers without a deadline
	hedge = 100 * time.Millisecond // then stop waiting for the last leader alone
	pause = 100 * time.Millisecond // between attempts to find a leader

	// A server must tell its role within this time, or the others are asked
	// again. A dead one would otherwise hide a leader elected meanwhile. Later
	// attempts are more patient, for a leader that is only slow.
	prompt  = 500 * time.Millisecond
	patient = time.Second
)

var keyFile, certFile, caFile = "/var/run/tls/key", "/var/run/tls/cert", "/var/run/tls/cacert"

// Select reads the columns of all rows that match every condition.
type Select struct {
	Table   string
	Columns []string
	Where   []Condition
	// Set only by Advance. Then it has no columns, and no rows as a result.
	mutations []Condition
}

// Condition is a column, a function and a value in OVSDB notation.
type Condition [3]any

func Equal(column string, value any) Condition { return Condition{column, "==", value} }

// Row maps columns to values in OVSDB notation, with json.Number for numbers.
type Row map[string]any

// Version is the cluster and the log entry that its rows include at least.
// Two equal versions have the same content, whichever server answered: the
// index is the last entry exposed to clients and only increases. It is empty
// for a database without a cluster, and then equal to nothing.
type Version struct{ cluster, index string }

func (v Version) known() bool { return v.cluster != "" && v.index != "" }

// The last known leader of each list of servers.
var leaders sync.Map

func ordered(remotes string) []string {
	servers := strings.Split(remotes, ",")
	if last, ok := leaders.Load(remotes); ok {
		if i := slices.Index(servers, last.(string)); i > 0 {
			servers[0], servers[i] = servers[i], servers[0]
		}
	}
	return servers
}

// Ordered lists the last known leader first, for a tool that tries the
// servers in this order.
func Ordered(remotes string) string { return strings.Join(ordered(remotes), ",") }

// Read runs all selects in a single transaction on the leader. The result has
// one element per select. It repeats until a leader answers or time runs out.
func Read(ctx context.Context, remotes, database string, selects ...Select) ([][]Row, error) {
	rows, _, err := ReadSince(ctx, remotes, database, Version{}, selects...)
	return rows, err
}

// ReadSince returns no rows and the same version if the leader still exposes
// exactly the version of an earlier read of these selects.
func ReadSince(ctx context.Context, remotes, database string, last Version, selects ...Select) ([][]Row, Version, error) {
	if remotes == "" {
		return nil, Version{}, errors.New("an explicit OVN database address is required")
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for patience := prompt; ; patience = patient {
		rows, version, err := race(ctx, patience, remotes, database, last, selects)
		var refused *Refused
		if err == nil || errors.As(err, &refused) {
			return rows, version, err
		}
		select {
		case <-ctx.Done():
			return nil, Version{}, fmt.Errorf("read %s: %w", database, err)
		case <-time.After(pause):
		}
	}
}

// Advance increments the sequence number of the northbound database, as the
// OVN tools do before they wait. Whoever has reached the new number has seen
// every change committed before the call. Repeating it is harmless. A later
// read may still return an older number, from a new leader that does not yet
// know this entry to be committed.
func Advance(ctx context.Context, remotes string) (int64, error) {
	rows, err := Read(ctx, remotes, Northbound,
		Select{Table: "NB_Global", mutations: []Condition{{"nb_cfg", "+=", 1}}},
		Select{Table: "NB_Global", Columns: []string{"nb_cfg"}})
	if err != nil {
		return 0, err
	}
	if len(rows[1]) != 1 {
		return 0, errors.New("missing or duplicate NB_Global row")
	}
	number, _ := rows[1][0]["nb_cfg"].(json.Number)
	seq, err := number.Int64()
	if err != nil || seq <= 0 {
		return 0, fmt.Errorf("invalid sequence number %q", number)
	}
	return seq, nil
}

// Refused is the leader's own answer. Asking again would not change it.
type Refused struct{ Reason string }

func (r *Refused) Error() string { return "OVSDB refused the transaction: " + r.Reason }

func race(ctx context.Context, patience time.Duration, remotes, database string, last Version, selects []Select) ([][]Row, Version, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type answer struct {
		server  string
		rows    [][]Row
		version Version
		err     error
	}
	servers := ordered(remotes)
	answers := make(chan answer, len(servers))
	started := 0
	start := func(upTo int) {
		for ; started < min(upTo, len(servers)); started++ {
			go func(server string) {
				rows, version, err := ask(ctx, patience, server, database, last, selects)
				answers <- answer{server, rows, version, err}
			}(servers[started])
		}
	}
	late := time.NewTimer(hedge)
	defer late.Stop()
	start(1)
	var faults []error
	for len(faults) < len(servers) {
		select {
		case <-late.C:
			start(len(servers))
		case a := <-answers:
			if a.err == nil {
				leaders.Store(remotes, a.server)
				return a.rows, a.version, nil
			}
			if _, refused := errors.AsType[*Refused](a.err); refused {
				return nil, Version{}, a.err
			}
			faults = append(faults, fmt.Errorf("%s: %w", a.server, a.err))
			start(len(servers))
		}
	}
	return nil, Version{}, errors.Join(faults...)
}

func dial(ctx context.Context, server string) (net.Conn, error) {
	kind, address, _ := strings.Cut(server, ":")
	var d net.Dialer
	switch kind {
	case "unix", "tcp":
		return d.DialContext(ctx, kind, address)
	case "ssl":
		config, err := secure()
		if err != nil {
			return nil, err
		}
		return (&tls.Dialer{NetDialer: &d, Config: config}).DialContext(ctx, "tcp", address)
	}
	return nil, fmt.Errorf("unsupported OVSDB address %q", server)
}

// Like the OVN tools, require a chain to the configured CA and do not compare
// names. The files are read each time, because they can be rotated.
func secure() (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, err
	}
	ca, err := os.ReadFile(caFile)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, errors.New("no usable OVSDB CA certificate")
	}
	return &tls.Config{
		MinVersion:         tls.VersionTLS12,
		Certificates:       []tls.Certificate{cert},
		InsecureSkipVerify: true, // #nosec G402 -- VerifyConnection checks the chain, only the name is ignored.
		VerifyConnection: func(s tls.ConnectionState) error {
			if len(s.PeerCertificates) == 0 {
				return errors.New("OVSDB server sent no certificate")
			}
			chain := x509.NewCertPool()
			for _, c := range s.PeerCertificates[1:] {
				chain.AddCert(c)
			}
			_, err := s.PeerCertificates[0].Verify(x509.VerifyOptions{Roots: roots, Intermediates: chain, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}})
			return err
		},
	}, nil
}

type session struct {
	conn net.Conn
	dec  *json.Decoder
}

type request struct {
	ID     int    `json:"id"`
	Method string `json:"method"`
	Params []any  `json:"params"`
}

func transaction(id int, database string, selects []Select) request {
	params := []any{database}
	for _, s := range selects {
		where := s.Where
		if where == nil {
			where = []Condition{}
		}
		if s.mutations != nil {
			params = append(params, map[string]any{"op": "mutate", "table": s.Table, "where": where, "mutations": s.mutations})
			continue
		}
		params = append(params, map[string]any{"op": "select", "table": s.Table, "where": where, "columns": s.Columns})
	}
	return request{id, "transact", params}
}

func (s *session) send(requests ...any) error {
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	for _, r := range requests {
		if err := enc.Encode(r); err != nil {
			return err
		}
	}
	_, err := s.conn.Write(out.Bytes())
	return err
}

// Only one request is outstanding. The server may ask for an echo in between.
func (s *session) result(id int) (json.RawMessage, error) {
	for {
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if err := s.dec.Decode(&m); err != nil {
			return nil, err
		}
		if m.Method == "echo" {
			if err := s.send(map[string]any{"id": m.ID, "result": m.Params, "error": nil}); err != nil {
				return nil, err
			}
			continue
		}
		if m.Method != "" {
			continue
		}
		if string(m.ID) != strconv.Itoa(id) {
			return nil, fmt.Errorf("unexpected OVSDB reply %s", m.ID)
		}
		if len(m.Error) != 0 && string(m.Error) != "null" {
			return nil, &Refused{string(m.Error)}
		}
		return m.Result, nil
	}
}

func (s *session) leads(id int) (Version, error) {
	raw, err := s.result(id)
	if err != nil {
		return Version{}, err
	}
	results, err := Parse(raw, 1)
	if err != nil {
		return Version{}, err
	}
	if len(results[0]) != 1 {
		return Version{}, errors.New("no such database on this server")
	}
	db := results[0][0]
	if db["connected"] != true {
		return Version{}, errors.New("server is not connected to its database")
	}
	if db["model"] == "standalone" {
		return Version{}, nil
	}
	if db["model"] != "clustered" || db["leader"] != true {
		return Version{}, errors.New("server is not the leader")
	}
	var v Version
	if cid, ok := db["cid"].([]any); ok && len(cid) == 2 && cid[0] == "uuid" {
		v.cluster, _ = cid[1].(string)
	}
	if index, ok := db["index"].(json.Number); ok {
		v.index = index.String()
	}
	return v, nil
}

func ask(ctx context.Context, patience time.Duration, server, database string, last Version, selects []Select) ([][]Row, Version, error) {
	early, cancel := context.WithTimeout(ctx, patience)
	defer cancel()
	conn, err := dial(early, server)
	if err != nil {
		return nil, Version{}, err
	}
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { _ = conn.Close() })()
	inTime := context.AfterFunc(early, func() { _ = conn.Close() })
	s := &session{conn, json.NewDecoder(conn)}
	role := func(id int) request {
		return transaction(id, "_Server", []Select{{
			Table: "Database", Columns: []string{"model", "connected", "leader", "cid", "index"},
			Where: []Condition{Equal("name", database)},
		}})
	}
	// Do not load a follower with the transaction itself. Then ask again
	// behind it, so that the rows cannot predate a lost leadership.
	if err = s.send(role(0)); err != nil {
		return nil, Version{}, err
	}
	// The rows may already include later entries. Their version must be the
	// one from before, which can only cause a needless read, never a stale one.
	version, err := s.leads(0)
	if err != nil {
		return nil, Version{}, err
	}
	if !inTime() {
		return nil, Version{}, early.Err()
	}
	if version.known() && version == last {
		return nil, version, nil
	}
	if err = s.send(transaction(1, database, selects)); err != nil {
		return nil, Version{}, err
	}
	raw, err := s.result(1)
	if err != nil {
		return nil, Version{}, err
	}
	// Only now. A clustered server may answer this one first.
	if err = s.send(role(2)); err != nil {
		return nil, Version{}, err
	}
	if _, err = s.leads(2); err != nil {
		return nil, Version{}, err
	}
	rows, err := Parse(raw, len(selects))
	return rows, version, err
}

// Parse accepts only complete results, one for each of the n selects.
func Parse(raw []byte, n int) ([][]Row, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var results []*struct {
		Error, Details string
		Rows           []Row
		Count          *int // of a mutation
	}
	if err := dec.Decode(&results); err != nil {
		return nil, fmt.Errorf("invalid OVSDB result: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("trailing OVSDB output")
	}
	// A failed operation is reported in its place and later ones are null.
	// A failure of the entire transaction is an extra element.
	for i, r := range results {
		if r != nil && r.Error != "" {
			return nil, &Refused{fmt.Sprintf("operation %d: %s: %s", i, r.Error, r.Details)}
		}
	}
	if len(results) != n {
		return nil, fmt.Errorf("expected %d OVSDB results, got %d", n, len(results))
	}
	rows := make([][]Row, n)
	for i, r := range results {
		if r == nil || r.Rows == nil && r.Count == nil {
			return nil, fmt.Errorf("missing OVSDB result %d", i)
		}
		rows[i] = r.Rows
	}
	return rows, nil
}
