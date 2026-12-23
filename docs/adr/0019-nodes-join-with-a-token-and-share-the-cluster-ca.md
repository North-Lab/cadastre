---
type: adr
id: cadastre/adr/0019-nodes-join-with-a-token-and-share-the-cluster-ca
project: cadastre
date: 2026-12-23
status: accepted
tags: [clustering, raft, tls, security]
related: ["#22", "#23", "#25", "#54", "cadastre/adr/0002-embedded-raft-and-a-cluster-of-one", "cadastre/adr/0006-iac-native", "cadastre/adr/0013-an-owner-is-a-kind-and-a-name", "cadastre/adr/0016-audit-entries-are-made-by-applying-a-change", "cadastre/adr/0017-dns-updates-are-decided-in-the-replicated-state"]
supersedes: []
---

# Nodes join with a token, and share the cluster's CA

Nodes talk to each other on one port, `cluster.address`, over TLS 1.3. The client names one of three protocols as it connects: Raft, requests between nodes, or joining. The first two need a certificate from the cluster's own certificate authority (CA). Joining needs none, and accepts only one small request with a join token.

**The CA is replicated state.** The first join token makes it. Its key is sealed with the operator's encryption key, like the secrets of update keys (ADR 0017). Every node can therefore open it, and signs its own certificate when it starts, and again a month before the certificate ends. Nothing has to be asked for or stored, so a node that was off for a year comes back.

**A certificate names a node by its ID and a number** that is another one each time a node joins. The roster, which is the replicated list of nodes, has both, so a removed node is refused although its certificate is still good, also after another one joined with its ID. A node accepts a number that is higher than any it has heard of. Such a node joined later, and may be the leader that will tell of it. Refusing it could shut out a node that was off in the meantime.

**A node keeps the roster outside the log too.** After a start it must know whom to accept before it can know which changes in its log are committed (ADR 0002).

**A join token has the fingerprint of the CA.** The new node checks the other side's certificate against it before it sends the token. It also sends the token sealed with its own encryption key, so the cluster refuses a node with another key before the token is used up. `cadastre join` does this, by IP address, and writes the result to an empty `data_dir`. The node becomes part of Raft only when it is served: first without a vote, and with one once it has caught up. Otherwise a cluster of one would stop accepting changes between the two commands.

**A change goes to the leader as the entry for the log.** The node that got the request makes the entry, with its writer, route, client and time, and sends it on. It then waits until it has applied the entry itself, and answers with what that gave. All nodes apply a change alike, so no result has to be sent back. A node asks another one only while no node has begun with the request, because a change whose answer was lost may have been made.

**Removal first takes the node out of Raft, then off the roster.** If the leader stops in between, the node is still on the roster and the removal can be asked for again. The other way around, a cluster of two could be left needing the vote of a node that nobody talks to any more. A node that is in Raft without being on the roster, after two changes of leader during a removal, can be removed too. The leader refuses to remove a node if too few of the others can be reached to make changes, because nothing could undo that. A removed node stops, so that it does not answer from old zones. It ends with an exit code of its own, 4, so that a service manager does not start it again: each start could answer from old zones until the node hears of its removal (ADR 0023).

**An empty `data_dir` becomes a new cluster, unless `cadastre serve` has `-no-new-cluster`.** Then it ends with exit code 3 until somebody has run `cadastre join` or `cadastre restore`. A service that starts at boot needs this on a node that is to join. Once the cluster has others, every node should have it, because one that lost its disk would otherwise answer from an empty cluster of its own. Creating a cluster stays the default, so that a single node needs one command (ADR 0002). It is a flag and not a setting of the bootstrap file, because it is about how the service is started: `cadastre join` and `cadastre restore` read the same file and have no use for it.

**Nodes and join tokens have no owner, and OpenTofu does not manage them,** which is an exception to ADR 0006. Owners keep tools from overwriting each other's settings (ADR 0013), and neither has any. A token lives for minutes and works once, so OpenTofu would plan another one after each use. A node comes from a command on its own machine. The audit history has both. The writer of a node that joined is its token.

## Considered options

- **The leader signs certificates.** The CA's key would still have to be on every node that can lead, and a node whose certificate ended while it was off could never ask for another.
- **Join through the API's port.** The new node would have to trust the operator's certificate, which can come from anywhere, and could not tell which cluster is behind it.
- **Start and join in one command.** The token would have to be in a file or the environment of the service, where it stays after its only use.

## Consequences

- Whoever has a node's `data_dir` and its encryption key can make a certificate for any node. Removing a node keeps an honest one out, not a stolen one. After a theft, build a new cluster with another encryption key.
- A cluster that has had a join token cannot change its encryption key. A command for it can come later (#54).
- Clocks may differ by a month before nodes refuse each other's certificates.
- A version from before this one stops at the first join token (ADR 0002). It could not join, so none can be among several nodes.
- A node that cannot read a snapshot from its leader stops its state, as at a change that it cannot read (ADR 0002).
- A leader refuses a change from another node that its own version cannot read. #25 decides when new formats start.
