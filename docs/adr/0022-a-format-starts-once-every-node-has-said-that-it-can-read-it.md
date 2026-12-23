---
type: adr
id: cadastre/adr/0022-a-format-starts-once-every-node-has-said-that-it-can-read-it
project: cadastre
date: 2026-12-23
status: accepted
tags: [clustering, raft, upgrades, storage]
related: ["#2", "#25", "#65", "#23", "#24", "#74", "cadastre/adr/0002-embedded-raft-and-a-cluster-of-one", "cadastre/adr/0019-nodes-join-with-a-token-and-share-the-cluster-ca", "cadastre/adr/0023-a-node-without-quorum-answers-from-its-last-known-state", "cadastre/adr/0025-a-snapshot-is-a-file-that-becomes-a-new-cluster"]
supersedes: []
---

# A format starts once every node has said that it can read it

Joe upgrades a cluster node by node, and a node stops at an entry that it cannot read (ADR 0002). So nobody may write anything new until every node can read it. #25 built this. `model/Formats.tla` is a model of it, which TLC has checked (`model/README.md`).

**This rests on the rules of ADR 0019 for a change of leader (#74).** The model joins and removes nodes with those that keep Raft and the roster in step: `GuardRaft`, `GuardRoster` and `Unlisted`. It leaves out `CutFirst` and `VoteLast`, which are about who can still be elected, and `model/Nodes.tla` checks those (`model/README.md`). Without them Raft can have a node that the roster does not, and a start, which counts only the roster, would leave that node behind. The model leaves out a node that joins again with the same ID. The rule for that, the number from the roster, is argued below and not checked.

**One number, the format, covers all that nodes share:** the entries of the log, the snapshots, and the requests between nodes. It rises by one when a version adds something that the one before cannot read. Most versions add nothing, and keep the number. The replicated state has the format that the cluster uses. Every node writes that one, however new its version is. A new cluster begins with the newest format of the version that creates it. One that is restored keeps the format of the snapshot, or begins with the oldest that the version writes if the snapshot's is older.

**The format covers the state inside a snapshot file, not the file around it.** The first line of a file, its header, has a number of its own (`cadastre_snapshot`), which rises only if the header or the way the file is packed changes. The two never have to agree.

**A version reads every format up to its newest, and writes its newest and the one before.** It takes part in a cluster that uses one of those two. A node that is too old or too new for that is refused, when it joins and when it starts, and hears which format the cluster uses and which ones it knows. Whoever skipped a format on the way starts the version between first.

## How the cluster knows

**Each node says the newest format that it can read, whenever it starts.** This is part of the request with which it asks the leader to let it take part (`attend`), or to join. The leader puts it in the log if it is new, so that the roster has it for every node, also for one that is off or has joined and not started yet. A node is ready only once what it says now is committed.

**It says a number with it, which it counts up on its own disk each time that it starts with another version than before,** also if that one reads the same formats, because the roster shows people the version too. The entry has no effect if the roster has the same number or a higher one. It also names the number that the roster gave the node when it joined, and has no effect on another one, so that a removed node says nothing for the one that joined again with its ID. Without that, a request from before a node went back could arrive late, and the cluster would count on a version that is gone. A disk that was put back to an earlier time, such as that of a virtual machine, has a number that the roster is past already. The leader says so, and the node counts on until its number is new.

## How a format starts

1. The leader sees that every node on the roster can read the next format, and that all of them have been reachable and ready for 10 minutes. The wait is not needed for safety. It leaves time to go back after the last node is upgraded.
2. It writes a snapshot of the state to its `snapshots.directory`, as a requested one, which no schedule deletes. It never writes it to `data_dir`, which has to be empty to restore it (ADR 0025). If that fails, or the leader has no such directory, it does not start the format, and says why in its log and its status. The format then waits until the directory is there or a node that has one leads. Nothing is lost by waiting, except that [later upgrades are refused](#consequences) in the end.
3. It writes an entry that starts the format, with the name of that snapshot and its own ID.
4. **Whether the format starts is decided when that entry is applied,** at its place in the log: only if the format is the next one, and every node on the roster at that place can read it. Otherwise the entry does nothing. So a node that joined or went back a moment earlier stops the start, and of two such entries only one counts. From then on, the log refuses a node that joins or starts with a version that cannot read the format.
5. Each node with a `snapshots.directory` that applies it also writes a snapshot there. It has the state from just before the start takes effect, so it is still in the old format, and the version before can restore it. It also has every change up to the start, of which the leader's can lack the last ones. The node copies the state before it applies the entry, and writes the file while it goes on. If it cannot, or stops meanwhile, the leader's is still there.

The entries for joining, for what a node can read and for starting a format keep their form for ever, because a node of any version must be able to read them.

## Who gets what

**A node talks Raft only with nodes that can read everything on its disk.** What it needs is the newest format of any entry in its log, committed or not, or the one that has started if that is newer. Each side names the formats that it knows as it connects, in the name of the protocol, so a node of the wrong version gets nothing at all. A node that stores the first entry of a new format closes its connections to older ones before it goes on.

The log is what counts, and not what the node has applied. A leader that was just elected can have entries in the new format without knowing yet that the format has started.

**The same goes for a version that starts on a disk.** The store has what is needed to read it, written before the first entry that needs it. If the node stops between the two, its disk asks for a format that it has no entry in yet. That is safe, because such an entry exists only once the format has started. An older version refuses to start on that, and names the snapshot. If the node stopped before it applied the start, the older version finds that name in the log, in the entry that started the format. If the format started while the node was off, its disk does not say so. Then the leader tells it when it asks to take part, which every version can ask. A node that already answers from its last known state by then stops too, as it would have at its start with the leader there. So does one that finds the start in its own log.

**A version that is too old or too new must not be started again by itself.** Both end with the same exit code of their own, 5, which the NixOS module has in `RestartPreventExitStatus`, like that of a removed node (ADR 0019). Starting again helps neither. No format ever goes back, so one that is too old stays so. One that is too new could take part once the format in between has started, but that format waits until every node on the roster works, this one too. Until somebody installs another version, each start could only answer from old zones until the leader refuses it again. The message says which of the two it is, and what to install: a newer version, or first the one in between.

## Going back

Until the format starts, a node can go back to the previous version: nothing on its disk is new. Once it is ready, no start can leave it behind. After the start, the way back is `cadastre restore` with the snapshot, into a new cluster (ADR 0025).

A node without a leader can answer from its last known state before it is ready in this sense (ADR 0023). A start can still leave that one behind.

## What the model found

These rules were missing from the first draft, and TLC had a counterexample for each:

- the number with what a node says, and that a node is ready only once its latest one is committed;
- that the log refuses such an entry after the start, if that version cannot read the format;
- that a start looks at the entries on the disk, and not only at the format that the node knows of.

## Considered options

- **A command that starts the format.** Joe would have the last word, but could forget it, and the next upgrade would then be refused.
- **The leader asks every node just before it starts the format.** A node can stop and go back after it answered, so the log has to decide anyway.
- **Count only the nodes that Raft has.** A node that has joined and not started yet would be left out, and could then not start. The model has this as a case that must fail.
- **Refuse Raft to a node that went back until the cluster knows of it.** In a cluster of two, that needs the vote of the very node that waits. The model has this as a case that must fail.
- **No number, but skip what is unknown.** ADR 0002 rejects that: the nodes would have different zones.

## Consequences

- A cluster whose leader has no `snapshots.directory` does not start a new format, and its status says so. **The upgrades after that are refused in the end:** a version takes part only in a cluster that uses its newest format or the one before, so the first one that is two formats ahead cannot start. Its message names the missing directory as the usual cause. Add the directory to the nodes that run, wait until the format has started, and upgrade then.
- One node that is off, or that only joined, holds up new formats for all. It has to come back or be removed.
- The version that brings this is the one that every later one can count on, and has format 1. Versions from before it cannot be in a cluster with it.
- #25 keeps data of every format as a test, because a version must read all formats up to its own.
