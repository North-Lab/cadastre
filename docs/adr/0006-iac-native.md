---
type: adr
id: cadastre/adr/0006-iac-native
project: cadastre
date: 2026-12-23
status: accepted
tags: [api, iac, opentofu, configuration]
related: ["cadastre/adr/0004-one-model-with-owned-objects"]
supersedes: []
---

# Everything is an API resource that OpenTofu can manage

Cadastre is configured as code from the first release:

- The bootstrap file holds only what a node needs before its API can serve, and the addresses it listens on, which differ from node to node (ADR 0003). Everything else is replicated state, changed only through the API.
- Every setting is an API resource with a stable ID. Nothing exists only in a UI or CLI.
- Writes can be repeated safely, existing objects can be imported, and a read returns exactly what was written, so a second plan is always empty. Secrets are the exception: they are never returned.
- A feature is not done until the OpenTofu provider supports it.
- A new cluster can go from nothing to fully configured without anyone opening a UI.

The API is described by an OpenAPI document committed to the repo. The Go client is generated from it, and the provider is written by hand on that client.

RFC 2136 updates stay a supported way to write records beside it, so external-dns and the `hashicorp/dns` provider keep working.

## Considered options

- **Zones and policy in local files**, managed by NixOS. That would be a second source of truth, which would fight the replicated one and the records external-dns writes.
