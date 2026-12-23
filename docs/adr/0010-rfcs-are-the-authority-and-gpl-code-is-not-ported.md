---
type: adr
id: cadastre/adr/0010-rfcs-are-the-authority-and-gpl-code-is-not-ported
project: cadastre
date: 2026-12-23
status: accepted
tags: [licensing, testing, prior-art]
related: []
supersedes: []
---

# RFCs are the authority, and GPL code is not ported

RFCs decide how Cadastre behaves. Other servers are references: we ask ours and theirs the same questions, and every difference is fixed or explained in a test.

What may be taken from them depends on their licence, because Cadastre may be published one day:

- **Permissive** (Unbound, CoreDNS, Hickory, NLnet Labs' `domain`): code may be adapted, with attribution.
- **MPL-2.0** (BIND, dora): a copied file stays under the MPL.
- **GPL** (Technitium, PowerDNS, AdGuard Home): read to understand behaviour, never port.
