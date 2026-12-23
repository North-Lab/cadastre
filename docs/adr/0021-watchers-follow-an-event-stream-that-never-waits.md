---
type: adr
id: cadastre/adr/0021-watchers-follow-an-event-stream-that-never-waits
project: cadastre
date: 2026-12-23
status: accepted
tags: [events, metrics, logging, audit, raft]
related: ["#21", "#22", "#23", "cadastre/adr/0018-forwarding-rules-name-upstreams", "cadastre/adr/0003-only-what-nodes-must-agree-on-is-replicated", "cadastre/adr/0006-iac-native", "cadastre/adr/0008-no-in-process-plugins", "cadastre/adr/0016-audit-entries-are-made-by-applying-a-change", "cadastre/adr/0019-nodes-join-with-a-token-and-share-the-cluster-ca", "cadastre/adr/0023-a-node-without-quorum-answers-from-its-last-known-state"]
supersedes: []
---

# Watchers follow an event stream that never waits for them

What happens in a node goes into one stream of events inside the process: each answered query, each question to an upstream, and each new audit entry. Metrics and the query log only follow that stream, and so will webhooks (ADR 0008).

**A consumer that is too slow loses events.** Each has its own queue of 8192. When it is full, new events for that consumer are dropped and counted in `cadastre_events_lost_total`. Waiting would let a stuck log reader stop DNS, and a queue without a limit would fill the memory.

**The node's own log follows the same rule.** The query path logs problems too, so a full pipe behind standard error would block it as surely as a slow consumer. The lines go through a queue of 4096, and lost ones are counted in `cadastre_log_lines_lost_total`. The query log writes to standard error by itself, so that its volume never pushes out the other lines.

**A replicated change is an event on every node, when that node applies it.** The event is the audit entry (ADR 0016), so it says who changed what and never holds a secret. A refusal and a login are entries, and so events, too.

**No node publishes a change twice.** Raft applies the changes on disk again after a restart. So the node publishes a change only after it has recorded on disk that the change is committed (ADR 0023). At a start, the changes up to the recorded one count as published, and any later one is an event once the node applies it. That holds for changes that were not committed yet when the node stopped, and for others that the leader puts in their place. The first record is made when the node is ready, so the changes that it applies before that wait until then.

**A zone transfer is not a query, and no event.** Neither is a DNS update as such, only the change that it makes. The log has the transfers that are refused or break off. An event for each can be added when something needs it.

**An upstream has the name in the metrics that the operator gave it**, as a blocklist does. The name comes from the choice of upstreams for each question (ADR 0018), so two upstreams with the same server are counted apart, although they share whether they are in use.

**The metrics have their own address in the bootstrap file**, over HTTP and without credentials, because that is what collectors expect and the address already limits who can reach them. No label holds a client's address or a name that a client asked for. These have no limit, so anyone could fill the memory of the node and of the collector, and they tell who looks at what. The query log is for that, and it is off until someone turns it on.

**Whether queries are logged is a replicated setting**, not one of the bootstrap file, so that it is changed through the API for every node at once (ADR 0006).

## Considered options

- **Counting in the query path**, without a stream. Slightly cheaper, but each new watcher would need a place there.
- **Remembering on disk which change was published last**, apart from the recorded commit. It costs one more write for each change, and a crash between that write and the event would still leave a gap.
- **Publishing first and recording after.** A crash in between would publish changes twice, which is worse for a webhook than one that is missing. The audit history has every change.

## Consequences

- A node that gets a snapshot from the leader instead of single changes publishes nothing about what is in it. A node that joins or was off for long can get one (ADR 0019). Webhooks must decide whether the gap matters.
- A node that joins and gets single changes publishes each of them, also those from long before. They are new to that node, so its counters start with the cluster's past.
- A crash can still lose events, but only those of changes that were recorded and that no consumer had handled yet: the ones in the queues, and any between the record and its event. A clean stop gives the consumers a limited time for the queues.
- A node that has never been ready since versions record commits cannot tell what it published. All that is on its disk at a start then counts as published. This concerns the first start after an upgrade, and a node that joined and was stopped before it was ready for the first time.
- What a node applied but did not record before it stopped is published after the next start, unless a snapshot has taken its place by then. That takes a node that could not write the record, or that stopped before it was ready again.
- A node that was not ready for long publishes everything that waited at once. More than 8192 changes can so be too many for a consumer, and those that it loses are counted.
- `prometheus/client_golang` is a dependency. It also provides the metrics of the Go runtime and the process.
