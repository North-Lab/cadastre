---
type: adr
id: cadastre/adr/0029-leases-are-replicated-and-their-names-are-worked-out
project: cadastre
date: 2026-12-25
status: accepted
tags: [dhcp, leases, ipam, data-model, audit, clustering]
related: ["cadastre/research-note/strongly-consistent-state-in-ddi-products", "cadastre/research-note/embedded-etcd-or-generic-key-value-state", "cadastre/adr/0003-only-what-nodes-must-agree-on-is-replicated", "cadastre/adr/0004-one-model-with-owned-objects", "cadastre/adr/0015-reverse-records-are-worked-out-and-not-stored", "cadastre/adr/0016-audit-entries-are-made-by-applying-a-change", "cadastre/adr/0021-watchers-follow-an-event-stream-that-never-waits", "cadastre/adr/0023-a-node-without-quorum-answers-from-its-last-known-state", "cadastre/adr/0025-a-snapshot-is-a-file-that-becomes-a-new-cluster", "cadastre/adr/0027-services-are-enabled-for-the-cluster-and-kept-running-by-the-core"]
supersedes: []
---

# Leases are replicated, and their names are worked out

DHCP is not designed yet. This settles only what the structure of Cadastre has to allow for: where a lease is kept, what happens without a quorum, and what a lease is in the model. The DHCP Spec decides the protocol.

**A lease is replicated state.** [ADR 0003](0003-only-what-nodes-must-agree-on-is-replicated.md) replicates what nodes must agree on, and two nodes that disagree about a lease give one address to two clients. So every node stays alike, and DHCP is one more writer to the log. The design is for about 10,000 clients at a site and a few changes a second. We measure again before going beyond that.

**Without a quorum, a node renews what it knows and gives nothing new.** It confirms a lease that is in its last known state, to the same client, and answers no new client. The cluster gives the address to nobody else while such a renewal can still hold. This is the rule of [ADR 0023](0023-a-node-without-quorum-answers-from-its-last-known-state.md) for DHCP: with two of three nodes down for a day, every client keeps its address, and only a new device gets none.

**A lease is not an owned object.** The DHCP service makes it for a client, and no writer with a role changes it, so it has no owner and no takeover. What an operator decides, such as a range or a fixed address for one client, is an owned object like any other.

**A lease makes no audit entry.** The audit history says who changed what by which route, and it has a limit that leases would use up. Lease changes are events ([ADR 0021](0021-watchers-follow-an-event-stream-that-never-waits.md)). Who had an address last Tuesday is a question for IPAM, with a retention of its own, and the IPAM Spec has to answer it. Until then that history is only in whatever collects the logs.

**The name of a lease is worked out, not stored.** It is a generated record set that every node works out from the leases that it holds, as reverse records are ([ADR 0015](0015-reverse-records-are-worked-out-and-not-stored.md)). A record set that someone wrote at that name wins, and the lease shows a conflict. This changes one sentence of [ADR 0004](0004-one-model-with-owned-objects.md), which has DHCP as a later owner of record sets. Its aim is met more strongly: DHCP cannot write a record set at all.

**A lease ends by a change that the leader writes,** with its time in the log. If each node judged by its own clock, two nodes would answer differently for the same serial of a zone. Without a leader no lease ends.

## Considered options

- **Leases on the node that gave them, with failover between two nodes,** as ISC DHCP, Windows and most DDI products do. They answer first and tell the partner later, and the failover draft itself describes a case where two clients get one address. Cadastre would also get a second kind of replication, and nodes that differ.
- **A part of the free addresses for each node,** so that new clients get an address without a quorum. Known from failover and from Calico. It uses up small networks, so we start without it.
- **A stored record set that DHCP owns.** It needs repair whenever a zone is created or deleted, a lease ends, or a snapshot is restored. ADR 0015 rejected that for reverse records.

## Open for the DHCP Spec

- The Research Note proposes a committed time for each lease, *reserved until*, later than the lease the client has. A node renews up to it by itself, and the cluster gives the address to nobody else before it. It needs a model in TLA+ first. It also makes a clock decide when an address is free, which ADR 0023 avoids so far.
- How far ahead that time is, and what a node does once it has passed without a quorum.
- How the cluster knows that every node has applied a release.
- What happens to leases when a snapshot is restored ([ADR 0025](0025-a-snapshot-is-a-file-that-becomes-a-new-cluster.md)): the leases since then are forgotten, and their addresses look free.
- Whether the DHCP service runs as a process of its own (ADR 0027).

## Consequences

- A person cannot take over the name of a lease. They write their own record set there.
- The address of a client that has left stays taken for as long as a node without a quorum could still renew it.
