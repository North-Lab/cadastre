---
type: adr
id: cadastre/adr/0006-iac-native
project: cadastre
date: 2026-12-23
status: accepted
tags: [api, iac, opentofu, configuration]
related: ["cadastre/adr/0004-one-model-with-owned-objects", "cadastre/adr/0019-nodes-join-with-a-token-and-share-the-cluster-ca"]
supersedes: []
---

# Everything is an API resource that OpenTofu can manage

Cadastre is configured as code from the first release:

- The bootstrap file holds only what a node needs before its API can serve, and the addresses it listens on, which differ from node to node (ADR 0003). Everything else is replicated state, changed only through the API.
- Every setting is an API resource with a stable ID. Nothing exists only in a UI or CLI.
- Writes can be repeated safely, existing objects can be imported, and a read returns exactly what was written, so a second plan is always empty. Secrets are the exception: they are never returned. Cadastre makes three kinds of secret, the values of API tokens, of sessions and of join tokens, and shows each once, when it is created. So repeating the creation of an API token is a conflict instead of an answer without the value, each login starts another session, and each request for a join token makes another one.
- Repeating the creation of the identity provider or the default filtering policy is a conflict too, even with the same settings. There is only one of each, so it has no ID that tells a writer whether it set it.
- A feature is not done until the OpenTofu provider supports it. Nodes and join tokens are the exception: a node comes from a command on its own machine, and a join token works once, so a second plan would not be empty (ADR 0019).
- A new cluster can go from nothing to fully configured without anyone opening a UI.

The API is described by an OpenAPI document committed to the repo. The Go client is generated from it, and the provider is written by hand on that client.

Two rules hold for every resource of the provider:

- **It checks a configuration with the node's own rules.** The provider reaches a node only through the client, but it also links the server's validation (the `Check` methods of `internal/zones`, `internal/settings`, `internal/networks`, `internal/filtering`, `internal/tokens`, `internal/identity`, `internal/virtualips` and `internal/updatekeys`, and `ReadSecret` of the last), so that a mistake shows in the plan. OpenTofu usually deletes the old object of a replacement first, so a mistake that only the node found would come after the deletion. The node still checks every change.
- **It never adopts an object that exists.** A creation that finds the same object answers 200 instead of 201, or 409 for an API token, and the provider refuses it. For a 200, or a 409 for the identity provider or the default filtering policy, it asks for an import or a `moved` block. If it adopted the object, renaming a resource's block could delete the live object while the apply succeeds, because both blocks would hold the same one. Owners (ADR 0004) do not change this: both blocks have the same owner, OpenTofu. A setting that always exists, such as client access, has defaults instead: the node refuses to create it once anything has set it, even to the same values, and deleting the resource brings the defaults back.

RFC 2136 updates stay a supported way to write records beside it, so external-dns and the `hashicorp/dns` provider keep working.

## Consequences

- The provider's rules are those of the version it was built from. One older than the node refuses types and values that only the node knows, so build both from the same version, and upgrade the provider with the nodes.
- A creation that commits but whose answer is lost, in a timeout for example, leaves an object that OpenTofu does not know. Repeating the request is safe, although it is a conflict for an API token, the identity provider or the default filtering policy, but the next apply refuses until someone imports the object. An API token's value is lost with the answer, so delete the token instead.

## Considered options

- **Zones and policy in local files**, managed by NixOS. That would be a second source of truth, which would fight the replicated one and the records external-dns writes.
