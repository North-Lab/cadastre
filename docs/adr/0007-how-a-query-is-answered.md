---
type: adr
id: cadastre/adr/0007-how-a-query-is-answered
project: cadastre
date: 2026-12-23
status: accepted
tags: [dns, zones, filtering]
related: []
supersedes: []
---

# How a query is answered

Each query goes through the same steps, and the first that produces an answer ends it:

1. **Is the client allowed?** Private, loopback, link-local and Tailscale (`100.64.0.0/10`) addresses by default. Others are refused.
2. **Local zones**, the most specific first.
3. **Filtering**, by the client group's policy.
4. **Cache, then an upstream**, chosen by forwarding rule or default.

Local zones come before filtering, so a blocklist can never break Joe's own names. A name that falls through an overlay zone is still filtered.

A zone is authoritative or an overlay. An overlay exists because the same domain can be public in Cloudflare and overridden at home. Three rules keep it predictable:

- A local wildcard is a match, so it hides public names below it.
- A name that exists locally with another record type answers "no data" and does not fall through. Otherwise a public AAAA would bypass a local A.
- A name exists locally when it has a record set. The SOA that Cadastre gives every zone answers SOA queries, but does not count, and neither does a name that only has names below it. Otherwise every overlay would hide the public website, mail servers and DNSSEC keys of its own name.

A local CNAME or DNAME, in either kind of zone, is followed through the local zones and then upstream. An upstream's answer is final: CNAMEs in it are not looked up locally.

There is one exception. When an upstream says that a name does not exist, but a local zone has that name or one below it, the answer becomes "no data", still with the public SOA and without the AD flag. A resolver may take "does not exist" to deny everything below the name too (RFC 8020), which would hide the local names. An error that comes with CNAMEs is about the name that they lead to, so it stays.
