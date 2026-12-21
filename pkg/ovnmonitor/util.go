package ovnmonitor

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/kubeovn/ovsdb"
	"k8s.io/klog/v2"

	"github.com/cloudyfolks-io/fabric/pkg/ovs"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnsb"
)

func (e *Exporter) IncrementErrorCounter() {
	e.errorsLocker.Lock()
	defer e.errorsLocker.Unlock()
	atomic.AddInt64(&e.errors, 1)
}

// Give every read its own budget so one stalled daemon cannot prevent the
// next check or suppress a result already obtained from its peer.
func (e *Exporter) commandContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), time.Duration(max(1, e.timeout))*time.Second)
}

func (e *Exporter) readDatabase(db, command string) (string, error) {
	ctx, cancel := e.commandContext()
	defer cancel()
	return ovs.OvnDatabaseControlContext(ctx, db, command, db)
}

func (e *Exporter) getOvnStatus() map[string]int {
	result := make(map[string]int)

	output, err := e.readDatabase(ovnnb.DatabaseName, "cluster/status")
	if err != nil {
		klog.Errorf("get ovn-northbound status failed, err %v", err)
		result["ovsdb-server-northbound"] = 0
	}
	result["ovsdb-server-northbound"] = parseDbStatus(output)

	output, err = e.readDatabase(ovnsb.DatabaseName, "cluster/status")
	if err != nil {
		klog.Errorf("get ovn-southbound status failed, err %v", err)
		result["ovsdb-server-southbound"] = 0
	}
	result["ovsdb-server-southbound"] = parseDbStatus(output)

	ctx, cancel := e.commandContext()
	defer cancel()
	if output, err = ovs.AppctlContext(ctx, "ovn-northd", "status"); err != nil {
		klog.Errorf("get ovn-northd status failed, err %v", err)
		result["ovn-northd"] = 0
	} else if len(strings.Split(output, ":")) != 2 {
		result["ovn-northd"] = 0
	} else {
		status := strings.TrimSpace(strings.Split(output, ":")[1])
		switch status {
		case "standby":
			result["ovn-northd"] = 2
		case "active":
			result["ovn-northd"] = 1
		}
	}

	return result
}

func (e *Exporter) getOvnStatusContent() map[string]string {
	result := map[string]string{"ovsdb-server-northbound": "", "ovsdb-server-southbound": ""}

	output, err := e.readDatabase(ovnnb.DatabaseName, "cluster/status")
	if err != nil {
		klog.Errorf("get ovn-northbound status failed, err %v", err)
	}
	if strings.Contains(output, "Servers:") {
		servers := strings.Split(output, "Servers:")[1]
		result["ovsdb-server-northbound"] = servers
	}

	output, err = e.readDatabase(ovnsb.DatabaseName, "cluster/status")
	if err != nil {
		klog.Errorf("get ovn-southbound status failed, err %v", err)
	}
	if strings.Contains(output, "Servers:") {
		servers := strings.Split(output, "Servers:")[1]
		result["ovsdb-server-southbound"] = servers
	}

	return result
}

func (e *Exporter) getClusterEnableState(dbName string) (bool, error) {
	ctx, cancel := e.commandContext()
	defer cancel()
	cmd := exec.CommandContext(ctx, "ovsdb-tool", "db-is-clustered", dbName) // #nosec G204
	cmd.WaitDelay = time.Second
	_, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if err != nil {
		// ovsdb-tool uses exit 2 for a non-clustered database and 1 for an error.
		if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 2 {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (e *Exporter) setLogicalSwitchInfoMetric() {
	lsws, err := e.Client.GetLogicalSwitches()
	if err != nil {
		klog.Errorf("failed to get logical switches: %v", err)
		e.IncrementErrorCounter()
	} else {
		for _, lsw := range lsws {
			metricLogicalSwitchInfo.WithLabelValues(e.Client.System.Hostname, lsw.UUID, lsw.Name).Set(1)
			metricLogicalSwitchPortsNum.WithLabelValues(e.Client.System.Hostname, lsw.UUID, lsw.Name).Set(float64(len(lsw.Ports)))
			if len(lsw.Ports) > 0 {
				for _, p := range lsw.Ports {
					metricLogicalSwitchPortBinding.WithLabelValues(e.Client.System.Hostname, lsw.UUID, p, lsw.Name).Set(1)
				}
			}
			if len(lsw.ExternalIDs) > 0 {
				for k, v := range lsw.ExternalIDs {
					metricLogicalSwitchExternalIDs.WithLabelValues(e.Client.System.Hostname, lsw.UUID, k, v, lsw.Name).Set(1)
				}
			}
			metricLogicalSwitchTunnelKey.WithLabelValues(e.Client.System.Hostname, lsw.UUID, lsw.Name).Set(float64(lsw.TunnelKey))
		}
	}
}

func lspAddress(addresses []ovsdb.OvnLogicalSwitchPortAddress) (mac, ip string) {
	if len(addresses) == 0 {
		return "", ""
	}
	if addresses[0].Router {
		return "router", "router"
	}
	if addresses[0].Unknown {
		return "unknown", "unknown"
	}
	if addresses[0].Dynamic {
		return "dynamic", "dynamic"
	}

	if addresses[0].MacAddress != nil {
		mac = addresses[0].MacAddress.String()
	}
	ips := make([]string, 0, len(addresses[0].IpAddresses))
	for _, address := range addresses[0].IpAddresses {
		ips = append(ips, address.String())
	}
	ip = strings.Join(ips, " ")
	return mac, ip
}

func (e *Exporter) setLogicalSwitchPortInfoMetric() {
	lswps, err := e.Client.GetLogicalSwitchPorts()
	if err != nil {
		klog.Errorf("%s: %v", e.Client.Database.Southbound.Name, err)
		e.IncrementErrorCounter()
	} else {
		for _, port := range lswps {
			mac, ip := lspAddress(port.Addresses)
			metricLogicalSwitchPortInfo.WithLabelValues(e.Client.System.Hostname, port.UUID, port.Name, port.ChassisUUID,
				port.LogicalSwitchName, port.DatapathUUID, port.PortBindingUUID, mac, ip).Set(1)
			metricLogicalSwitchPortTunnelKey.WithLabelValues(e.Client.System.Hostname, port.UUID, port.LogicalSwitchName, port.Name).Set(float64(port.TunnelKey))
		}
	}
}

func (e *Exporter) getClusterInfo(dbName string) (*OVNDBClusterStatus, error) {
	output, err := e.readDatabase(dbName, "cluster/status")
	if err != nil {
		return nil, fmt.Errorf("failed to retrieve cluster/status info for database %s: %w", dbName, err)
	}

	return parseClusterInfo(output)
}

// Parse a complete cluster/status reply before publishing it. A joining
// server may have no cluster ID yet, and an empty Connections line is valid.
func parseClusterInfo(output string) (*OVNDBClusterStatus, error) {
	c := &OVNDBClusterStatus{}
	var sawConnections bool
	for line := range strings.SplitSeq(output, "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		switch key {
		case "Cluster ID", "Server ID":
			if key == "Cluster ID" && value == "not yet known" {
				c.cid = value
				continue
			}
			_, id, found := strings.Cut(value, "(")
			id, closed := strings.CutSuffix(id, ")")
			if !found || !closed || id == "" {
				return nil, fmt.Errorf("invalid %s in cluster/status", key)
			}
			if key == "Cluster ID" {
				c.cid = id
			} else {
				c.sid = id
			}
		case "Status":
			c.status = value
		case "Role":
			c.role = value
		case "Leader":
			c.leader = value
		case "Vote":
			c.vote = value
		case "Term", "Election timer", "Entries not yet committed", "Entries not yet applied":
			if key == "Election timer" {
				// The leader may append "(changing to ...)".
				value, _, _ = strings.Cut(value, " ")
			}
			n, err := strconv.ParseUint(value, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("invalid %s in cluster/status: %w", key, err)
			}
			switch key {
			case "Term":
				c.term = float64(n)
			case "Election timer":
				c.electionTimer = float64(n)
			case "Entries not yet committed":
				c.logNotCommitted = float64(n)
			case "Entries not yet applied":
				c.logNotApplied = float64(n)
			}
		case "Log":
			left, right, found := strings.Cut(value, ",")
			start, errStart := strconv.ParseUint(strings.TrimPrefix(left, "["), 10, 64)
			next, errNext := strconv.ParseUint(strings.TrimSuffix(strings.TrimSpace(right), "]"), 10, 64)
			if !found || errStart != nil || errNext != nil || !strings.HasPrefix(value, "[") || !strings.HasSuffix(value, "]") {
				return nil, errors.New("invalid log range in cluster/status")
			}
			c.logIndexStart = float64(start)
			c.logIndexNext = float64(next)
		case "Connections":
			sawConnections = true
			for conn := range strings.FieldsSeq(value) {
				switch {
				case strings.HasPrefix(conn, "->"):
					c.connOut++
				case strings.HasPrefix(conn, "<-"):
					c.connIn++
				case strings.HasPrefix(conn, "(->"):
					c.connOutErr++
				case strings.HasPrefix(conn, "(<-"):
					c.connInErr++
				}
			}
		}
	}
	if c.cid == "" || c.sid == "" || c.status == "" || c.role == "" || !sawConnections {
		return nil, errors.New("incomplete cluster/status reply")
	}
	return c, nil
}

func (e *Exporter) setOvnClusterInfoMetric(c *OVNDBClusterStatus, dbName string) {
	metricClusterRole.WithLabelValues(e.Client.System.Hostname, dbName, c.sid, c.cid, c.role).Set(1)
	metricClusterStatus.WithLabelValues(e.Client.System.Hostname, dbName, c.sid, c.cid, c.status).Set(1)
	metricClusterTerm.WithLabelValues(e.Client.System.Hostname, dbName, c.sid, c.cid).Set(c.term)

	if c.leader == "self" {
		metricClusterLeaderSelf.WithLabelValues(e.Client.System.Hostname, dbName, c.sid, c.cid).Set(1)
	} else {
		metricClusterLeaderSelf.WithLabelValues(e.Client.System.Hostname, dbName, c.sid, c.cid).Set(0)
	}
	if c.vote == "self" {
		metricClusterVoteSelf.WithLabelValues(e.Client.System.Hostname, dbName, c.sid, c.cid).Set(1)
	} else {
		metricClusterVoteSelf.WithLabelValues(e.Client.System.Hostname, dbName, c.sid, c.cid).Set(0)
	}

	metricClusterElectionTimer.WithLabelValues(e.Client.System.Hostname, dbName, c.sid, c.cid).Set(c.electionTimer)
	metricClusterNotCommittedEntryCount.WithLabelValues(e.Client.System.Hostname, dbName, c.sid, c.cid).Set(c.logNotCommitted)
	metricClusterNotAppliedEntryCount.WithLabelValues(e.Client.System.Hostname, dbName, c.sid, c.cid).Set(c.logNotApplied)
	metricClusterLogIndexStart.WithLabelValues(e.Client.System.Hostname, dbName, c.sid, c.cid).Set(c.logIndexStart)
	metricClusterLogIndexNext.WithLabelValues(e.Client.System.Hostname, dbName, c.sid, c.cid).Set(c.logIndexNext)

	metricClusterInConnTotal.WithLabelValues(e.Client.System.Hostname, dbName, c.sid, c.cid).Set(c.connIn)
	metricClusterOutConnTotal.WithLabelValues(e.Client.System.Hostname, dbName, c.sid, c.cid).Set(c.connOut)
	metricClusterInConnErrTotal.WithLabelValues(e.Client.System.Hostname, dbName, c.sid, c.cid).Set(c.connInErr)
	metricClusterOutConnErrTotal.WithLabelValues(e.Client.System.Hostname, dbName, c.sid, c.cid).Set(c.connOutErr)
}

func parseDbStatus(output string) int {
	var status string
	var result int
	lines := strings.SplitSeq(output, "\n")
	for line := range lines {
		if strings.Contains(line, "Role:") {
			status = strings.TrimSpace(strings.Split(line, ":")[1])
			break
		}
	}

	switch status {
	case "leader":
		result = 1
	case "follower":
		result = 2
	default:
		result = 0
	}
	return result
}

func (e *Exporter) getDBStatus(dbName string) (bool, error) {
	output, err := e.readDatabase(dbName, "ovsdb-server/get-db-storage-status")
	if err != nil {
		return false, err
	}
	return parseStorageStatus(output)
}

// ovsdb-server reports either "status: ok" or "status: <storage error>".
// A malformed reply gives us no reading for this database.
func parseStorageStatus(output string) (bool, error) {
	value, found := strings.CutPrefix(strings.TrimSpace(output), "status:")
	value = strings.TrimSpace(value)
	if !found || value == "" || strings.ContainsAny(value, "\r\n") {
		return false, errors.New("invalid OVN database storage status response")
	}
	return value == "ok", nil
}

func resetLogicalSwitchMetrics() {
	metricLogicalSwitchInfo.Reset()
	metricLogicalSwitchPortsNum.Reset()
	metricLogicalSwitchPortBinding.Reset()
	metricLogicalSwitchExternalIDs.Reset()
	metricLogicalSwitchTunnelKey.Reset()
}

func resetLogicalSwitchPortMetrics() {
	metricLogicalSwitchPortInfo.Reset()
	metricLogicalSwitchPortTunnelKey.Reset()
}
