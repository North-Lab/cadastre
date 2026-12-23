---
type: adr
id: cadastre/adr/0024-the-holder-of-a-virtual-ip-lets-go-by-itself
project: cadastre
date: 2026-12-23
status: accepted
tags: [clustering, networking, vrrp]
related: ["#26", "cadastre/adr/0021-watchers-follow-an-event-stream-that-never-waits", "cadastre/adr/0002-embedded-raft-and-a-cluster-of-one", "cadastre/adr/0003-only-what-nodes-must-agree-on-is-replicated", "cadastre/adr/0005-virtual-ip-built-in-and-independent-of-quorum", "cadastre/adr/0023-a-node-without-quorum-answers-from-its-last-known-state", "cadastre/adr/0010-rfcs-are-the-authority-and-gpl-code-is-not-ported", "cadastre/adr/0025-a-snapshot-is-a-file-that-becomes-a-new-cluster"]
supersedes: []
---

# The holder of a virtual IP lets go by itself

[ADR 0005](0005-virtual-ip-built-in-and-independent-of-quorum.md) has VRRP elect the holder of a virtual IP. RFC 9568 leaves open how a holder that is killed, stuck or cut off loses the address, and it moves the address more often than clients like. These are our answers.

**The kernel takes the address away.** The holder adds it with a lifetime of 2 seconds and renews that with every advertisement, twice a second. A process that was killed or hangs cannot remove an address, but it cannot renew it either. Without this, a stuck holder would keep answering ARP for an address that another node has taken.

**An advertisement goes out every 0.5 seconds**, not every second as the RFC proposes. A node takes over after three missed ones and a short wait, which is 1.5 to 1.8 seconds, and leaves room within the 3 seconds that we promise.

**A node asks its own DNS as a client would**, over UDP, with a name below `invalid` that passes access, zones and filtering, and that no upstream gets. The name is a random one, so that these questions can stay out of the metrics and the query log ([ADR 0021](0021-watchers-follow-an-event-stream-that-never-waits.md)) without a name that clients could use unseen. So the check covers what the node itself does, and an upstream that is down moves nothing. TCP is not checked, because a client that uses up the connections could then move the address.

**A working holder keeps the address.** RFC 9568 lets a node of higher priority take it at once. Here only a preferred node takes it back, and only after it has worked without a fault for a time that the operator sets. If two nodes of equal priority both hold it, the one with the higher address wins, as in the RFC.

**Contact with the cluster's leader decides between two holders.** After a split both sides have one, and the one that was cut off should give way, or a bad cable would move the address twice each time. A holder without lasting contact therefore advertises a lower priority. No node needs a leader to take the address or to keep it, so ADR 0005 still holds.

**A node whose state works comes before one whose state stopped.** Under [ADR 0002](0002-embedded-raft-and-a-cluster-of-one.md), a node that meets a change it cannot read keeps answering from its last known state, so its own check passes while its answers get older. It advertises a priority below every other, and a node whose state works takes the address from such a holder at once, preferred or not. It still takes or keeps the address if no other node can, because old answers are better than none. A node that only lacks a quorum counts as working, as ADR 0005 requires. That is also so after a restart, because it then answers from its last known state ([ADR 0023](0023-a-node-without-quorum-answers-from-its-last-known-state.md)).

**A node whose state stopped goes by the settings that it last knew**, so it also gives way to a node that has the same address under another virtual router ID. Any other node ignores those advertisements, because the ID tells one VRRP group from another.

**The settings are replicated, and the interface is not.** Interface names differ between machines, so each has its own in the bootstrap file. One object is one address, because each address has an election of its own.

**What stops a node from taking part never stops its DNS.** A missing capability or interface is an error in the log and in the node's status.

## Where we deviate from RFC 9568

- The address uses the interface's own MAC address, not the virtual router's. Hypervisors and switches often drop frames from a MAC address that they do not know. The holder announces each move with ARP or neighbor discovery instead.
- An IPv6 virtual IP need not be link-local, and the Router flag in its neighbor advertisements is clear, because it is an address for DNS and no router.
- A node whose address is the virtual IP does not get priority 255. An address that a machine has of its own is refused, because dropping it would take the machine off the network.
- A holder that gives the address up says so three times within 20 milliseconds, because one lost packet would add the usual wait to the time that a failure took to be noticed.
- A holder advertises less than its priority after it lost the leader, or once its replicated state stopped.

## Consequences

- A node whose state stopped can still hold a virtual IP that was deleted or given another address since, and it may not hear the holder once `node_addresses` has changed. Nothing tells it, until it runs a version that can read the change.
- In a cluster of two, a split leaves both nodes without a leader. Either can then keep the address.
- While the only node whose state works is itself unstable, each of its failures moves the address twice. We prefer that to old answers.
- A machine that is so busy that the node does not run for about 1.5 seconds loses the address, because another node can have it by then.
- A cluster restored from a snapshot has the virtual IPs of the old one, and its CA does not keep the two apart here, because VRRP does not use it. Nodes of both that run on one segment take part in the same election, so an old node can hold the address and answer from the state that was discarded. The operator has to stop the old cluster first ([ADR 0025](0025-a-snapshot-is-a-file-that-becomes-a-new-cluster.md)).
- Everyone on the network segment can claim the address, because VRRP version 3 has no authentication. That is no worse than with ARP.
