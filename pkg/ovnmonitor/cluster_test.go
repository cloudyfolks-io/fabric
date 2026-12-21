package ovnmonitor

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStorageStatus(t *testing.T) {
	for _, line := range []string{"status: ok", "status: ok\n", " status:  ok \r\n"} {
		ok, err := parseStorageStatus(line)
		require.NoError(t, err)
		require.True(t, ok)
	}
	for _, line := range []string{"status: ovsdb error: I/O failure", "status: database unavailable", "status: ok is not the result"} {
		ok, err := parseStorageStatus(line)
		require.NoError(t, err)
		require.False(t, ok)
	}
	for _, line := range []string{"", "status:", "other status: ok", "status: ok\nstatus: error", "unrecognized output"} {
		_, err := parseStorageStatus(line)
		require.Error(t, err)
	}
}

const clusterReply = `5b93
Name: OVN_Northbound
Cluster ID: 22ae (22ae1819-7f16-413c-8e6d-77e7cf7c620e)
Server ID: 5b93 (5b93aacf-d80a-4ebb-801c-89c96b4d1015)
Status: cluster member
Role: leader
Term: 7
Leader: self
Vote: self

Election timer: 1000 (changing to 2000)
Log: [2, 3842]
Entries not yet committed: 3
Entries not yet applied: 2
Connections: ->b <-c (<-d) (->d) (->e)
Disconnections: 17
`

func TestParseClusterInfo(t *testing.T) {
	got, err := parseClusterInfo(clusterReply)
	require.NoError(t, err)
	require.Equal(t, &OVNDBClusterStatus{
		cid: "22ae1819-7f16-413c-8e6d-77e7cf7c620e", sid: "5b93aacf-d80a-4ebb-801c-89c96b4d1015",
		status: "cluster member", role: "leader", term: 7, leader: "self", vote: "self",
		electionTimer: 1000, logIndexStart: 2, logIndexNext: 3842, logNotCommitted: 3, logNotApplied: 2,
		connIn: 1, connOut: 1, connInErr: 1, connOutErr: 2,
	}, got)

	got, err = parseClusterInfo("Cluster ID: not yet known\nServer ID: 5b93 (s)\nStatus: joining cluster\nRole: follower\nConnections:\n")
	require.NoError(t, err)
	require.Equal(t, "joining cluster", got.status)
	require.Equal(t, "not yet known", got.cid)
	require.Zero(t, got.connInErr)
	require.Zero(t, got.connOutErr)
}

func TestMalformedClusterInfo(t *testing.T) {
	for _, line := range []string{"Cluster ID:", "Server ID: 5b93", "Status:", "Role:", "Log: [2]", "Log: [2, 3", "Term: NaN", "Entries not yet committed:"} {
		key, _, _ := strings.Cut(line, ":")
		lines := strings.Split(clusterReply, "\n")
		for i, old := range lines {
			if strings.HasPrefix(old, key+":") {
				lines[i] = line
			}
		}
		got, err := parseClusterInfo(strings.Join(lines, "\n"))
		require.Error(t, err, line)
		require.Nil(t, got, line)
	}
	for i := range len(clusterReply) {
		// Truncated command output must never panic.
		_, _ = parseClusterInfo(clusterReply[:i])
	}
	incomplete, _, _ := strings.Cut(clusterReply, "Connections:")
	_, err := parseClusterInfo(incomplete)
	require.Error(t, err)
}
