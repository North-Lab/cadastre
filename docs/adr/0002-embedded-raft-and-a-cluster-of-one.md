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

## Considered options

- **Primary and secondaries with zone transfer**, as Technitium does. Changes stop when the primary is lost, and promotion is by hand.
- **Replicated SQLite.** Ad hoc queries would be easier, but it adds a layer that this amount of data does not need.
- **PostgreSQL**, as Reliquary uses. Rejected for the start-up loop above.

## Consequences

- Two nodes are no safer than one for changes: high availability means three.
