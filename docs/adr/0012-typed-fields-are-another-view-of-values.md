---
type: adr
id: cadastre/adr/0012-typed-fields-are-another-view-of-values
project: cadastre
date: 2026-12-23
status: accepted
tags: [api, iac, opentofu, records]
related: ["#6", "cadastre/adr/0001-go-with-miekg-dns-v2-behind-our-own-types", "cadastre/adr/0006-iac-native"]
supersedes: []
---

# Typed fields are another view of a record set's values

A record set has a type and a list of values in zone-file syntax. That one form covers every type, so it is what the API takes, what the Raft log holds and what a read returns, exactly as written. Two values are the same when they mean the same in DNS, whatever their spelling. The comparison never changes what is stored.

Zone-file syntax is awkward for the types people write most, so the OpenTofu provider also has a typed field for each of A, AAAA, CAA, CNAME, MX, SRV and TXT. These fields exist only in the provider, which writes them as values and reads them back from values. A configuration uses either form, and the plan and the state always have both. So changing from one form to the other plans nothing, and neither does importing a record set that something else wrote.

A typed field never holds more than the values do. When it cannot show them, such as a TXT that is not UTF-8, it is null and `values` still has everything.

## Considered options

- **Typed fields in the API too.** Every client would have to handle two forms of the same data, and the API would need a rule for which one wins.
- **A provider resource for each type.** The types share everything but their values, and moving a record set from one form to the other would replace it.
- **Store the canonical form.** A read would no longer return what was written, which ADR 0006 requires.

## Consequences

- A type must never leave the list of types that can be stored, and its values must never become invalid, because a node has to load what it once accepted.
- `tofu plan -generate-config-out` writes both forms. The provider accepts both when they agree.
- Writing a value in another spelling through the API stores the new spelling and raises the zone's serial number. The provider plans no change for it.
