---
type: adr
id: cadastre/adr/0007-how-a-query-is-answered
project: cadastre
date: 2026-12-23
status: accepted
tags: [dns, zones, filtering]
related: ["#57", "cadastre/adr/0010-rfcs-are-the-authority-and-gpl-code-is-not-ported", "cadastre/adr/0018-forwarding-rules-name-upstreams"]
supersedes: []
---

# How a query is answered

Each query goes through the same steps, and the first that produces an answer ends it:

1. **Is the client allowed?** Private, loopback, link-local and Tailscale (`100.64.0.0/10`) addresses by default. Others are refused.
2. **Local zones**, the most specific first.
3. **Filtering**, by the client group's policy.
4. **Special names**, such as the reverse names of private addresses, unless a forwarding rule covers the name.
5. **Cache, then an upstream**, chosen by forwarding rule or default (ADR 0018).

Local zones come before filtering, so a blocklist can never break Joe's own names. A name that falls through an overlay zone is still filtered.

A zone is authoritative or an overlay. An overlay exists because the same domain can be public in Cloudflare and overridden at home. Three rules keep it predictable:

- A local wildcard is a match, so it hides public names below it.
- A name that exists locally with another record type answers "no data" and does not fall through. Otherwise a public AAAA would bypass a local A.
- A name exists locally when it has a record set. The SOA that Cadastre gives every zone answers SOA queries, but does not count, and neither does a name that only has names below it. Otherwise every overlay would hide the public website, mail servers and DNSSEC keys of its own name.

A local CNAME or DNAME, in either kind of zone, is followed through the local zones and then upstream. An upstream's answer is final: CNAMEs in it are not looked up locally.

There is one exception. When an upstream says that a name does not exist, but a local zone has that name or one below it, the answer becomes "no data", still with the public SOA and without the AD flag. A resolver may take "does not exist" to deny everything below the name too (RFC 8020), which would hide the local names. An error that comes with CNAMEs is about the name that they lead to, so it stays.

## Special names

Some names mean something only on the local network, or nothing in DNS at all. A default upstream cannot know them, and asking it would tell a stranger about internal addresses. Cadastre answers them itself, also when it has no upstream. The RFCs and IANA's registries of [special-use domain names](https://www.iana.org/assignments/special-use-domain-names/) and [locally served zones](https://www.iana.org/assignments/locally-served-dns-zones/), read on 2026-12-23, decide which ones:

| Domain, with everything below it | Answer | Source |
|---|---|---|
| Reverse zones of private, shared (`100.64.0.0/10`), loopback, link-local, documentation, "this network", broadcast and unspecified addresses | An empty zone: "no data" at its own name, "does not exist" below | RFC 6303, RFC 7793 |
| `home.arpa`, `service.arpa` | An empty zone, but a DS question for the domain's own name is forwarded, because the public answer proves to a client that the zone may be unsigned | RFC 8375, RFC 9665 |
| `resolver.arpa` | "No data" for every name, which says that Cadastre offers no encrypted DNS to clients. An upstream's answer would name a server whose certificate does not fit | RFC 9462 |
| `localhost` | `127.0.0.1` and `::1`, and "no data" for other types | RFC 6761 |
| `invalid`, `test` | Does not exist | RFC 6761 |
| `local`, `9.3.3.3.3.eth-addr.arpa` | Does not exist: only multicast DNS has these names | RFC 6762, draft-ietf-pim-ipv6-zeroconf-assignment |
| `onion` | Does not exist: only Tor has these names | RFC 7686 |
| `internal` | Does not exist. It is not in IANA's registry, but ICANN keeps it out of the public DNS for private use | [ICANN resolution 2024.07.29.06](https://www.icann.org/en/board-activities-and-meetings/materials/approved-resolutions-special-meeting-of-the-icann-board-29-07-2024-en) |

The rest of the special-use registry is forwarded like any other name:

- **`example`, `example.com`, `example.net`, `example.org` and `alt`:** a resolver should not treat them as special (RFC 6761, RFC 9476).
- **`ipv4only.arpa`, `170.0.0.192.in-addr.arpa` and `171.0.0.192.in-addr.arpa`:** the same (RFC 8880). An upstream may do DNS64, and its answer for the first one tells clients so.
- **`eap.arpa`, `eap-noob.arpa` and `6tisch.arpa`:** their RFCs (9965, 9031) ask nothing of a resolver.

These choices go with that:

- **A zone that answers such a name, or a forwarding rule for it, wins**, also one for a domain above it. Someone made it on purpose, and a router may know the names of its DHCP clients. This is also the way to turn a special name off, which RFC 6303 requires, so there is no setting for it. The DS question for `home.arpa` is no exception: RFC 8375 would forward it even then, but the owner of the zone or rule decides.
- **A special name that falls through an overlay zone is still special.** An overlay asks upstream for the rest of a public domain, and these have none. Only a rule sends them on.
- **The DS questions of the reverse zones are not forwarded**, only those of the two domains whose RFCs demand it. On 2026-12-23, Google's and Cloudflare's resolvers proved nothing for the zones of RFC 1918, but answered "does not exist" without a signature. A client that validates for itself has to leave these zones out, as it does for local zones (ADR 0009).
- **"Does not exist" becomes "no data" when a zone or a rule has a name below**, for the same reason as with an upstream's answer.
- **The SOA is the one in RFC 6303**, with a TTL of 3 hours and the domain as its own server, so it is easy to see that the answer is local.
- **Filtering comes first**, as for every name that is not in a zone.

## When no upstream answers

An answer whose TTL has ended stays in the cache and is used while every upstream for the name fails, as RFC 8767 describes and with the times that it recommends: a TTL of 30 seconds, a wait of at most 1.8 seconds for the upstreams, and 30 seconds before a failed name is asked again. Only how long an answer may be used that way is a setting, because the other times suit any network. The default is 1 day.

- **"Does not exist" and "no data" are used that way too.** Most devices ask for `A` and `AAAA` together, and an error for the missing `AAAA` would spoil the `A` that is still known.
- **Nothing is waited for while every upstream for the name is out of use and ignored its last question.** They are asked and checked in the background, and waiting would only make every lookup slow for as long as the outage lasts.
- **The AD flag is left out**, because the upstream's verdict held only for the TTL.
- **An error from an upstream, such as SERVFAIL, counts as no answer**, which the RFC allows.

## Filtering

A client has one filtering policy: that of the client group with the most specific address range that holds it, or else the default one. Two groups with the same range would make that ambiguous, so a change that leads to it is refused, instead of a hidden order deciding.

- **The question decides what is local.** A name that a local zone answers is never filtered, and neither is the public name that its CNAME or DNAME leads to: someone wrote that record on purpose. A name that falls through an overlay is filtered.
- **Filtering looks at answers after the cache.** The cache holds what upstreams said, the same for every client, and each client's policy is applied to what comes out of it. A blocked question never reaches the cache or an upstream.
- **Every CNAME target in an upstream's answer is checked**, and a blocked one blocks the answer. An allow entry for the question skips this check, so allowing a name is enough to make it work. An allow entry for a target covers only that target, and the check goes on behind it. Otherwise, allowing a shared name, such as a CDN's, would allow everything that any name reaches through it. For a single name, any allow entry wins over any block entry.
- **A blocked NXDOMAIN has the same exception as an upstream's.** It becomes "no data" when a local zone or an allow entry has a name below it.
- **Blocked answers live for 10 seconds**, so that an allow entry fixes a false positive almost at once. Those without a record come with a made-up SOA, or clients would ask again every time.
- **A domain in a blocklist covers everything below it**, in every format, as a policy's own entries do. A hosts file means only the exact names, but trackers use many names below one domain. A name with a single label, such as `local`, is not taken from a list, because hosts files have such names for other reasons and it would block everything below it.

## Blocklists

A policy has the IDs of its blocklists, which several policies can share. Each node downloads every list for itself (ADR 0003), and a new version replaces the old one between two queries.

- **The last good copy stays in use until a better one is there.** A version is refused if it is empty, has no domain that Cadastre understands, is larger than 64 MiB, has more than 2,000,000 domains, or has less than half the domains of the last good copy. Blocking too little for a while is safer than a list that suddenly blocks nothing or ends the process.
- **Another URL makes it another list.** Its size is not compared with the old one, whose last good copy stays in use until the first download works. That is also how someone accepts a list that really became small, on every node at once: the part of a URL after `#` is never sent, so any change there is enough.
- **The node loads its last good copies before it answers its first query**, so a restart lets nothing through.
- **The node resolves its own lookups through the local zones and the upstreams, without filtering.** Otherwise a list that blocks its own host could never be corrected. The same resolver finds the identity provider (ADR 0014).
