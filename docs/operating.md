# Operating Cadastre

A node starts as a cluster of one, and [others can join it](#run-three-nodes). It answers DNS for the zones you create through its management API, and asks the upstreams you choose for every other name.

## Start a node

[On NixOS](#run-it-on-nixos), a module does most of this. Elsewhere, build the programs with Go 1.27 and copy the one for your machine to `/usr/local/bin/cadastre`:

```sh
go run ./internal/release
```

That puts static Linux binaries of the server and the OpenTofu provider for amd64 and arm64 in `dist/`, which need nothing else on the machine. `cadastre version` prints the commit that it was built from.

You supply every secret that a node needs to start. Cadastre never generates or prints one of these, and does not start without them.

1. Put a TLS certificate and its private key, both PEM, where the node can read them.
2. Make the encryption key, and keep a copy somewhere safe:

   ```sh
   (umask 077 && openssl rand -base64 32 > /etc/cadastre/encryption.key)
   ```

3. Choose the emergency admin's password and store its hash. The command asks for the password twice, or reads one line from a pipe:

   ```sh
   (umask 077 && cadastre hash-password > /etc/cadastre/admin.hash)
   ```

4. Write the bootstrap file, `/etc/cadastre/bootstrap.toml`:

   ```toml
   data_dir = "/var/lib/cadastre"
   encryption_key_file = "/etc/cadastre/encryption.key"

   [node]
   id = "dns-1"

   [api]
   listen = ["192.0.2.1:8443"]
   certificate_file = "/etc/cadastre/tls.crt"
   private_key_file = "/etc/cadastre/tls.key"

   [dns]
   listen = ["192.0.2.1:53"]

   [metrics]
   listen = ["192.0.2.1:9153"]

   [snapshots]
   directory = "/var/backups/cadastre"

   [emergency_admin]
   password_hash_file = "/etc/cadastre/admin.hash"
   ```

5. Run `cadastre serve`, or `cadastre serve -bootstrap FILE` for a file elsewhere.

To let other nodes join later, add `cluster.address` as in [Run three nodes](#run-three-nodes).

Port 53 needs root or the capability `CAP_NET_BIND_SERVICE`. Only private addresses may ask at first; see [Choose who may ask](#choose-who-may-ask).

## The bootstrap file

Every setting is required except `metrics.listen`, `cluster.address`, `virtual_ip.interface` and `snapshots.directory`, and every path is absolute. An unknown or invalid setting stops the start with a message naming it. Changes need a restart.

| Setting | Meaning |
|---|---|
| `data_dir` | Where the node keeps its state. Created if missing. One process can use it at a time. |
| `encryption_key_file` | A file with 32 random bytes in base64. It encrypts the secrets of [update keys](#let-dns-software-change-records) in `data_dir`, so a node with another key [does not start](#the-encryption-key). |
| `node.id` | The node's name in the cluster: letters, digits, dots, hyphens and underscores. It cannot change once `data_dir` holds state. |
| `api.listen` | IP addresses and ports for the API, such as `192.0.2.1:8443` or `[::]:8443`. Names are not accepted, because a node must start without DNS. |
| `api.certificate_file`, `api.private_key_file` | The API's TLS certificate chain and key, in PEM. |
| `dns.listen` | IP addresses and ports for DNS, each over both UDP and TCP. |
| `metrics.listen` | IP addresses and ports for the [metrics](#metrics), such as one on a monitoring network. Without the `[metrics]` table there are none. |
| `cluster.address` | The IP address and port where the other nodes reach this one, such as `192.0.2.1:8444`. Only a cluster of one can do without. The node listens there too, so it cannot be `0.0.0.0`. |
| `virtual_ip.interface` | The network interface, such as `eth0`, on which this node can hold a [virtual IP](#share-a-virtual-ip). Without it, the node holds none. |
| `snapshots.directory` | Where the node writes its [snapshots](#take-snapshots). Created if missing. It cannot be inside `data_dir`, which is empty when you restore one. Without it the node takes none, and logs a warning, and no [new format](#upgrade) starts while it leads. |
| `emergency_admin.password_hash_file` | A file with the output of `cadastre hash-password`. |

## Run it on NixOS

The repo's flake has a NixOS module that writes the bootstrap file, makes the user `cadastre` and runs the service as it. Add the flake to your own, and the module to the machine:

```nix
{
  inputs.cadastre = {
    url = "github:North-Lab/cadastre";
    inputs.nixpkgs.follows = "nixpkgs";
  };
  # In nixosSystem: modules = [ cadastre.nixosModules.default ./dns-1.nix ];
}
```

```nix
# dns-1.nix
{ config, ... }:
{
  services.cadastre = {
    enable = true;
    openFirewall = true;
    settings = {
      node.id = "dns-1";
      dns.listen = [ "192.0.2.1:53" ];
      api.listen = [ "192.0.2.1:8443" ];
      api.certificate_file = "/var/lib/acme/dns-1.example.com/fullchain.pem";
      api.private_key_file = "/var/lib/acme/dns-1.example.com/key.pem";
      encryption_key_file = config.sops.secrets."cadastre/encryption-key".path;
      emergency_admin.password_hash_file = config.sops.secrets."cadastre/admin-hash".path;
      snapshots.directory = "/var/backups/cadastre";
    };
  };

  sops.secrets."cadastre/encryption-key".owner = "cadastre";
  sops.secrets."cadastre/admin-hash" = {
    owner = "cadastre";
    restartUnits = [ "cadastre.service" ];
  };
  users.users.cadastre.extraGroups = [ "acme" ];
}
```

`settings` has the settings of [the bootstrap file](#the-bootstrap-file) under the same names. `node.id` is the host name at first, and `data_dir` is `/var/lib/cadastre`. The package needs Go 1.27 from your nixpkgs, which NixOS 26.05 has.

**Secrets** are paths of files on the machine, which the user `cadastre` must be able to read, as above with [sops-nix](https://github.com/Mic92/sops-nix). A file in the Nix store is refused, because every user can read it there. The node reads the password hash and the encryption key only when it starts, so `restartUnits` restarts it for a new password. It notices a new certificate by itself.

**Privileges.** The service can use ports below 1024 only if a setting has one. It can change the machine's addresses and send raw packets only if `virtual_ip.interface` is set.

**Firewall.**

| Option | Opens |
|---|---|
| `openFirewall` | The ports of `dns.listen`, that of `cluster.address`, and VRRP on `virtual_ip.interface`. |
| `openFirewallForApi` | The ports of `api.listen`. |
| `openFirewallForMetrics` | The ports of `metrics.listen`. |

All are off at first. To let only some machines use the API, leave it closed and write a rule of your own.

**A node that joins** needs `createCluster = false`, or it makes a cluster of its own as soon as the machine starts. Its service then ends at once, with `it is in no cluster` in its log, until you have [joined it](#run-three-nodes) or [restored a snapshot](#restore-a-snapshot) there:

```sh
sudo -u cadastre cadastre join 192.0.2.1:8444
sudo systemctl start cadastre
```

Set it on every node once the cluster has others, also on the first. A machine that lost its disk then waits to join again, instead of answering from an empty cluster.

`systemd-resolved` listens on port 53 of `127.0.0.53`, so `dns.listen` cannot be `0.0.0.0:53` or `[::]:53` beside it. Name the machine's addresses, or turn it off with `services.resolved.enable = false`.

The flake also has the [OpenTofu provider](#use-opentofu) as the package `terraform-provider-cadastre`, for `opentofu.withPlugins`. Its version there is `0.0.` and the time of the commit, so run `tofu init -upgrade` after an update of the flake.

## Run three nodes

Three nodes keep taking changes when one of them is lost. Two are no safer than one for changes, because both are needed. Every node answers DNS and serves the API, and any of them takes a change: it passes it to the leader, and has it itself when the answer comes.

1. Give the first node an address for the others in its bootstrap file, and restart it. A node that already has zones keeps them:

   ```toml
   [cluster]
   address = "192.0.2.1:8444"
   ```

2. On the new machine, write a [bootstrap file](#the-bootstrap-file) with its own `node.id`, addresses and `cluster.address`. Copy the encryption key from the first node: it must be the same on all of them. The certificate can differ, and so can the emergency admin's password. Do not run `cadastre serve` yet, because that would make a cluster of its own. With `-no-new-cluster` it ends with exit code 3 instead, which suits a service that starts at boot.
3. Check that you have a safe copy of the encryption key. Once the cluster has made its first join token, this key [cannot be changed](#the-encryption-key), and without it no node can start again.
4. Create a join token on a node of the cluster. It works once, for an hour, or for as many minutes as `valid_minutes` says, up to 1440:

   ```sh
   curl --user admin --json '{}' https://dns-1.example.com:8443/v1/join-tokens
   ```

5. On the new machine, join through the `cluster.address` of any node. The command asks for the token, or reads it from a pipe. It needs no DNS. Run it as the user that the service runs as, because it writes to `data_dir`:

   ```sh
   cadastre join 192.0.2.1:8444
   cadastre serve
   ```

The new node answers DNS once it has everything that the cluster has. Repeat steps 2, 4 and 5 for the third node. To see all of them:

```sh
curl --user admin https://dns-1.example.com:8443/v1/nodes
```

| `state` | Meaning |
|---|---|
| `joined` | The node has used its token, and has not started yet. |
| `catching-up` | It is getting the cluster's state, and does not answer yet. |
| `active` | It counts for the quorum, whether it can be reached now or not. |

**What the port needs.** The nodes must reach each other's `cluster.address` over TCP, and nobody else has to. They use certificates from the cluster's own CA, which renew by themselves, and refuse everyone else. The clocks of the nodes may not differ by more than a month.

**The token** names the cluster. The new node checks that it talks to that cluster before it sends the token. A token matches `cadastre_join_[A-Z2-7]{26}_[A-Z2-7]{52}` for a secret scanner. `GET /v1/join-tokens` lists those that still work, and `DELETE /v1/join-tokens/JOIN_TOKEN_ID` ends one early.

**If joining fails,** the message says why, and the token still works unless the cluster had accepted the node. If the answer was lost after that, the node is in the list as `joined`: remove it, and join again with a new token and an empty `data_dir`.

**Remove a node** with a request to any node, also to the one that goes:

```sh
curl --user admin -X DELETE https://dns-1.example.com:8443/v1/nodes/dns-3
```

It then stops, and `cadastre serve` ends with exit code 4 each time it is started. A service manager should not start it again by itself after that, as [the NixOS module](#run-it-on-nixos) does not: until the node reaches the others, it could answer from old zones. A node that was off learns of it at its next start. To bring it back, empty its `data_dir` and join with a new token. The request is refused while too few of the other nodes can be reached to make changes without it. It is also refused if another node joins with the same ID while the request waits for a leader: ask again to remove that one.

Removing a node does not protect against someone who has stolen its disk with the encryption key. Build a new cluster with another encryption key then.

**Move a node** to another address by changing `cluster.address` and restarting it, one node at a time, while the others run. With only two nodes that does not work, because neither can make changes without the other: remove the one that moves, and join it again.

**Nodes and join tokens have no [owner](#owners),** and OpenTofu does not manage them. The [audit history](#see-who-changed-what) has both.

## When nodes fail

**When one of three nodes is lost,** the other two go on. If it was the leader, a change waits a few seconds until they have another one. You need not do anything. When the node comes back, it catches up by itself. An answer of 503 that says that a change may have been made or not is for one that was under way at that moment: read the object, and send the change again if it is not there.

**Without quorum,** which is when a node reaches too few others or too few of them can take changes, it keeps answering from its last known state, and refuses changes with 503. `/v1/status` then has `"quorum": false`, [`cadastre_node_has_quorum`](#metrics) is 0, and the log has `this node has no quorum`. That is also so after a restart: the node waits 5 seconds for the others, and then answers. Only a node that has just joined, and never had the whole state, waits until it reaches the leader.

While a node is cut off, it does not hear what the others change. So it can give old answers, and accept an API token that was revoked or a session that was ended, until it is back or they expire. Nobody can change anything with them there, only read. If a token has leaked and that matters, stop the node.

**After a split of the network** the larger side goes on, and the smaller one is without quorum. When they are together again, the smaller side gets what it missed. No change that was acknowledged is lost.

**Replace a dead node** while the others run. [Remove it](#run-three-nodes) through one of them, then join a new one with a new token. It can have the same `node.id`, with an empty `data_dir`. Do that soon, because with two nodes left, both are needed for changes.

**A full disk,** which is one with less than 16 MiB free for `data_dir`, stops changes on that node: it answers them with 503 and the reason, and DNS goes on. The other nodes still take changes, so send them there. Once there is room, the node catches up by itself, within about 10 seconds. A node with a full disk does not count for the quorum, so do not stop another one. If too few nodes with room are left, only the leader reports that there is no quorum: within seconds if its own disk is full, and otherwise once a change has waited 10 seconds. The others still report one, because they reach the leader, so ask every node.

**Clocks** that differ do not change any answer from a zone. They do decide when an API token or a session expires, and the times in the [audit history](#see-who-changed-what). A node whose clock is off by more than about 5 minutes refuses signed DNS updates and zone transfers with [`BADTIME`](#let-dns-software-change-records), so a tool such as external-dns stops working through it. With more than a month between them, the nodes refuse each other. So keep the clocks right with NTP.

## Upgrade

Upgrade one node at a time, while the others answer and take changes. If the stopped node was the leader, a change that was under way can get an answer of 503 that says that it may have been made or not: do what [the loss of a node](#when-nodes-fail) asks for. Each node must run the version before or a later one that [can take part](#versions-that-can-take-part):

1. Check that every node works. With three nodes, `quorum` in `/v1/status` must be true on each, and no disk may be full.
2. Stop one node, replace the `cadastre` binary, and start it.
3. Wait until its log says `node ready`, and it is `active` in `GET /v1/nodes` with the new `version`. Then go on with the next one.

With two nodes, neither takes changes while the other one is stopped. DNS goes on. Clients that ask only the stopped node need [another address](#share-a-virtual-ip).

**A new format starts by itself.** The nodes share data in a form with a number, the format. Most versions keep it. If a version brings a new one, the cluster goes on with the old format until every node can read the new one and all have worked for 10 minutes. Then the leader takes a [snapshot](#take-snapshots) and starts it. `format` in `/v1/status`, and `cadastre status`, have the one `in_use`, and `waits` says what the next one waits for:

| `waits` | What to do |
|---|---|
| `these nodes cannot read format 2 yet` | Upgrade the nodes that it names. One that is gone for good has to be [removed](#run-three-nodes). |
| `waits until these nodes work` | Start them, or make room on their disks. The leader can be among them. |
| `starts at` a time | Nothing. This is your last chance to go back without a restore. |
| `has no snapshots.directory` | Give the leader a `snapshots.directory` and restart it, or restart it so that a node with one leads. |
| `the snapshot before it failed` | Repair what the reason says. The leader tries again every minute. |
| `the leader decides when it starts` | Ask the node in `leader_id`. |

**Go back** before the new format starts by doing the same with the previous version. Nothing is lost.

**After it started,** the previous version refuses to start, ends with exit code 5, and names the snapshot and the node that has it. To go back, [restore](#restore-a-snapshot) that file with the previous version. Changes since then are lost. The other nodes with a `snapshots.directory` also have a file from that moment. It ends in `-requested.snapshot`, and can have a few changes more, up to the very start. The schedule deletes none of them, so delete them yourself once you are sure of the new version.

### Versions that can take part

A version takes part in a cluster that uses its newest format or the one before. Otherwise `cadastre join` and `cadastre serve` stop, and say which format the cluster uses and which ones the version knows. A node that starts while it cannot reach the others answers from its last known state at first, and stops once they refuse it. A join token is still good after that. `reads_format` in `GET /v1/nodes` has the newest that each node reads.

In both cases `cadastre serve` ends with exit code 5, and its log says whether the version is too old or too new, and what to install. A service manager should not start it again by itself after that, as [the NixOS module](#run-it-on-nixos) does not: it would be refused again, and until the node reaches the others, it could answer from old zones.

- **Too old:** install a newer version.
- **Too new:** you skipped a version. Install one in between on every node first, and wait until its format is `in_use`. If every node had that one already, its format never started, and the usual cause is a missing `snapshots.directory`. That format waits for this node too, so install the version in between here as well.

So give every node a `snapshots.directory`. Without one on the leader, no format starts, and a later upgrade is refused.

## Share a virtual IP

A virtual IP is one address for clients that always leads to a node that answers. One node holds it. When that node is lost, or its DNS stops answering, another takes the address, and clients get answers again within 3 seconds. This works without quorum, down to the last node. The nodes must share one network segment, such as a VLAN, and run on Linux.

1. Choose a free address in the subnet of the nodes, outside every DHCP range. No machine may have it as its own.
2. Name the network interface for it in the [bootstrap file](#the-bootstrap-file) of each node, and restart them one at a time. It can differ between nodes. A node without it never holds the address:

   ```toml
   [virtual_ip]
   interface = "eth0"
   ```

3. Give `cadastre serve` the capabilities `CAP_NET_ADMIN`, to add the address, and `CAP_NET_RAW`, for VRRP. As root it has them. In a systemd unit that runs it as another user:

   ```ini
   AmbientCapabilities=CAP_NET_BIND_SERVICE CAP_NET_ADMIN CAP_NET_RAW
   ```

4. Let IP protocol 112, which is VRRP, through any firewall between the nodes, in both directions. With `nft`, that is `ip protocol 112 accept` and `ip6 nexthdr 112 accept`.
5. Create the virtual IP, and give its address to your clients as their DNS server:

   ```sh
   curl --user admin --json '{"name": "lan", "address": "192.0.2.53", "virtual_router_id": 53}' https://dns-1.example.com:8443/v1/virtual-ips
   ```

For IPv4 and IPv6, create two. A second DNS server in the clients' settings is not needed.

| Setting | Meaning |
|---|---|
| `name` | What you call it. |
| `address` | One IPv4 or IPv6 address. Link-local ones are refused. |
| `virtual_router_id` | A number from 1 to 255 that nothing else on the segment uses for VRRP. Routers and keepalived often have 1 or 51. An IPv4 and an IPv6 address can share one. |
| `node_addresses` | The own address of every node on that interface, this one included, all of the same kind as `address`. Set it where the network does not carry multicast, as in many clouds. It is empty at first, and the nodes then find each other by multicast. Add a new node here before it can take part. |
| `preferred_nodes` | The IDs of up to 10 nodes that should hold the address, the most preferred first. It is empty at first, and the address then stays where it is until its holder stops. Any node can be the first to hold a new address, and a preferred one then takes it once it has worked without a fault for `take_back_after`. |
| `take_back_after` | For how many seconds, from 1 to 86400, a more preferred node must have worked without a fault before it takes the address back. 300 at first. |

A `PUT` with another `address`, `virtual_router_id` or `node_addresses` starts a new election, during which nobody holds the address for about 2 seconds. The other settings change without one.

**Which node holds it?** Each node knows only about itself, so ask each one:

```sh
curl --user admin https://dns-1.example.com:8443/v1/virtual-ip-status
```

| `state` | Meaning |
|---|---|
| `holding` | This node has the address. |
| `ready` | It takes the address when the holder stops. A `problem` here says why other nodes come before it. |
| `unable` | It cannot, and `problem` says why. It still answers DNS on its own addresses. |

**When the address moves.** Each node asks its own DNS four times a second for a name that it never forwards. After three failures it gives the address up. An upstream that is down is no reason to move, because it is down for the other nodes too. A holder that was killed or is stuck loses the address by itself after about 2 seconds, because the kernel removes it. A node that is stopped with SIGTERM hands it over at once, so an upgrade of one node at a time costs clients well under a second.

**An unstable node** does not make the address bounce. Nobody takes it back from a node that works, except a more preferred one after `take_back_after`, and every fault starts that time again.

**A node whose replicated state stopped,** because it met a [change it cannot read](#logs), still answers DNS, but from old zones and settings. So any node whose state works takes the address from it within about 2 seconds, without waiting for `take_back_after`. If no other node can hold the address, it keeps or takes it. `/v1/virtual-ip-status` still answers there, with the reason in `problem`, but only for the emergency admin, because the node can no longer check tokens and sessions. A node that only lacks quorum counts as working.

Such a node goes by the settings that it last knew. It notices a new `virtual_router_id`, and still leaves the address to a node that works. But it can hold a virtual IP that was deleted or given another `address` since, and with other `node_addresses` it may not hear the node that has the address. So run the newer version on it before you change these, or stop it.

**If the network splits,** each side has a holder and answers. When it is whole again, the holder that lost the cluster's leader gives way. In a cluster of two, both lose the leader, so either can.

**`dns.listen`** needs no change. If it has only certain addresses, the node also listens on the virtual IP, at the same ports, for as long as it holds it.

**Security.** VRRP version 3 has no authentication, so any machine on the segment can claim the address, as it can with ARP. Packets from other segments are ignored.

The virtual IP uses the MAC address of its holder's interface, and the holder announces each move with ARP or neighbor discovery. A switch or hypervisor that lets a machine use only its assigned IP addresses must allow the virtual IP on every node.

## The encryption key

A node that cannot decrypt the secrets in `data_dir` stops with an `error` that starts with `encryption_key_file`. Give it the key that it had before. If that is lost, so are the secrets, and there is no way to start with that `data_dir`. A [snapshot](#restore-a-snapshot) with update keys needs the same key.

To change the key of a node that never made a join token, while you still have it, delete every update key, stop the node, replace the file, start the node, and create the update keys again with the same names. They then own what they owned before. A node without secrets to decrypt accepts any key.

Once a cluster has had a join token, it also has a [cluster CA](#run-three-nodes) whose key is such a secret and cannot be made again. The encryption key can then no longer be changed in place. A snapshot leaves the CA out, so you can build the cluster again with another key: delete every update key, take a snapshot, [restore it](#restore-a-snapshot) with a bootstrap file that has the new key, and create the update keys again.

## Take snapshots

A snapshot is one file with everything that the cluster agrees on: zones, settings, owners, credentials and the audit history. A new cluster can start from it. It does not have the nodes, join tokens and [cluster CA](#run-three-nodes), because a new cluster gets its own, or the cache, downloaded blocklists, logs, the bootstrap file, or the files that this one names.

Each node with a `snapshots.directory` in its [bootstrap file](#the-bootstrap-file) takes one every 24 hours and keeps the last 7. The first comes as soon as the node runs. Give at least two nodes a directory, and copy the files to another machine, because a snapshot on the disk that broke is no help. To choose another schedule for all nodes, with up to 8784 hours between snapshots and up to 1000 kept:

```sh
curl --user admin -X PUT --json '{"interval_hours": 6, "keep": 28}' $api/snapshot-schedule
```

With `"interval_hours": 0` there are no scheduled snapshots. `DELETE` on the same address brings the first schedule back. Like client access, the schedule [belongs](#owners) to whoever sets it.

To take one now, use either of these. Before a [new format](#upgrade) starts, the cluster does it by itself. The node that you ask writes it to its own directory. The schedule never deletes it, so delete it yourself:

```sh
cadastre snapshot
curl --user admin -X POST $api/snapshots
```

The first needs [a login](#log-in-as-yourself). `GET /v1/snapshots` lists what the node that answers has. Snapshots have no owner and no entry in the audit history.

The node answers queries as usual meanwhile. A file gets its name, such as `cadastre-dns-1-20270101T120000.000Z-scheduled.snapshot`, only once it is whole and on disk, so you can copy any `.snapshot` file at any time. The node goes by the name: it never deletes a file that you renamed, or one of another node. A snapshot dated in the future, which a wrong clock leaves behind, is neither counted nor deleted until then.

**Protect the files.** The secrets of update keys in them are encrypted with [the encryption key](#the-encryption-key), and API tokens and sessions are only hashes. Everything else can be read, such as your zones and who changed what. Only the user of the service can read the files at first. Keep the encryption key somewhere else, but keep it: a snapshot with update keys cannot be restored without it.

**If a scheduled snapshot fails,** because the disk is full for example, the node logs `a scheduled snapshot failed` with the reason and tries again every 5 minutes. It deletes old ones only after a new one succeeded. `last_error` in `GET /v1/snapshots` has the reason too. A disk that hangs gives no error, and neither does a node that is off, so let your monitoring watch both of these [metrics](#metrics). The second one is for a snapshot every 24 hours:

```promql
cadastre_snapshot_failed == 1
time() - cadastre_snapshot_scheduled_timestamp_seconds > 2 * 24 * 3600
```

## Restore a snapshot

Restoring makes a new cluster of one node, which others can then join. Use it when the whole cluster is lost, or to go back to an earlier state. If only one node is lost, [join another](#run-three-nodes) instead.

1. Stop every node of the old cluster that still runs. They cannot connect to the new one, but they would go on answering DNS from the old state, and could keep a [virtual IP](#share-a-virtual-ip) from it.
2. Write a [bootstrap file](#the-bootstrap-file), or take that of an old node. `encryption_key_file` must have the key of the old cluster. `data_dir` must be empty or missing, so move an old one away. `node.id` and the addresses can be the old ones or others.
3. Restore, as the user that the service runs as, and start the node:

   ```sh
   cadastre restore /var/backups/cadastre/cadastre-dns-1-20270101T120000.000Z-scheduled.snapshot
   cadastre serve
   ```

   `-bootstrap FILE`, before the snapshot, names a bootstrap file elsewhere.
4. Empty the `data_dir` of each other node, and [join it](#run-three-nodes) with a new join token.

API tokens, update keys, sessions and the history work as they did when the snapshot was taken. Whatever was changed later is gone, so a token that you revoked after that works again: revoke it once more. The emergency admin's password comes from the bootstrap file. Old join tokens do not work. [Virtual IPs](#share-a-virtual-ip) come back with their settings, so if the nodes have other IDs or addresses now, change `preferred_nodes` and `node_addresses`.

Servers that [copied a zone](#let-dns-software-read-a-whole-zone) may have a version from after the snapshot. Restoring raises the serial number of every zone by the seconds since the snapshot and an hour more, so that they fetch the restored one. If the clock is wrong while you restore, or a zone changed more often than once a second, delete their copies.

The command checks the whole snapshot before it writes anything. It refuses one that is damaged, that has a newer [format](#upgrade) than this version of Cadastre reads, or whose secrets need another encryption key. If it is interrupted, run it again.

## Renew the certificate

Replace the certificate and key files. New connections use them at once, with no restart. If the new pair cannot be used, the node logs an error and keeps the last good one.

## Use the API

`api/openapi.yaml` describes the API, which answers only over HTTPS. On a new node, log in as the emergency admin with HTTP basic authentication and the user name `admin`. For anything after that, [create an API token](#create-an-api-token) for each tool, and let people [log in as themselves](#log-in-as-yourself).

```sh
curl --user admin https://dns-1.example.com:8443/v1/status
```

`/v1/health` and `/v1/version` need no credentials. Health is about the node itself: a node without a leader still answers from its last known state, so it is healthy. In `/v1/status`, `quorum` says whether the cluster can make changes, as far as the node knows, `leader_id` is left out while the node reaches no leader, and `format` is about [upgrades](#upgrade). Every other request without valid credentials answers 401.

## Create an API token

Give each tool its own token, so that it gets only the role it needs and you can revoke it alone. From a new node to OpenTofu takes one request as the emergency admin:

```sh
curl --user admin --json '{"name": "opentofu", "role": "admin", "expires_at": "2027-12-31T00:00:00Z"}' https://dns-1.example.com:8443/v1/api-tokens
```

The answer has the token in `value`, and nothing shows it again: Cadastre keeps only its hash. Store it in your password manager, then [use OpenTofu](#use-opentofu) with it in `CADASTRE_TOKEN`. Other tools send it as a bearer token:

```sh
read -rs CADASTRE_TOKEN
curl --oauth2-bearer "$CADASTRE_TOKEN" https://dns-1.example.com:8443/v1/status
```

| Role | Can do |
|---|---|
| `admin` | Everything, including creating and revoking tokens. |
| `read-only` | Read everything in the API. Any change answers 403. |

**Expiry.** Every token needs one, in RFC 3339 form. From that time on it answers 401. It stays in the list until you delete it, and `PUT` with a later `expires_at` makes it work again. A new `expires_at` must be in the future.

**Revoke** a token with `DELETE` on `/v1/api-tokens/TOKEN_ID`. It stops working at once, but on a node that is [cut off](#when-nodes-fail) only when that is back. Only the token's [owner](#owners) can revoke it. If a token has leaked and someone else owns it, take it over, then delete it:

```sh
curl --user admin -X POST https://dns-1.example.com:8443/v1/api-tokens/TOKEN_ID/takeover
curl --user admin -X DELETE https://dns-1.example.com:8443/v1/api-tokens/TOKEN_ID
```

**Replace** a token by deleting it and creating one with the same name. The new one [owns](#owners) what the old one made. A token that you rename keeps what it owns, so do not rename the old token out of the way of a new one: the new one would own nothing. If a tool cannot be without a token for a moment, give its token a later `expires_at` instead.

**Lost answers.** Creating a token with a name that exists is refused with 409, even with the same settings, because its value cannot be shown again. If you lost the value, delete the token and create it again.

**Leaks.** Every token matches `cadastre_[A-Z2-7]{26}`, which you can give to a secret scanner.

## Log in as yourself

People log in with an identity provider that speaks OpenID Connect and offers the device-code flow, such as Pocket ID.

1. Create a client for Cadastre at the provider. Make it a public client, which has no secret, and allow the device-code flow. It needs no callback URL for Cadastre.
2. Tell Cadastre about it, and which of the provider's groups get which role:

   ```sh
   curl --user admin --json '{"issuer": "https://id.example.com", "client_id": "CLIENT_ID", "admin_groups": ["dns_admins"], "read_only_groups": ["family"]}' https://dns-1.example.com:8443/v1/identity-provider
   ```

3. Log in. The command prints an address and a code, and waits until you approve the login in a browser on any device:

   ```sh
   export CADASTRE_URL=https://dns-1.example.com:8443
   cadastre login
   cadastre status
   ```

`cadastre status` shows the node, whether it has a [quorum](#when-nodes-fail), and who you are logged in as. `cadastre logout` ends the session on the server, then deletes it from your computer. If it cannot reach the node, it keeps the session so that you can try again.

| `cadastre login` flag | Environment variable | Meaning |
|---|---|---|
| `-url` | `CADASTRE_URL` | The address of a node's API. It must be HTTPS. |
| `-ca-certificate-file` | `CADASTRE_CA_CERTIFICATE_FILE` | A PEM file with the only certificates to trust for the API. Without it, the command trusts what the system trusts. |

**The issuer** must be written exactly as the provider's `/.well-known/openid-configuration` writes it, including any slash at the end. That address and all those the document names must be HTTPS. The node and your computer must both reach them, and trust their certificates as the system does. The node finds the provider's address in its own zones or through its [upstreams](#forward-other-names), so it needs an upstream for a provider with a public name. Your computer uses its own resolver.

**Groups** come from the `groups` claim of the ID token, and must match exactly. Someone in groups of both roles is an admin. Someone in none is refused. A change of `admin_groups` or `read_only_groups` applies to every session at once, and a session whose groups have no role left can only log out. A change of someone's groups at the provider applies only at their next login.

**Sessions** last 8 hours. They are in `cadastre/session.json` in your configuration directory, `~/.config` on Linux and `~/Library/Application Support` on macOS, which only you can read. A session works as a bearer token, like an API token, and matches `cadastre_session_[A-Z2-7]{26}` for a secret scanner. A new login does not end your older sessions, but Cadastre keeps only the 10 newest of each person. To end everyone's, delete the identity provider and create it again, which only its [owner](#owners) can do. Another `issuer` or `client_id` ends them too.

**Who you are** to Cadastre is the provider's stable subject for you, not your name or email address. `cadastre status` shows it. What you create [belongs to you](#owners) by that subject and the issuer, so it stays yours when your name or address changes. If the issuer changes, you are someone else to Cadastre, and need a takeover for what you made before.

**When the provider is down,** nobody can log in with it. Sessions that exist, API tokens, the emergency admin and DNS do not need it.

## Failed logins

The fifth wrong password in a row for the emergency admin makes its address wait 1 second before the next login, and each further one doubles the wait, up to 1 minute. During the wait even the right password answers 429, and `Retry-After` says how many seconds are left. A successful login, or 15 minutes without a wrong password, ends the count.

The emergency admin is never locked out for good, and guesses from one address do not delay another. API tokens and logins with the identity provider are not affected. Logins whose ID token has a forged signature are counted by themselves, and wait in the same way.

Clients behind one proxy, or behind a router that forwards with its own address, such as a Tailscale subnet router, count as one address. If one of them keeps sending a wrong password, the right one gets 429 nearly every time from that address. Stop that client, or log in from another address. If the node itself is the router, a login from it to its own LAN address shares that address too, but one over loopback does not. That needs a loopback address in `api.listen`:

```sh
curl --user admin --resolve dns-1.example.com:8443:127.0.0.1 https://dns-1.example.com:8443/v1/status
```

## Create a zone

Create a zone, then its record sets. The answer to the first request has the zone's `id`:

```sh
api=https://dns-1.example.com:8443/v1
curl --user admin --json '{"name": "home.example"}' $api/zones
curl --user admin --json '{"name": "www.home.example", "type": "A", "ttl": 300, "values": ["192.0.2.10"]}' $api/zones/ZONE_ID/record-sets
dig @192.0.2.1 www.home.example
```

A change is in that node's DNS as soon as the request returns. Repeating a request changes nothing, and creating the same object twice returns the first one, with status 200 instead of 201. If someone else owns the first one, that is refused with 409. `PUT` replaces an object, and `DELETE` on a zone also deletes its record sets. Only [the owner](#owners) of an object can do either. A name or a type cannot be changed: delete the object and create another.

**Names.** `name`, `soa.primary_server` and `soa.mailbox` are always full names, with or without the trailing dot. Case never matters. A first label of `*` makes a wildcard, as RFC 4592 describes. Spaces work. A name with a dot inside a label, such as a printer called "HP 4.1", does not. Only a mailbox can have one, written `\.`: in `soa.mailbox` and in `RP`, `MG`, `MR` and `MINFO` values, such as `joe\.north.home.example.`.

**Values** use zone-file syntax:

| Type | Example value |
|---|---|
| `A` | `192.0.2.10` |
| `AAAA` | `2001:db8::10` |
| `CAA` | `0 issue "ca.example.net"` |
| `CNAME`, `DNAME`, `NS`, `PTR` | `www.home.example.` |
| `DS` | `60485 13 2` and a digest in hexadecimal |
| `HTTPS`, `SVCB` | `1 . alpn=h2,h3 ipv4hint=192.0.2.10` |
| `MX` | `10 mail.home.example.` |
| `NAPTR` | `100 10 "s" "SIP+D2U" "" _sip._udp.home.example.` |
| `SRV` | `0 5 5060 sip.home.example.` |
| `SSHFP` | `4 2` and a fingerprint in hexadecimal |
| `TLSA` | `3 1 1` and a digest in hexadecimal |
| `TXT` | `"v=spf1 -all"` |

Names in values must end with a dot, so that a short name is refused instead of guessed at. Write a space in one as `\032`. Strings need their double quotes, which JSON writes as `\"`.

Every other type that holds data works too, such as `LOC`, `OPENPGPKEY`, `SMIMEA` and `URI`. A value that is not valid is refused with what its type expects and an example. These types are refused:

| Type | Why |
|---|---|
| `SOA` | The zone's `soa` settings make it. |
| `RRSIG`, `NSEC`, `NSEC3`, `NSEC3PARAM`, `SIG`, `NXT` | Signing a zone makes them, and Cadastre does not sign its zones. |
| `ZONEMD` | It is a digest of one version of the zone, and storing it already makes a new version. |
| `DELEG`, `DELEGPARAM` | They have assigned numbers only since recently, and Cadastre does not know those yet. |
| `NULL` | RFC 1035 does not allow it in a zone. |
| `ANY`, `AXFR`, `IXFR` | They only exist in questions. |
| `OPT`, `TSIG`, `TKEY`, `NXNAME` | They only exist in messages. |

A type must have a name that Cadastre knows. The generic syntax of RFC 3597, `TYPE731` with `\# 4 0a000001`, does not work. In `HTTPS` and `SVCB`, write a parameter by its name, such as `alpn` and not `key1`. Numbers are for parameters without a name.

**Spelling.** `2001:db8::1` and `2001:DB8:0::1` are the same value, and so are names in another case and `HTTPS` parameters in another order. A record set cannot have the same value twice, however it is written. A read returns the spelling that you wrote.

**Long texts.** DNS holds a `TXT` value as strings of at most 255 bytes, which clients join without a space. The node splits a longer string into such parts, and a value can also have several strings of its own: `"first part" "second part"`.

**SOA.** The zone's `soa` settings make its SOA record, so it is not a record set. Every setting has a default, and the serial number increases by itself. `negative_ttl` is how long clients remember that a name does not exist, 300 seconds unless you change it.

**NS.** Cadastre creates no NS records. Give the zone's own name an `NS` record set if something reads it. An `NS` record set on a name below that delegates the name: the node then refers clients to those servers and does not answer for anything under it.

**CNAME.** The node follows a CNAME through all its zones, and then asks upstream for a target that they do not answer for. Without upstreams, the answer ends with the CNAME. A name with a CNAME can have no other record set, so the zone's own name cannot have one.

**DNAME.** A `DNAME` record set redirects every name below its own to the same name below the target, but not its own name. The node follows it like a CNAME. No name below it can have record sets.

**DS.** A `DS` record set belongs beside the `NS` record set that delegates a name, not at the zone's own name.

An answer too large for the UDP size that the client gave is sent truncated, and the client asks again over TCP.

## Create reverse records

Set `reverse_records` on an A or AAAA record set, and Cadastre generates a PTR record for each of its addresses:

```sh
curl --user admin --json '{"name": "2.0.192.in-addr.arpa"}' $api/zones
curl --user admin --json '{"name": "nas.home.example", "type": "A", "ttl": 300, "values": ["192.0.2.20"], "reverse_records": true}' $api/zones/ZONE_ID/record-sets
dig @192.0.2.1 -x 192.0.2.20
```

The PTR records change with their addresses, in the same change, and disappear with them. A wildcard cannot have the setting, because it has no name of its own. `PUT` without the setting turns it off.

**The reverse zone** can be at any label, such as `10.in-addr.arpa`, `2.0.192.in-addr.arpa` or `8.b.d.0.1.0.0.2.ip6.arpa`. The most specific one that you have gets the records. It can come later: the PTR records that waited for it appear when you create it.

**Several names for one address** all get a PTR record, in alphabetical order, with the lowest of their TTLs. Programs that want one name usually take the first. Set `reverse_records` on only one of the record sets if that matters. After 100 names, the rest get none.

**Records of your own win.** Cadastre never replaces a PTR record set that someone wrote. The address record set then shows the address and the reason in `reverse_conflicts`. The same happens when the reverse name has a CNAME, is below a DNAME, or is delegated by an NS record set, as in RFC 2317, and when a more specific zone answers for the name of the address record set. Once you delete what is in the way, the generated record appears. The other way round, creating a PTR record set replaces a generated one, but a [DNS update](#let-dns-software-change-records) cannot do that.

**A wildcard PTR** is no conflict: the generated record beats it for its own address. As RFC 4592 says, any specific name also takes others out of the wildcard. With `*.10.in-addr.arpa`, a record for `10.0.0.5` leaves the rest of `10.0.0.0/16` without an answer. Put the wildcard in the last label, such as `*.0.0.10.in-addr.arpa`, to avoid that.

**Generated record sets** are in the list of the reverse zone with `generated` set to true and without an owner. They cannot be changed, deleted or taken over: change the address record set instead. They do not stop you from deleting the reverse zone.

## Override part of a public domain

A zone is authoritative unless you say otherwise: a name that it does not hold does not exist. An overlay zone asks the upstreams for such a name instead, so you can hold some names of a public domain at home and still reach the rest. It needs [an upstream](#forward-other-names); without one, the node refuses those names.

```sh
curl --user admin --json '{"name": "example.com", "overlay": true}' $api/zones
curl --user admin --json '{"name": "nas.example.com", "type": "A", "ttl": 300, "values": ["192.0.2.20"]}' $api/zones/ZONE_ID/record-sets
```

Switch a zone either way with `PUT` and another `overlay`. Like every `PUT`, it replaces all the settings, so send the zone's `soa` too if you changed it. Leaving out `overlay` makes the zone authoritative. Devices can remember older answers until their TTL ends.

An overlay holds a name that has a record set of any type:

- **Other types of a held name are never asked upstream.** With only an `A` record set for `nas.example.com`, its `AAAA` answers "no data", so a public IPv6 address cannot bypass yours.
- **A wildcard holds every name it matches**, and so hides the public ones. As in any zone, `*.example.com` does not match `b.example.com` or names below it once you hold `a.b.example.com`. An overlay asks upstream for those.
- **The zone's own name** is asked upstream until you give it a record set, so the public website and mail servers of `example.com` keep working. The first record set there, even an `NS` one, hides all its public types. Copy those you need, such as `MX` and `TXT`. The SOA record is always the zone's own.
- **A `DNAME` record set holds every name below its own**, and an `NS` record set below the zone's own name holds its name and every name below it.
- **A more specific zone wins.** With an authoritative zone `lab.example.com` as well, nothing below that name is asked upstream.

A public "does not exist" comes with the public zone's SOA, and one from your zone with your SOA, which tells you who answered. When a public name does not exist but your zones have names below it, the answer is "no data", because "does not exist" would deny those too. CNAMEs inside an upstream's answer lead to public records, even when your zone holds the target.

**DNSSEC.** Local zones are not signed. If the public domain is, a client that validates DNSSEC itself rejects your overrides of it as forged, whichever server gives them. Most devices leave validation to their DNS server and are not affected. Some do it themselves, such as a Linux machine with `DNSSEC=yes` in systemd-resolved, or a resolver of its own that forwards to Cadastre. For those, turn validation off for the domain, or hold the names in a domain that is not signed. A record set at the zone's own name also hides the public `DNSKEY`, and then such clients reject every name in the domain.

## Owners

Whoever creates a zone, a record set, an upstream, a forwarding rule, a network, a client group, a filtering policy, a blocklist, an API token, an update key, a virtual IP or the identity provider owns it, and every read shows that in `owner`. Several tools can therefore share a zone: anyone with the admin role can add record sets to it, and nobody can change another's by accident.

| `kind` | `name` | Who it is |
|---|---|---|
| `api-token` | The token's name | Whoever uses a token of that name, now or later |
| `emergency-admin` | `admin` | The emergency admin |
| `update-key` | The key's name, in lower case and without a trailing dot | Whoever signs [DNS updates](#let-dns-software-change-records) with a key of that name, now or later |
| `person` | The identity provider's issuer, a `#`, and its stable subject for the person, such as `https://id.example.com#SUBJECT` | Someone who [logged in](#log-in-as-yourself), in any of their sessions |

A change or deletion by anyone else is refused with 409, and the message names the owner. To go ahead, take the object over first. That is a separate request, which changes only the owner:

```sh
curl --user admin -X POST $api/zones/ZONE_ID/record-sets/RECORD_SET_ID/takeover
```

`/takeover` after the address of any other object does the same for it. Taking a zone over leaves the record sets in it to their owners. A script can recognise a refusal that a takeover solves by its `type`, which is `urn:cadastre:problem:not-owner`.

A zone that holds record sets of others is not deleted, unless its owner adds `?force=true` to the `DELETE` request. That deletes them too. The refusal without it has the `type` `urn:cadastre:problem:zone-holds-others`.

**[Client access](#choose-who-may-ask)** belongs to whoever sets it, and its takeover is at `/v1/client-access/takeover`. The list that applies at first has no owner, so anyone with the admin role can replace it. The same holds for the [limits of the audit history](#see-who-changed-what), at `/v1/audit-retention/takeover`, and for the setting for [stale answers](#answer-while-every-upstream-is-down), at `/v1/stale-answers/takeover`.

**The [default filtering policy](#filter-by-client-group)** works the same way, with its takeover at `/v1/default-filtering-policy/takeover`. While there is none, anyone with the admin role can set it.

**Objects from an older version** of Cadastre, which recorded no owners, have no `owner`. Take each one over before you change it. [Generated record sets](#create-reverse-records) have none either, and cannot be taken over.

## Let DNS software change records

ExternalDNS, DHCP servers, ACME clients and `nsupdate` can change record sets over DNS itself, with updates as RFC 2136 describes. Each update must be signed with an update key, which says what it may change. The same key can let a tool [read a whole zone](#let-dns-software-read-a-whole-zone). Make one key for each tool:

```sh
secret=$(openssl rand -base64 32)
curl --user admin --json '{"name": "external-dns", "zones": ["home.example"], "names": ["*.apps.home.example"], "types": ["A", "AAAA", "TXT"], "secret": "'"$secret"'"}' $api/update-keys
```

| Setting | Meaning |
|---|---|
| `name` | What the tool calls the key: letters, digits, hyphens and underscores, with dots between them. Case and a trailing dot do not matter. |
| `algorithm` | `hmac-sha256`, which is the default, `hmac-sha384` or `hmac-sha512`. Give the tool the same one. Older algorithms, such as HMAC-MD5 and HMAC-SHA-1, are refused. |
| `secret` | 16 to 512 bytes in base64. You choose it, and nothing shows it again. |
| `zones` | The zones that the key may change. They need not exist yet. |
| `names` | The full names that it may change. `*.apps.home.example` stands for every name below `apps.home.example`, at any depth, but not for `apps.home.example` itself. Without the list, it is every name in the zones. |
| `types` | The record types that it may change. Without the list, it is every type. |
| `zone_transfers` | Whether it may also read its zones by zone transfer. It is `false` unless you set it. |

Then try it:

```sh
nsupdate -y "hmac-sha256:external-dns:$secret" <<'END'
server 192.0.2.1
zone home.example
update add web.apps.home.example 300 A 192.0.2.20
send
END
```

An update is made completely or not at all, and raises the zone's serial number once. If any part of it is outside the key's limits, all of it is refused.

**Owners.** The key [owns](#owners) the record sets that it creates. It cannot change those of others, and nobody else can change its own without a takeover. A new key with the name of a deleted one owns what the old one made, and a key that you rename keeps what it owns.

**Change the secret** with `PUT` and a new `secret`. The old one stops working at once. `PUT` replaces all the other settings too, but without a `secret` it keeps the one that the key has. `secret_version` increases with each new secret.

[ExternalDNS](#use-externaldns) and [OpenTofu's `hashicorp/dns` provider](#use-the-hashicorpdns-provider) have a section each.

**Refusals.** The node logs `a DNS update was refused` with the key, the code and the reason for every new update that has a good signature and reaches the zones. Of those that anyone could send, it logs only one a minute of each kind: updates with a wrong signature or form, and copies of a signed message, which include any update that could never be made, such as one that adds an SOA record.

| Answer | Why |
|---|---|
| `REFUSED` | The update is not signed, is outside the key's limits, would change another owner's record set or a generated one, or has a value that a record set cannot have. Or the client is outside the list of [who may ask](#choose-who-may-ask). |
| `NOTAUTH` with `BADKEY` | There is no key with that name, or it has another algorithm. |
| `NOTAUTH` with `BADSIG` | The secret is another one. |
| `NOTAUTH` with `BADTIME` | The clocks differ by more than the client allows, usually 5 minutes, or the node got the same message before. |
| `NOTAUTH` alone | There is no such zone. |
| `NXDOMAIN`, `YXDOMAIN`, `NXRRSET`, `YXRRSET` | A prerequisite of the update does not hold. |
| `SERVFAIL` | The node cannot make changes now. |

**Use TCP** if the tool can. Over UDP, an update can have at most 1232 bytes. If the answer over UDP is lost and the client sends the same message again, it gets `BADTIME` although the first one worked.

**What an update cannot do.** It cannot change the SOA record, or delete the last `NS` record of the zone's own name. As RFC 2136 says, adding a CNAME beside other records, or other records beside a CNAME, has no effect and is no error. It cannot ask for [reverse records](#create-reverse-records), but one that changes a record set with them changes the PTR records too. An update that would change or delete a [generated record set](#create-reverse-records), or add a value to it, is refused.

## Let DNS software read a whole zone

A client with an update key that has `zone_transfers` can copy a zone with AXFR (RFC 5936), over TCP only:

```sh
dig @192.0.2.1 -y "hmac-sha256:external-dns:$secret" home.example AXFR
```

It gets every record of the zone, also those that the key's `names` and `types` do not let it change, [generated PTR records](#create-reverse-records) and names below a delegation. All are from one moment, with the serial number that the SOA record has then. Changes that arrive in the meantime wait for the next transfer. Every message is signed, but nothing is encrypted.

A request for only the changes since a serial number (IXFR, RFC 1995) gets the whole zone too. If the client already has the latest version, it gets only the SOA record, and also over UDP, which tells it to ask again over TCP. The node does not tell other servers about changes with NOTIFY.

If you delete a zone and create it again, its serial number starts at 1. Delete the copies that other servers made of the old zone, or they keep it as the newer one.

| Answer | Why |
|---|---|
| `REFUSED` | The request is not signed, the key does not have `zone_transfers` or the zone, or an AXFR came over UDP. Or the client is outside the list of [who may ask](#choose-who-may-ask). |
| `NOTAUTH` with `BADKEY`, `BADSIG` or `BADTIME` | As for [an update](#let-dns-software-change-records), but the same request can come again. |
| `NOTAUTH` alone | There is no such zone. |
| `FORMERR` | An IXFR does not have the SOA record of the version that the client has. |
| `SERVFAIL` | The node is sending 32 zones on this address already, has not loaded its state, or has a record so large that it does not fit in a message with its signature. The log says which. |

The node logs `a zone transfer was refused` with the reason, at most once a minute. A client that stops reading for 4 seconds loses its connection, and the log then says `a zone transfer broke off`, also at most once a minute.

## Use ExternalDNS

ExternalDNS works with its `rfc2136` provider. If it wrote to another DNS server before, change only the server and the key. Cadastre is tested with version 0.24.0.

It learns which records exist from a [zone transfer](#let-dns-software-read-a-whole-zone), so its key needs `zone_transfers`. `types` needs those that your sources make, usually `A`, `AAAA` or `CNAME`, and `TXT`, in which it remembers what it made:

```sh
secret=$(openssl rand -base64 32)
curl --user admin --json '{"name": "external-dns", "zones": ["home.example"], "types": ["A", "TXT"], "zone_transfers": true, "secret": "'"$secret"'"}' $api/update-keys
kubectl -n external-dns create secret generic rfc2136-tsig --from-literal=keyname=external-dns --from-literal=algorithm=hmac-sha256 --from-literal=secret="$secret"
```

These are values for its Helm chart, for the routes of one Gateway:

```yaml
provider:
  name: rfc2136
env:
  - name: EXTERNAL_DNS_RFC2136_TSIG_KEYNAME
    valueFrom: {secretKeyRef: {name: rfc2136-tsig, key: keyname}}
  - name: EXTERNAL_DNS_RFC2136_TSIG_SECRET
    valueFrom: {secretKeyRef: {name: rfc2136-tsig, key: secret}}
  - name: EXTERNAL_DNS_RFC2136_TSIG_SECRET_ALG
    valueFrom: {secretKeyRef: {name: rfc2136-tsig, key: algorithm}}
sources: [gateway-httproute]
gatewayNamespace: gateways
domainFilters: [home.example]
policy: sync
registry: txt
txtOwnerId: k8s-lan
txtPrefix: _extdns.
extraArgs:
  - --gateway-name=edge
  - --rfc2136-host=192.0.2.1
  - --rfc2136-port=53
  - --rfc2136-zone=home.example
  - --rfc2136-axfr
  - --rfc2136-min-ttl=5m
```

**`--rfc2136-min-ttl`** is the TTL of every record set whose source sets none or a lower one. Without it, a source that sets none gets the TTL 0, and no client caches the answer. If a source sets a lower one, ExternalDNS sends its record set again at each interval, which changes nothing on the node.

**Record sets of others.** ExternalDNS skips a name that has a record set which, going by its TXT records, is not its own. Neither its log at the normal level nor the node's says so. If a route's name keeps another address, look at the `owner` of its record set. To give the name to ExternalDNS, [take the record set over](#owners) and delete it.

If ExternalDNS does try to change another owner's record set, for example without its registry, the node refuses that and logs whose it is. ExternalDNS sends up to 50 changes in one update, so one refused change stops the others with it, and it tries again at each interval.

**A new key** must have the name of the old one, or ExternalDNS can no longer change what it made.

## Use the hashicorp/dns provider

The `hashicorp/dns` provider of OpenTofu manages record sets with DNS updates. Configuration that you have for another DNS server works after you change the server and the key. Cadastre is tested with version 3.6.2. For new configuration, [Cadastre's own provider](#use-opentofu) can do more, such as creating zones and keys.

```sh
secret=$(openssl rand -base64 32)
curl --user admin --json '{"name": "tofu", "zones": ["home.example"], "secret": "'"$secret"'"}' $api/update-keys
```

```hcl
terraform {
  required_providers {
    dns = {
      source  = "hashicorp/dns"
      version = "~> 3.6"
    }
  }
}

provider "dns" {
  update {}
}

resource "dns_a_record_set" "int_wildcard" {
  zone      = "home.example."
  name      = "*.int"
  addresses = ["192.0.2.50"]
  ttl       = 300
}
```

The server and the key come from the environment:

```sh
export DNS_UPDATE_SERVER=192.0.2.1
export DNS_UPDATE_TRANSPORT=tcp
export DNS_UPDATE_KEYNAME=tofu.
export DNS_UPDATE_KEYALGORITHM=hmac-sha256
export DNS_UPDATE_KEYSECRET="$secret"
tofu apply
```

The key's name needs the dot at its end here. The provider knows `hmac-sha256` and `hmac-sha512`, but not `hmac-sha384`.

**A state from another server** still fits. The first plan finds none of the record sets in an empty zone, and creates them all.

**Use TCP.** The provider sends updates over UDP unless you set `DNS_UPDATE_TRANSPORT=tcp`. Over UDP an update can have at most 1232 bytes, about 25 addresses, and a larger one fails with `FORMERR`. If an answer is lost, the provider repeats the update without a signature and reports `REFUSED`, although the first one may have worked.

**Another TTL** makes the provider delete the record set and create it again, so the name does not exist for a moment.

**Record sets of others**, such as those of ExternalDNS in the same zone, are safe: creating, changing or deleting one fails with `REFUSED`, and the node's log names the owner. The provider has no takeover, so [take the record set over](#owners) through the API. That makes you the owner and not the key, so delete it then, and let the provider create it.

## See who changed what

The audit history has an entry for every change: who made it, when, by which route and from which address, and the object before and after. The `route` is `api`, `join` for a [node that joined](#run-three-nodes), whose writer is its join token, `dns-update` for a [DNS update](#let-dns-software-change-records), whose writer is its update key, or `cluster` for what a node does by itself, whose writer is that node: `say-version` when it runs another version, and `start-format` when a [new format](#upgrade) starts. Any token can read it, also a read-only one. To find out why a name stopped working:

```sh
curl --user admin "$api/audit-history?object=www.home.example"
```

The latest entry comes first. These filters can be combined:

| Filter | Chooses |
|---|---|
| `object` | An object by its ID or name. A DNS name can have any spelling, and finds the record sets of every type. Use the ID to follow an object through a new name. |
| `writer`, `writer_kind` | A writer by the name and `kind` of an [owner](#owners). |
| `since`, `until` | Times in RFC 3339 form, such as `2027-01-31T00:00:00Z`. An entry from exactly `since` is included, one from exactly `until` is not. |
| `limit` | The most entries in one answer: 100, or up to 1000 if you ask. |
| `before` | The next page: send the `next` of the previous answer. The last page has no `next`. |

`action` is what the request asked for, which can be about another object than the entry's. Deleting a zone also makes a `delete-zone` entry for each record set in it. Renaming a token also makes a `replace-token` entry for each object it owns, because their owner has another name, and renaming an update key makes `replace-update-key` entries in the same way. A DNS update makes an `update-record-sets` entry for each record set that it changes. A request that changes nothing makes no entry. The `serial` of a zone is in no entry.

These have entries too:

- **Takeovers.** `before` and `after` show both owners.
- **Refused changes** to an object of another owner, also by a DNS update, and refused deletions of a zone with record sets of others. `refused` has the reason. A tool that keeps trying from one address gets one entry an hour for the same refusal. Other refusals, such as an invalid value, a name that is taken, a read-only token or an update outside its key's limits, have none.
- **Logins of the emergency admin**, as `log-in`. Every request with the password is a login, so each node records the first one from an address and then at most one an hour. Wrong passwords have no entry. If a node cannot record a login, for example without a leader, it lets the emergency admin in and logs a warning.
- **Logins of people**, as `create-session`, and their logouts, as `delete-session`. A session that a change of the identity provider or an 11th login ends has an entry with that action. One that expires has none.

Secrets are in no entry. `secret_changed` says that an object got a new one. A `before` or `after` larger than 384 KiB, which only a very long filtering policy or padded values reach, is left out, and `omitted` says so.

**Limits.** An entry is removed after 90 days, or earlier when all entries together take more than 32 MiB, the oldest first. Every node holds them in memory. To choose other limits, from 1 to 3650 days and from 1 to 256 MiB:

```sh
curl --user admin -X PUT --json '{"max_age_days": 365, "max_size_mib": 64}' $api/audit-retention
```

A lower limit removes entries at once and for good. `DELETE` on the same address brings the first limits back. Like client access, the limits [belong](#owners) to whoever sets them.

Keep the clocks of the nodes right. A node gives each change the time of its own clock. If that is far ahead, older entries look too old and are removed. If it is more than the 90 days behind, the entry itself looks too old and is not shown. The node logs `the clock of this node is behind, or that of the node that made an earlier change was ahead` when its time is more than a minute before the latest entry's.

The history starts with the version of Cadastre that brought it. Earlier changes have no entries.

## Forward other names

A name that is in none of the zones goes to an upstream. So does one that [an overlay zone](#override-part-of-a-public-domain) does not hold, and the target of a CNAME that leads out of your zones. Until you create an upstream, the node refuses such names. Some domains can go to [upstreams of their own](#send-a-domain-to-certain-upstreams), and the node answers [special names](#names-that-never-leave-the-network) itself.

```sh
curl --user admin --json '{"name": "1-quad9", "address": "9.9.9.9", "protocol": "dot", "tls_name": "dns.quad9.net"}' $api/upstreams
curl --user admin --json '{"name": "2-cloudflare", "address": "1.1.1.1", "protocol": "doh", "tls_name": "cloudflare-dns.com"}' $api/upstreams
```

| `protocol` | How the upstream is asked | Usual port |
|---|---|---|
| `plain`, the default | DNS over UDP and TCP, which anyone on the way can read and change | 53 |
| `dot` | DNS over TLS | 853 |
| `doh` | DNS over HTTPS, at `path`, which is `/dns-query` unless you set it | 443 |

An address is always an IP address, so that a node can start without DNS. It can have a port, such as `192.0.2.1:5353`. Upstreams must resolve names for others, as public resolvers and most routers do. Never use a Cadastre node as its own upstream.

**Certificates.** `dot` and `doh` need `tls_name`, the host name that the upstream's certificate must have. If the certificate has another name, has expired or is from an authority that the system does not trust, the node sends that upstream no questions. For an upstream with a private authority, add that to the system's certificates, or name a file with every authority to trust, including the [identity provider's](#log-in-as-yourself), in the environment variable `SSL_CERT_FILE`. A change of either needs a restart.

**Encrypted and plain upstreams together.** The node never asks an encrypted upstream over plain DNS. As long as there is any encrypted default upstream, it also leaves out every plain one, even if no encrypted one answers. To have a plain one asked too, set `mix_with_encrypted` to `true` on it. Your internet provider can then read the questions that go there.

Deleting the last encrypted default upstream, even for a moment to replace it, sends all questions to the plain ones that were left out. The node then logs `no encrypted default upstream is left, so questions go over plain DNS`. To avoid that, delete the plain ones first, or create the new encrypted one before you delete the old one. In OpenTofu, `create_before_destroy` does that if the new one has another name.

**Failover.** Upstreams are asked in the order of their names. The next one is asked when one gives no answer in 1.5 seconds, or less if there are more than three, or answers with an error. One that gives no answer, cannot be connected to, or answers with an HTTP error is out of use at once, and later questions go straight to the others. The node checks it in the background, first at once and then at least every 5 seconds, by asking for the name servers of the root. Any DNS answer brings it back. So a single lost packet has hardly any effect, and an upstream that answers only with DNS errors stays in use. One that passes these checks but ignores three questions in a row stays out of use for longer each time, up to 30 seconds. When every upstream is out of use, the node still asks them all.

When none answers, the client gets [a stale answer](#answer-while-every-upstream-is-down) or, within 5 seconds, SERVFAIL. The node logs `no upstream answered` with the reasons, at most once a minute. It asks again for the same name after a second, or after 30 seconds if it had a stale answer. At most 4096 questions wait for upstreams at once. More get a stale answer or SERVFAIL at once, and the node logs `too many questions are waiting for upstreams`, also at most once a minute.

**Cache.** Each node remembers answers for as long as their TTL says, in up to 128 MiB of memory, and drops those that were unused for longest when that is full. "Does not exist" and "no data" are remembered for as long as the public zone's SOA says, but for 3 hours at most. Answers past their TTL stay as long as they may be used as stale ones, or until the space is needed. A restart empties the cache. Changing the default upstreams does not, so restart the node if the old one gave wrong answers.

**DNSSEC.** Cadastre does not validate answers. It passes DNSSEC records and the upstream's verdict (the AD flag) to clients that ask for them, so choose upstreams that validate, and ask them over `dot` or `doh`. Over plain DNS, anyone on the way can change both.

## Send a domain to certain upstreams

A forwarding rule sends a domain and everything below it to the upstreams that it names. This one sends the names of a tailnet to Tailscale's resolver, which the node reaches if Tailscale runs on its machine:

```sh
curl --user admin --json '{"name": "tailscale", "address": "100.100.100.100", "only_for_rules": true}' $api/upstreams
curl --user admin --json '{"domain": "ts.net", "upstream_ids": ["UPSTREAM_ID"]}' $api/forwarding-rules
```

- **The most specific rule wins.** With a second rule for `lab.ts.net`, the first one does not cover `nas.lab.ts.net`.
- **No other upstream is ever asked** for these names, even when none of the rule's own answers. The client then gets [a stale answer](#answer-while-every-upstream-is-down) or SERVFAIL.
- **`only_for_rules`** keeps an upstream from being asked for any other name. Without it, the upstream is a default one too, which is asked for every name that no rule covers, except [special names](#names-that-never-leave-the-network). Set it when you create a private resolver, or that is asked public names until you do.
- **A plain upstream** that a rule names is asked for the rule's domain even while there are encrypted upstreams. It does not need `mix_with_encrypted`.
- **Several upstreams** in one rule are asked in the order of their names, with the same failover as the default ones.
- **Reverse domains** work like any other. For the addresses `192.168.0.0/16`, the domain is `168.192.in-addr.arpa`. Private ones [need a rule](#names-that-never-leave-the-network) to reach a router.
- **Local zones come first.** A rule has no effect on names that an authoritative zone covers. For an overlay zone, it applies to the names that the zone does not hold.

A new rule, or one with other upstreams, applies at once, also to names that are in the cache. An upstream that a rule names cannot be deleted: delete the rule or give it other upstreams first. The refusal has the `type` `urn:cadastre:problem:upstream-in-rule`.

## Names that never leave the network

Some names mean nothing to a public resolver, and asking it would tell it about your internal addresses. The node answers these itself, and needs no upstream for them:

| Name | Answer |
|---|---|
| Reverse names of private addresses (`10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, `fd00::/8`), of `100.64.0.0/10`, which Tailscale uses, and of loopback, link-local, documentation (`192.0.2.0/24`, `198.51.100.0/24`, `203.0.113.0/24`, `2001:db8::/32`), `0.0.0.0/8`, `255.255.255.255` and `::` addresses | Does not exist |
| `localhost` and names below it | `127.0.0.1` and `::1` |
| `home.arpa`, `service.arpa`, `internal`, `test`, `invalid`, `local`, `onion`, `9.3.3.3.3.eth-addr.arpa`, and names below them | Does not exist |
| `resolver.arpa` and names below it | No data |

The own names of the reverse domains, `home.arpa` and `service.arpa` answer "no data". Only the DS records of `home.arpa` and `service.arpa` are asked upstream, which reveals nothing about your network.

**Your zones and forwarding rules win.** Create a zone, such as `home.arpa` or `10.in-addr.arpa`, to hold such names yourself. [An overlay zone](#override-part-of-a-public-domain) does not send the special names that it lacks to the default upstreams: only a rule does that. To ask a router that knows the names of its DHCP clients, send it the reverse domain of your network with a forwarding rule:

```sh
curl --user admin --json '{"name": "router", "address": "192.168.1.1", "only_for_rules": true}' $api/upstreams
curl --user admin --json '{"domain": "1.168.192.in-addr.arpa", "upstream_ids": ["UPSTREAM_ID"]}' $api/forwarding-rules
```

The rule is needed even if the router is already a default upstream. In that case, name that upstream in the rule. Each private range that you use needs its own rule, such as `d.f.ip6.arpa` for `fd00::/8`. A rule for a domain that the router serves, such as `internal`, works in the same way.

**DNSSEC.** These answers are not signed. A client that validates DNSSEC itself can reject them, unless it leaves these domains out, as systemd-resolved does for most of them.

A device can remember "does not exist" for up to 3 hours, so it may take that long to notice a new zone or rule. A [filtering policy](#filter-by-client-group) applies to special names too, so one that blocks every name (`.`) also blocks `localhost`.

## Answer while every upstream is down

When no upstream for a name answers, or all of them answer with errors, the node uses the last answer it had, even if its TTL has ended. Such a stale answer has a TTL of 30 seconds. While the upstreams still have a chance to answer, a client waits up to 1.8 seconds before it gets one. When an upstream is back, a fresh answer replaces the stale one within about 30 seconds.

A stale answer can be up to 1 day past its TTL. To change that, set another number of seconds, up to 7 days (604800). `0` turns stale answers off:

```sh
curl --user admin -X PUT --json '{"max_age": 259200}' $api/stale-answers
```

`DELETE` on the same address brings the default back. Stale answers come from the cache, so a restart or a full cache loses them, and a name that was not asked before gets SERVFAIL.

## Choose who may ask

At first, only these addresses may ask: private (`10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, `fc00::/7`), loopback, link-local, and Tailscale's `100.64.0.0/10`. Everyone else gets REFUSED, for your own zones and for DNS updates too. Your own list replaces that one completely:

```sh
curl --user admin -X PUT --json '{"allowed_ranges": ["192.168.0.0/16", "127.0.0.0/8", "2001:db8:1::/48"]}' $api/client-access
```

Devices often ask over IPv6 from a public address. If yours do, add your network's prefix. `DELETE` on the same address brings the first list back.

## Limits for each client

One client that is broken, slow or hostile cannot use up a node. No setting changes these limits:

| Limit | What happens above it |
|---|---|
| 64 open connections from one address, for DNS over TCP, for the API and for the metrics, each counted by itself | The node closes a new one at once, and logs `a client has too many connections, and gets no more`. |
| 256 open connections from one IPv6 prefix (`/64`), counted the same way, because one machine can use every address in it | The same. |
| 512 open connections in all, for each address and port of DNS, the API and the metrics | A new one waits until another ends. |
| 128 connections to the cluster's port that have not shown a certificate yet, for 10 seconds each, and 16 of machines that want to join | The node closes a new one at once. |
| 16 questions in progress on one DNS connection | The node reads the next one after an answer. |
| 10 seconds without a question on a DNS connection | The node closes it, as RFC 7766 allows. |
| 4 seconds for a client to take a DNS answer, or 30 seconds for each part of an API answer | The node closes the connection. |
| 10 seconds for a client of the API to finish the TLS handshake, and then the header of its request | The node closes the connection. |

All clients behind one router with NAT, or behind one proxy, share an address and so its 64 connections. DNS over UDP needs no connection and has no such limit.

## Filter by client group

A filtering policy says which names to block, itself or with [blocklists](#subscribe-to-blocklists), a client group says who gets that policy, and a network is an address range with a name, which groups can use:

```sh
curl --user admin --json '{"name": "lan", "address_range": "192.168.1.0/24"}' $api/networks
curl --user admin --json '{"name": "family", "block": ["ads.example.net"], "allow": ["good.ads.example.net"]}' $api/filtering-policies
curl --user admin --json '{"name": "everyone", "network_ids": ["NETWORK_ID"], "filtering_policy_id": "POLICY_ID"}' $api/client-groups
curl --user admin --json '{"name": "workstation", "address_ranges": ["192.168.1.20/32"]}' $api/client-groups
```

Here everyone on the network has the policy `family`, except the workstation, for which nothing is filtered.

**Which group.** A group has the clients of its networks and of its own `address_ranges`. A client in several groups gets the one with the most specific range, so `192.168.1.20/32` wins over `192.168.1.0/24`. Two groups cannot have the same range: a change that would do that is refused with 409. To move a range to another group, take it out of the first one before you add it to the other. A device that also asks over IPv6 needs its IPv6 range in the same group.

**No group.** A group without a `filtering_policy_id` is never filtered. Neither are clients in no group, until you set a default policy for them:

```sh
curl --user admin -X PUT --json '{"filtering_policy_id": "POLICY_ID"}' $api/default-filtering-policy
```

`DELETE` on the same address removes the default again.

**Entries.** Each entry in `block` and `allow` covers a domain and everything below it, so write `example.com` and not `*.example.com`. An allow entry always wins, even over a more specific block entry. The entry `.` covers every name, so a policy that blocks it lets through only what it allows.

**CNAMEs.** When the name asked for has no entry, every CNAME target in the upstream's answer is checked too, and a blocked one blocks the whole answer. Allowing the name asked for also allows whatever its CNAMEs lead to. Allowing a target allows only that target, so a blocked one behind it still blocks the answer.

**The answer** for a blocked name is `0.0.0.0` for `A`, `::` for `AAAA`, and "no data" for other types. With `"blocked_answer": "nxdomain"` in the policy, the name does not exist instead. When your zones or the policy's allow entries have names below the blocked one, it answers "no data" even then, because "does not exist" would deny those too. Clients may remember that a name is blocked for 10 seconds, so a new allow entry works almost at once. A new block entry works when the client forgets the public answer.

**Your own zones are never filtered**, and neither is what a CNAME in them leads to. A name that falls through [an overlay zone](#override-part-of-a-public-domain) is filtered like any public name.

**In use.** A network that a group has cannot be deleted, and neither can a policy that a group has or that is the default. Networks, groups, policies and the default each have [an owner](#owners).

**Tailscale.** A subnet router forwards queries from the tailnet with its own LAN address, unless you turned that off (`--snat-subnet-routes=false`). Cadastre then sees all those devices as that one address: they share the policy of the router's group, and no group can tell them apart. Clients that reach a node over the tailnet directly, because the node runs Tailscale itself, keep their own addresses from `100.64.0.0/10`, and can have groups of their own.

## Subscribe to blocklists

Create a blocklist with the address of a list, then give its ID to the policies that should block what it has:

```sh
curl --user admin --json '{"name": "ads", "url": "https://lists.example.com/ads.txt"}' $api/blocklists
curl --user admin -X PUT --json '{"name": "family", "blocklist_ids": ["BLOCKLIST_ID"], "allow": ["good.ads.example.net"]}' $api/filtering-policies/POLICY_ID
```

Like every `PUT`, the second one replaces all the settings. Several policies can have the same list, and a policy can have several lists. An allow entry of the policy wins over every list. A list cannot be deleted while a policy has it.

**Formats.** A list can have one domain on each line, be a hosts file, or have adblock rules of the form `||example.com^`. In each, a name covers the domain and everything below it. In a hosts file, only names with the address `0.0.0.0`, `::`, or a loopback address count. Any other line is skipped and counted, such as other adblock rules, exceptions (`@@`), wildcards, and names without a dot.

**Updates.** Each node downloads every list for itself, as soon as you create it and then every 6 hours, and asks only for what has changed. After a failure it tries again in a minute, then waits twice as long each time, up to an hour. A new version takes effect at once, while queries go on. To check a list now, on the node that you ask:

```sh
curl --user admin -X POST $api/blocklists/BLOCKLIST_ID/download
```

**A bad update is rejected**, and the last good copy stays in use. That is one that does not arrive whole, has no domains, is larger than 64 MiB, has more than 2,000,000 domains, or has less than half as many domains as the last good copy. If a list really became that small, change its `url`, which makes it another list. A `#` and any text at the end is enough, such as `https://lists.example.com/ads.txt#2`. The last good copy stays in use until the first download from the new address.

**Restarts.** The last good copies are in `blocklists` in `data_dir`. A node loads them before it answers its first query, and needs no internet for that. Until a list was downloaded once, it blocks nothing.

**Status.** Each node reports what it has of every list: the version, which is the SHA-256 of the file, the number of domains and of skipped lines, and why the last check failed, if it did:

```sh
curl --user admin $api/blocklist-status
```

**Addresses.** The node finds the host of a list in its own zones or through its [upstreams](#forward-other-names), never with the resolver of its machine, so it needs an upstream for a public list. Filtering does not apply to that. An `https` list needs a certificate that the system trusts, and is never fetched from an `http` address that it redirects to. A `url` cannot have a user name or a password.

## Compare with the DNS server you replace

`cadastre replay` asks two DNS servers the same captured queries and reports the answers that differ in a way that matters. Use it before you move clients from Technitium to Cadastre:

```sh
cadastre replay -old 192.0.2.2 -new 192.0.2.1 -accept accepted.txt queries.csv
```

It needs no login, and runs on any computer that both servers answer. It sends only ordinary queries over UDP, or TCP for a long answer, so it changes no setting or record on either server. Both do put the answers in their caches, ask their upstreams, and log the queries if they log any.

| Flag | Meaning |
|---|---|
| `-old`, `-new` | The two servers, each an IP address with an optional port. |
| `-accept` | A file with [differences that you accept](#accept-differences). |
| `-rate` | How many questions each server gets in a second at most, 8 by default. One with a long answer goes out twice, over UDP and then TCP. |
| `-timeout` | How long to wait for an answer, `5s` by default. A server that does not answer is asked once more. |
| `-show-expected` | List the expected differences too, instead of only counting them. |

**Technitium limits its clients.** As shipped, it answers one IPv4 address at most 600 queries a minute, and drops the rest, which the report would show as `no-answer-from-old`. The default rate stays below that, so 10,000 questions take about 20 minutes. To go faster, add the computer's address to the list that bypasses the limit, in Technitium's settings, and raise `-rate`.

It ends with exit code 0 if there are no differences left to look at, 3 if there are, 2 if it was called in a wrong way, and 1 if it failed for another reason.

### Captured queries

A file is CSV. Its first line names the columns, in any order:

```csv
Domain,Type
www.example.com,A
nas.int.example.com,AAAA
```

`Type` is a name or a number. If there is a column `Class`, only the class `IN` is asked. Other columns are ignored. Each question is asked once, however often it is in the files. Zone transfers, `ANY` and lines that cannot be used are skipped, and the report counts them and says where the first one is.

**[Special names](#names-that-never-leave-the-network) are always asked too**: reverse names of private and other special addresses, `localhost`, `home.arpa`, and a name below each special domain, such as `internal` or `local`. Cadastre answers these itself. Servers often treat these differently, and captured queries can lack them. The report marks a difference in one with `not captured`, as no client is known to have asked for it. It still counts for the exit code, until you accept it.

**From Technitium.** This is the format that Technitium 13.4 and later export, so use its file as it is:

1. Install the DNS app *Query Logs (Sqlite)*, if you have not, and let it log for some days. As shipped, it keeps only the last 10,000 queries and 7 days: raise `maxLogRecords` in its config first.
2. In the web console, open *Logs*, then *Query Logs*, choose the app and a period, and select *Export*. Or use its API, with a token that may view logs:

   ```sh
   curl --fail --get http://192.0.2.2:5380/api/logs/export \
     --data-urlencode "token=$TECHNITIUM_TOKEN" \
     --data-urlencode "name=Query Logs (Sqlite)" \
     --data-urlencode "classPath=QueryLogsSqlite.App" \
     --data-urlencode "start=2026-12-16T00:00:00Z" \
     --data-urlencode "end=2026-12-23T00:00:00Z" \
     --output queries.csv
   ```

3. Do this on every server that clients ask, and give `cadastre replay` all the files.

The file shows which device asked for what, so do not share it. A later export also has the queries of the replay itself: choose an `end` before it.

**Which client asks matters.** Every question comes from the computer that runs the command, so both servers answer as they would for that computer. If you have several [client groups](#filter-by-client-group), run it once from each, with the queries of that group: add `clientIpAddress` to the export for a single device.

### Read the report

Each difference is one line with its cause, name and type, and what both servers said. The lines are grouped by cause:

| Cause | Meaning |
|---|---|
| `blocked-by-old`, `blocked-by-new` | Only that server blocks the name. |
| `blocked-differently` | Both block it, with different answers, such as `0.0.0.0` and `NXDOMAIN`. |
| `missing-name-on-old`, `missing-name-on-new` | Only that server says that the name does not exist. |
| `missing-records-on-old`, `missing-records-on-new` | Only that server says that the name has no records of the type. |
| `different-local-answer` | The values differ, and one of them is a private or Tailscale address or comes from a zone that the server holds. |
| `different-answer` | Any other values that differ. |
| `error-from-old`, `error-from-new`, `error-from-both` | A server answered an error, such as `SERVFAIL`. When both do, nothing was compared. If both say `REFUSED` to everything, they do not let this computer ask. |
| `no-answer-from-old`, `no-answer-from-new`, `no-answer-from-both` | A server did not answer in time, or its answer could not be used. For a local CNAME, that can be about its target, which is asked for separately and then named in front. |

A difference counts only if it is still there when both are asked again. These are expected, so they are only counted:

- different public addresses for a name, as content networks give, also inside `HTTPS` and `SVCB` records, and behind a local CNAME;
- the same records, reached through other CNAMEs;
- a difference that was gone when asked again. If there are many, a server fails now and then: see which with `-show-expected`.

TTLs, the order of records, upper and lower case in names, and the serial number of a zone are not compared. Neither are flags, such as the one for a validated answer, nor records outside the answer section.

A name counts as blocked if the answer is `0.0.0.0` or `::`, or if the server says so. Technitium does while *Allow TXT Blocking Report* is on, which it is by default. Without it, a name that Technitium blocks with `NXDOMAIN` looks like a missing name, and one that it blocks with an address of your own can even count as a rotating public address, so leave it on for the replay.

### Accept differences

A report is also a file of accepted differences: add its lines to your file, and later runs show only new ones. Lines that start with `#` are comments, so you can say why:

```text
# The NAS gets a new address with the move.
different-local-answer nas.int.example.com. A 192.168.1.5 => 192.168.1.6
# Cadastre has a stricter list.
blocked-by-new *.ads.example.com *
missing-name-on-new old-printer.int.example.com. A
```

A line has a cause, a name and a type. `*.` in front of a name means every name below it, and `*` alone every name or type. A comment can follow after a space and a `#`. The values are only for `different-local-answer` and `different-answer`: with them, the line covers exactly these values, so another change is reported again. Without them, it covers any values.

**Values that change by themselves** are not in the line, so that it still covers the difference tomorrow. `(public-address)` stands for one or more public addresses of any value, and an `HTTPS` or `SVCB` record is written without its public hints and `ech`. What the servers said comes after the `#`:

```text
different-local-answer www.example.com. A 192.168.1.5 => (public-address) # old: 192.168.1.5; new: 192.0.2.80
```

If a zone of the server has the name as a CNAME, `behind` and its target follow, with the next target too if that is a CNAME in such a zone, and so on. Values that come from a zone of the server itself are always written in full. Copy the values as the report writes them: a public address that you fill in yourself covers only one from such a zone.

## Use OpenTofu

The provider manages zones, record sets, upstreams, forwarding rules, stale answers, client access, audit retention, the query log, the snapshot schedule, networks, client groups, filtering policies, blocklists, API tokens, update keys, virtual IPs and the identity provider. It is in no registry yet, so build it and put it where OpenTofu looks for local providers. The version directory can have any version number:

```sh
dir=~/.terraform.d/plugins/registry.opentofu.org/north-lab/cadastre/0.1.0/$(go env GOOS)_$(go env GOARCH)
mkdir -p "$dir"
go build -o "$dir/" ./cmd/terraform-provider-cadastre
```

Build it from the same version as the node, and again when you upgrade the node: an older provider refuses types and values that only a newer node knows.

OpenTofu then uses that copy and never asks a registry for this provider. `.terraform.lock.hcl` holds its checksum, so after a new build with the same version, delete the provider's entry from that file and run `tofu init` again.

Describe a zone and a record set in `main.tf`:

```hcl
terraform {
  required_providers {
    cadastre = {
      source = "north-lab/cadastre"
    }
  }
}

provider "cadastre" {
  url = "https://dns-1.example.com:8443"
}

resource "cadastre_zone" "home" {
  name = "home.example"
}

resource "cadastre_record_set" "www" {
  zone_id = cadastre_zone.home.id
  name    = "www.home.example"
  ttl     = 300
  a       = ["192.0.2.10"]
}
```

Give an admin token in the environment, so that it is in no file, then apply. [Create an API token](#create-an-api-token) shows how to make the first one:

```sh
read -rs CADASTRE_TOKEN && export CADASTRE_TOKEN
tofu init
tofu apply
dig @192.0.2.1 www.home.example
```

| Provider setting | Environment variable | Meaning |
|---|---|---|
| `url` | `CADASTRE_URL` | The address of a node's API. It must be HTTPS. Use an IP address if the name is one that Cadastre serves. |
| `token` | `CADASTRE_TOKEN` | An API token. A read-only one is enough for `tofu plan`. |
| `password` | `CADASTRE_PASSWORD` | The emergency admin's password, in place of a token. |
| `ca_certificate_file` | `CADASTRE_CA_CERTIFICATE_FILE` | A PEM file with the only certificates to trust. Without it, the provider trusts what the system trusts. |

Give either a token or a password. One in the provider block wins over both environment variables.

**Zones** have the settings of the API: `name`, `overlay`, which is false unless you set it, and `soa`, whose settings each have a default. Removing one from the configuration gives it its default again. Changing `overlay` keeps the zone and its record sets.

**Record sets** take `zone_id`, `name`, `ttl` and their values, all required. Seven types have a field of their own, without zone-file syntax. The field makes the type, so leave `type` out:

| Field | Value |
|---|---|
| `a`, `aaaa` | A list of addresses. |
| `caa` | A list of objects with `flags`, `tag` and `value`. |
| `cname` | One name. |
| `mx` | A list of objects with `preference` and `exchange`. |
| `srv` | A list of objects with `priority`, `weight`, `port` and `target`. |
| `txt` | A list of texts of any length, without extra quotes. |

```hcl
resource "cadastre_record_set" "mail" {
  zone_id = cadastre_zone.home.id
  name    = "home.example"
  ttl     = 300
  mx      = [{ preference = 10, exchange = "mail.home.example." }]
}
```

For any other type, set `type` and `values`, as in the API. Strings then need their own double quotes: `values = ["0 issue \"ca.example.net\""]`. This form also works for the seven types. The state always has both forms, so changing from one to the other plans nothing. The order of the values has no meaning, and another spelling of the same value plans nothing. Names in values need their trailing dot in both forms.

A field is null when it cannot show the values, such as a TXT that is not UTF-8. `values` always has everything.

**[Reverse records](#create-reverse-records)** come with `reverse_records = true` on an A or AAAA record set. OpenTofu does not manage the PTR records themselves: they are in no plan and cannot be imported. If something else is in the way of one, each plan and apply warns with the reason.

```hcl
resource "cadastre_record_set" "nas" {
  zone_id         = cadastre_zone.home.id
  name            = "nas.home.example"
  ttl             = 300
  a               = ["192.0.2.20"]
  reverse_records = true
}
```

**Upstreams** take `name` and `address`, and optionally `protocol`, `tls_name`, `path`, `mix_with_encrypted` and `only_for_rules`. **Client access** takes `allowed_ranges`, whose order has no meaning:

```hcl
resource "cadastre_upstream" "quad9" {
  name     = "1-quad9"
  address  = "9.9.9.9"
  protocol = "dot"
  tls_name = "dns.quad9.net"
}

resource "cadastre_client_access" "lab" {
  allowed_ranges = ["192.168.0.0/16", "127.0.0.0/8"]
}
```

There is only one client access, so use one block for it. Deleting that block brings the first list back.

**Forwarding rules** take `domain` and `upstream_ids`, whose order has no meaning. **Stale answers** take `max_age`, and there is only one of those too:

```hcl
resource "cadastre_upstream" "tailscale" {
  name           = "tailscale"
  address        = "100.100.100.100"
  only_for_rules = true
}

resource "cadastre_forwarding_rule" "tailnet" {
  domain       = "ts.net"
  upstream_ids = [cadastre_upstream.tailscale.id]
}

resource "cadastre_stale_answers" "lab" {
  max_age = 259200
}
```

OpenTofu deletes an upstream before it changes a rule that named it, and the node refuses that. To do both in one apply, first apply `create_before_destroy = true` in the upstream's `lifecycle` block. Otherwise take the upstream out of the rule in one apply and delete it in the next.

**Audit retention** takes `max_age_days` and `max_size_mib`, both required. There is only one of it too, and deleting its block brings the [first limits](#see-who-changed-what) back:

```hcl
resource "cadastre_audit_retention" "lab" {
  max_age_days = 365
  max_size_mib = 64
}
```

**The [query log](#log-every-query)** takes `enabled`. There is only one of it too, and deleting its block turns it off:

```hcl
resource "cadastre_query_log" "lab" {
  enabled = true
}
```

**The [snapshot schedule](#take-snapshots)** takes `interval_hours` and `keep`, both required. There is only one of it too, and deleting its block brings the first schedule back:

```hcl
resource "cadastre_snapshot_schedule" "lab" {
  interval_hours = 6
  keep           = 28
}
```

**[Filtering](#filter-by-client-group)** has five resources. The order of `network_ids`, `address_ranges`, `block`, `allow` and `blocklist_ids` has no meaning, and each is empty unless you set it. `blocked_answer` is `zero-address` unless you set it:

```hcl
resource "cadastre_network" "lan" {
  name          = "lan"
  address_range = "192.168.1.0/24"

  lifecycle {
    create_before_destroy = true
  }
}

resource "cadastre_blocklist" "ads" {
  name = "ads"
  url  = "https://lists.example.com/ads.txt"

  lifecycle {
    create_before_destroy = true
  }
}

resource "cadastre_filtering_policy" "family" {
  name           = "family"
  block          = ["ads.example.net"]
  allow          = ["good.ads.example.net"]
  blocked_answer = "nxdomain"
  blocklist_ids  = [cadastre_blocklist.ads.id]

  lifecycle {
    create_before_destroy = true
  }
}

resource "cadastre_client_group" "everyone" {
  name                = "everyone"
  network_ids         = [cadastre_network.lan.id]
  address_ranges      = ["2001:db8:1::/64"]
  filtering_policy_id = cadastre_filtering_policy.family.id
}

resource "cadastre_default_filtering_policy" "this" {
  filtering_policy_id = cadastre_filtering_policy.family.id
}
```

There is only one default policy, so use one block for it. Deleting that block leaves clients in no group unfiltered.

`create_before_destroy` lets one apply take a network or a policy out of a group, or a blocklist out of a policy, and delete it. Without it, OpenTofu deletes first, which is refused while something has it. To move a range from one group to another, apply its removal first, because OpenTofu may otherwise change the other group first, which is refused.

**API tokens** take `name`, `role` and `expires_at`, all required, and give the secret as `value`:

```hcl
resource "cadastre_api_token" "dashboard" {
  name       = "dashboard"
  role       = "read-only"
  expires_at = "2027-12-31T00:00:00Z"
}
```

OpenTofu keeps `value` in its state, so protect the state like the token itself. A change of the settings keeps the value. For a new value, run `tofu apply -replace=cadastre_api_token.dashboard`, which revokes the old one first. Do not let OpenTofu manage the token that it logs in with: a replacement would revoke that token and then fail.

**Update keys** take the settings of [the API](#let-dns-software-change-records). `name`, `zones` and `secret` are required:

```hcl
variable "external_dns_secret" {
  type      = string
  sensitive = true
}

resource "cadastre_update_key" "external_dns" {
  name   = "external-dns"
  secret = var.external_dns_secret
  zones  = ["home.example"]
  names  = ["*.apps.home.example"]
  types  = ["A", "AAAA", "TXT"]

  zone_transfers = true
}
```

OpenTofu keeps `secret` in its state, so protect the state like the secret itself. The node never shows a secret, but it does show `secret_version`. If something else changes the secret, the next plan shows that, and applying it puts yours back.

**The identity provider** takes `issuer` and `client_id`, and `admin_groups` or `read_only_groups` or both. [Log in as yourself](#log-in-as-yourself) explains them:

```hcl
resource "cadastre_identity_provider" "pocket_id" {
  issuer           = "https://id.example.com"
  client_id        = "CLIENT_ID"
  admin_groups     = ["dns_admins"]
  read_only_groups = ["family"]
}
```

There is only one, so use one block for it. Deleting it, or changing `issuer` or `client_id`, ends every session.

Another `zone_id`, name or type replaces a zone or record set. A new spelling of the same name, such as another case, changes it in place. Deleting or replacing a zone also deletes every record set in it that has the same owner, even those that OpenTofu does not manage. `prevent_destroy` protects a zone from that. While the zone holds record sets of [others](#owners), its deletion is refused. To delete those too, apply `force_destroy = true` on the zone first.

**[Virtual IPs](#share-a-virtual-ip)** take `name`, `address` and `virtual_router_id`, all required, and optionally `node_addresses`, `preferred_nodes` and `take_back_after`. The order of `node_addresses` has no meaning, while `preferred_nodes` has the most preferred node first. Each node's network interface stays in its bootstrap file:

```hcl
resource "cadastre_virtual_ip" "lan" {
  name              = "lan"
  address           = "192.0.2.53"
  virtual_router_id = 53
  preferred_nodes   = ["dns-1"]
}
```

**Take over** an object that has another [owner](#owners) with `takeover = true` on its resource. OpenTofu then takes it over before it changes or deletes it. Without it, such a change is refused:

```hcl
resource "cadastre_record_set" "www" {
  takeover = true
  # and the settings as before
}
```

You need it once after importing what someone else made, after OpenTofu starts to log in with a token of another name or with a token in place of the password, and after an upgrade from a version without owners. Remove it once it is applied, or keep it to let OpenTofu win every time. For a deletion or a replacement, apply it first, because OpenTofu deletes with the settings it applied last. If the change is then refused for another reason, OpenTofu stays the owner. A plan does not show that someone took an object over if they changed nothing else.

Mistakes such as an invalid value show in the plan. Others, such as a name that is taken, show only when the node refuses the change, and by then a replacement has deleted the old object. With `create_before_destroy` the old one stays until the new one exists. That does not work between a CNAME and another type of the same name, which cannot exist together.

**Data sources** read what something else manages: `cadastre_zone` by `name`, and `cadastre_record_set` by `zone_id`, `name` and `type`. Both show the [owner](#owners) in `owner.kind` and `owner.name`, and `owner` is null for an object without one. For a record set there are also `generated`, `reverse_records` and `reverse_conflicts`.

**Import** what already exists by its names. Write a space in a record set's name or zone as `\032`, because spaces separate the parts:

```sh
tofu import cadastre_zone.home home.example
tofu import cadastre_record_set.www 'home.example www.home.example A'
tofu import cadastre_upstream.quad9 1-quad9
tofu import cadastre_forwarding_rule.tailnet ts.net
tofu import cadastre_stale_answers.lab stale-answers
tofu import cadastre_client_access.lab client-access
tofu import cadastre_audit_retention.lab audit-retention
tofu import cadastre_query_log.lab query-log
tofu import cadastre_snapshot_schedule.lab snapshot-schedule
tofu import cadastre_network.lan lan
tofu import cadastre_client_group.everyone everyone
tofu import cadastre_filtering_policy.family family
tofu import cadastre_blocklist.ads ads
tofu import cadastre_default_filtering_policy.this default-filtering-policy
tofu import cadastre_api_token.dashboard dashboard
tofu import cadastre_update_key.external_dns external-dns
tofu import cadastre_identity_provider.pocket_id identity-provider
tofu import cadastre_virtual_ip.lan lan
```

An ID works in place of the name of a zone, upstream, network, client group, filtering policy, blocklist, token, update key or virtual IP, or the domain of a forwarding rule, and a record set's ID in place of its name and type. An imported token has no `value`. An imported update key has no `secret`, so the next plan shows a change, which sends yours to the node. With `import` blocks, `tofu plan -generate-config-out=FILE` writes the configuration too. It writes both forms of the values, which the provider accepts while they agree: keep one of them.

The provider never adopts an object that exists: creating it again is refused until you import it. This also happens when a node created an object but its answer was lost, in a timeout for example. After you rename a resource's block, add a `moved` block, or OpenTofu deletes the object and creates it again.

## Metrics

With `metrics.listen` in [the bootstrap file](#the-bootstrap-file), the node serves metrics for Prometheus or VictoriaMetrics at `/metrics`. They come over HTTP and without a login, so choose an address that only your monitoring can reach. Collect them from every node, because each counts for itself:

```yaml
scrape_configs:
  - job_name: cadastre
    static_configs:
      - targets: ["192.0.2.1:9153"]
```

Only queries count as such: a [DNS update](#let-dns-software-change-records) shows up in `cadastre_changes_total` when it makes an entry in the audit history, and a [zone transfer](#let-dns-software-read-a-whole-zone) only in the log, when it is refused or breaks off. The questions with which a node checks its own DNS for a [virtual IP](#share-a-virtual-ip) do not count, and are not in the query log. No label has a client's address or a name that a client asked for. Upstreams, blocklists and virtual IPs have the names that you gave them. Counters start at zero when the node does. Those of `cadastre_changes_total` on a node that has just joined can include older changes of the cluster, which are new to that node.

Two upstreams can have the same server, under two names. A question then counts for the upstream that it was meant for: the default one, or the one that the forwarding rule names. Whether a server is in use concerns both, so `cadastre_upstream_in_use` is the same for them. An upstream with a new name starts new series. The log names the server of an upstream, not its name.

| Metric | Meaning |
|---|---|
| `cadastre_queries_total{result,reason}` | Queries by the code of the answer, such as `NOERROR`, and [the reason](#reasons). |
| `cadastre_query_duration_seconds{reason}` | A histogram of the time until the answer was ready. |
| `cadastre_cache_entries`, `cadastre_cache_bytes`, `cadastre_cache_limit_bytes` | What is in the cache, and how much may be. |
| `cadastre_upstream_in_use{upstream}` | 0 while an upstream is out of use. An upstream that is left out because of encrypted ones is not there. |
| `cadastre_upstream_queries_total{upstream,outcome}` | Questions to each upstream: `answered`, `error-code`, `unusable`, `timeout` or `failed`. Checks do not count. |
| `cadastre_upstream_query_duration_seconds{upstream}` | A histogram of how long those took. |
| `cadastre_blocklist_info{blocklist,sha256}` | The version of the last good copy that the node has. Always 1. |
| `cadastre_blocklist_domains{blocklist}` | How many domains it has, which is 0 until the first download. |
| `cadastre_blocklist_downloaded_timestamp_seconds{blocklist}` | When it was downloaded. |
| `cadastre_blocklist_checked_timestamp_seconds{blocklist}`, `cadastre_blocklist_check_failed{blocklist}` | When the list was last checked since the start, and 1 if that failed. |
| `cadastre_changes_total{object,route,result}` | New entries of the [audit history](#see-who-changed-what), `applied` or `refused`, by the kind of object. Logins of the emergency admin are among them. |
| `cadastre_snapshot_failed` | 1 if the last [scheduled snapshot](#take-snapshots) of the node failed. Only a node with a `snapshots.directory` has this and the next one. |
| `cadastre_snapshot_scheduled_timestamp_seconds` | When the node took its latest scheduled snapshot. |
| `cadastre_node_ready` | 1 once the node has loaded its state. |
| `cadastre_replicated_state_stopped` | 1 if the node met a change that it cannot read. |
| `cadastre_node_has_quorum` | 1 while the cluster can make changes, as far as the node knows. It is the `quorum` of `/v1/status`. When [disks are full](#when-nodes-fail), only the leader may know that there is none. |
| `cadastre_raft_state{state}` | 1 for one of `follower`, `candidate`, `leader` and `shutdown`. |
| `cadastre_raft_has_leader`, `cadastre_cluster_nodes`, `cadastre_raft_term` | Whether the node knows a leader, how many nodes there are, and a number that rises with each election. |
| `cadastre_raft_commit_index`, `cadastre_raft_applied_index` | The last change that the cluster committed and that the node applied. |
| `cadastre_virtual_ip_held{virtual_ip}` | 1 if this node holds the [virtual IP](#share-a-virtual-ip). |
| `cadastre_virtual_ip_able{virtual_ip}` | 1 if this node holds the virtual IP, or could take it if its holder stopped. It is 0 in the state `unable`. |
| `cadastre_events_lost_total{consumer}` | Events that `metrics` or `query-log` was too slow for. While it rises for `metrics`, the counters are too low. |
| `cadastre_log_lines_lost_total` | Lines missing in the log, because nothing read standard error fast enough. |
| `cadastre_build_info{version}` | The version that the node runs. Always 1. |

There are also the usual `go_` and `process_` metrics, such as `process_resident_memory_bytes`.

The share of queries that were blocked, and that the cache answered:

```promql
sum(rate(cadastre_queries_total{reason="blocked"}[5m])) / sum(rate(cadastre_queries_total[5m]))
sum(rate(cadastre_queries_total{reason="cache"}[5m])) / sum(rate(cadastre_queries_total{reason=~"cache|stale|upstream|upstreams-failed"}[5m]))
```

The virtual IPs that no node holds, and those that would have no holder if one more node failed:

```promql
sum by (virtual_ip) (cadastre_virtual_ip_held) == 0
sum by (virtual_ip) (cadastre_virtual_ip_able) < 2
```

During a move the first can be true for a moment, so let an alert wait for a minute.

### Reasons

| Reason | How the answer came about |
|---|---|
| `local` | Your own zones answered. |
| `cache` | The cache had the answer. |
| `upstream` | An upstream answered. |
| `stale` | [A stale answer](#answer-while-every-upstream-is-down) was used. |
| `blocked` | The client's filtering policy blocks the name, or one that its CNAMEs lead to. |
| `special-name` | The node answered [a private or other special name](#names-that-never-leave-the-network) itself. |
| `client-refused` | [Client access](#choose-who-may-ask) does not have the client. |
| `no-upstream` | There is no upstream for the name. |
| `upstreams-failed` | No upstream for the name gave an answer. |
| `overloaded` | Too many questions were waiting for upstreams already. |
| `recursion-not-requested` | The name was not in the cache, and the client did not want upstreams to be asked. |
| `unsupported` | The query was of a kind that the node does not answer, such as one for `MAILB` records. |
| `malformed` | The query could not be read. |
| `unpackable` | The answer does not fit in a DNS message. |

When a CNAME in your own zones leads elsewhere, the reason is that of the answer from there.

### Lost queries on a busy node

Queries over UDP wait in a buffer of the system while the node is busy for a moment, such as when it replaces a large blocklist. The system drops those that do not fit, so the node's metrics cannot count them. `RcvbufErrors` in `/proc/net/snmp` does, for all programs on the machine.

Cadastre asks for 1 MiB, unless `net.core.rmem_default` gives it as much already, but Linux gives no more than `net.core.rmem_max`, which is often about 200 KiB. If `RcvbufErrors` rises, raise the limit as root, and restart the node:

```sh
echo net.core.rmem_max=1048576 > /etc/sysctl.d/60-cadastre.conf
sysctl --system
```

[Performance](performance.md) has what a node can take, and how to measure it.

## Log every query

The query log is off at first, because it shows who looks at what. This turns it on for every node:

```sh
curl --user admin -X PUT --json '{"enabled": true}' $api/query-log
```

`DELETE` on the same address turns it off again. Each node then writes a line to its log for each query that it answered, but not for DNS updates and zone transfers, and no node keeps them:

```json
{"time":"2027-01-01T12:00:00.123Z","level":"INFO","msg":"query","client":"192.168.1.20","name":"www.example.com.","type":"A","result":"NOERROR","reason":"cache","duration_ms":0.045}
```

`time` is when the query arrived, `result` is the code of the answer, and [the reason](#reasons) says how it came about. The name has the upper and lower case that the client sent, and is in zone-file syntax: a space, a control character or any other unusual byte is `\DDD`, its decimal number, so in JSON a space is `\\032`. A malformed query can be without `client`, `name` and `type`. If standard error is not read fast enough, lines are lost and no query waits. `cadastre_events_lost_total{consumer="query-log"}` counts them.

## Logs

The node logs JSON lines to standard error, also for the error that stops it: `the node cannot run` has the reason in `error`. Only wrong command-line arguments and a crash of the program are plain text. DNS names in the fields `name`, `zone` and `key` are in zone-file syntax, as in the [query log](#log-every-query). If nothing reads the lines fast enough, some are lost and [counted](#metrics), because DNS must not wait for a log. `cluster listening` gives the address for other nodes, `a node joined the cluster` names a new one, and `a connection to the cluster's port was refused` says why, at most once a minute. `an upstream is out of use` gives the reason, such as a certificate that does not fit, and `an upstream is in use again` follows when it is back. `API listening`, `DNS listening` and `metrics listening` give each address. `this node has no quorum` means that it takes no changes, and `this node has a quorum again` follows when it does. `the node cannot catch up with the cluster yet` gives the [reason](#when-nodes-fail) why it starts with its last known state. `the node could not record which changes are committed` means that a write to `data_dir` failed: if the node starts without a quorum before one works again, its answers are older than they need to be. `node ready` says that the node has loaded its zones and blocklists. Until then it leaves DNS queries waiting, and answers 503 to API requests that use a token or a session, or are about zones, tokens, update keys, logins, the audit history or any setting. `a login could not be checked` says why the node could not use the identity provider. `a DNS response could not be packed` names a question that got SERVFAIL, usually because its answer is larger than a DNS message can be. `a client has too many connections, and gets no more` names a client at its [limit](#limits-for-each-client), at most once a minute. `a DNS update was refused` says [why](#let-dns-software-change-records), and `a DNS update failed` that the node could not make changes. `a blocklist has a new version` and `a blocklist could not be updated` name the [blocklist](#subscribe-to-blocklists), and the second one the reason. `a snapshot was taken` names the [snapshot](#take-snapshots), and `a scheduled snapshot failed` gives the reason and the `next_try`. `the cluster uses a new format` names it and the [snapshot](#upgrade) from before it, and `a new format waits` gives the `reason`. `the state from before the new format could not be written` is about this node's own copy: the snapshot of the node that led is still there. `this node holds the virtual IP` and `this node no longer holds the virtual IP` say when a [virtual IP](#share-a-virtual-ip) moved, and `this node cannot hold the virtual IP, and still answers DNS on its own addresses` gives the reason. `ignored a VRRP packet` names a machine that uses the same virtual router ID for something else, or sends broken packets, at most once a minute. `the replicated state stopped` means that the node met a change it cannot read, usually from a newer version of Cadastre. It does not start with such a change in `data_dir`: run the newer version. `the node starts from an older snapshot and its log, because it cannot read a newer one` has the reason in `error`. This is about a snapshot that the node keeps for itself in `data_dir`, not one [that you take](#take-snapshots). If it is from a newer version of Cadastre, run that. Otherwise it is damaged: the node made up for it from its log, but check the disk, which may be failing.
