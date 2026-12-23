---
type: adr
id: cadastre/adr/0020-a-zone-transfer-is-a-copy-for-a-key-with-permission
project: cadastre
date: 2026-12-23
status: accepted
tags: [dns, transfers, tsig, security]
related: ["#15", "#16", "cadastre/adr/0001-go-with-miekg-dns-v2-behind-our-own-types", "cadastre/adr/0015-reverse-records-are-worked-out-and-not-stored", "cadastre/adr/0016-audit-entries-are-made-by-applying-a-change", "cadastre/adr/0017-dns-updates-are-decided-in-the-replicated-state"]
supersedes: []
---

# A zone transfer is a copy for a key with permission

Tools such as ExternalDNS read a whole zone with AXFR (RFC 5936) before they decide what to change. A client needs an update key for that, because a zone shows everything on the network at once.

**Reading is a permission of its own**, `zone_transfers`, which is off unless someone sets it. A key that may change one name would otherwise read every name. The permission is for all zones of the key, and its limits by name and type do not apply: a zone without some of its records would look to the client as if they did not exist.

**The node copies the list of records under one lock**, and then sends it at the client's speed. So a transfer is one version of the zone, and a slow client delays no change. Values are shared with the zone and never changed in place, so the copy is small.

**Everything that the zone holds is sent**, as RFC 5936, section 3.5, wants: also the names below a delegation or in a more specific zone, and generated reverse records.

**An IXFR gets the whole zone**, which RFC 1995, section 4, allows. The state has no differences between versions, and its zones are small. A client that has the latest version gets only the SOA record, and so does any IXFR over UDP, which sends the client to TCP.

**Messages are filled to about 16 KiB**, because names further on cannot be compressed. Every one is signed.

## Where we choose within or beside the RFCs

- An AXFR over UDP, which RFC 5936 does not define, gets REFUSED.
- A repeated request is answered again, unlike a repeated update. It changes nothing, and whoever could copy the request could also read the answer to it.
- An IXFR of a zone without any record set gets its SOA record twice, which is that whole zone. dnspython takes this for a broken answer, while `dig` accepts it. An AXFR works with both.
- An ordinary query that is signed gets an answer without a signature. No tool that we know needs one.

## Consequences

- A record of nearly 64 KiB might not fit in a message beside a signature with a very long key name. The transfer then fails with SERVFAIL before it starts.
- The library closes a connection when no query has come for a while, and gives each write half a second. Our connections keep both from ending a transfer that is under way.
- One address sends at most 32 zones at once, and one connection one. The next request gets SERVFAIL, or waits for its connection. Otherwise a client that reads slowly could fill the memory with copies.
- A client that takes no message for 4 seconds loses its connection, and the node logs that the transfer broke off.
- The audit history leaves `zone_transfers` out while it is off, and the API adds it when an entry is read. Otherwise nodes from before this permission would keep different entries for every update key (ADR 0016).
- A zone that is deleted and created again starts at serial number 1. A server that copied the old one with IXFR then thinks that it has a newer version, until its copy is deleted.
- Nothing tells another DNS server about a change, so one that copies zones from Cadastre has to ask by itself.
