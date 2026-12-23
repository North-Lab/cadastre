---
type: adr
id: cadastre/adr/0013-an-owner-is-a-kind-and-a-name
project: cadastre
date: 2026-12-23
status: accepted
tags: [data-model, ownership, api, opentofu]
related: ["#13", "#14", "#19", "#20", "#22", "cadastre/adr/0004-one-model-with-owned-objects", "cadastre/adr/0006-iac-native", "cadastre/adr/0017-dns-updates-are-decided-in-the-replicated-state"]
supersedes: []
---

# An owner is a kind and a name

ADR 0004 gives every object one owner. An owner is stored as a kind and a name, such as `api-token` and `opentofu`. Every change in the Raft log carries its writer in the same form, except a DNS update, which names its update key instead (ADR 0017), and the object is changed only if the two are equal. Zones, record sets, upstreams, forwarding rules, client access, stale answers, audit retention, networks, client groups, filtering policies, the default filtering policy, blocklists, API tokens, update keys and the identity provider all have owners. Where ADRs 0004 and 0006 name OpenTofu as an owner, the owner is the token that it logs in with.

**A token is known by its name, not its ID.** A new token with the name of a deleted one owns what the old one made, so replacing an expired token orphans nothing. No two tokens have the same name at one time. A token that is renamed keeps what it owns: the same change in the log renames the owner of its objects.

**The emergency admin is an owner of its own.** A fix made by hand in OpenTofu's record set needs a takeover first, so that the next `tofu apply` does not revert it silently.

**A person is known by the issuer and the subject**, never by a name or an email address, which can move to someone else (ADR 0014). The owner's kind is `person`, and its name is the issuer, a `#` and the subject. An issuer cannot have a `#`, so the first one ends it. The same subject at another issuer is another owner. A session has no owner: only the person who uses it can end it, or a change of the identity provider.

**The kinds are an open set.** A node stores, shows and compares a kind that it does not know. The API's document lists no fixed values, so a new kind changes neither stored data nor the schema.

**A takeover is a request of its own**, `POST` on the object's `/takeover`, and it changes only the owner. Any admin may do it: owners prevent accidents, and roles decide who may change things at all. A refusal is 409 and names the owner, because 403 already means that the role is too weak. Its problem has the `type` `urn:cadastre:problem:not-owner`, so that a client can tell it from other conflicts and offer a takeover. A creation that meets another's object does not have it, because a takeover would not make the creation work.

**Deleting a zone with record sets of others** needs `force=true`, and the zone itself must be the sender's. Force is not a takeover, so this refusal has a `type` of its own, `urn:cadastre:problem:zone-holds-others`.

**Client access and audit retention belong to whoever sets them.** Their defaults have no owner, so anyone may replace them, and a reset brings them back without one. A takeover of the defaults is refused with 404, because there is nothing to own. The default filtering policy follows the same rule: anyone may set it while there is none, a reset leaves it without an owner, and a takeover is then 404.

**Objects from before owners were recorded have none.** Nobody can say who made them, so everyone needs a takeover to change them.

## In the OpenTofu provider

`takeover = true` on a resource takes the object over before each change or deletion. It does not adopt an object that OpenTofu does not know, which must still be imported (ADR 0006). The provider does not compare owners in a plan: if someone else takes an object over and changes nothing, the plan is empty, and OpenTofu takes the object back with its next change. The data sources for zones and record sets show `owner`. The resources do not, because a new owner would then show as a change made outside OpenTofu.

## Considered options

- **The token's ID as the owner.** Replacing a token would orphan everything it made.
- **An owner setting on each token**, separate from its name. Two tokens could then share an owner while one replaces the other. It is one more setting to explain, and a token's expiry can already be extended in place. It can be added later, with the name as its default.
- **Refusing to rename a token.** Simpler, but renaming already works, and the ownership check would be the only reason to stop it.

## Consequences

- Whoever may create tokens can act as any deleted one. Only admins can, and they may take over anyway.
- Moving an old token out of the way by renaming it, to overlap it with a new one, moves its objects along with it. Extend the old token's expiry instead, or delete it first.
- The writer's name is read when a request is authenticated. A request that is under way while its token is renamed can create an object under the old name, which then needs a takeover.
- A takeover stores only the new owner on the object. The audit history has who the owner was before, from the same change (ADR 0016).
- A version from before owners ignores the writer, so it would apply a change that newer ones refuse. That is harmless while a cluster has one node. Joining nodes (#22) must keep such versions out.
- If the identity provider's issuer changes, even only in its spelling, everyone needs a takeover for what they made before.
- Renaming a token to the name of a deleted one merges what the two own.
