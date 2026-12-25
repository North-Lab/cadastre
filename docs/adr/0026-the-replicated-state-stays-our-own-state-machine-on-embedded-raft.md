---
type: adr
id: cadastre/adr/0026-the-replicated-state-stays-our-own-state-machine-on-embedded-raft
project: cadastre
date: 2026-12-25
status: accepted
tags: [clustering, raft, storage, dhcp, ipam]
related: ["cadastre/research-note/embedded-etcd-or-generic-key-value-state", "cadastre/research-note/strongly-consistent-state-in-ddi-products", "cadastre/adr/0002-embedded-raft-and-a-cluster-of-one", "cadastre/adr/0016-audit-entries-are-made-by-applying-a-change", "cadastre/adr/0017-dns-updates-are-decided-in-the-replicated-state", "cadastre/adr/0022-a-format-starts-once-every-node-has-said-that-it-can-read-it", "cadastre/adr/0023-a-node-without-quorum-answers-from-its-last-known-state"]
supersedes: []
---

# The replicated state stays our own state machine on embedded Raft

Before DHCP and IPAM were designed, we asked whether DNS, DHCP and IPAM as one product need another kind of storage. They do not. Cadastre keeps the design of [ADR 0002](0002-embedded-raft-and-a-cluster-of-one.md): one Raft log, and a state machine that knows the model and applies each change by its rules. Two Research Notes in the Home Repo have the measurements and the comparison with other products.

**A node that gets a change passes it to the leader.** It does not refuse the change or send the client elsewhere. A DHCP client cannot look for a leader, and a DNS client rarely does.

**The log carries the request, and every node decides it when it applies it** ([ADR 0016](0016-audit-entries-are-made-by-applying-a-change.md), [ADR 0017](0017-dns-updates-are-decided-in-the-replicated-state.md)). An entry names its choice: "lease this address to this client if it is free", never "lease this client something". What needs a clock or a random value is chosen before the entry is written.

## Considered options

- **Embedded etcd.** On a full disk the process ended and did not start again, where a node today keeps answering ([ADR 0023](0023-a-node-without-quorum-answers-from-its-last-known-state.md)). It would replace less than half of `internal/cluster`: join tokens, the cluster CA, formats, snapshots and the audit rules would stay ours. The binary grew from 18.6 MB to 32.4 MB. A transaction is limited to 128 operations, so deleting a zone with more record sets needs more than one.
- **A general key-value state on our own Raft,** with the rules outside the log. Two writers then each pass their own check and both commit. Tests of this left a client group that pointed at a deleted network. It is the way to go only if the rules in the state machine become too hard to keep alike across versions.
- **The result in the log, decided by the leader,** as ZooKeeper, Kafka and CockroachDB do. A bug in a rule then cannot stop every node at the same entry, and nodes of different versions need the same data only. But the leader has to decide each change against changes that are not committed yet, and both ADR 0016 and ADR 0017 would be replaced. [ADR 0028](0028-a-change-is-applied-whole-or-not-at-all.md) takes the two gains another way.
- **Followers that refuse changes.** Simpler for the node, and every client would have to find the leader.

## Consequences

- No DDI product that we read keeps its main database by a majority vote. One of three nodes can be lost here without losing a change that was acknowledged, and nobody has to promote a server.
- Every rule runs on every node, so a changed rule can make nodes of two versions differ. ADR 0028 says how that is kept from happening.
- The write rate decides nothing: 10,000 clients with leases of 24 hours renew about 0.23 times a second.
