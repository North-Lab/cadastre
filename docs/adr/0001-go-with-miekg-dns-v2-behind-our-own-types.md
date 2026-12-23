---
type: adr
id: cadastre/adr/0001-go-with-miekg-dns-v2-behind-our-own-types
project: cadastre
date: 2026-12-23
status: accepted
tags: [go, dns, dependencies]
related: []
supersedes: []
---

# Go, with miekg/dns v2 behind our own types

Cadastre is written in Go and uses `codeberg.org/miekg/dns` (v2) for wire format, record types, TSIG and transports. We write the server behaviour ourselves: zone lookup, cache, forwarding, filtering and updates. Parsing hostile packets is where a hand-written version would gain least and risk most.

The library is pre-1.0, says breaking changes are allowed, expects 1.0 around 2028, and is mostly one person's work. So its version is pinned exactly, and its types stay inside one package. The rest of Cadastre uses our own types.

## Names with a dot inside a label

v2 deliberately has no escaping in domain names. The two-label wire name `[www.example][com]` therefore decodes to the same string as `www.example.com`, and encodes back as a different packet (confirmed on v0.6.158). A cache or filter must not confuse the two, so the wire package inspects the raw message before anything uses a name from it, and rejects any name with a dot inside a label. Mailbox fields are exempt, because dots are legitimate there and v2 writes them as `\.`: the mailboxes of SOA, RP, MG, MR and MINFO records. v2 does not escape a backslash, so a mailbox with one could still look like another, and is rejected. The same rules hold for values that Cadastre stores.

The library's server decodes the question before it calls any of our code, and offers no earlier hook. The inspection therefore reads the raw message straight after that, and before the library decodes any other record. A rejected message is answered without its question, so the ambiguous name is never looked up, logged or sent back. Joe accepted this order: inspecting the message earlier would mean writing our own UDP and TCP transports.

## Considered options

- **Rust with Hickory.** openraft has made clustering in Rust credible, and Reliquary is in Rust. Joe chose Go and this library.
- **`github.com/miekg/dns` (v1).** It handles escapes, but receives only specific fixes and will be archived.

## Consequences

- Service names containing a dot, such as a printer called "HP 4.1", do not resolve through Cadastre. Names with spaces do.
- There is no DNS over QUIC, because v2 has none.
