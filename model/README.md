# Models of the cluster

Two models in TLA+ describe what Cadastre adds to Raft. TLC tries every order of the steps in them, within bounds, and looks for one that breaks a rule.

| Model | About |
|---|---|
| `Nodes.tla` | How nodes join and leave: `internal/cluster/nodes.go` and [ADR 0019](../docs/adr/0019-nodes-join-with-a-token-and-share-the-cluster-ca.md) |
| `Formats.tla` | How a new format starts during an upgrade: [ADR 0022](../docs/adr/0022-a-format-starts-once-every-node-has-said-that-it-can-read-it.md), built in `internal/cluster/format.go`, `internal/cluster/format_start.go` and `internal/nodes/format.go` |

**A change to the code or the ADR that alters a step below also changes the model,** in the same pull request, and the other way around.

## Run it

```sh
go run ./internal/model                  # what the check `model` runs, in a few minutes
go run ./internal/model Nodes-changes    # one configuration
go run ./internal/model -large           # the larger bounds
```

It needs Java 11 or later. The first run downloads TLC 1.7.4 and checks its SHA-256. `-java` names another Java, and `-memory 12g` gives TLC more memory than 2 GB.

Each `.cfg` file is one configuration, and says at its top what TLC must report. **Some must fail.** `broken` ones take a rule out, which shows that the model can fail and what the rule is for ([below](#what-it-found)). `control` ones differ from a `broken` one only in the rule that it takes out, and pass. `limit` ones have every rule, and show what is still not promised. The others have every rule and must pass. To try other bounds, copy a file, change the numbers and name it. One with `-large-` in its name runs only with `-large` or when it is named.

## Bounds

TLC tried every order of the steps within these bounds, with the results that the files expect. A stop is one that an upgrade needs, or a crash. A removal of a node that has joined and was never in Raft is free in `Formats`, so there can be one more than the number says. *Ends* are the configurations that check that something ends, and not only that no rule is broken.

| Configuration | Bounds | Ends | Distinct states |
|---|---|---|---|
| `Formats-back` | 2 nodes, 3 stops, 1 goes back, 1 change of leader |  | 126,907 |
| `Formats-finish` | 2 nodes, 3 stops, 1 goes back | yes | 37,283 |
| `Formats-join` | 2 nodes, 1 joins, 2 stops |  | 108,144 |
| `Formats-remove` | 3 nodes, 1 of them not started yet, 1 removal, 1 stop |  | 36,753 |
| `Formats-three` | 3 nodes, 3 stops |  | 117,868 |
| `Nodes-changes` | 3 nodes, 1 joins with an ID that was removed, 1 removal, 2 changes of leader |  | 237,053 |
| `Nodes-control-lock` | 4 nodes, 1 of them dead, 2 removals |  | 2,673 |
| `Nodes-finish-change` | 3 nodes, 1 joins with an ID that was removed, 1 removal, 1 change of leader | yes | 18,807 |
| `Nodes-finish-crash` | 3 nodes, 1 joins with an ID that was removed, 1 removal, 1 crash | yes | 21,421 |
| `Nodes-finish-four` | 4 nodes, 1 removal, 1 loss for good | yes | 27,628 |
| `Nodes-finish-join` | 2 nodes, 1 joins, 1 removal, 1 change of leader | yes | 74,585 |
| `Nodes-finish-loss` | 3 nodes, 1 joins with an ID that was removed, 1 removal, 1 loss for good | yes | 3,138 |
| `Nodes-finish-two` | 3 nodes, 2 removals | yes | 3,425 |
| `Nodes-finish-vote` | 2 nodes, 1 joins, 1 change of leader, 1 loss for good | yes | 5,852 |
| `Nodes-finish-vote-four` | 3 nodes, 1 joins, 1 loss for good | yes | 7,716 |
| `Nodes-four` | 4 nodes, 1 of them dead, 2 removals, 1 change of leader |  | 146,472 |
| `Formats-large-back` | 3 nodes, 1 of them not started yet, 3 stops, 1 goes back |  | 14,204,564† |
| `Formats-large-finish-back` | 3 nodes, 2 stops, 1 goes back | yes | 134,920 |
| `Formats-large-finish-three` | 3 nodes, 3 stops | yes | 117,868 |
| `Formats-large-join` | 2 nodes, 1 joins, 1 removal, 2 stops, 1 change of leader |  | 12,895,747† |
| `Formats-large-remove` | 3 nodes, 1 of them not started yet, 1 removal, 2 stops |  | 993,550 |
| `Formats-large-three-back` | 3 nodes, 4 stops, 1 goes back |  | 23,597,023† |
| `Nodes-large-both` | 3 nodes, 1 joins with an ID that was removed, 1 removal, 1 crash, 2 changes of leader |  | 5,284,465 |
| `Nodes-large-control-behind` | 2 nodes, 1 joins, 1 removal, 1 crash, 1 change of leader | yes | 1,975,223 |
| `Nodes-large-control-unlisted` | 2 nodes, 1 joins, 1 removal, 2 changes of leader | yes | 244,025 |
| `Nodes-large-finish-two` | 3 nodes, 2 removals, 1 change of leader | yes | 97,795 |
| `Nodes-large-finish-two-of-four` | 4 nodes, 2 removals | yes | 89,165 |
| `Nodes-large-fresh` | 3 nodes, 1 joins, 1 removal, 1 change of leader |  | 3,191,664 |
| `Nodes-large-two-joins` | 2 nodes, 1 joins, 1 joins with an ID that was removed, 1 removal, 1 change of leader |  | 697,287 |

† From before the review of PR #77. Neither its changes nor `HeardFirst`, which is off here, affect these.

On two cores, the small ones took about 3 minutes together, and the large ones up to 20 minutes each. A configuration that must fail stops at the first fault, so its number of states says nothing.

## Nodes

A **machine** is one data directory. Two machines can have the same node ID, which is how a node joins again while the removed one still runs.

| Step | In the code |
|---|---|
| `Admit` | `admit`, and `JoinNode` in `nodes.Store.Apply`. The node that is asked checks what it knows itself, which can be old. |
| `Answer`, `NoAnswer` | `Join` gets the answer and writes its roster, or never gets it |
| `Attend` | `attend`, and `takeIn` up to the `fence`, which it writes only if there is something to change |
| `CheckAttend` | `takeIn`: the second look at the roster (`partOf`), after the `fence` |
| `Add` | `takeIn`: `AddNonvoter`, or `AddVoter` for a node that has caught up |
| `Want`, `WantOrphan`, `Gone` | Someone asks for a removal until the API no longer lists the node |
| `Remove` | `removeAsLeader`, and `removeOther` up to the `fence`, with the `Barrier` and `checkRemoval` |
| `CheckRemove` | `removeOther` from there up to the second look at the term, with `checkRemoval` and `checkQuorumWithout` |
| `HandOver` | `removeAsLeader` and `handOverToLeave`, for the leader itself: the `Barrier`, `checkQuorumWithout` and `LeadershipTransfer` |
| `Drop` | `dropServer` |
| `Strike` | `RemoveNode`, with `commitWith` and `proposeAsLeader` |
| `GiveUp` | Any of these when the node does not lead any more |
| `Accepts`, `Learn` | `Roster.Has` in `internal/link`, and `nodesChanged` |
| `Replicate`, `Commit`, `Elect`, `StepDown` | `hashicorp/raft`. For `Replicate`, `guard` decides what a node gets |
| `Stop`: `Crash`, `Lose` | A node stops, for a while or for good |

| Rule | Says |
|---|---|
| `RemovedNeverVotes`, `OldNumberStaysOut` | Raft has a node, with or without a vote, only while the roster has it with that number |
| `QuorumStays` | After a removal, the voters that the leader reached are enough to make changes |
| `TokensWorkOnce`, `NumbersDiffer` | A join token lets in one node, and no two get the same number |
| `RemovalEnds`, `JoinEnds` | What was interrupted can be finished or asked for again |
| `LeaderReturns` | The cluster gets a leader again, unless too many voters are lost for good |
| `NeverHopeless` | Where no node is lost for good, the three rules above have no excuse. They have one only if the newest log that is left has too few living voters |
| `OneHistory` | Nodes agree on what is committed, so the picture of Raft is sound |

The constants `Lock`, `GuardRaft`, `GuardRoster`, `Unlisted`, `CutFirst` and `VoteLast` switch rules on and off. The code has them all. `Enough` is the exception of `VoteLast`, and is part of it.

**Left out:** what is in a token and when it expires, certificates, a node that moves to another address, snapshots, full disks (such a node is like one that does not run, and a leader that hands over is like one that loses its place), and `CreateJoinToken`, which is a change like any other. A removed machine never stops, which is worse than what happens. A change that would be refused when it is applied is not in the log at all, because it alters nothing. Two leaders that are both to go could pass the lead on for ever, so `Handovers` limits that. `Admit` waits until nobody asks for the removal of that ID any more. In the code, `RemoveNode` asks again for up to 20 seconds, and a node can join again with that ID meanwhile. It keeps the number of the node that it was asked to remove, and refuses to remove another one.

**Not promised:** a node that gets a vote and is then lost for good can leave too few voters, as any lost voter can. With one or two nodes that stops all changes. `VoteLast` helps only while the others are enough: if one of them stops while the entry with the vote is under way, and the leader is then lost for good, the cluster can be stuck. `Nodes-limit-vote-crash` is that case. It takes two failures at once, in the moment between a vote and its commit. Waiting for the stopped node instead would keep a cluster from replacing a dead node, so this is accepted. The way out is `cadastre restore`.

## Formats

There are two versions. Version 1 knows format 1, and version 2 knows both. Joining, `attend` and removal are those of `Nodes.tla`, in fewer steps. Of [the repairs there](#what-it-found) they have three:

- `GuardRaft`: `Attend` and `Drop` check and write in one step, and only when the last change of Raft's servers is committed.
- `GuardRoster`: `Strike` takes a node off the roster only while Raft does not have it, also in one step.
- `Unlisted`: `Drop` does not ask whether the roster has the node.

They leave out two. `Replicate` still sends to a node the entry that drops it, so there is no `CutFirst`. Nothing holds back the entry with a node's own vote, so there is no `VoteLast`. The rules below about what a node can read hold without them. Whether a leader can still be elected after a join or a removal is checked only in `Nodes.tla`.

| Step | In ADR 0022 | In the code |
|---|---|---|
| `Announce` | A node says what it can read, with its number, also late | `attend` and `hearVersion`, or `sayVersion` for the leader itself, and `hear` in `nodes.Store.Apply`. The code also counts a version that reads the same formats, which changes nothing here |
| `StartFormat` | The entry that starts format 2, decided at its place in the log | `considerStart`, and `startFormat` in `nodes.Store.Apply` |
| `Write` | The first entry in the new format, which any node can make | `newProposal`, and `extensionsFor` |
| `Connected`, `Needs` | Who talks Raft with whom, and what a disk needs | `UseFormats` in `internal/link`, and `need` in the store, which comes before the entry. The model has both in one step |
| `Boot`, `Refuse` | A version starts, or is refused by its own disk or by the leader | `useFormats`, and `attend` |
| `Stop`, `Upgrade`, `GoBack` | What Joe does | |
| `Admit`, `Answer`, `Attend`, `Drop`, `Strike` | Joining and leaving | As for `Nodes` |

| Rule | Says |
|---|---|
| `NothingUnreadable`, `DiskIsReadable` | No node gets an entry that it cannot read, or runs on a disk that has one |
| `StartsOnce` | The format starts once |
| `AllCanRead` | When it is in use, every node on the roster has said that it can read it |
| `NobodyLeftBehind`, `GoingBackWorks` | A node that went back before the start becomes ready, and then no start leaves it behind |
| `Starts` | The format starts once every node is upgraded and runs. That an upgrade in progress gets there is up to Joe, and not checked |

`ReadyOnceSaid` and `NumberCounts` switch off what ADR 0022 says about when a node is ready and which of its messages count. `Formats-broken-ready` and `Formats-broken-number` show that each is needed. `HeardFirst` switches on an option that the ADR rejects, to refuse Raft to a node until the cluster knows its version. `Formats-broken-back` and `Formats-broken-start` show that a cluster of two then gets stuck.

**Left out:** the snapshot before the start, the wait of 10 minutes, a disk that is put back to an earlier time, a node that joins again with the same ID, and formats after the second. So no version is ever too new, only too old. **No configuration checks that a format still starts after a join or a removal.** `Starts` is checked only where no node joins or leaves. With joins and removals, only the rules that nothing may break are checked.

## What is assumed of hashicorp/raft

Both models take the log and the election as given. A leader sends its whole log at once, an election is one step, and at most one node leads. Each assumption was checked in the source of version 1.8.0. `raft_library_test.go` and `guard_test.go` in `internal/cluster` test those that the repairs rest on, marked with ✓. **Check the others again when that version changes.**

| Assumption | Where |
|---|---|
| A change of the servers counts from when a node has it in its log, not from when it is committed. `GetConfiguration` returns that one too. If the entry is replaced, the change is undone. ✓ | `appendConfigurationEntry`, `appendEntries`, `getLatestConfiguration` |
| A leader takes such a change only once the last one is committed, and something in its own term is. So at most one is open. ✓ | `configurationChangeChIfStable` |
| `prevIndex` 0 means that nothing is compared. `GetConfiguration` and `Stats` do not give the index to pass: it is always 0. The future of a change of the servers does. ✓ | `nextConfiguration`, `GetConfiguration`, `Stats` |
| `AddVoter` and `AddNonvoter` for an ID that is there replace the address. `AddNonvoter` keeps a vote. `AddVoter` for the leader itself writes the same servers again, and it goes on leading. ✓ | `nextConfiguration` |
| What a leader waits for fails when it loses its place, and can still be committed later. What it has not handed to Raft yet does not notice: the calls work again if the same node leads again. Nothing in the API is tied to a term. | `runLeader`, `ApplyLog`, `requestConfigChange` |
| A node that believes it leads without being the leader can commit nothing, and gives up when it does not reach more than half of the voters. So a second leader needs no step of its own. | `checkLeaderLease`, `appendEntries` |
| More than half of the voters in a node's own latest list elect it. They refuse a node that is not in theirs or has no vote there, and one with an older log. A node with an empty list votes for anyone. One without a vote in its own list does not stand for election. | `electSelf`, `requestVote`, `runFollower` |
| A leader that removes a node also tries to send it the entry that does so. Without `CutFirst`, that node can be the only other one that gets it. ✓ | `startStopReplication`, `replicateTo` |
| A new leader first commits an empty entry. What `Barrier`, `Apply` or a change of the servers returned after is applied here. ✓ | `runLeader`, `runFSM` |
| A node that cannot store entries refuses them without `NoRetryBackoff`, and one that lacks earlier ones refuses with it. ✓ | `appendEntries` |
| After a refusal, Raft reads no more answers of a pipeline, which then blocks for ever if two more requests are under way. `guard` ends the pipeline at a refusal, so a node whose disk was full gets the log again. ✓ | `pipelineDecode`, `netPipeline` |
| `LeadershipTransfer` picks the voter with the most of the log. The leader takes no changes meanwhile, and goes on leading if it fails. If nothing was written since a voter died, that one can be picked, again and again, until something is. The `Barrier` in `removeAsLeader` writes something, so `HandOver` goes only to a node that can be reached. | `pickServer`, `leaderLoop` |

## What it found

These are orders of steps that broke the rules in an earlier version of `nodes.go`, or that would. The code now has a repair for each, and each configuration takes one out to show what it is for. `internal/cluster/orders_test.go` forces the same orders on real nodes, except for the last two lines of the table: another test has the first of them, and the code never had the second.

The first four need **a leader that loses its place and gets it back while one of its removals or attendances is between two steps**. Its checks are then from before another leader's changes, and nothing notices. The next two need **a leader that stops leading just after it wrote a removal**, when only the removed node has got it. `Nodes-broken-vote` needs **a leader that is lost for good just after it gave a node its vote**.

| Configuration | What happens |
|---|---|
| `Nodes-broken-attend` | `takeIn` adds a node to Raft that was removed after the check |
| `Nodes-broken-voter` | A removal takes a node off the roster although Raft has it again, as a voter |
| `Nodes-broken-quorum` | A removal goes on after another one, and too few voters are left |
| `Nodes-broken-strike` | With `GuardRaft` alone, an old removal still takes a node off the roster that has joined again |
| `Nodes-broken-last-word` | Only the removed node has the entry that removes it. It refuses its vote to the others, whose logs are older, and does not stand for election. Without its vote, two of four nodes are too few once the leader is lost for good |
| `Nodes-large-broken-behind` | The same with three nodes, all of them alive. One was stopped while another one got its vote. It refuses its vote to that one, because it does not know of it yet. The removed node refuses its own to the one that is behind. `Nodes-large-control-behind` is the same with `CutFirst`, and passes |
| `Nodes-broken-vote` | Only the node that gets a vote has the entry with it. The others refuse it their votes, because they do not know of its vote, and it refuses them its own, because their logs are older. Two of three nodes are alive and can never elect a leader |
| `Nodes-large-broken-unlisted` | A node that only Raft has can never be removed (`TestNodeThatIsOnlyInRaftCanBeRemoved`) |
| `Nodes-broken-enough` | `VoteLast` without its exception: a node that joins one that is alone never gets its vote. No version of the code did this |

The repairs:

- **`GuardRaft`** (`fence`): before its checks, a removal or attendance writes Raft's servers once more, unchanged, with `AddVoter` for the leader itself. It passes the index of that entry as `prevIndex` to the change that follows. Any other change in between has then moved the index, and Raft refuses.
- **`GuardRoster`** (`nodes.Change.Term`): the entry that takes a node off the roster has the term of the checks. Applying it does nothing if the entry's own term in the log is another one.
- **`Unlisted`** (`checkRemoval`): a node that only Raft has can be removed.
- **`CutFirst`** (`guard`): the leader never sends a node the entry that takes it out of Raft.
- **`VoteLast`** (`guard`): the leader does not send a node the entry with its vote until that is committed, as long as it reaches enough of the others to commit it. So those know of the vote first.

The last two look at each request that Raft sends, and at the last two lists of servers in the log. Only the latest can be uncommitted, so the one before says who had a vote. This depends on the log and not on what the leader is doing, so it also holds for one that lost its place and leads again, or was restarted. A node counts as reached until it has not answered for a second, also at the start of a term. One that cannot store what it is sent does not count: at once if its disk is full, and if it hangs after two seconds, or up to about 12 if a request was already under way in a pipeline.
