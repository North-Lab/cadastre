# Cadastre

DNS, DHCP and IPAM as one system: the register of which names and addresses on a network belong to what.

## Language

### Running it

**Node**:
One running Cadastre server with its own data directory.
_Avoid_: instance, member, peer

**Cluster**:
The **Nodes** that share one **Replicated state**. A single Node is a Cluster of one.
_Avoid_: group, pool

**Service**:
One of the things a **Cluster** does for clients on a network: DNS now, DHCP later. It is enabled for the whole Cluster, and is off until someone enables it. IPAM is not one: it is the model that the Services share.
_Avoid_: subservice, subsystem, plugin, server

**Core**:
What every **Node** always runs, whichever **Services** are enabled: it keeps the **Replicated state**, serves the API, and keeps each enabled Service running.
_Avoid_: control plane, supervisor, kernel

**Replicated state**:
Everything every **Node** must agree on: zones, record sets, settings, credentials, the **Roster**, the **Cluster CA** and the **Audit history**.
_Avoid_: database, config

**Format**:
The one number for the form of everything that **Nodes** share: the entries of the log, **Snapshots**, and requests between Nodes. The **Replicated state** has the one that the **Cluster** uses. A new one *starts* once, for the whole Cluster, when every Node on the **Roster** can read it.
_Avoid_: data format, format number, schema version, protocol version

**Quorum**:
More than half of a **Cluster's** **Nodes** in contact with each other and able to take changes, which one with a full disk is not. Changes need it; answering queries does not.
_Avoid_: majority

**Last known state**:
The **Replicated state** up to the last change that a **Node** knows was committed. Without a **Quorum**, a Node answers from it, and it can be older than what the other Nodes have.
_Avoid_: stale state, cached state, local state

**Bootstrap file**:
The small local file holding only what a **Node** needs before it can serve its API, the addresses it listens on, and the network interface for a **Virtual IP**.
_Avoid_: config file, settings file

**Roster**:
Which **Nodes** belong to a **Cluster**, as its **Replicated state** has them. It decides whose connections a Node accepts, so each Node also keeps a copy that it can read before it knows the Replicated state.
_Avoid_: list of nodes, member list, membership

**Join token**:
A short-lived, single-use secret that lets one new **Node** into a **Cluster**.
_Avoid_: invite, cluster key

**Cluster CA**:
The certificate authority inside a **Cluster**, whose certificates only its **Nodes** have. The API's certificate is another one, from the operator.
_Avoid_: internal CA, root certificate

**Snapshot**:
A copy of the **Replicated state** at one moment, without its **Roster**, **Join tokens** and **Cluster CA**, from which a new **Cluster** can be created.
_Avoid_: backup, dump, export

**Snapshot schedule**:
How often each **Node** takes a **Snapshot** by itself, and how many of those it keeps. A requested snapshot is one you ask for, or one that the **Cluster** takes by itself before a new **Format** starts. It is kept until you delete it.
_Avoid_: backup job, rotation, retention policy

**Virtual IP**:
An address clients use for DNS that moves to a healthy **Node** when its holder stops answering.
_Avoid_: VIP, floating IP, failover address

**Holder**:
The **Node** that has a **Virtual IP** now. The Nodes elect it among themselves, without a **Quorum**, and it need not be the **Cluster's** leader.
_Avoid_: master, active node, owner

**Preferred node**:
A **Node** that should be the **Holder** of a **Virtual IP** whenever it has worked without a fault for long enough.
_Avoid_: primary, priority

### Watching it

**Event**:
One thing that happened in a **Node**, such as an answered query or a new **Audit entry**, told to the parts of that Node that watch it.
_Avoid_: message, notification

**Event stream**:
All **Events** of one **Node** in their order, inside its process. It never waits for a **Consumer**, and is not kept.
_Avoid_: event log, event bus, queue

**Consumer**:
A part of a **Node** that follows the **Event stream**, such as its metrics. One that is too slow loses **Events**.
_Avoid_: subscriber, listener, handler

**Query log**:
The lines that a **Node** logs about each query, with who asked for what, while the **Cluster** has that turned on.
_Avoid_: access log, query history

**Reason**:
How the answer to a query came about, such as from the cache or because the name is blocked.
_Avoid_: source, status

### Names

**Zone**:
A domain whose records Cadastre holds itself.
_Avoid_: domain

**Authoritative zone**:
A **Zone** that answers "does not exist" for a name it does not hold.
_Avoid_: normal zone, primary zone

**Overlay zone**:
A **Zone** that sends a name it does not hold to an **Upstream**, so that its records override a public domain's. A **Special name** goes there only if a **Forwarding rule** covers it.
_Avoid_: split zone, fallthrough zone, split-horizon

**Record set**:
All the values of one name and record type in one **Zone**, with one TTL. The smallest thing that is created, owned or changed.
_Avoid_: record, RRset, entry

**Typed field**:
An attribute of the OpenTofu provider that shows the values of a **Record set** of one type without zone-file syntax, such as `mx`.
_Avoid_: typed attribute, shorthand

**Reverse zone**:
A **Zone** that is `in-addr.arpa`, `ip6.arpa` or below one of them, where the names of addresses are found.
_Avoid_: PTR zone, arpa zone

**Reverse record**:
A PTR record that Cadastre gives an address, with the name of an A or AAAA **Record set** that asks for it. It is one value of a **Generated record set**. A PTR that someone writes is not one.
_Avoid_: automatic PTR, pointer record

**Generated record set**:
The PTR **Record set** at one address's name in a **Reverse zone**, which holds all **Reverse records** of that address. Cadastre works it out, so it has no **Owner** and cannot be edited.
_Avoid_: automatic record, synthetic record

**Reverse conflict**:
The reason why an address whose **Record set** asks for a **Reverse record** has none, although there is a **Reverse zone** for it, such as a PTR that someone wrote. Waiting for a **Reverse zone** is not one.
_Avoid_: reverse error, PTR collision

**View**:
A version of a **Zone** that only one **Client group** sees.
_Avoid_: split-horizon

### Changing things

**Owner**:
The writer that created an object and the only one that may change it, such as one **API token**, one **Update key**, a person, or an **Integration**. An **API token** or **Update key** is known by its name, so a new one with the same name is the same Owner. A person is known by the **Identity provider**'s issuer and its stable subject for them, so the same subject at another issuer is another Owner.
_Avoid_: source, manager, creator

**Takeover**:
An explicit, audited act that makes a different writer an object's **Owner**.
_Avoid_: override, force

**Audit history**:
Who changed what in the **Replicated state**, when, by which **Route**, and what it was before.
_Avoid_: audit log, changelog, event log

**Route**:
The way a change reached Cadastre, such as the API or a DNS update.
_Avoid_: channel, source, path

**Audit entry**:
One thing that happened to one object, as the **Audit history** keeps it. It is never changed, and never holds a secret.
_Avoid_: event, log line

**Audit retention**:
How long, and in how much space, the **Cluster** keeps its **Audit history**.
_Avoid_: expiry, rotation

**Update key**:
A TSIG key that signs DNS updates, limited to certain zones, names and record types. With permission for it, the key also signs requests for a **Zone transfer** of those zones.
_Avoid_: DDNS key, TSIG secret

**Zone transfer**:
A copy of everything that one **Zone** holds at one moment, which a client with an **Update key** gets over DNS.
_Avoid_: zone dump, replication

**API token**:
A secret with a name, a **Role** and an expiry, with which one tool uses the API.
_Avoid_: API key, access key, credential

**Role**:
What a person or an **API token** may do: an admin everything, a read-only one only look.
_Avoid_: permission, scope

**Emergency admin**:
The one local administrator, defined in the **Bootstrap file**, who can log in when the identity provider cannot be reached.
_Avoid_: root, break-glass, superuser

**Identity provider**:
The outside system that confirms who a person is and which groups they are in, such as Pocket ID. A person is known by the provider's issuer and its stable subject for them, together.
_Avoid_: IdP, SSO, OIDC server

**Session**:
One person's login, which carries the **Role** of their groups and ends by itself after a few hours.
_Avoid_: login token, access token, cookie

**Integration**:
A part of Cadastre that keeps objects in step with an outside system and is their **Owner**.
_Avoid_: plugin, connector, sync

### Answering queries

**Upstream**:
A DNS server that Cadastre asks for names it does not hold.
_Avoid_: forwarder, resolver

**Out of use**:
Said of an **Upstream** that failed, which a **Node** asks only after all others until it answers a check. Each Node decides this for itself.
_Avoid_: left out, down, unhealthy

**Left out**:
Said of a plain **Default upstream** that is not asked as one, because there is an encrypted Default upstream and it does not say that it may be mixed with those. A **Forwarding rule** that names it still has it asked.
_Avoid_: out of use, not in use, disabled

**Default upstream**:
An **Upstream** that is asked for every name that no **Forwarding rule** covers and that is not a **Special name**. Every Upstream is one unless it is only for rules.
_Avoid_: global forwarder

**Special name**:
A name that means something only on the local network, or nothing in DNS at all, such as `localhost` or the reverse name of a private address. Cadastre answers it itself unless a **Zone** holds it or a **Forwarding rule** covers it.
_Avoid_: special-use domain, local name, empty zone

**Forwarding rule**:
The choice of **Upstreams** for one domain and everything below it.
_Avoid_: conditional forwarder

**Stale answer**:
An answer from the cache whose TTL has ended, used because no **Upstream** for the name answers.
_Avoid_: expired answer, serve-stale

**Client access**:
The one list of address ranges, for the whole **Cluster**, whose clients may ask at all. It decides nothing about the answer, which is what a **Client group** is for.
_Avoid_: ACL, allowlist

**Network**:
A named address range, such as one VLAN's subnet.
_Avoid_: subnet, scope

**Client group**:
A named set of clients, identified today by the **Networks** or address ranges they ask from.
_Avoid_: tenant, device group

**Filtering policy**:
What a **Client group** is refused, or the clients in none if it is the default one: its **Blocklists**, its own block and allow entries, and the answer given for a blocked name.
_Avoid_: profile, ruleset

**Blocklist**:
A list of domains fetched from a URL that Cadastre is subscribed to.
_Avoid_: adlist, feed

**Last good copy**:
What a **Node** last downloaded and accepted of a **Blocklist**. The Node uses it until a better one arrives, and also after a restart. It is not **Replicated state**, so Nodes can have different ones for a while.
_Avoid_: copy in use, stored copy, cached list

### Replacing another server

**Captured query**:
A name and type that a client once asked another DNS server, as that server logged it.
_Avoid_: log entry, sample

**Replay**:
Asking an old and a new DNS server the same **Captured queries**, and also about some **Special names**, to find the answers that would change.
_Avoid_: comparison test, shadowing, mirroring

**Accepted difference**:
A difference between the two servers that someone knows about, so a **Replay** leaves it out of its report.
_Avoid_: ignored, baseline, allowlist

**Expected difference**:
A difference that a **Replay** only counts, because it says nothing about the new server, such as another address of a content network. Nobody has to accept it.
_Avoid_: noise, harmless difference
