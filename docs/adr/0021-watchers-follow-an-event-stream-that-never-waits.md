---
type: adr
id: cadastre/adr/0021-watchers-follow-an-event-stream-that-never-waits
project: cadastre
date: 2026-12-23
status: accepted
tags: [events, metrics, logging, audit, raft]
related: ["#21", "#22", "#23", "cadastre/adr/0018-forwarding-rules-name-upstreams", "cadastre/adr/0003-only-what-nodes-must-agree-on-is-replicated", "cadastre/adr/0006-iac-native", "cadastre/adr/0008-no-in-process-plugins", "cadastre/adr/0016-audit-entries-are-made-by-applying-a-change", "cadastre/adr/0019-nodes-join-with-a-token-and-share-the-cluster-ca"]
supersedes: []
---

# Watchers follow an event stream that never waits for them

What happens in a node goes into one stream of events inside the process: each answered query, each question to an upstream, and each new audit entry. Metrics and the query log only follow that stream, and so will webhooks (ADR 0008).

**A consumer that is too slow loses events.** Each has its own queue of 8192. When it is full, new events for that consumer are dropped and counted in `cadastre_events_lost_total`. Waiting would let a stuck log reader stop DNS, and a queue without a limit would fill the memory.

**The node's own log follows the same rule.** The query path logs problems too, so a full pipe behind standard error would block it as surely as a slow consumer. The lines go through a queue of 4096, and lost ones are counted in `cadastre_log_lines_lost_total`. The query log writes to standard error by itself, so that its volume never pushes out the other lines.

**A replicated change is an event on every node, when that node applies it.** The event is the audit entry (ADR 0016), so it says who changed what and never holds a secret. A refusal and a login are entries, and so events, too.

**No node publishes a change twice.** Raft applies the changes on disk again after a restart. Those that were on disk when the node started are therefore no events. A change that was written but not yet applied when a node died is missing from its stream, which is better than telling a webhook everything since the last snapshot again. The audit history has every change.

**A zone transfer is not a query, and no event.** Neither is a DNS update as such, only the change that it makes. The log has the transfers that are refused or break off. An event for each can be added when something needs it.

**An upstream has the name in the metrics that the operator gave it**, as a blocklist does. The name comes from the choice of upstreams for each question (ADR 0018), so two upstreams with the same server are counted apart, although they share whether they are in use.

**The metrics have their own address in the bootstrap file**, over HTTP and without credentials, because that is what collectors expect and the address already limits who can reach them. No label holds a client's address or a name that a client asked for. These have no limit, so anyone could fill the memory of the node and of the collector, and they tell who looks at what. The query log is for that, and it is off until someone turns it on.

**Whether queries are logged is a replicated setting**, not one of the bootstrap file, so that it is changed through the API for every node at once (ADR 0006).

## Considered options

- **Counting in the query path**, without a stream. Slightly cheaper, but each new watcher would need a place there.
- **Remembering on disk which change was published last.** It would close the gap after a crash, for one more write to disk with each change.

## Consequences

- A node that gets a snapshot from the leader instead of single changes publishes nothing about what is in it. A node that joins or was off for long can get one (ADR 0019). Webhooks must decide whether the gap matters.
- A node that joins and gets single changes publishes each of them, also those from long before. They are new to that node, so its counters start with the cluster's past.
- The changes on disk at a start are not only those that the node published before. A follower can stop with changes on disk that the cluster had not committed yet. When they are committed after the restart, the node applies them without an event. The leader can also replace them with other changes at the same indexes, and those are no events on this node either. No metric counts this. A cluster of one has only the case of a crash, above. Working out something better, such as remembering on disk which change was published last, is for #23.
- `prometheus/client_golang` is a dependency. It also provides the metrics of the Go runtime and the process.
