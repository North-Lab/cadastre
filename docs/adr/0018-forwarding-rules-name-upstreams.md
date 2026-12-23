---
type: adr
id: cadastre/adr/0018-forwarding-rules-name-upstreams
project: cadastre
date: 2026-12-23
status: accepted
tags: [dns, forwarding, api, opentofu]
related: ["#9", "#57", "cadastre/adr/0004-one-model-with-owned-objects", "cadastre/adr/0007-how-a-query-is-answered", "cadastre/adr/0009-not-a-public-server-and-upstreams-validate"]
supersedes: []
---

# Forwarding rules name upstreams, and an upstream can be for rules only

A forwarding rule is an object of its own, with one domain and the IDs of the upstreams to ask for it. It covers the domain and everything below it, and the rule for the most specific domain wins. Its questions go to its own upstreams or nowhere: a name inside a private network must not leak to a public resolver because the private one is down.

**An upstream says whether it is a default one.** Unless it sets `only_for_rules`, it is asked for every name that no rule covers, except the special ones. If being named in a rule changed that by itself, a rule that names a default upstream would silently take it away from all other names, and a private resolver would be asked everything between its own creation and that of its rule.

**A rule wins over the special names** (ADR 0007). Cadastre looks for a rule first, then answers the special names itself, such as the reverse names of private addresses, and only then asks the default upstreams. So a rule for `168.192.in-addr.arpa` sends those names to a router that knows them. Without one they go nowhere, even if a default upstream is that router: Cadastre cannot tell a router from a public resolver.

**Only default upstreams count for the rule about encryption** (ADR 0009). An encrypted upstream that is only for rules does not cause plain default ones to be left out, and a plain upstream that a rule names is always asked for that rule's domain.

**An upstream that a rule names cannot be deleted.** Otherwise a rule could be left without upstreams. The refusal is 409 with the `type` `urn:cadastre:problem:upstream-in-rule`.

**The cache is separate for each rule, and starts empty when the rule gets other upstreams.** So a new or corrected rule applies at once, even to a name that another upstream has just said does not exist.

## Considered options

- **The upstream's address in the rule itself.** One object instead of two, but the protocol, TLS name and path would exist in two places, and two rules could not share an upstream.
- **A list of domains on each upstream.** Two upstreams for one domain would then have to agree on the list, and may have different owners.
- **A rule for the root domain**, in place of default upstreams. It is refused, because it would make every default upstream useless and get around the rule about encryption.

## Consequences

- OpenTofu deletes an upstream before it changes a rule that named it, so doing both in one apply is refused unless the upstream has `create_before_destroy`. The provider's error says so.
- A question for the `DS` record of a rule's own domain goes to the rule's upstreams, although the parent domain holds the answer. Sending it elsewhere would leak the domain.
- Local zones still come first (ADR 0007), so a rule has no effect on a name that an authoritative zone covers.
