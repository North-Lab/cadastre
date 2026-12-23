---
type: adr
id: cadastre/adr/0017-dns-updates-are-decided-in-the-replicated-state
project: cadastre
date: 2026-12-23
status: accepted
tags: [dns, updates, tsig, security, data-model]
related: ["#14", "#15", "#19", "#22", "cadastre/adr/0002-embedded-raft-and-a-cluster-of-one", "cadastre/adr/0010-rfcs-are-the-authority-and-gpl-code-is-not-ported", "cadastre/adr/0013-an-owner-is-a-kind-and-a-name", "cadastre/adr/0015-reverse-records-are-worked-out-and-not-stored", "cadastre/adr/0016-audit-entries-are-made-by-applying-a-change"]
supersedes: []
---

# DNS updates are decided in the replicated state, and secrets are sealed outside it

A DNS update (RFC 2136) is one entry in the Raft log. The node that gets it checks its signature and its form. Everything that depends on the state is decided when the entry is applied: the key's limits, prerequisites, ownership, and whether the message came before. So nothing can change between a check and the change it allows, and the update is made completely or not at all. A refusal is a result and not an error, so it does not stop the state (ADR 0002).

**An update that no state could allow never reaches the log.** Examples are one with a wrong form, one that adds an SOA record and one with a value that a record set cannot have. The node that gets it refuses it.

**Secrets are encrypted before they reach the log.** The operator's encryption key seals each secret with AES-256-GCM, so the log, the snapshots and any copy of them hold only sealed text. The replicated state never decrypts. Every node needs the same key, and one that cannot decrypt a stored secret does not start. Without any stored secret there is nothing to compare, so a wrong key is found only once there is one.

**A counter shows that a secret changed.** The API never returns a secret, but `secret_version` increases with each new one. OpenTofu compares it with its state and plans a change if something else set the secret. A node that is given the secret that a key already has stores nothing new, so repeating a request changes nothing.

**Used signatures are part of the state**, until they would be too old anyway and 5 minutes more, for clocks that differ. A message is then refused with BADTIME when it comes again, at another node or after a restart too. That includes one that was refused when it was applied, because it could succeed later. An update that never reached the log is not remembered, because it cannot succeed: a copy of it gets the same refusal again and not BADTIME. Anyone who saw such a message can send it, so the node logs these refusals, and those of replays, at most once a minute.

**A key is limited by zone, and optionally by name and type.** Zones are given by name, so that a key can exist before its zone. A missing list has no limit, and an empty one is refused, because it could mean nothing or everything. Prerequisites are not limited: they show no more than a query does.

**An update key is an owner like an API token** (ADR 0013), with the kind `update-key` and its name in lower case. The entry of an update has the key's ID and no writer. The writer is the key, by the name that it has when the entry is applied, so a rename in between cannot make the two differ. The audit history takes the writer from there too (ADR 0016).

**Generated reverse records follow in the same change** (ADR 0015). An update that changes an address record set with reverse records changes its PTR records too. A record set that one update deletes and adds again keeps its wish for them. An update cannot express that wish for a new one.

**An update that names a generated record set is refused**, whether it would delete it or add a value to it. Through the API, creating a PTR record set replaces a generated one. In an update, adding a value means that the others stay, and they cannot stay in a record set that someone wrote. A takeover would not help, so the refusal has no audit entry. Any other record set of an update makes a generated one that is in its way give way, as in ADR 0015.

## Where we choose within or beside the RFCs

- RFC 8945 suggests refusing a message that is signed earlier than the last one from the same key. We do not, because clients that send several updates at once would fail at random. Exact replays are refused instead.
- An update that is not signed gets REFUSED, as RFC 2136, section 3.3, says for one without permission.
- An update that adds an SOA record is refused. RFC 2136 would replace the zone's SOA, but here the zone's settings make it.
- An update is refused, and not partly ignored, if it would put a record below a DNAME, or a DNAME above other names. RFC 6672, section 5.2, asks for the first. A CNAME beside other records is ignored, as RFC 2136, section 3.4.2.2, requires.

## Considered options

- **Sealing with a key that Cadastre makes.** It would have to be on the same disk, so it would protect nothing.
- **A hash of the secret in the API**, to show a change. A weak secret could be guessed from it.
- **A write-only attribute in OpenTofu**, which keeps the secret out of its state. The provider could then not tell that the configuration has a new secret, unless the operator also raises a version by hand.
- **Remembering signatures on each node.** Simpler, but a restart or another node would accept a replay.

## Consequences

- Each new update that has a good signature, and that some state could allow, writes to the Raft log, even if it is refused. Only holders of a key can cause that.
- A client that repeats a message over UDP, because the answer was lost, gets BADTIME although the update was made.
- Changing the encryption key means deleting and creating the update keys again, and is not possible once the cluster has a CA (ADR 0019). A command for it can come later.
- A new node must show that it has the same encryption key before it can join (ADR 0019).
- Zone transfers use the same keys (ADR 0020).
