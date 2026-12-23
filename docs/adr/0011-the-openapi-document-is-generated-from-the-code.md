---
type: adr
id: cadastre/adr/0011-the-openapi-document-is-generated-from-the-code
project: cadastre
date: 2026-12-23
status: accepted
tags: [api, openapi, dependencies]
related: ["#3", "cadastre/adr/0006-iac-native"]
supersedes: []
---

# The OpenAPI document is generated from the API's code

ADR 0006 wants a committed OpenAPI document, a Go client generated from it, and no difference between document and code. The API is written with `huma` on the standard library's router. Huma derives the document from the Go types and operations, and checks requests against the same types. `go generate ./...` writes `api/openapi.yaml`, then `oapi-codegen` generates `internal/client` from that file. The `generated` check fails when either is out of date.

Each operation is registered as public or protected. That choice sets both what the document says and what the server enforces, and the server refuses a request without valid credentials unless it is for a public operation.

## Considered options

- **Write the document by hand and generate the server from it.** The document stays the source, but validation needs a second library, and every resource is described in YAML and then again in handlers.

## Consequences

- An API change is reviewed as a change to `api/openapi.yaml`, though nobody edits that file.
- Huma's `$schema` field in bodies is turned off, because a read returns exactly what was written.
