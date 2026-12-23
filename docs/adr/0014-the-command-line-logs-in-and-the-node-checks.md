---
type: adr
id: cadastre/adr/0014-the-command-line-logs-in-and-the-node-checks
project: cadastre
date: 2026-12-23
status: accepted
tags: [oidc, access, cli]
related: ["#20", "#18", "cadastre/adr/0002-embedded-raft-and-a-cluster-of-one", "cadastre/adr/0003-only-what-nodes-must-agree-on-is-replicated", "cadastre/adr/0013-an-owner-is-a-kind-and-a-name", "cadastre/adr/0023-a-node-without-quorum-answers-from-its-last-known-state"]
supersedes: []
---

# The command line runs the login, and the node checks its result

`cadastre login` asks a node for the issuer and client ID, then runs the OIDC device-code flow with the identity provider itself. It sends the ID token that it gets to the node. The node checks the token with the provider's keys and answers with a session of its own, which works like an API token for 8 hours.

A session is replicated state, stored with only the hash of its value, so every node accepts it and a logout ends it everywhere. The exception is a node that is cut off from the others: the session still reads there, until the node is back or the session expires (ADR 0023). The node asks the provider only during a login. Nothing else can fail or wait because the provider is down.

- **The client at the provider is a public one.** The command line runs on people's computers, where a client secret would not be secret.
- **A person is the issuer and the subject**, never a name or an email address, which can move to someone else. The two together own what the person creates (ADR 0013). The session keeps no other personal data.
- **A session holds the person's groups, not a role.** A new mapping of groups to roles applies to it at once. Changes to someone's groups at the provider apply at their next login.
- **An ID token with a nonce is refused.** The device-code flow (RFC 8628) has no nonce, so such a token came from another kind of login.
- **Everything the provider names must be HTTPS**, including the address of its keys.
- **The checks use `go-oidc`, and the flow uses `golang.org/x/oauth2`,** because mistakes in our own code for signatures would be hard to see.

## Considered options

- **The node runs the flow for the command line.** The ID token would never reach the person's computer, and the client could have a secret. But a login that waits for approval would be state on one node, or replicated for every attempt by a stranger.
- **Use the ID token itself as the credential.** There would be no session to store, but also none to end: a logout could not work before the token expires, and every request would depend on the provider's keys.

## Consequences

- Both the node and the person's computer must reach the provider.
- The node finds the provider with its own resolver (ADR 0007), so a provider in a local zone works, and one with a public name needs an upstream. The command line shares the code that asks the provider, but uses the system's resolver.
- Until its ID token expires, someone who steals one can start a session with it. The command line never stores it.
- Starting a session needs no credentials, so strangers can send anything. A node asks the provider about one login at a time, and only when nothing but the signature is left to check. An address that sends forged signatures has to wait, as after wrong passwords, and a person has at most 10 sessions.
