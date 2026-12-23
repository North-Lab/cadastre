---
type: adr
id: cadastre/adr/0023-a-node-without-quorum-answers-from-its-last-known-state
project: cadastre
date: 2026-12-23
status: accepted
tags: [clustering, raft, storage, access]
related: ["#23", "#34", "#12", "cadastre/adr/0002-embedded-raft-and-a-cluster-of-one", "cadastre/adr/0014-the-command-line-logs-in-and-the-node-checks", "cadastre/adr/0016-audit-entries-are-made-by-applying-a-change", "cadastre/adr/0017-dns-updates-are-decided-in-the-replicated-state", "cadastre/adr/0019-nodes-join-with-a-token-and-share-the-cluster-ca", "cadastre/adr/0021-watchers-follow-an-event-stream-that-never-waits"]
supersedes: []
---

# A node without quorum answers from its last known state

A node that is cut off keeps answering, also after a restart, and takes no changes. Old answers are better than none for a network that is already in trouble. This settles what ADR 0002 left open.

**A node records how far the log is committed**, in a key of its own beside the log. Raft does not keep that, so a restarted node could not tell a committed change on its disk from one that was never agreed on. A node that takes a change records it before it answers, so an acknowledged change is in its answers after any restart. The others record it as soon as they hear of it. An entry is on disk before it can be committed, and is never taken back after that, so the two writes need not be one. The same record tells which changes the node has published as events (ADR 0021).

**The key exists once the node has been ready.** Until then the node has a part of the state at most, and half of the zones would give wrong answers. So a node that has just joined waits for the leader, however long that takes.

**A start waits 5 seconds for a leader,** which is longer than an election takes. After that the node answers from the last state it knows was committed, and goes on trying to catch up. A node whose disk is full does the same, because it cannot catch up either.

**The node restores that state itself, before Raft runs.** Raft then hands it the same changes again, and it leaves those out. It takes no Raft snapshot until Raft has come as far, because Raft would label it with an earlier change.

**A change waits for the end of an election,** if no node has begun with it. So the loss of the leader delays a change and does not refuse it. A node that has been without a leader for 5 seconds refuses at once.

**A revoked API token still reads on a node that is cut off,** until the node is back or the token expires, and so does a session that was ended. The node cannot know of it. It takes no changes, so nobody can do more than read there what they could read before. Refusing all tokens instead would leave only the emergency admin to look at a cluster that is in trouble.

## A full disk

A node with less than 16 MiB free on the disk of `data_dir` takes no changes, neither from clients nor from the leader, and does not vote. It would only win an election that it cannot use. It goes on answering, and catches up once there is room. If it leads, it passes that on as soon as another node sends it a change.

The 16 MiB are for what a node must write even so, such as the term of an election. If even that fails, Raft would panic and take the answers with it. So the node keeps the term in memory, and until it is on disk it keeps no entry and gives no vote. A promise in a term that the node could forget might be broken after a restart, and a change lost with it.

Such a node still answers the leader, which therefore keeps its place even if nobody has room for its changes. So a leader waits 10 seconds for a change at most. After that it says that it does not know what will become of the change, reports no quorum, and refuses others until that one is through. A leader whose own disk is full takes no change that could show this. It asks the others every second whether they have room, and reports no quorum if too few do for one of them to take over. Only the leader knows this. The others see a leader, so they report a quorum. For the removal of another node, a node without room counts as one that cannot be reached.

## Clocks

No clock decides which changes there are, their order, or who leads. Raft measures only how long something takes, and a zone's serial counts changes. The clock of the node that takes a change gives its time in the audit history. This does depend on a clock:

- When a token or a session expires, on the node that checks it.
- Which audit entries are too old, on the node that takes the next change (ADR 0016).
- Whether a signed DNS request is accepted. A node whose clock is off by more than the client allows, usually 5 minutes, refuses its updates and zone transfers with BADTIME. Used signatures are kept 5 minutes longer than they are good, for clocks that differ (ADR 0017).
- Whether nodes accept each other's certificates. Clocks that differ by more than a month can so cost the quorum (ADR 0019).

## Considered options

- **`RestoreCommittedLogs` of `hashicorp/raft`.** It is made for this. In v1.8.0 it leaves out the configuration entries of the log that it restores, so the node forgets the others, and it hangs from 8,192 changes after the last snapshot. It also records a commit only with the next change, so a quiet cluster would lose its last one from the answers.
- **Answer from everything on disk.** A change that was never acknowledged, and that the others then did not make, would be in the answers.
- **Wait for quorum,** as before. A power cut that only one node survives would leave the network without DNS.

## Consequences

- Each change costs one more write to disk. Changes at the same time share it.
- A node that was cut off for long gives old answers, without a mark in them. `quorum` in `/v1/status`, `cadastre_node_has_quorum` and the log say so.
- A node that was never ready under a version with this decision waits for quorum once more.
