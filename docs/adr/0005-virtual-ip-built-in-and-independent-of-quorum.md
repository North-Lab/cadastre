---
type: adr
id: cadastre/adr/0005-virtual-ip-built-in-and-independent-of-quorum
project: cadastre
date: 2026-12-23
status: accepted
tags: [clustering, networking, vrrp]
related: ["cadastre/adr/0002-embedded-raft-and-a-cluster-of-one"]
supersedes: []
---

# The virtual IP is built in and independent of quorum

Many clients stall for seconds on a dead first DNS server, so healthy failover needs an address that moves. Cadastre holds that address itself, using VRRP, instead of asking for keepalived beside it.

VRRP elects the holder, not Raft. Failover matters most when the cluster is in trouble, so it must work without quorum. A node gives the address up when its own DNS stops answering. The holder need not be the Raft leader.

## Consequences

- It needs `CAP_NET_ADMIN` and `CAP_NET_RAW`, and works only where nodes share a network segment. It is optional.
- If the segment itself splits, each side can hold the address. Both sides still answer from their own state.
