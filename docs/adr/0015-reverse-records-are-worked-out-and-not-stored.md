---
type: adr
id: cadastre/adr/0015-reverse-records-are-worked-out-and-not-stored
project: cadastre
date: 2026-12-23
status: accepted
tags: [dns, zones, data-model]
related: ["#11", "cadastre/adr/0002-embedded-raft-and-a-cluster-of-one", "cadastre/adr/0004-one-model-with-owned-objects", "cadastre/adr/0013-an-owner-is-a-kind-and-a-name"]
supersedes: []
---

# Reverse records are worked out and not stored

An A or AAAA record set can ask for reverse records. The Raft log and snapshots hold only that wish. Each node works out the PTR record sets from the record sets and zones it holds, in the same step as every change that can affect them, and after loading a snapshot. So the result depends only on what exists and never on the order in which it was made, and an address and its PTR cannot disagree.

**The most specific zone gets the record**, if it is `in-addr.arpa`, `ip6.arpa` or below one of them. Without such a zone the wish waits, which is not a conflict.

**What someone wrote always wins.** A generated record set is never in the way of a creation: it goes, and it comes back when the other one is deleted. A PTR or CNAME at the reverse name, a DNAME above it, or an NS that delegates it is a conflict, which every read of the address record set shows. A wildcard is no conflict, because a specific name beats it (RFC 4592). As with any specific name, it then also stops covering the names beside the labels above that one.

**Only a name that its zone answers for counts.** When a more specific zone holds the name, the record set is hidden, which is a conflict too.

**All names of an address get a PTR**, in one record set in alphabetical order, with the lowest of their TTLs. RFC 2181, section 10.2, allows several. Past 100 names, the rest are conflicts, so that the record set always fits in a DNS message.

**Generated record sets have no owner** and are marked `generated`. They cannot be changed, deleted or taken over, and they do not stop the deletion of their zone. Whoever owns the address record set decides about them.

## Considered options

- **Store the PTRs as record sets of a special owner.** Creating a zone, deleting a PTR and loading an old snapshot would each need to repair them, and the order of changes could show in the result.
- **One name for each address**, such as the first in alphabetical order. A new name could then take the reverse record away from an unrelated one.
- **Refuse a PTR where a generated one is.** The result would depend on which came first.

## Consequences

- A version that generates other records from the same state would differ from its neighbours during an upgrade, with the same serial number. Such a change of these rules must activate only when every node has it, like a new data format.
- A version from before reverse records stops at the first record set that has the wish, as at any field that it does not know (ADR 0002). The field is left out of what is stored while it is off.
- A change to an address record set can raise the serial number of a reverse zone that belongs to someone else.
- The audit history (#19) records the change to the address record set, and not each PTR that follows from it.
