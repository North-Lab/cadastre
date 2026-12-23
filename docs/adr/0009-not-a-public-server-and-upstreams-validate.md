---
type: adr
id: cadastre/adr/0009-not-a-public-server-and-upstreams-validate
project: cadastre
date: 2026-12-23
status: accepted
tags: [scope, dnssec, security]
related: ["#8", "#9"]
supersedes: []
---

# Not a public server, and upstreams validate DNSSEC

Cadastre never serves authoritative DNS to the internet. That is a different threat model, and Cloudflare already does it for Joe's domains.

The first milestone does not validate DNSSEC itself. It relies on validating upstreams reached over an encrypted connection, passes DNSSEC data through, and leaves local zones unsigned. Our own validation belongs with full recursion, which comes later behind the same interface as forwarding.

## Encrypted upstreams are not mixed with plain ones

As long as there is an encrypted default upstream, every plain one is left out unless it sets `mix_with_encrypted`. This holds even when no encrypted upstream answers. Otherwise an outage, which anyone on the way can cause, would silently send the questions in plain text and let the answers be changed.

- **Refusing the mix** instead would make the result of an OpenTofu apply depend on the order in which it creates and changes upstreams.
- **The rule covers the default upstreams only** (ADR 0018). A forwarding rule may name a plain upstream for one domain, such as Tailscale's resolver for `ts.net`. Naming it there is the explicit choice. That upstream does not need the setting, and naming it does not let it be asked for any other domain.

## Consequences

- When no encrypted default upstream answers, a name that no forwarding rule covers gets a stale answer (ADR 0007), or fails if the cache has none, although a plain upstream might answer.
- Deleting the last encrypted default upstream brings the plain ones that were left out back. Each node logs a warning at its next question to an upstream.
- If a public domain is signed, clients that validate for themselves reject local overrides of it. That would be true of any server.
