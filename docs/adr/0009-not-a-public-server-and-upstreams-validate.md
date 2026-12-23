---
type: adr
id: cadastre/adr/0009-not-a-public-server-and-upstreams-validate
project: cadastre
date: 2026-12-23
status: accepted
tags: [scope, dnssec, security]
related: []
supersedes: []
---

# Not a public server, and upstreams validate DNSSEC

Cadastre never serves authoritative DNS to the internet. That is a different threat model, and Cloudflare already does it for Joe's domains.

The first milestone does not validate DNSSEC itself. It relies on validating upstreams reached over an encrypted connection, passes DNSSEC data through, and leaves local zones unsigned. Our own validation belongs with full recursion, which comes later behind the same interface as forwarding.

## Consequences

- If a public domain is signed, clients that validate for themselves reject local overrides of it. That would be true of any server.
