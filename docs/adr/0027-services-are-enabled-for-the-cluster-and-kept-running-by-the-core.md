---
type: adr
id: cadastre/adr/0027-services-are-enabled-for-the-cluster-and-kept-running-by-the-core
project: cadastre
date: 2026-12-25
status: accepted
tags: [services, clustering, dns, dhcp, ipam, virtual-ip, api]
related: ["cadastre/research-note/embedded-etcd-or-generic-key-value-state", "cadastre/adr/0002-embedded-raft-and-a-cluster-of-one", "cadastre/adr/0004-one-model-with-owned-objects", "cadastre/adr/0005-virtual-ip-built-in-and-independent-of-quorum", "cadastre/adr/0006-iac-native", "cadastre/adr/0008-no-in-process-plugins", "cadastre/adr/0021-watchers-follow-an-event-stream-that-never-waits", "cadastre/adr/0022-a-format-starts-once-every-node-has-said-that-it-can-read-it", "cadastre/adr/0023-a-node-without-quorum-answers-from-its-last-known-state", "cadastre/adr/0024-the-holder-of-a-virtual-ip-lets-go-by-itself", "cadastre/adr/0026-the-replicated-state-stays-our-own-state-machine-on-embedded-raft"]
supersedes: []
---

# Services are enabled for the cluster, and the core keeps them running

Cadastre is one binary, and stays one. Inside it, a node has a core and services. This is decided before DHCP is designed, so that DHCP is built as the second service and not as a second half of DNS.

**Not built yet.** Today `cadastre serve` always answers DNS, and a DNS listener that stops ends the process. The work that builds this changes [ADR 0002](0002-embedded-raft-and-a-cluster-of-one.md), [ADR 0005](0005-virtual-ip-built-in-and-independent-of-quorum.md) and [ADR 0024](0024-the-holder-of-a-virtual-ip-lets-go-by-itself.md) where they say otherwise.

**A service is what the cluster does for clients:** DNS now, DHCP later. IPAM is not one. It is the model that the services share ([ADR 0004](0004-one-model-with-owned-objects.md)), so the stores are not divided up by service, and zones can read leases directly. The rules of a service's state run on every node always, because every node applies every change. Enabling a service only decides whether nodes answer clients.

**The core is what a node always has:** the replicated state, the API, the metrics, snapshots, and the election for virtual IPs. The core knows a service only as something to start, to stop and to ask whether it works. Each service connects its own parts.

## Enabling

**A service is enabled in the replicated state, for the whole cluster.** A new cluster starts with every service off, so that starting Cadastre changes nothing on the network. Enabling one is a setting that exists once, with an owner and audit entries like the others. One request can therefore stop DNS on every node, and ownership is the guard against that.

**The bootstrap file says where a service listens, never whether.** Addresses and interfaces are facts about one machine. A node whose file says nothing about DNS listens on port 53 on all addresses. Every node runs every enabled service.

**A port that cannot be bound is a fault of the service, not a failed start.** The change that enabled the service is committed before any node tries the port, so the request succeeds, and the node's status and metrics show the fault.

**The format that brings this turns DNS on** for a cluster that exists, so an upgrade never stops DNS ([ADR 0022](0022-a-format-starts-once-every-node-has-said-that-it-can-read-it.md)).

## Keeping a service running

**A service that fails is started again, with a growing wait, inside the process.** The other services go on. Status and metrics say how often it failed and why, and a virtual IP lets go while it is down. Goroutines are not isolated as processes are: this covers an error that is returned and a panic that is caught, and not a deadlock or a fault of the runtime.

**The process ends only when** the node was removed, the cluster refused it, the API cannot listen, or the node cannot start from its state ([ADR 0028](0028-a-change-is-applied-whole-or-not-at-all.md) narrows the last one).

**A node stops in this order:** virtual IPs are handed over, then the services stop, then the API, then the core. A service keeps answering until the virtual IPs are gone, which is what makes a planned restart invisible to clients.

## How a service follows the replicated state

**A service is told that there is something newer, and reads it.** It is not sent each change. A stream of changes needs a queue for each service, and a full queue must either make the core wait, so that a slow DHCP service stops changes to DNS, or lose a change. The stores never change what they hold in place, so a reader gets one consistent state without a copy. A slow service skips the states in between. Nothing needs those: the audit history has every change.

**The whole state has one revision,** the place in the log, and each kind knows the revision of its last change. So a service waits for one kind, and can say how far it has acted.

**The same way tells a service the node's condition:** without a quorum, or with a state that stopped. Each service has its own rule for that. DNS keeps answering, and DHCP only renews ([ADR 0029](0029-leases-are-replicated-and-their-names-are-worked-out.md)).

**This is not the event stream** ([ADR 0021](0021-watchers-follow-an-event-stream-that-never-waits.md)). A consumer of events may lose some. A service may not.

## The API

**The API stays one, and every node serves all of it,** whichever services are enabled. It reads and changes the replicated state, which every node has. An API in parts would give the OpenAPI document another content on another cluster.

## Virtual IPs

**The core runs the election and asks the services.** Each service offers one check of itself, as a client would ask it, and owns that check completely. The election decides how often it asks and how many failures count, so that an address moves equally fast for every service.

**An address is given up at once when the core sees a service stop,** and also when the check fails although the service seems to run. A service is told when the node gets or loses an address, so that it can answer there.

**A virtual IP has no field for the services behind it yet.** With one service it would have one value and cost a format. DHCP adds it.

## Considered options

- **A process for each service.** It isolates a failure completely, and lets DHCP run with other rights. Each process then needs the state sent to it, which is a second way to replicate, inside one machine. The DHCP Spec decides it, because raw sockets may be the reason. The way a service follows the state is chosen so that it can cross a process later.
- **Ending the process when a service fails,** and leaving the restart to systemd, as it was. Simpler and safer, but one failing service then stops the others on that node.
- **Enabling in the bootstrap file.** It is where a machine's facts are, and a wrong port would fail the start cleanly. But a product for DNS and DHCP should change nothing on a network until someone decides that through the API, in one place for the cluster.
- **Enabling in the bootstrap file of the first node only.** A setting that is read once: the file and the replicated state disagree after the first change through the API, and editing the file does nothing.
- **Enabling for each node.** It waits for a design with a small core and nodes at the edge.
- **Following the state as a stream of every change.** See above.

## Consequences

- A new site needs one step more than today: start Cadastre at a fixed address, log in to it by IP as the emergency admin, and enable DNS. Nothing here needs DNS or an identity provider to work.
- OpenTofu does not notice a service that cannot bind its port unless it reads the node's status.
- Every test that starts a cluster has to enable DNS first.
- A node keeps out of the election for a virtual IP only by an empty `virtual_ip.interface`.
