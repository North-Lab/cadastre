---
type: adr
id: cadastre/adr/0004-one-model-with-owned-objects
project: cadastre
date: 2026-12-23
status: accepted
tags: [data-model, ownership, ipam, dhcp]
related: []
supersedes: []
---

# One model for DNS, DHCP and IPAM, with owned objects

DNS, DHCP and IPAM share one model from the start, though DNS ships first. Objects have stable IDs, and networks and client groups are objects of their own. They have a package and a key in the stored state of their own (`networks`), which filtering, and later DHCP, IPAM and views, depend on. A client group stores the ID of its filtering policy, but nothing else about filtering.

Every record set and setting has one owner: OpenTofu, one update key, a person, or later DHCP or an integration. Any other writer is refused until it performs an explicit, audited takeover. Without this, a fix made by hand is silently reverted by the next `tofu apply`, and DHCP could overwrite a record someone wrote on purpose. Adding ownership after several writers exist would mean guessing who wrote what.

Ownership is per record set, not per zone, because external-dns and OpenTofu already share a zone in Joe's lab.

## Consequences

- The kinds of owner are an open set. An integration such as UniFi Network joins as one more owner and uses the same write path, so it can never overwrite what someone else owns.
- Networks can carry references to the same network in an outside system.
