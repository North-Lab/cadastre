---
type: adr
id: cadastre/adr/0002-embedded-raft-and-a-cluster-of-one
project: cadastre
date: 2026-12-23
status: accepted
tags: [clustering, storage, raft]
related: []
supersedes: []
---

# Embedded Raft and bbolt, where one node is a cluster of one

Replicated state goes through `hashicorp/raft`, is stored in `bbolt`, and is served from memory. There is no external database or coordination service. DNS sits underneath everything else on the network, so anything it depended on could need DNS to start.

A single node runs the same way, as a cluster of one. Growing to three means joining nodes, not migrating, and there is only one write path to build and test.

Losing one of three nodes leaves both answers and changes working with no manual promotion. A node without quorum keeps answering from its last known state and refuses changes.

## When a node may answer after a start

Raft names a leader before the changes on disk are in memory, and an answer from half of the zones could be wrong. So a node answers DNS and zone requests only once it is ready.

Today it is ready when a Raft barrier passes, which only a leader can do. That is enough for a cluster of one, the only kind that can exist until nodes can join. It is not enough for the promise above, and two Tickets must replace it:

- **Joining nodes (#22):** a follower is ready once it has applied its leader's commit index. It has to learn that index from the leader, because a follower that is behind does not know it.
- **Losing nodes (#23):** a node that restarts without quorum answers from the last state it knows was committed. Raft can restore that by itself (`RestoreCommittedLogs`), but only from a log store that records the commit index, and `raft-boltdb` does not. Until one does, such a node cannot tell committed changes on disk from uncommitted ones, so it waits.

## Considered options

- **Primary and secondaries with zone transfer**, as Technitium does. Changes stop when the primary is lost, and promotion is by hand.
- **Replicated SQLite.** Ad hoc queries would be easier, but it adds a layer that this amount of data does not need.
- **PostgreSQL**, as Reliquary uses. Rejected for the start-up loop above.

## Consequences

- Two nodes are no safer than one for changes: high availability means three.
