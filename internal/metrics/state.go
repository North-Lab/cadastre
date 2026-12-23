package metrics

import (
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/North-Lab/cadastre/internal/blocklists"
	"github.com/North-Lab/cadastre/internal/cluster"
	"github.com/North-Lab/cadastre/internal/events"
	"github.com/North-Lab/cadastre/internal/forward"
	"github.com/North-Lab/cadastre/internal/logs"
	"github.com/North-Lab/cadastre/internal/snapshots"
	"github.com/North-Lab/cadastre/internal/vrrp"
)

// Sources are the parts of a node whose state the metrics show.
type Sources struct {
	Node       *cluster.Node
	Blocklists *blocklists.Keeper
	Snapshots  *snapshots.Keeper
	Events     *events.Stream
	Log        *logs.Writer
	Version    string
	VirtualIPs *vrrp.Manager
}

// state reads its values at each scrape, so that nothing is shown any more about
// an upstream or a blocklist that is gone.
type state struct {
	sources  Sources
	answerer *atomic.Pointer[forward.Answerer]
}

func describe(name, help string, labels ...string) *prometheus.Desc {
	return prometheus.NewDesc("cadastre_"+name, help, labels, nil)
}

var (
	buildInfo = describe("build_info", "Always 1, with the version that the node runs.", "version")

	nodeReady    = describe("node_ready", "Whether the node has loaded its state.")
	stateStopped = describe("replicated_state_stopped", "Whether the node met a change that it cannot read, and applies no more.")
	raftState    = describe("raft_state", "1 for the state that Raft has on this node, and 0 for the others.", "state")
	raftLeader   = describe("raft_has_leader", "Whether the node knows a leader.")
	nodeQuorum   = describe("node_has_quorum", "Whether the cluster can make changes, as far as the node knows.")
	raftTerm     = describe("raft_term", "The current Raft term, which rises with each election.")
	raftCommit   = describe("raft_commit_index", "The index of the last committed change that the node knows.")
	raftApplied  = describe("raft_applied_index", "The index of the last change that the node applied.")
	clusterNodes = describe("cluster_nodes", "How many nodes the cluster has.")

	cacheEntries = describe("cache_entries", "Answers in the cache, including those past their TTL.")
	cacheBytes   = describe("cache_bytes", "About how much memory the cache takes.")
	cacheLimit   = describe("cache_limit_bytes", "How much memory the cache may take.")
	upstreamUse  = describe("upstream_in_use", "Whether an upstream is in use, which it is not from a failure until it answers a check.", "upstream")

	listInfo       = describe("blocklist_info", "Always 1, with the version of the last good copy that this node has of a blocklist.", "blocklist", "sha256")
	listDomains    = describe("blocklist_domains", "Domains in the last good copy of a blocklist.", "blocklist")
	listDownloaded = describe("blocklist_downloaded_timestamp_seconds", "When the last good copy of a blocklist was downloaded.", "blocklist")
	listChecked    = describe("blocklist_checked_timestamp_seconds", "When a blocklist was last checked since the node started.", "blocklist")
	listFailed     = describe("blocklist_check_failed", "Whether the last check of a blocklist failed.", "blocklist")

	virtualIPHeld  = describe("virtual_ip_held", "Whether this node holds a virtual IP.", "virtual_ip")
	virtualIPAble  = describe("virtual_ip_able", "Whether this node holds a virtual IP or could take it if its holder stopped.", "virtual_ip")
	snapshotFailed = describe("snapshot_failed", "Whether the last scheduled snapshot of this node failed. Absent without a snapshots.directory.")
	snapshotTaken  = describe("snapshot_scheduled_timestamp_seconds", "When this node took its latest scheduled snapshot. Absent while it has none.")

	eventsLost = describe("events_lost_total", "Events that a consumer lost because it was too slow.", "consumer")
	linesLost  = describe("log_lines_lost_total", "Lines that are missing in the log because nothing read standard error fast enough. Lost lines of the query log are lost events.")
)

// Describe tells the registry that the metrics differ from one scrape to the next.
func (s *state) Describe(chan<- *prometheus.Desc) {}

func (s *state) Collect(collected chan<- prometheus.Metric) {
	gauge := func(d *prometheus.Desc, value float64, labels ...string) {
		collected <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, value, labels...)
	}
	counter := func(d *prometheus.Desc, value uint64, labels ...string) {
		collected <- prometheus.MustNewConstMetric(d, prometheus.CounterValue, float64(value), labels...)
	}
	gauge(buildInfo, 1, s.sources.Version)

	health := s.sources.Node.Health()
	gauge(nodeReady, truth(health.Ready))
	gauge(stateStopped, truth(health.Stopped))
	for _, name := range cluster.States() {
		gauge(raftState, truth(name == health.State), name)
	}
	gauge(raftLeader, truth(health.HasLeader))
	gauge(nodeQuorum, truth(health.HasQuorum))
	gauge(raftTerm, float64(health.Term))
	gauge(raftCommit, float64(health.CommitIndex))
	gauge(raftApplied, float64(health.AppliedIndex))
	gauge(clusterNodes, float64(health.NodeCount))

	if answerer := s.answerer.Load(); answerer != nil {
		entries, size, limit := answerer.CacheUse()
		gauge(cacheEntries, float64(entries))
		gauge(cacheBytes, float64(size))
		gauge(cacheLimit, float64(limit))
		for name, inUse := range answerer.InUse() {
			gauge(upstreamUse, truth(inUse), name)
		}
	}
	s.collectBlocklists(gauge)
	s.collectVirtualIPs(gauge)
	if s.sources.Snapshots.Directory != "" {
		status := s.sources.Snapshots.Status()
		gauge(snapshotFailed, truth(status.LastError != ""))
		if !status.LatestScheduled.IsZero() {
			gauge(snapshotTaken, float64(status.LatestScheduled.Unix()))
		}
	}

	for consumer, lost := range s.sources.Events.Lost() {
		counter(eventsLost, lost, consumer)
	}
	counter(linesLost, s.sources.Log.Lost())
}

func (s *state) collectBlocklists(gauge func(d *prometheus.Desc, value float64, labels ...string)) {
	filter, err := s.sources.Node.Filtering()
	if err != nil {
		return
	}
	for _, list := range filter.Blocklists() {
		status := s.sources.Blocklists.Status(list)
		if status.SHA256 != "" {
			gauge(listInfo, 1, list.Name, status.SHA256)
			gauge(listDownloaded, float64(status.DownloadedAt.Unix()), list.Name)
		}
		gauge(listDomains, float64(status.DomainCount), list.Name)
		if !status.CheckedAt.IsZero() {
			gauge(listChecked, float64(status.CheckedAt.Unix()), list.Name)
			gauge(listFailed, truth(status.LastError != ""), list.Name)
		}
	}
}

func (s *state) collectVirtualIPs(gauge func(d *prometheus.Desc, value float64, labels ...string)) {
	known, err := s.sources.Node.LastVirtualIPs()
	if err != nil {
		return
	}
	for _, v := range known.VirtualIPs() {
		status := s.sources.VirtualIPs.Status(v.ID)
		gauge(virtualIPHeld, truth(status.State == vrrp.Holding), v.Name)
		gauge(virtualIPAble, truth(status.State != vrrp.Unable), v.Name)
	}
}

func truth(b bool) float64 {
	if b {
		return 1
	}
	return 0
}
