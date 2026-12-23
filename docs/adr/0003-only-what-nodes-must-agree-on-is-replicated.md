---
type: adr
id: cadastre/adr/0003-only-what-nodes-must-agree-on-is-replicated
project: cadastre
date: 2026-12-23
status: accepted
tags: [clustering, logging, filtering]
related: ["cadastre/adr/0002-embedded-raft-and-a-cluster-of-one"]
supersedes: []
---

# Only what nodes must agree on is replicated

Raft carries zones, record sets, settings, blocklist subscriptions, users, credentials and audit history. The cache, query logs, metrics and downloaded blocklists stay on each node. Replicating a query log would turn every lookup into a cluster write.

## Consequences

- A lost node's query log is unavailable unless it was shipped elsewhere, which structured logs are for.
- Each node downloads blocklists itself, so nodes can briefly hold different versions. `/v1/blocklist-status` shows what the node that answers holds.
