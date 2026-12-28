---
type: adr
id: cadastre/adr/0016-audit-entries-are-made-by-applying-a-change
project: cadastre
date: 2026-12-23
status: accepted
tags: [audit, data-model, raft, api]
related: ["#19", "#22", "cadastre/adr/0002-embedded-raft-and-a-cluster-of-one", "cadastre/adr/0003-only-what-nodes-must-agree-on-is-replicated", "cadastre/adr/0013-an-owner-is-a-kind-and-a-name", "cadastre/adr/0014-the-command-line-logs-in-and-the-node-checks"]
supersedes: []
---

# Audit entries are made by applying a change

Every node makes the audit entries itself, while it applies a change from the Raft log. It compares each object that the change can touch before and after, and adds an entry for each one that differs. So a change and its entry are one step on every node, and neither can exist without the other. The entries are part of the replicated state and of every snapshot.

The Raft log therefore carries what only the first node knows: the writer, the route, the client's address and the time. The time comes from the log and never from the clock of the node that applies it, or nodes would keep different entries. Old entries are removed by the same rule: each change removes those that are too old at its own time, then the oldest until the rest fit. While nothing changes, nothing is removed, so a read leaves out what is too old by now.

**One entry is about one object.** Deleting a zone makes an entry for each of its record sets, and a new name of a token or an update key makes one for each object that it owns. Otherwise the history of a record set would not say how it ended.

**Values are stored as JSON**, with the fields that the API gave the object then, except secrets, a zone's serial and a session's role. A later version shows them without understanding them, with one exception: a field added to a kind of object that exists already is left out while it has its default, and the API adds the default when it reads an entry without the field. `zone_transfers` of an update key is one (ADR 0020).

**Secrets are left out where the entry is made**, not where it is read. The entry says only that the secret is another one. The secret of an update key is not even shown encrypted. A new kind of object with a secret must do the same in its store's `Held`.

**A refusal is recorded when a takeover or force would have solved it.** The log already holds the refused change, so this costs no extra write. An invalid change never gets into the log, and a read-only token is refused before that. Recording those would let someone who may change nothing write to the cluster. The same refusal is recorded once an hour, judged by the times in the history, because a tool that never stops trying would push out everything else.

**A refusal is stored as its type and the owners in the way**, and the sentence is made when it is read. Two versions with another wording would otherwise keep different entries, and disagree on which refusal is a repeated one.

**A creation that meets another's object has no entry**, although its answer names the owner. It asks for a new object, not to change that one, and a takeover would not make it work (ADR 0013). So two tools that compete for one name show only in the answers that they get.

**A DNS update has the route `dns-update` and the action `update-record-sets`.** Its writer is the update key that signed it, by the name that the key has when the update is applied (ADR 0017). Each record set that it leaves different has an entry. If it was refused because a record set has another owner, that record set has the entry, also when the update only wanted to add a value to it, because a takeover would have let it through. An update refused for any other reason, such as the key's limits, a prerequisite, a replay or a generated record set, has none. The PTR record sets that follow from an update have none either (ADR 0015).

**A login of the emergency admin is a change of its own**, which only makes an entry. HTTP basic authentication has no session, so every request is a login. A node records one an hour for each address. It lets the emergency admin in even when it cannot record that, and waits 2 seconds for it at most, because they are there to repair a cluster that does not work. Wrong passwords are not recorded, because anyone can send them.

**A person's login starts a session** (ADR 0014), so it is a change like any other. The session is the entry's object, without the role, which depends on the identity provider's settings at any time, and without the person's groups, which the API shows to nobody. A session that another change ends has an entry too: when the provider's issuer or client changes, and when an 11th session pushes out someone's oldest. One that has expired is only forgotten, which has no entry.

## Considered options

- **A log on each node.** Simpler, but a lost node would take its part of the history along, and a change could be committed without its entry.
- **The first node makes the entry and sends it with the change.** What it read as the values before could be out of date once the change is applied.
- **An entry for each request with the password.** One `tofu plan` as the emergency admin would make dozens, and reading the history would add to it.

## Consequences

- The history is in memory on every node, so its size has a limit of 256 MiB.
- A node whose clock is far ahead can remove the whole history with one change, and the entry of one whose clock is far behind is hidden at once. The node logs a warning when its clock is behind the latest entry.
- A value larger than 384 KiB is left out of its entry. Otherwise one change with padded values could push out everything else.
- Changes from before there was an audit history have no time in the log, and make no entries.
- What a store's `Held` returns decides whether an object has changed. A new kind of object needs a case there, and each new operation one in the store's `Touches` (`internal/replicated` has the contract). Only a DNS update has none there, because making it returns the record sets that it changed. Without it the change is not applied, and the state stops as at any change that it cannot read (ADR 0002). `TestEveryOperationHasAnEntry` finds that before a release: it reads the operations from the source and requires an entry of each.
- The default limits, the fields that `Held` returns, the types of refusal, the largest value that an entry keeps and the hour between equal refusals decide which entries exist or what they hold, but are in the code and not in the log. Nodes of two versions that differ in one of them would keep different histories without any error. So a new value or field has to be carried in the log, or take effect by a change that is written once every node has the new version.
- Every change carries its time, route and client, so a version from before the audit history stops at the first one (ADR 0002). Such a version cannot join a cluster, so none is among several nodes (ADR 0019).
