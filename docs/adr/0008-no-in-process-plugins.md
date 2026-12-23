---
type: adr
id: cadastre/adr/0008-no-in-process-plugins
project: cadastre
date: 2026-12-23
status: accepted
tags: [extensibility, events]
related: []
supersedes: []
---

# No in-process plugins

Cadastre is extended in two ways: features compiled into it by this project, and outside programs using its API and, later, webhooks. Metrics, audit, alerting and the UI consume an internal event stream and the API, so none of them needs a place in the query path.

Third-party code inside the process, such as WASM or a CoreDNS-style plugin chain, is rejected for now. It would freeze an interface on the hot path before we know its right shape.

## Consequences

- An integration with an outside system is compiled in, or runs beside Cadastre as an API client.
