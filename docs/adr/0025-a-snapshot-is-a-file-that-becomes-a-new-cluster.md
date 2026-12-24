---
type: adr
id: cadastre/adr/0025-a-snapshot-is-a-file-that-becomes-a-new-cluster
project: cadastre
date: 2026-12-23
status: accepted
tags: [snapshots, clustering, raft, security]
related: ["#24", "#25", "#54", "cadastre/adr/0002-embedded-raft-and-a-cluster-of-one", "cadastre/adr/0003-only-what-nodes-must-agree-on-is-replicated", "cadastre/adr/0006-iac-native", "cadastre/adr/0016-audit-entries-are-made-by-applying-a-change", "cadastre/adr/0017-dns-updates-are-decided-in-the-replicated-state", "cadastre/adr/0019-nodes-join-with-a-token-and-share-the-cluster-ca", "cadastre/adr/0024-the-holder-of-a-virtual-ip-lets-go-by-itself"]
supersedes: []
---

# A snapshot is a file that becomes a new cluster

A snapshot is the replicated state of one moment, except what concerns only the nodes, in the JSON that Raft's own snapshots have, between a header line and a SHA-256 checksum. One format means that a version reads old snapshots for as long as it reads old data directories, and that the tests for the one hold for the other.

**Restoring makes a new cluster, and never changes one that runs.** `cadastre restore` works without a running node, on an empty `data_dir`. It reads and checks everything in memory first, then writes it as the first Raft snapshot of a cluster of one. Whoever wants an old state back in a cluster stops that cluster.

**The roster, the join tokens and the cluster CA stay behind.** They are not in the file, because whoever has the CA's key can make a certificate for any node, and copies of the file go to other machines. Restoring drops them too if a file has them. The first join token of the new cluster makes another CA (ADR 0019), so both clusters refuse each other's certificates, even at the same addresses and with the same node IDs. Between their nodes no other fence is needed. A [virtual IP](0024-the-holder-of-a-virtual-ip-lets-go-by-itself.md) has none, because its election does not use the CA, so the old cluster has to be stopped before the new one starts.

**The zones get higher serial numbers.** A server that copied a zone after the snapshot would take the restored one for older and keep what was discarded. The numbers rise by the seconds since the snapshot and an hour's worth more, which is ahead of any zone that changed less than once a second. That also works when the same snapshot is restored again later, which a fixed step would not.

**Secrets stay encrypted.** The operator's encryption key is not in the file, and restoring says so when the key does not fit. A snapshot without update keys has no secret once the CA is gone, so any key will do.

**The schedule is replicated, the directory is not.** When to take snapshots and how many to keep is one setting for the cluster, which OpenTofu manages (ADR 0006). Where they go is a path on one machine, so it is in the bootstrap file. A node without it takes none.

**Each node with a directory takes its own.** They do not agree on one that does it, because then the snapshots would be on one disk, and a node that hangs could keep the others from taking any. The state is small, so a copy for each node costs little.

**Only scheduled snapshots are deleted by the schedule,** and only after a new one succeeded. Someone who takes one before an upgrade wants to find it later. The name of the file says which kind it is, and files with any other name are left alone.

**A snapshot is no replicated change.** It has no owner and no audit entry, and neither does restoring one: the history goes on where the snapshot ends. OpenTofu manages the schedule but no snapshots, because a file on one node is not a setting.

## Considered options

- **Restore through the API into a running cluster.** Every node would have to throw its state away at the same change, and a mistake would replace a good cluster at once.
- **Copy the data directory.** It is not of one moment while the node runs, and it holds the roster and the CA, so a copy would disturb the cluster that it is from.
- **Encrypt the whole file.** It would protect the zones and the history too, but nobody could look into a snapshot or check it without the key. Whoever copies the files elsewhere can encrypt them there.

## Consequences

- An API token or session that was revoked after the snapshot works again in the restored cluster until it expires or is revoked again.
- Building a cluster anew from a snapshot without update keys changes its encryption key, until there is a command for that (#54).
- The checksum finds damage, not forgery. Whoever can write to the directory can change what is restored.
- The format of the state in it decides whether a version can restore a snapshot, not the version that took it. One from a newer version can be restored as long as it has nothing that this version cannot read, because going back after an upgrade (#25) needs that.
- A version that knows a field but takes it to mean something else would misread it without an error. So a change of what existing data means needs a new format, which older versions refuse. The state in the file has its format, and ADR 0022 decides when a new one starts. The number in the header is another one, for the file around that state.
