# Operating Cadastre

A node runs as a cluster of one. It answers DNS for the zones you create through its management API, and refuses every other name: it does not forward queries yet.

## Start a node

You supply every secret. Cadastre never generates or prints one, and does not start without them.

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

   [emergency_admin]
   password_hash_file = "/etc/cadastre/admin.hash"
   ```

5. Run `cadastre serve`, or `cadastre serve -bootstrap FILE` for a file elsewhere.

Port 53 needs root or the capability `CAP_NET_BIND_SERVICE`. Only trusted networks should reach it: a node answers any client.

## The bootstrap file

Every setting is required, and every path is absolute. An unknown or invalid setting stops the start with a message naming it. Changes need a restart.

| Setting | Meaning |
|---|---|
| `data_dir` | Where the node keeps its state. Created if missing. One process can use it at a time. |
| `encryption_key_file` | A file with 32 random bytes in base64. |
| `node.id` | The node's name in the cluster: letters, digits, dots, hyphens and underscores. It cannot change once `data_dir` holds state. |
| `api.listen` | IP addresses and ports for the API, such as `192.0.2.1:8443` or `[::]:8443`. Names are not accepted, because a node must start without DNS. |
| `api.certificate_file`, `api.private_key_file` | The API's TLS certificate chain and key, in PEM. |
| `dns.listen` | IP addresses and ports for DNS, each over both UDP and TCP. |
| `emergency_admin.password_hash_file` | A file with the output of `cadastre hash-password`. |

## Renew the certificate

Replace the certificate and key files. New connections use them at once, with no restart. If the new pair cannot be used, the node logs an error and keeps the last good one.

## Use the API

`api/openapi.yaml` describes the API, which answers only over HTTPS. Log in as the emergency admin with HTTP basic authentication and the user name `admin`:

```sh
curl --user admin https://dns-1.example.com:8443/v1/status
```

`/v1/health` and `/v1/version` need no credentials. Health is about the node itself: a node without a leader still answers from its last known state, so it is healthy. `/v1/status` leaves out `leader_id` while there is no leader. Every other request without valid credentials answers 401.

## Create a zone

Create a zone, then its record sets. The answer to the first request has the zone's `id`:

```sh
api=https://dns-1.example.com:8443/v1
curl --user admin --json '{"name": "home.example"}' $api/zones
curl --user admin --json '{"name": "www.home.example", "type": "A", "ttl": 300, "values": ["192.0.2.10"]}' $api/zones/ZONE_ID/record-sets
dig @192.0.2.1 www.home.example
```

A change is in that node's DNS as soon as the request returns. Repeating a request changes nothing, and creating the same object twice returns the first one. `PUT` replaces an object, and `DELETE` on a zone also deletes its record sets. A name or a type cannot be changed: delete the object and create another.

**Names.** `name`, `soa.primary_server` and `soa.mailbox` are always full names, with or without the trailing dot. Case never matters. A first label of `*` makes a wildcard, as RFC 4592 describes. Spaces work. A name with a dot inside a label, such as a printer called "HP 4.1", does not.

**Values** use zone-file syntax:

| Type | Example value |
|---|---|
| `A` | `192.0.2.10` |
| `AAAA` | `2001:db8::10` |
| `CNAME`, `NS` | `www.home.example.` |
| `MX` | `10 mail.home.example.` |
| `TXT` | `"v=spf1 -all"` |

Names in values must end with a dot, so that a short name is refused instead of guessed at. Write a space in one as `\032`. TXT strings need their double quotes, which JSON writes as `\"`.

**SOA.** The zone's `soa` settings make its SOA record, so it is not a record set. Every setting has a default, and the serial number increases by itself. `negative_ttl` is how long clients remember that a name does not exist, 300 seconds unless you change it.

**NS.** Cadastre creates no NS records. Give the zone's own name an `NS` record set if something reads it. An `NS` record set on a name below that delegates the name: the node then refers clients to those servers and does not answer for anything under it.

**CNAME.** The node follows a CNAME through all its zones. When the target is in none of them, the answer ends with the CNAME.

An answer too large for the UDP size that the client gave is sent truncated, and the client asks again over TCP.

## Logs

The node logs JSON lines to standard error. `API listening` and `DNS listening` give each address. `node ready` says that the node has loaded its zones. Until then it leaves DNS queries waiting, and answers 503 to API requests about zones. `a DNS response could not be packed` names a question that got SERVFAIL, usually because its answer is larger than a DNS message can be. `the replicated state stopped` means that the node met a change it cannot read, usually from a newer version of Cadastre. It does not start with such a change in `data_dir`: run the newer version.
