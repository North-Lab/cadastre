---
type: adr
id: cadastre/adr/0028-a-change-is-applied-whole-or-not-at-all
project: cadastre
date: 2026-12-25
status: accepted
tags: [raft, storage, audit, data-model, upgrades]
related: ["cadastre/research-note/strongly-consistent-state-in-ddi-products", "cadastre/research-note/embedded-etcd-or-generic-key-value-state", "cadastre/adr/0002-embedded-raft-and-a-cluster-of-one", "cadastre/adr/0015-reverse-records-are-worked-out-and-not-stored", "cadastre/adr/0016-audit-entries-are-made-by-applying-a-change", "cadastre/adr/0017-dns-updates-are-decided-in-the-replicated-state", "cadastre/adr/0022-a-format-starts-once-every-node-has-said-that-it-can-read-it", "cadastre/adr/0023-a-node-without-quorum-answers-from-its-last-known-state", "cadastre/adr/0026-the-replicated-state-stays-our-own-state-machine-on-embedded-raft"]
supersedes: []
---

# A change is applied whole or not at all, also when applying it fails

Raft commits an entry first, and every node applies it after that. So a committed entry must give the same result on every node, and a client is answered only once the node that it asked has applied the change. Until now a change was whole because each store took care: the zones store changes its maps in place, and takes generated records out and puts them back around the change. Nothing undid a change that failed halfway. These rules replace that care, before DHCP adds more rules.

**Not built yet.** The work that builds this changes [ADR 0002](0002-embedded-raft-and-a-cluster-of-one.md) (a start with a change that cannot be read), [ADR 0016](0016-audit-entries-are-made-by-applying-a-change.md) (how entries are made) and [ADR 0022](0022-a-format-starts-once-every-node-has-said-that-it-can-read-it.md) (what a format covers) where they say otherwise.

**Every store builds its new state and then puts it in place.** A refusal or a panic leaves the old state as it was. The filtering store did this already. The work begins by measuring a DNS update to a large zone, because a part of the zone is copied for each change.

**One entry may change several kinds of object,** all or none. A lease with its address and PTR records is the case that needs it. Only Cadastre's own writers use this. The API has no way to group requests, because OpenTofu sends one object in each.

**Applying a change returns what it changed, with the values before and after,** and the audit entry is made from that. The core no longer asks the stores which objects a change might touch and compares them. A change and its entries are still one step ([ADR 0016](0016-audit-entries-are-made-by-applying-a-change.md)). A test that every kind must pass compares the whole state before and after with what was returned, so that no store can leave something out.

**A panic while a change is applied stops the state before that entry.** The node goes on answering from that state, takes no changes, and says so loudly. It does the same at a start: it applies the log up to the entry before and becomes ready there, and does not stop `cadastre serve`. That state is a real earlier one, so old answers are better than none, as in [ADR 0023](0023-a-node-without-quorum-answers-from-its-last-known-state.md). A version without the bug applies the entry and goes on. Before this, a rule with a bug ended every node at the same entry, and again at every start.

**A changed rule is a new format.** A node applies each entry by the rules of the format in use at that place in the log. [ADR 0015](0015-reverse-records-are-worked-out-and-not-stored.md), ADR 0016 and ADR 0025 each said this for one case, and it holds for every rule. A test applies recorded logs with the old and the new version and compares the whole state.

**All of this arrives as one format,** format 2: entries for several kinds, the setting that enables a service ([ADR 0027](0027-services-are-enabled-for-the-cluster-and-kept-running-by-the-core.md)), and whatever else changes in bytes. The upgrade test proves the step from the fixtures of format 1.

**What an owned object must do is one set of tests,** which every kind passes: a creation that is repeated returns the same object, another writer is refused, takeover, a new name of an owner, and what an owner owns. The stores need not look alike inside.

**The core is handed its stores** and does not name them. A DNS update becomes an ordinary change of the zones store, which is handed a reader of update keys. It is still decided when the entry is applied ([ADR 0017](0017-dns-updates-are-decided-in-the-replicated-state.md)).

## Considered options

- **Catching the panic and going on.** With maps that are changed in place, DNS would answer from half a change.
- **The leader applies each change to a copy before it writes it,** as Kafka does. A panic would then never reach the log. It needs a cheap copy of the whole state, which building and putting in place may give later.
- **Comparing a checksum of the state between nodes.** ZooKeeper, etcd and CockroachDB do it. Worth having, and not decided here.
- **Leaving the zones store as it is,** because it is the most proven code here. Then entries for several kinds could not be undone, and the rule for a panic would need the state rebuilt from a snapshot each time.

## Consequences

- A node that stopped before an entry answers from an older state until someone installs a version that can apply it. Its status and its metrics have to make that hard to miss.
- A fix of a rule that changes any result needs a format, and so waits until every node runs the new version.
- No cluster with real data exists yet, so format 2 is the cheapest one that there will be.
