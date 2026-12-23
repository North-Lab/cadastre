------------------------------- MODULE Nodes -------------------------------
(* How nodes join and leave a cluster: internal/cluster/nodes.go and ADR 0019.
   README.md says what each action stands for in the code, what is left out, and
   what is assumed of hashicorp/raft.

   A machine is one data directory. Several machines can have the same node ID,
   which is how a node joins again while the removed one still runs. A removed
   machine never stops here, which is worse than what the code does. *)
EXTENDS Integers, FiniteSets, TLC

CONSTANTS
    Start,       \* how many machines form the cluster at first
    Fresh,       \* how many more can join with an ID of their own
    Again,       \* how many more can join with the ID of machine Start
    Dead,        \* how many of the first machines are lost from the start, the last ones
    Tokens,      \* how many join tokens there are
    Removals,    \* how often someone asks to remove a node that could stay
    Crashes,     \* how often a node stops, and starts again later
    Losses,      \* how often a node stops for good
    Changes,     \* how often a leader loses its place without a reason
    Handovers,   \* how often a leader that is to go lets another one lead
    Lock,        \* the leader does one removal or attendance at a time
    GuardRaft,   \* it changes Raft's servers only if nobody else has since its checks
    GuardRoster, \* it takes a node off the roster only in the term of its checks
    Unlisted,    \* a node that only Raft has can be removed
    CutFirst,    \* a node never gets the entry that takes it out of Raft
    VoteLast,    \* a node gets the entry with its own vote after those who are enough without it
    Enough       \* that waits only while the others are enough

Machines == 1..(Start + Fresh + Again)
Ids == 1..(Start + Fresh)
IdOf(m) == IF m \in Ids THEN m ELSE Start

VARIABLES
    log,       \* what the whole log of a machine adds up to, committed or not
    known,     \* what the part adds up to that the machine knows is committed
    number,    \* the number in a machine's certificate, 0 without one
    stage,     \* how far a machine is
    up,
    leader,    \* the one machine that leads, or 0
    settled,   \* whether the leader has committed something in its term
    term,
    asks,      \* joins without an answer yet
    works,     \* removals and attendances that a leader has begun
    wanted,    \* the IDs that someone wants removed
    left       \* how much more may go wrong or be asked for

vars == <<log, known, number, stage, up, leader, settled, term, asks, works, wanted, left>>

None == [at |-> 0, votes |-> FALSE]

Voters(conf) == {i \in Ids : conf[i].votes}
Majority(some, all) == 2 * Cardinality(some) > Cardinality(all)
Listed(state) == {i \in Ids : state.roster[i] # 0}

-----------------------------------------------------------------------------
(* What a log adds up to. Its last entry is from the term `last`, which can be
   the empty entry with which a term begins. *)

Empty == [conf |-> [i \in Ids |-> None], confAt |-> 0, roster |-> [i \in Ids |-> 0],
          revision |-> 0, tokens |-> {}, length |-> 0]

First == [conf |-> [i \in Ids |-> IF i <= Start THEN [at |-> i, votes |-> TRUE] ELSE None],
          confAt |-> 1, roster |-> [i \in Ids |-> IF i <= Start THEN i ELSE 0],
          revision |-> Start, tokens |-> 1..Tokens, length |-> 1]

State(l) == [f \in DOMAIN Empty |-> l[f]]
InTerm(state, t) == [f \in DOMAIN Empty \cup {"last"} |-> IF f = "last" THEN t ELSE state[f]]

WithConf(state, conf) ==
    [state EXCEPT !.conf = conf, !.confAt = state.length + 1, !.length = state.length + 1]

\* nodes.Store.Apply for JoinNode and RemoveNode. A change that it would refuse alters
\* nothing, so it is left out of the log here.
JoinWorks(state, i, token) == token \in state.tokens /\ state.roster[i] = 0
WithJoin(state, i, token) ==
    [state EXCEPT !.length = @ + 1, !.tokens = @ \ {token},
                  !.revision = @ + 1, !.roster[i] = state.revision + 1]

RemovalWorks(state, i) == state.roster[i] # 0 /\ Cardinality(Listed(state)) > 1
WithoutNode(state, i) == [state EXCEPT !.length = @ + 1, !.revision = @ + 1, !.roster[i] = 0]

\* A machine keeps the latest roster that it ever heard of (nodesChanged).
Learn(old, new) ==
    IF new.length <= old.length THEN old
    ELSE IF new.revision >= old.revision THEN new
    ELSE [new EXCEPT !.revision = old.revision, !.roster = old.roster]

Newer(a, b) == a.last > b.last \/ (a.last = b.last /\ a.length >= b.length)

-----------------------------------------------------------------------------
(* Who talks to whom: Roster.Has in internal/link. *)

Accepts(a, b) ==
    /\ number[b] # 0
    /\ known[a].roster[IdOf(b)] = number[b] \/ number[b] > known[a].revision
Connected(a, b) == a = b \/ (up[a] /\ up[b] /\ Accepts(a, b) /\ Accepts(b, a))

Init ==
    /\ log = [m \in Machines |-> InTerm(IF m <= Start THEN First ELSE Empty, IF m <= Start THEN 1 ELSE 0)]
    /\ known = [m \in Machines |-> IF m <= Start THEN First ELSE Empty]
    /\ number = [m \in Machines |-> IF m <= Start THEN m ELSE 0]
    /\ stage = [m \in Machines |-> IF m <= Start THEN IF m > Start - Dead THEN "lost" ELSE "ready" ELSE "out"]
    /\ up = [m \in Machines |-> stage[m] # "lost"]
    /\ leader = 1 /\ settled = TRUE /\ term = 1
    /\ asks = {} /\ works = {} /\ wanted = {}
    /\ left = [removals |-> Removals, crashes |-> Crashes, losses |-> Losses, changes |-> Changes,
                handovers |-> Handovers]

-----------------------------------------------------------------------------
(* Raft, as an abstraction. *)

Leads(l) == leader = l /\ settled
\* Raft takes a change of its servers only once the last one is committed, and
\* something in this term is.
Stable(l) == Leads(l) /\ log[l].confAt <= known[l].length

Append(l, state) == log' = [log EXCEPT ![l] = InTerm(state, term)]

\* What a leader waits for has failed once it lost its place. What it had not begun to
\* wait for goes on, and finds out at its next step.
Waits(w) == w.step \in {"fencing", "dropping", "striking", "adding"}
Deposed(l) == works' = {w \in works : ~(w.at = l /\ Waits(w))}

\* Raft sends the entry that takes a node out also to that node.
BeingDropped(l, m) ==
    \E w \in works : w.at = l /\ w.step = "dropping" /\ known[l].conf[w.id].at = m

\* The vote of a node is not committed yet, and can be without that node. If it got the entry
\* first and the leader were lost, those without the entry would refuse it their votes, and
\* it would refuse them its own.
TooEarly(l, m) ==
    LET i == IdOf(m)
        vote == [at |-> m, votes |-> TRUE]
        voters == Voters(log[l].conf)
    IN  /\ log[l].conf[i] = vote /\ known[l].conf[i] # vote
        /\ Enough => Majority({v \in voters \ {i} : Connected(l, log[l].conf[v].at)}, voters)

Replicate(l, m) ==
    /\ leader = l /\ m # l /\ Connected(l, m) /\ (VoteLast => ~TooEarly(l, m))
    /\ (\E i \in Ids : log[l].conf[i].at = m) \/ (~CutFirst /\ BeingDropped(l, m))
    /\ LET heard == Learn(known[m], known[l])
           now == IF ~settled \/ stage[m] \notin {"joined", "caught"} THEN stage[m]
                  ELSE IF log[l].conf[IdOf(m)] = [at |-> m, votes |-> TRUE] THEN "ready" ELSE "caught"
       IN  /\ log[m] # log[l] \/ heard # known[m] \/ now # stage[m]
           /\ log' = [log EXCEPT ![m] = log[l]]
           /\ known' = [known EXCEPT ![m] = heard]
           /\ stage' = [stage EXCEPT ![m] = now]
    /\ UNCHANGED <<number, up, leader, settled, term, asks, works, wanted, left>>

Holders(l) == {i \in Voters(log[l].conf) : log[log[l].conf[i].at] = log[l]}

Commit(l) ==
    /\ leader = l
    /\ ~settled \/ known[l].length < log[l].length
    /\ Majority(Holders(l), Voters(log[l].conf))
    /\ known' = [known EXCEPT ![l] = Learn(known[l], State(log[l]))]
    /\ settled' = TRUE
    /\ stage' = [stage EXCEPT ![l] = "ready"]
    /\ works' = {CASE w.at = l /\ w.step = "fencing" -> [w EXCEPT !.step = "check"]
                   [] w.at = l /\ w.step = "dropping" -> [w EXCEPT !.step = "strike"]
                   [] OTHER -> w : w \in {w \in works : ~(w.at = l /\ w.step \in {"striking", "adding"})}}
    /\ UNCHANGED <<log, number, up, leader, term, asks, wanted, left>>

VotesFor(m) ==
    {i \in Voters(log[m].conf) :
        LET v == log[m].conf[i].at
        IN  v = m \/ (/\ Connected(m, v) /\ Newer(log[m], log[v])
                      /\ log[v].length = 0 \/ log[v].conf[IdOf(m)].votes)}

CanWin(m) ==
    /\ up[m]
    /\ log[m].conf[IdOf(m)].votes
    /\ Majority(VotesFor(m), Voters(log[m].conf))

Elect(m) ==
    /\ leader = 0 /\ CanWin(m)
    /\ leader' = m /\ settled' = FALSE /\ term' = term + 1
    /\ log' = [log EXCEPT ![m] = InTerm(State(log[m]), term + 1)]
    /\ UNCHANGED <<known, number, stage, up, asks, works, wanted, left>>

Reachable(l) == {i \in Voters(log[l].conf) : Connected(l, log[l].conf[i].at)}

\* A leader that reaches too few others gives up its place by itself (checkLeaderLease).
CutLeader(l) == leader = l /\ ~Majority(Reachable(l), Voters(log[l].conf))
StepDown(l) ==
    /\ leader = l
    /\ \/ CutLeader(l) /\ left' = left
       \/ left.changes > 0 /\ left' = [left EXCEPT !.changes = @ - 1]
    /\ leader' = 0 /\ settled' = FALSE
    /\ Deposed(l)
    /\ UNCHANGED <<log, known, number, stage, up, term, asks, wanted>>

\* A machine whose join gets no answer has no certificate.
WithoutAnswer(m) == {a.who : a \in {a \in asks : a.via = m}}

Stop(m, then) ==
    /\ up[m] /\ number[m] # 0 /\ stage[m] # "asked"
    /\ up' = [up EXCEPT ![m] = FALSE]
    /\ works' = {w \in works : w.at # m}
    /\ asks' = {a \in asks : a.via # m}
    /\ stage' = [q \in Machines |-> IF q = m THEN then ELSE IF q \in WithoutAnswer(m) THEN "out" ELSE stage[q]]
    /\ number' = [q \in Machines |-> IF q \in WithoutAnswer(m) THEN 0 ELSE number[q]]
    /\ IF leader = m THEN leader' = 0 /\ settled' = FALSE ELSE UNCHANGED <<leader, settled>>
    /\ UNCHANGED <<log, known, term, wanted>>

Crash(m) == left.crashes > 0 /\ left' = [left EXCEPT !.crashes = @ - 1] /\ Stop(m, "joined")
Lose(m) == left.losses > 0 /\ left' = [left EXCEPT !.losses = @ - 1] /\ Stop(m, "lost")

Restart(m) ==
    /\ ~up[m] /\ stage[m] # "lost"
    /\ up' = [up EXCEPT ![m] = TRUE]
    /\ UNCHANGED <<log, known, number, stage, leader, settled, term, asks, works, wanted, left>>

-----------------------------------------------------------------------------
(* Joining: admit, then attend and takeIn without and with a vote. *)

\* The node that is asked checks what it knows itself, which can be old. The entry
\* goes to the leader's log.
Admit(n, m) ==
    LET i == IdOf(m)
        token == CHOOSE t \in known[n].tokens : \A u \in known[n].tokens : t <= u
    IN  /\ stage[m] = "out" /\ i \notin wanted
        /\ up[n] /\ stage[n] = "ready" /\ known[n].tokens # {}
        /\ log[n].conf[i].at = 0
        /\ leader # 0 /\ Connected(n, leader) /\ JoinWorks(log[leader], i, token)
        /\ Append(leader, WithJoin(State(log[leader]), i, token))
        /\ stage' = [stage EXCEPT ![m] = "asked"]
        /\ number' = [number EXCEPT ![m] = log[leader].revision + 1]
        /\ asks' = asks \cup {[who |-> m, via |-> n, term |-> term]}
        /\ UNCHANGED <<known, up, leader, settled, term, works, wanted, left>>

Answer(a) ==
    /\ known[a.via].roster[IdOf(a.who)] = number[a.who]
    /\ stage' = [stage EXCEPT ![a.who] = "joined"]
    /\ known' = [known EXCEPT ![a.who] = [Empty EXCEPT !.roster = known[a.via].roster, !.revision = known[a.via].revision]]
    /\ asks' = asks \ {a}
    /\ UNCHANGED <<log, number, up, leader, settled, term, works, wanted, left>>

\* The entry can still be committed later.
NoAnswer(a) ==
    /\ leader = 0 \/ term # a.term
    /\ stage' = [stage EXCEPT ![a.who] = "out"]
    /\ number' = [number EXCEPT ![a.who] = 0]
    /\ asks' = asks \ {a}
    /\ UNCHANGED <<log, known, up, leader, settled, term, works, wanted, left>>

Free(l) == ~Lock \/ \A w \in works : w.at # l

\* With GuardRaft, a leader first writes the servers that Raft already has once more.
\* The index of that entry is the prevIndex of the change that follows the checks.
Begin(l, w) ==
    IF GuardRaft
    THEN /\ Stable(l) /\ Append(l, WithConf(State(log[l]), log[l].conf))
         /\ works' = works \cup {[w EXCEPT !.step = "fencing", !.confAt = log[l].length + 1]}
    ELSE /\ works' = works \cup {w} /\ UNCHANGED log

Work(kind, l, id, m, votes) ==
    [kind |-> kind, at |-> l, id |-> id, who |-> m, votes |-> votes, step |-> "check",
     confAt |-> 0, term |-> term, reached |-> {}]

Same(l, w) == \A v \in works : ~(v.at = l /\ v.kind = w.kind /\ v.id = w.id)

Attend(l, m) ==
    LET i == IdOf(m)
        has == log[l].conf[i]
        work == Work("attend", l, i, m, stage[m] = "caught")
    IN  /\ Leads(l) /\ stage[l] = "ready" /\ Free(l) /\ Same(l, work)
        /\ stage[m] \in {"joined", "caught"} /\ m # l /\ Connected(l, m)
        \* Otherwise there is nothing to change.
        /\ has.at # m \/ (stage[m] = "caught" /\ ~has.votes)
        /\ Begin(l, work)
        /\ UNCHANGED <<known, number, stage, up, leader, settled, term, asks, wanted, left>>

\* The Barrier has passed, so the leader knows everything that is committed.
CheckAttend(w) ==
    /\ w.kind = "attend" /\ w.step = "check"
    /\ Leads(w.at) /\ known[w.at].length = log[w.at].length
    /\ works' = (works \ {w}) \cup
         (IF known[w.at].roster[w.id] = number[w.who] THEN {[w EXCEPT !.step = "add"]} ELSE {})
    /\ UNCHANGED <<log, known, number, stage, up, leader, settled, term, asks, wanted, left>>

Unchanged(w) == ~GuardRaft \/ log[w.at].confAt = w.confAt

Add(w) ==
    /\ w.step = "add" /\ Stable(w.at)
    /\ IF Unchanged(w)
       THEN /\ Append(w.at, WithConf(State(log[w.at]), [log[w.at].conf EXCEPT ![w.id] =
                                 [at |-> w.who, votes |-> w.votes \/ log[w.at].conf[w.id].votes]]))
            /\ works' = (works \ {w}) \cup {[w EXCEPT !.step = "adding"]}
       ELSE works' = works \ {w} /\ UNCHANGED log
    /\ UNCHANGED <<known, number, stage, up, leader, settled, term, asks, wanted, left>>

-----------------------------------------------------------------------------
(* Leaving: RemoveNode and removeAsLeader. *)

InUse(i) ==
    leader # 0 /\ (known[leader].roster[i] # 0 \/ log[leader].conf[i].at # 0)

Want(i) ==
    /\ left.removals > 0 /\ i \notin wanted
    /\ leader # 0 /\ known[leader].roster[i] # 0
    /\ Cardinality(Listed(known[leader]) \ wanted) > 1
    /\ wanted' = wanted \cup {i}
    /\ left' = [left EXCEPT !.removals = @ - 1]
    /\ UNCHANGED <<log, known, number, stage, up, leader, settled, term, asks, works>>

\* The list of nodes has one that nobody can use: its machine never got the answer, or
\* it is only in Raft.
Orphan(i) ==
    /\ Leads(leader) /\ InUse(i)
    /\ \/ known[leader].roster[i] = 0
       \/ \A m \in Machines : number[m] # known[leader].roster[i]
WantOrphan(i) ==
    /\ i \notin wanted /\ leader # 0 /\ Orphan(i)
    /\ wanted' = wanted \cup {i}
    /\ UNCHANGED <<log, known, number, stage, up, leader, settled, term, asks, works, left>>

Gone(i) ==
    /\ i \in wanted /\ leader # 0 /\ Leads(leader) /\ ~InUse(i)
    /\ known[leader].length = log[leader].length
    /\ wanted' = wanted \ {i}
    /\ UNCHANGED <<log, known, number, stage, up, leader, settled, term, asks, works, left>>

CanRemove(l, i) ==
    LET listed == known[l].roster[i] # 0
        there == listed \/ (Unlisted /\ log[l].conf[i].at # 0)
    IN  there /\ (Cardinality(Listed(known[l])) > 1 \/ ~listed)

Others(l, i) == Voters(log[l].conf) \ {i}
Reached(l, i) == {v \in Others(l, i) : Connected(l, log[l].conf[v].at)}

Remove(l, i) ==
    LET work == Work("remove", l, i, 0, FALSE)
    IN  /\ leader = l /\ stage[l] = "ready" /\ i \in wanted /\ i # IdOf(l)
        /\ Free(l) /\ Same(l, work)
        /\ CanRemove(l, i) /\ Majority(Reached(l, i), Others(l, i))
        /\ Begin(l, work)
        /\ UNCHANGED <<known, number, stage, up, leader, settled, term, asks, wanted, left>>

\* A leader that is to go lets another one lead, which then removes it.
HandOver(l, m) ==
    /\ leader = l /\ settled /\ stage[l] = "ready" /\ IdOf(l) \in wanted /\ Free(l)
    /\ CanRemove(l, IdOf(l)) /\ Majority(Reached(l, IdOf(l)), Others(l, IdOf(l)))
    /\ m # l /\ Connected(l, m) /\ log[l].conf[IdOf(m)] = [at |-> m, votes |-> TRUE]
    /\ log[m] = log[l]
    /\ left.handovers > 0 /\ left' = [left EXCEPT !.handovers = @ - 1]
    /\ leader' = m /\ settled' = FALSE /\ term' = term + 1
    /\ log' = [log EXCEPT ![m] = InTerm(State(log[m]), term + 1)]
    /\ UNCHANGED <<known, number, stage, up, asks, works, wanted>>

\* The Barrier, checkQuorumWithout, and the comparison of the terms before and after it.
CheckRemove(w) ==
    /\ w.kind = "remove" /\ w.step = "check"
    /\ Leads(w.at) /\ known[w.at].length = log[w.at].length
    /\ works' = (works \ {w}) \cup
         (IF term = w.term /\ CanRemove(w.at, w.id) /\ Majority(Reached(w.at, w.id), Others(w.at, w.id))
          THEN {[w EXCEPT !.step = "drop", !.reached = Reached(w.at, w.id)]} ELSE {})
    /\ UNCHANGED <<log, known, number, stage, up, leader, settled, term, asks, wanted, left>>

\* dropServer
Drop(w) ==
    /\ w.step = "drop"
    /\ IF log[w.at].conf[w.id].at = 0
       THEN works' = (works \ {w}) \cup {[w EXCEPT !.step = "strike"]} /\ UNCHANGED log
       ELSE /\ Stable(w.at)
            /\ IF Unchanged(w)
               THEN /\ Append(w.at, WithConf(State(log[w.at]), [log[w.at].conf EXCEPT ![w.id] = None]))
                    /\ works' = (works \ {w}) \cup {[w EXCEPT !.step = "dropping",
                                    !.reached = @ \cup Reached(w.at, w.id)]}
               ELSE works' = works \ {w} /\ UNCHANGED log
    /\ UNCHANGED <<known, number, stage, up, leader, settled, term, asks, wanted, left>>

Strike(w) ==
    /\ w.step = "strike" /\ leader = w.at
    /\ IF (GuardRoster => term = w.term) /\ RemovalWorks(log[w.at], w.id)
       THEN /\ Append(w.at, WithoutNode(State(log[w.at]), w.id))
            /\ works' = (works \ {w}) \cup {[w EXCEPT !.step = "striking"]}
       ELSE works' = works \ {w} /\ UNCHANGED log
    /\ UNCHANGED <<known, number, stage, up, leader, settled, term, asks, wanted, left>>

GiveUp(w) ==
    /\ leader # w.at
    /\ works' = works \ {w}
    /\ UNCHANGED <<log, known, number, stage, up, leader, settled, term, asks, wanted, left>>

-----------------------------------------------------------------------------
\* These only give the steps their names in what TLC prints.
GetAnswer == \E a \in asks : Answer(a)
GetNoAnswer == \E a \in asks : NoAnswer(a)
DoCheckAttend == \E w \in works : CheckAttend(w)
DoAdd == \E w \in works : Add(w)
DoCheckRemove == \E w \in works : CheckRemove(w)
DoDrop == \E w \in works : Drop(w)
DoStrike == \E w \in works : Strike(w)
DoGiveUp == \E w \in works : GiveUp(w)

Next ==
    \/ \E l, m \in Machines : Replicate(l, m) \/ Attend(l, m) \/ HandOver(l, m) \/ Admit(l, m)
    \/ \E m \in Machines : Commit(m) \/ Elect(m) \/ StepDown(m) \/ Crash(m) \/ Lose(m) \/ Restart(m)
    \/ GetAnswer \/ GetNoAnswer
    \/ DoCheckAttend \/ DoAdd \/ DoCheckRemove \/ DoDrop \/ DoStrike \/ DoGiveUp
    \/ \E i \in Ids : Want(i) \/ WantOrphan(i) \/ Gone(i)
    \/ \E l \in Machines, i \in Ids : Remove(l, i)

Spec == Init /\ [][Next]_vars

(* What is possible for long enough happens. Nothing makes a node join that has no
   token, or makes someone want a removal. *)
Fair ==
    /\ \A m \in Machines :
        /\ WF_vars(\E l \in Machines : Replicate(l, m))
        /\ WF_vars(Restart(m))
        /\ WF_vars(\E l \in Machines : Attend(l, m))
        /\ WF_vars(\E a \in asks : a.who = m /\ (Answer(a) \/ NoAnswer(a)))
        /\ WF_vars(\E w \in works : w.at = m /\ (CheckAttend(w) \/ Add(w) \/ CheckRemove(w) \/ Drop(w) \/ Strike(w) \/ GiveUp(w)))
    /\ WF_vars(\E m \in Machines : Commit(m))
    /\ WF_vars(\E m \in Machines : Elect(m))
    /\ WF_vars(\E m \in Machines : CutLeader(m) /\ StepDown(m))
    /\ \A i \in Ids :
        /\ WF_vars(\E l \in Machines : Remove(l, i) \/ (i = IdOf(l) /\ \E m \in Machines : HandOver(l, m)))
        /\ WF_vars(WantOrphan(i)) /\ WF_vars(Gone(i))

FairSpec == Spec /\ Fair

-----------------------------------------------------------------------------
(* What must hold. *)

TypeOK ==
    /\ leader \in Machines \cup {0} /\ settled \in BOOLEAN
    /\ \A m \in Machines : stage[m] \in {"out", "asked", "joined", "caught", "ready", "lost"}
    /\ \A w \in works : w.step \in {"fencing", "check", "add", "adding", "drop", "dropping", "strike", "striking"}

\* Raft's own promise, which shows that the abstraction is a sound one.
OneHistory ==
    \A a, b \in Machines : known[a].length = known[b].length /\ known[a].length > 0 =>
        known[a].conf = known[b].conf /\ known[a].tokens = known[b].tokens

\* What Raft counts as a voter is always the machine that the roster has.
RemovedNeverVotes ==
    \A m \in Machines : \A i \in Voters(log[m].conf) :
        log[m].roster[i] = number[log[m].conf[i].at]

\* The same for a node without a vote, which Raft would send everything to.
OldNumberStaysOut ==
    \A m \in Machines : \A i \in Ids :
        log[m].conf[i].at # 0 => log[m].roster[i] = number[log[m].conf[i].at]

NumbersDiffer ==
    \A a, b \in Machines : a # b /\ number[a] # 0 => number[a] # number[b]

\* A token lets in one node at most.
TokensWorkOnce ==
    \A m \in Machines : log[m].length > 0 =>
        Cardinality(Listed(log[m])) <= Start + Tokens - Cardinality(log[m].tokens)

\* The nodes that are left after a removal can make changes, if those are still there
\* that the leader reached when it checked or when it removed the node.
QuorumStays ==
    \A w \in works : w.step = "dropping" =>
        Majority(w.reached \cap Voters(log[w.at].conf), Voters(log[w.at].conf))

\* Too many nodes are gone for good, or it is the last one that votes. The newest log that
\* is left decides: one that is behind, or a machine without a log, does not know who votes.
Hopeless(i) ==
    \E m \in Machines :
        /\ up[m] /\ log[m].length > 0
        /\ \A q \in Machines : up[q] => Newer(log[m], log[q])
        /\ LET v == Voters(log[m].conf) \ {i}
           IN  ~Majority({j \in v : stage[log[m].conf[j].at] # "lost"}, v)
\* Without a loss there is no such excuse, so the rules below are really tested.
NeverHopeless == ~Hopeless(0)

\* The bound on Handovers can leave a leader that cannot go. The code has no such bound.
Stranded(i) == left.handovers = 0 /\ leader # 0 /\ i = IdOf(leader)
RemovalEnds == \A i \in Ids : i \in wanted ~> (i \notin wanted \/ Hopeless(i) \/ Stranded(i))

\* The cluster can make changes again after anything that leaves enough voters.
LeaderReturns == (leader = 0) ~> (settled \/ Hopeless(0))

JoinEnds ==
    \A m \in Machines : stage[m] \in {"joined", "caught"} ~>
        (stage[m] \in {"ready", "lost"} \/ Hopeless(0) \/ \E q \in Machines : known[q].roster[IdOf(m)] # number[m] /\ known[q].revision >= number[m])
=============================================================================
