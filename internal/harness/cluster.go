package harness

import (
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/North-Lab/cadastre/internal/client"
)

var lastAddress atomic.Uint32

// NewClusterConfig is for a node that others can reach. Each has a loopback address
// of its own, so that nothing else takes its port while it restarts.
func NewClusterConfig(t testing.TB, id string) *Config {
	t.Helper()
	config := NewConfig(t)
	config.Set("node.id", id)
	n := lastAddress.Add(1)
	config.Set("cluster.address", fmt.Sprintf("127.%d.%d.%d:0", 1+os.Getpid()%250, n/250, 1+n%250))
	return config
}

// NewJoinToken asks the node for a token.
func (n *Node) NewJoinToken() client.CreatedJoinToken {
	n.t.Helper()
	response, err := n.AdminClient().CreateJoinTokenWithResponse(n.t.Context(), client.JoinTokenSettings{})
	if err != nil {
		n.t.Fatal(err)
	}
	if response.JSON201 == nil {
		n.t.Fatalf("a join token answered %s: %s", response.Status(), response.Body)
	}
	return *response.JSON201
}

// RunJoin runs the command with which the node of this config joins through another.
func RunJoin(t testing.TB, config *Config, through *Node, token string) Result {
	t.Helper()
	return runIn(t, config, token+"\n", "join", "-bootstrap", config.Write(t), through.ClusterAddress)
}

// RunServe runs a node that is expected to stop by itself.
func RunServe(t testing.TB, config *Config) Result {
	t.Helper()
	return runIn(t, config, "", "serve", "-bootstrap", config.Write(t))
}

// StartJoined starts a new node in the cluster of another one.
func StartJoined(t testing.TB, config *Config, through *Node) *Node {
	t.Helper()
	if result := RunJoin(t, config, through, through.NewJoinToken().Value); result.Code != 0 {
		t.Fatalf("joining exited with %d: %s", result.Code, strings.TrimSpace(result.Stderr))
	}
	return Start(t, config)
}

// StartCluster starts the nodes node-1, node-2 and so on in one cluster.
func StartCluster(t testing.TB, size int) []*Node {
	t.Helper()
	var configs []*Config
	for i := range size {
		configs = append(configs, NewClusterConfig(t, fmt.Sprintf("node-%d", i+1)))
	}
	return StartClusterOf(t, configs...)
}

// StartClusterOf starts nodes with these configs in one cluster.
func StartClusterOf(t testing.TB, configs ...*Config) []*Node {
	t.Helper()
	all := []*Node{Start(t, configs[0])}
	for _, config := range configs[1:] {
		all = append(all, StartJoined(t, config, all[0]))
	}
	return all
}
