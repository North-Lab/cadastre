------------------------------ MODULE Formats ------------------------------
(* How a cluster starts a new format while its nodes are upgraded one at a
   time: ADR 0022. README.md says what is left out and what is assumed.

   There are two versions of Cadastre. Version 1 reads and writes format 1.
   Version 2 reads both, and writes the one that the cluster uses. A node counts how
   often its version changed, and says that number with the format that it can read, so
   that an old message is known as one. Even numbers are version 1 and odd ones 2. Joining and
   leaving are those of Nodes.tla with its guards, in fewer steps. *)
EXTENDS Integers, FiniteSets, TLC

CONSTANTS
    Start,      \* how many nodes form the cluster at first, all of version 1
    Fresh,      \* how many more can join, of either version
    Voting,     \* how many of the first nodes vote; the others have joined only
    Removals,
    Crashes,    \* how often a node stops, which it also does for an upgrade
    Backs,      \* how often a node goes back to version 1
    Changes,    \* how often a leader loses its place without a reason
    WaitForJoined, \* a start counts the nodes that have joined and not started yet
    CheckInLog,    \* whether all can read a format is decided where its start is in the log
    CutOff,        \* a node talks Raft only with nodes that can read all of its log
    ReadyOnceSaid, \* a node is ready only once what it can read now is committed
    HeardFirst,    \* who gets nothing over Raft until the cluster knows its version: "nobody", those
                   \* that went "back", or all that "changed"
    NumberCounts   \* what a node says has no effect once a later number of it is there

Nodes == 1..(Start + Fresh)

VARIABLES
    log,       \* what the whole log of a node adds up to, committed or not
    known,     \* what the part adds up to that the node knows is committed
    turn,      \* how often a node's version changed
    stage,     \* "out", "asked", "joined", "ready", or "refused" for a version that may not start
    up,
    leader, settled, term,
    left

vars == <<log, known, turn, stage, up, leader, settled, term, left>>

Majority(some, all) == 2 * Cardinality(some) > Cardinality(all)

VersionAt(t) == IF t % 2 = 0 THEN 1 ELSE 2
version == [n \in Nodes |-> VersionAt(turn[n])]

(* roster: who belongs to the cluster. raft: whom Raft counts. said: the last number that
   each node said, or -1. format: the one that the cluster uses. highest: the
   newest format of any entry. starts: how often format 2 has started. *)
Empty == [roster |-> {}, raft |-> {}, raftAt |-> 0, said |-> [n \in Nodes |-> -1],
          format |-> 1, highest |-> 1, starts |-> 0, length |-> 0]
First == [Empty EXCEPT !.roster = 1..Start, !.raft = 1..Voting, !.raftAt = 1,
                       !.said = [n \in Nodes |-> IF n <= Start THEN 0 ELSE -1], !.length = 1]

State(l) == [f \in DOMAIN Empty |-> l[f]]
InTerm(state, t) == [f \in DOMAIN Empty \cup {"last"} |-> IF f = "last" THEN t ELSE state[f]]
Learn(old, new) == IF new.length > old.length THEN new ELSE old
Newer(a, b) == a.last > b.last \/ (a.last = b.last /\ a.length >= b.length)

Init ==
    /\ log = [n \in Nodes |-> IF n <= Voting THEN InTerm(First, 1) ELSE InTerm(Empty, 0)]
    /\ known = [n \in Nodes |-> IF n <= Voting THEN First ELSE Empty]
    /\ turn = [n \in Nodes |-> 0]
    /\ stage = [n \in Nodes |-> IF n <= Voting THEN "ready" ELSE IF n <= Start THEN "joined" ELSE "out"]
    /\ up = [n \in Nodes |-> n <= Voting]
    /\ leader = 1 /\ settled = TRUE /\ term = 1
    /\ left = [removals |-> Removals, crashes |-> Crashes, backs |-> Backs, changes |-> Changes]

-----------------------------------------------------------------------------
\* The oldest format that reads all that a node has on its disk. An entry in a new format
\* can be there before the node knows that the format has started.
Needs(n) == IF known[n].format > log[n].highest THEN known[n].format ELSE log[n].highest
Unheard(a, b) ==
    /\ \/ HeardFirst = "changed" /\ turn[b] > 0
       \/ HeardFirst = "back" /\ turn[b] > 0 /\ version[b] = 1
    /\ known[a].said[b] # turn[b]
Connected(a, b) ==
    a = b \/ (/\ up[a] /\ up[b] /\ ~Unheard(a, b) /\ ~Unheard(b, a)
              /\ CutOff => version[a] >= Needs(b) /\ version[b] >= Needs(a))

Leads(l) == leader = l /\ settled
Current(l) == Leads(l) /\ known[l].length = log[l].length
Append(l, state) == log' = [log EXCEPT ![l] = InTerm([state EXCEPT !.length = @ + 1], term)]

\* A version that meets the start of a format that it cannot read stops.
AfterLearning(n, state, now) == IF state.format > version[n] THEN "refused" ELSE now

HasSaid(state, n) == ReadyOnceSaid => state.said[n] = turn[n]

Replicate(l, n) ==
    /\ leader = l /\ n # l /\ n \in log[l].raft \cup known[l].raft /\ Connected(l, n) /\ stage[n] # "refused"
    /\ LET heard == Learn(known[n], known[l])
           \* A node is ready once what it can read now is committed.
           now == AfterLearning(n, heard,
                    IF settled /\ stage[n] = "joined" /\ HasSaid(heard, n) THEN "ready" ELSE stage[n])
       IN  /\ log[n] # log[l] \/ heard # known[n] \/ now # stage[n]
           /\ log' = [log EXCEPT ![n] = log[l]]
           /\ known' = [known EXCEPT ![n] = heard]
           /\ stage' = [stage EXCEPT ![n] = now]
           /\ up' = [up EXCEPT ![n] = now # "refused"]
    /\ UNCHANGED <<turn, leader, settled, term, left>>

Commit(l) ==
    /\ leader = l
    /\ ~settled \/ known[l].length < log[l].length
    /\ Majority({n \in log[l].raft : log[n] = log[l]}, log[l].raft)
    /\ LET heard == Learn(known[l], State(log[l]))
           now == AfterLearning(l, heard, IF HasSaid(heard, l) THEN "ready" ELSE stage[l])
       IN  /\ known' = [known EXCEPT ![l] = heard]
           /\ stage' = [stage EXCEPT ![l] = now]
           /\ up' = [up EXCEPT ![l] = now # "refused"]
           /\ leader' = IF now = "refused" THEN 0 ELSE l
           /\ settled' = (now # "refused")
    /\ UNCHANGED <<log, turn, term, left>>

CanWin(n) ==
    /\ up[n] /\ n \in log[n].raft
    /\ Majority({v \in log[n].raft : v = n \/ (Connected(n, v) /\ Newer(log[n], log[v])
                                               /\ (log[v].length = 0 \/ n \in log[v].raft))}, log[n].raft)
Elect(n) ==
    /\ leader = 0 /\ CanWin(n)
    /\ leader' = n /\ settled' = FALSE /\ term' = term + 1
    /\ log' = [log EXCEPT ![n] = InTerm(State(log[n]), term + 1)]
    /\ UNCHANGED <<known, turn, stage, up, left>>

CutLeader(l) == leader = l /\ ~Majority({n \in log[l].raft : Connected(l, n)}, log[l].raft)
StepDown(l) ==
    /\ leader = l
    /\ \/ CutLeader(l) /\ left' = left
       \/ left.changes > 0 /\ left' = [left EXCEPT !.changes = @ - 1]
    /\ leader' = 0 /\ settled' = FALSE
    /\ UNCHANGED <<log, known, turn, stage, up, term>>

Stop(n) ==
    /\ up[n] /\ left.crashes > 0 /\ left' = [left EXCEPT !.crashes = @ - 1]
    /\ up' = [up EXCEPT ![n] = FALSE]
    /\ stage' = [stage EXCEPT ![n] = "joined"]
    /\ IF leader = n THEN leader' = 0 /\ settled' = FALSE ELSE UNCHANGED <<leader, settled>>
    /\ UNCHANGED <<log, known, turn, term>>

\* A version that cannot read what is on the disk refuses to start.
Boot(n) ==
    /\ ~up[n] /\ stage[n] = "joined"
    /\ IF Needs(n) > version[n]
       THEN stage' = [stage EXCEPT ![n] = "refused"] /\ UNCHANGED up
       ELSE up' = [up EXCEPT ![n] = TRUE] /\ UNCHANGED stage
    /\ UNCHANGED <<log, known, turn, leader, settled, term, left>>

\* A node that asks to take part hears it if the cluster uses a format that it cannot
\* read. This request is one that every version understands.
Refuse(n) ==
    /\ up[n] /\ stage[n] = "joined" /\ Leads(leader) /\ n # leader
    /\ known[leader].format > version[n]
    /\ stage' = [stage EXCEPT ![n] = "refused"] /\ up' = [up EXCEPT ![n] = FALSE]
    /\ UNCHANGED <<log, known, turn, leader, settled, term, left>>

Upgrade(n) ==
    /\ ~up[n] /\ version[n] = 1
    /\ turn' = [turn EXCEPT ![n] = @ + 1]
    /\ stage' = [stage EXCEPT ![n] = IF @ = "refused" THEN "joined" ELSE @]
    /\ UNCHANGED <<log, known, up, leader, settled, term, left>>

GoBack(n) ==
    /\ ~up[n] /\ version[n] = 2 /\ stage[n] = "joined"
    /\ left.backs > 0 /\ left' = [left EXCEPT !.backs = @ - 1]
    /\ turn' = [turn EXCEPT ![n] = @ + 1]
    /\ UNCHANGED <<log, known, stage, up, leader, settled, term>>

-----------------------------------------------------------------------------
\* Each node says what it can read when it starts, and the leader writes it, also for
\* itself. What a node said before it stopped can still arrive. Applying the entry refuses
\* an older number, and a version that cannot read the format in use.
Announce(l, n) ==
    /\ Current(l) /\ n \in known[l].roster
    /\ \E t \in IF NumberCounts THEN (known[l].said[n] + 1)..turn[n] ELSE (0..turn[n]) \ {known[l].said[n]} :
        /\ t = turn[n] => up[n]
        /\ VersionAt(t) >= known[l].format
        /\ Append(l, [State(log[l]) EXCEPT !.said[n] = t])
    /\ UNCHANGED <<known, turn, stage, up, leader, settled, term, left>>

\* Who has to be able to read a format before it starts.
Counted(state) == IF WaitForJoined THEN state.roster ELSE state.raft
AllRead(state) == \A n \in Counted(state) : VersionAt(state.said[n]) = 2

\* The entry with which a format starts can be read by every version. It takes effect only
\* if all can read the new format at that place in the log. The leader looks at what it knows.
StartFormat(l) ==
    /\ leader = l /\ stage[l] = "ready" /\ version[l] = 2
    /\ known[l].format = 1 /\ AllRead(known[l])
    /\ IF CheckInLog THEN log[l].format = 1 /\ AllRead(log[l]) ELSE log[l].starts < 2
    /\ Append(l, [State(log[l]) EXCEPT !.format = 2, !.starts = @ + 1])
    /\ UNCHANGED <<known, turn, stage, up, leader, settled, term, left>>

\* A change to anything else, from any node, in the format that this node knows of. One is
\* enough to see who gets it.
Write(n) ==
    /\ up[n] /\ stage[n] = "ready" /\ leader # 0 /\ Connected(n, leader)
    /\ known[n].format > log[leader].highest
    /\ version[leader] >= known[n].format
    /\ Append(leader, [State(log[leader]) EXCEPT !.highest = known[n].format])
    /\ UNCHANGED <<known, turn, stage, up, leader, settled, term, left>>

\* The leader's log decides whether the version of a new node is new enough.
Admit(n, v) ==
    /\ leader # 0 /\ stage[leader] = "ready" /\ stage[n] = "out"
    /\ v >= log[leader].format
    /\ Append(leader, [State(log[leader]) EXCEPT !.roster = @ \cup {n}, !.said[n] = v - 1])
    /\ stage' = [stage EXCEPT ![n] = "asked"]
    /\ turn' = [turn EXCEPT ![n] = v - 1]
    /\ UNCHANGED <<known, up, leader, settled, term, left>>

\* The node starts later. An entry that was lost leaves it out.
Answer(n) ==
    /\ stage[n] = "asked" /\ Current(leader)
    /\ stage' = [stage EXCEPT ![n] = IF n \in known[leader].roster THEN "joined" ELSE "out"]
    /\ UNCHANGED <<log, known, turn, up, leader, settled, term, left>>

Stable(l) == Leads(l) /\ log[l].raftAt <= known[l].length

Attend(l, n) ==
    /\ Stable(l) /\ Current(l) /\ n \in known[l].roster \ log[l].raft
    /\ up[n] /\ stage[n] = "joined" /\ version[n] >= known[l].format
    /\ known[l].said[n] = turn[n]
    /\ Append(l, [State(log[l]) EXCEPT !.raft = @ \cup {n}, !.raftAt = log[l].length + 1])
    /\ UNCHANGED <<known, turn, stage, up, leader, settled, term, left>>

Drop(l, n) ==
    /\ Stable(l) /\ Current(l) /\ n # l /\ n \in log[l].raft
    /\ left.removals > 0 /\ left' = [left EXCEPT !.removals = @ - 1]
    /\ LET others == log[l].raft \ {n} IN Majority({v \in others : Connected(l, v)}, others)
    /\ Append(l, [State(log[l]) EXCEPT !.raft = @ \ {n}, !.raftAt = log[l].length + 1])
    /\ UNCHANGED <<known, turn, stage, up, leader, settled, term>>

\* Also for a node that has only joined. Without a limit, one that has no answer yet could
\* be removed and join again for ever. Drop has counted the others, except those that were
\* never in Raft: removing one of them is free.
Strike(l, n) ==
    /\ Current(l) /\ n # l /\ n \in log[l].roster \ log[l].raft
    /\ Removals > 0
    /\ IF stage[n] = "asked"
       THEN left.removals > 0 /\ left' = [left EXCEPT !.removals = @ - 1]
       ELSE left' = left
    /\ Append(l, [State(log[l]) EXCEPT !.roster = @ \ {n}, !.said[n] = -1])
    /\ UNCHANGED <<known, turn, stage, up, leader, settled, term>>

Next ==
    \/ \E l, n \in Nodes : Replicate(l, n) \/ Announce(l, n) \/ Attend(l, n) \/ Drop(l, n) \/ Strike(l, n)
    \/ \E n \in Nodes : \/ Commit(n) \/ Elect(n) \/ StepDown(n) \/ Stop(n) \/ Boot(n) \/ Refuse(n)
                        \/ Upgrade(n) \/ GoBack(n) \/ StartFormat(n) \/ Write(n) \/ Answer(n)
    \/ \E n \in Nodes, v \in 1..2 : Admit(n, v)

Spec == Init /\ [][Next]_vars

(* Upgrade is not fair, because it is up to Joe. Starts is about what follows once he has
   upgraded every node, and nothing checks that an upgrade in progress gets there. *)
Fair ==
    /\ \A n \in Nodes :
        /\ WF_vars(\E l \in Nodes : Replicate(l, n)) /\ WF_vars(Boot(n)) /\ WF_vars(Refuse(n))
        /\ WF_vars(\E l \in Nodes : Announce(l, n)) /\ WF_vars(\E l \in Nodes : Attend(l, n))
        /\ WF_vars(Answer(n))
    /\ WF_vars(\E n \in Nodes : Commit(n)) /\ WF_vars(\E n \in Nodes : Elect(n))
    /\ WF_vars(\E n \in Nodes : CutLeader(n) /\ StepDown(n)) /\ WF_vars(\E n \in Nodes : StartFormat(n))
FairSpec == Spec /\ Fair

-----------------------------------------------------------------------------
TypeOK == \A n \in Nodes : stage[n] \in {"out", "asked", "joined", "ready", "refused"}

OneHistory == \A a, b \in Nodes : known[a].length = known[b].length => known[a] = known[b]

Format == IF \E n \in Nodes : known[n].format = 2 THEN 2 ELSE 1

\* No node gets an entry that its version cannot read.
NothingUnreadable ==
    [][\A n \in Nodes : log'[n].highest > log[n].highest => version[n] >= log'[n].highest]_vars

\* Nor does one run on a disk that has one.
DiskIsReadable == \A n \in Nodes : up[n] => log[n].highest <= version[n]

StartsOnce == \A n \in Nodes : log[n].starts <= 1

\* When a format is in use, everyone who belongs to the cluster said that they can read it.
AllCanRead == \A n \in Nodes : known[n].format = 2 => \A m \in known[n].roster : VersionAt(known[n].said[m]) = 2

\* A node that is ready stays so: no start leaves one behind that has gone back.
NobodyLeftBehind ==
    \A n, m \in Nodes : stage[n] = "ready" /\ known[m].format = 2 /\ n \in known[m].roster => version[n] = 2

\* A node of either version gets ready unless the format has started, or it was removed.
GoingBackWorks ==
    \A n \in Nodes : (up[n] /\ stage[n] = "joined") ~>
        (stage[n] = "ready" \/ ~up[n] \/ Format = 2 \/ \E m \in Nodes : known[m].length > 1 /\ n \notin known[m].roster)

\* The format starts once every node is upgraded and runs.
Starts ==
    (\A n \in Nodes : stage[n] # "out" => version[n] = 2 /\ up[n]) ~>
        (Format = 2 \/ \E n \in Nodes : stage[n] # "out" /\ (version[n] = 1 \/ ~up[n]))
=============================================================================
