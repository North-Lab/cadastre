package api_test

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/raft"
	raftboltdb "github.com/hashicorp/raft-boltdb/v2"
	"golang.org/x/crypto/bcrypt"

	"github.com/North-Lab/cadastre/internal/api"
	"github.com/North-Lab/cadastre/internal/cluster"
	"github.com/North-Lab/cadastre/internal/events"
)

func TestNodeWithoutQuorumIsHealthyAndReportsNoLeader(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	createClusterOfTwo(t, dataDir, "node-1", "node-2")
	node, err := cluster.Open(dataDir, "node-1", nil, events.NewStream(), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { node.Close() })
	hash, err := bcrypt.GenerateFromPassword([]byte("password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	handler := api.New(api.Options{Node: node, EmergencyAdminHash: string(hash), Log: slog.New(slog.DiscardHandler)})

	health := httptest.NewRecorder()
	handler.ServeHTTP(health, httptest.NewRequest(http.MethodGet, "/v1/health", nil))
	if health.Code != http.StatusOK {
		t.Errorf("health answered %d: %s", health.Code, health.Body)
	}

	request := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
	request.SetBasicAuth("admin", "password")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	var status api.Status
	if err := json.Unmarshal(response.Body.Bytes(), &status); err != nil || response.Code != http.StatusOK {
		t.Fatalf("status answered %d: %s", response.Code, response.Body)
	}
	if status.LeaderID != "" || len(status.Nodes) != 2 {
		t.Errorf("status %+v, want two nodes and no leader", status)
	}

	if got := node.Health(); got.Ready || got.HasLeader || got.Stopped || got.State == "leader" || got.NodeCount != 2 {
		t.Errorf("health %+v, want two nodes, no leader and not ready", got)
	}

	zones := httptest.NewRequest(http.MethodGet, "/v1/zones", nil)
	zones.SetBasicAuth("admin", "password")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, zones)
	if response.Code != http.StatusServiceUnavailable {
		t.Errorf("a node that has not loaded its state listed zones with %d: %s", response.Code, response.Body)
	}

	creation := httptest.NewRequest(http.MethodPost, "/v1/zones", strings.NewReader(`{"name": "home.example", "soa": {}}`))
	creation.Header.Set("Content-Type", "application/json")
	creation.SetBasicAuth("admin", "password")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, creation)
	if response.Code != http.StatusServiceUnavailable {
		t.Errorf("a node without quorum answered a new zone with %d: %s", response.Code, response.Body)
	}
}

func createClusterOfTwo(t *testing.T, dataDir string, id, absent raft.ServerID) {
	t.Helper()
	store, err := raftboltdb.New(raftboltdb.Options{Path: filepath.Join(dataDir, "raft.db"), MsgpackUseNewTimeFormat: true})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	config := raft.DefaultConfig()
	config.LocalID = id
	address, transport := raft.NewInmemTransport(raft.ServerAddress(id))
	servers := raft.Configuration{Servers: []raft.Server{
		{ID: id, Address: address},
		{ID: absent, Address: raft.ServerAddress(absent)},
	}}
	if err := raft.BootstrapCluster(config, store, store, raft.NewInmemSnapshotStore(), transport, servers); err != nil {
		t.Fatal(err)
	}
}

func TestTokenCheckOnAnUnreadyNodeTellsStrangersNothing(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	createClusterOfTwo(t, dataDir, "node-1", "node-2")
	node, err := cluster.Open(dataDir, "node-1", nil, events.NewStream(), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { node.Close() })
	request := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
	request.Header.Set("Authorization", "Bearer x")
	response := httptest.NewRecorder()
	api.New(api.Options{Node: node, Log: slog.New(slog.DiscardHandler)}).ServeHTTP(response, request)
	if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), `"the node cannot check API tokens now"`) {
		t.Errorf("got %d: %s", response.Code, response.Body)
	}
}
