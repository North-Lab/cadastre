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

A leader is ready when a Raft barrier passes. Any other node asks the leader how far the log is committed, because a node that is behind does not know it, and is ready once it has applied that much.

A node that restarts without quorum cannot do either, so it waits. Losing nodes (#23) must replace that, because such a node should answer from the last state it knows was committed. Raft can restore that by itself (`RestoreCommittedLogs`), but only from a log store that records the commit index, and `raft-boltdb` does not. Until one does, such a node cannot tell committed changes on disk from uncommitted ones.

## A change that a node cannot read

A node on an older version can meet a committed change that it does not know. Skipping it would give the node other zones than the rest of the cluster, so its state stops there instead. It logs an error, applies nothing after that change, and takes no Raft snapshot, which would delete the change from its log before a newer version could read it.

A field that a node does not know, in a change or in a snapshot, counts as one that it cannot read, because ignoring it would lose what the newer version meant by it. A zone whose `overlay` is ignored, for example, would deny every public name that it does not hold. So a new field stops older nodes as a new operation does, but only when it is written: leave it out of the JSON (`omitempty`) while it has the value that older versions assume. A field that was ever stored must stay known, even once nothing uses it.

The node that wrote a change checked it first. So a committed change of any kind (to a zone, a record set, an API token, an update key, a DNS update, the identity provider, a session or a setting, which is an upstream, a forwarding rule, client access, stale answers or audit retention) that fails those checks, such as one with an unknown record type or role, or an invalid value, is also one that this version cannot read. Making a check stricter would therefore stop every node that has an older change on disk which now fails it, so later versions must accept whatever an earlier one accepted.

There is one exception, made before the first release, when no node ran anywhere and so none could have such a change. `DELEG` and `DELEGPARAM` could be stored at first, and are now refused everywhere, also in the log and in snapshots. The DNS library still has the private numbers of a draft for them, 65432 and 65433, and not those that IANA assigned, 61440 and 54. Records stored now would be served under the wrong type, which would be worse to undo later. They can be stored once the library has the assigned numbers.

At a start, such a node never becomes ready, and `cadastre serve` stops with an error. A node that was already ready keeps answering DNS from its last known state, and refuses zone requests. A complete snapshot from its leader, or a version that knows the change, puts it right.

A change that breaks a rule, such as a name that is taken, is different: every node refuses it alike and goes on.

## Considered options

- **Primary and secondaries with zone transfer**, as Technitium does. Changes stop when the primary is lost, and promotion is by hand.
- **Replicated SQLite.** Ad hoc queries would be easier, but it adds a layer that this amount of data does not need.
- **PostgreSQL**, as Reliquary uses. Rejected for the start-up loop above.

## Consequences

- Two nodes are no safer than one for changes: high availability means three.
