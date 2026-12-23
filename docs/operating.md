# Operating Cadastre

A node runs as a cluster of one. It answers DNS for the zones you create through its management API, and refuses every other name: it does not forward queries yet.

## Start a node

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

`api/openapi.yaml` describes the API, which answers only over HTTPS. On a new node, log in as the emergency admin with HTTP basic authentication and the user name `admin`. For anything after that, [create an API token](#create-an-api-token).

```sh
curl --user admin https://dns-1.example.com:8443/v1/status
```

`/v1/health` and `/v1/version` need no credentials. Health is about the node itself: a node without a leader still answers from its last known state, so it is healthy. `/v1/status` leaves out `leader_id` while there is no leader. Every other request without valid credentials answers 401.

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

**Revoke** a token with `DELETE` on `/v1/api-tokens/TOKEN_ID`. It stops working at once. Only the token's [owner](#owners) can revoke it. If a token has leaked and someone else owns it, take it over, then delete it:

```sh
curl --user admin -X POST https://dns-1.example.com:8443/v1/api-tokens/TOKEN_ID/takeover
curl --user admin -X DELETE https://dns-1.example.com:8443/v1/api-tokens/TOKEN_ID
```

**Replace** a token by deleting it and creating one with the same name. The new one [owns](#owners) what the old one made. A token that you rename keeps what it owns, so do not rename the old token out of the way of a new one: the new one would own nothing. If a tool cannot be without a token for a moment, give its token a later `expires_at` instead.

**Lost answers.** Creating a token with a name that exists is refused with 409, even with the same settings, because its value cannot be shown again. If you lost the value, delete the token and create it again.

**Leaks.** Every token matches `cadastre_[A-Z2-7]{26}`, which you can give to a secret scanner.

## Failed logins

The fifth wrong password in a row for the emergency admin makes its address wait 1 second before the next login, and each further one doubles the wait, up to 1 minute. During the wait even the right password answers 429, and `Retry-After` says how many seconds are left. A successful login, or 15 minutes without a wrong password, ends the count.

The emergency admin is never locked out for good, and guesses from one address do not delay another. API tokens are not affected.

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

## Owners

Whoever creates a zone, a record set or an API token owns it, and every read shows that in `owner`. Several tools can therefore share a zone: anyone with the admin role can add record sets to it, and nobody can change another's by accident.

| `kind` | `name` | Who it is |
|---|---|---|
| `api-token` | The token's name | Whoever uses a token of that name, now or later |
| `emergency-admin` | `admin` | The emergency admin |

A change or deletion by anyone else is refused with 409, and the message names the owner. To go ahead, take the object over first. That is a separate request, which changes only the owner:

```sh
curl --user admin -X POST $api/zones/ZONE_ID/record-sets/RECORD_SET_ID/takeover
```

`/v1/zones/ZONE_ID/takeover` and `/v1/api-tokens/TOKEN_ID/takeover` do the same for a zone and a token. Taking a zone over leaves the record sets in it to their owners.

A zone that holds record sets of others is not deleted, unless its owner adds `?force=true` to the `DELETE` request. That deletes them too.

**Objects from an older version** of Cadastre, which recorded no owners, have no `owner`. Take each one over before you change it.

## Use OpenTofu

The provider manages zones, record sets and API tokens. It is in no registry yet, so build it and put it where OpenTofu looks for local providers. The version directory can have any version number:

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
  type    = "A"
  ttl     = 300
  values  = ["192.0.2.10"]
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

**Zones** have the settings of the API: `name` and `soa`, whose settings each have a default. Removing one from the configuration gives it its default again.

**Record sets** take `zone_id`, `name`, `type`, `ttl` and `values`, all required. The order of the values has no meaning. TXT strings need their own double quotes: `values = ["\"v=spf1 -all\""]`.

**API tokens** take `name`, `role` and `expires_at`, all required, and give the secret as `value`:

```hcl
resource "cadastre_api_token" "dashboard" {
  name       = "dashboard"
  role       = "read-only"
  expires_at = "2027-12-31T00:00:00Z"
}
```

OpenTofu keeps `value` in its state, so protect the state like the token itself. A change of the settings keeps the value. For a new value, run `tofu apply -replace=cadastre_api_token.dashboard`, which revokes the old one first. Do not let OpenTofu manage the token that it logs in with: a replacement would revoke that token and then fail.

Another `zone_id`, name or type replaces the object. A new spelling of the same name, such as another case, changes it in place. Deleting or replacing a zone also deletes every record set in it that has the same owner, even those that OpenTofu does not manage. `prevent_destroy` protects a zone from that. While the zone holds record sets of [others](#owners), its deletion is refused. To delete those too, apply `force_destroy = true` on the zone first.

**Take over** an object that has another [owner](#owners) with `takeover = true` on its resource. OpenTofu then takes it over before it changes or deletes it. Without it, such a change is refused:

```hcl
resource "cadastre_record_set" "www" {
  takeover = true
  # and the settings as before
}
```

You need it once after importing what someone else made, after OpenTofu starts to log in with a token of another name or with a token in place of the password, and after an upgrade from a version without owners. Remove it once it is applied, or keep it to let OpenTofu win every time. For a deletion or a replacement, apply it first, because OpenTofu deletes with the settings it applied last. If the change is then refused for another reason, OpenTofu stays the owner. A plan does not show that someone took an object over if they changed nothing else.

Mistakes such as an invalid value show in the plan. Others, such as a name that is taken, show only when the node refuses the change, and by then a replacement has deleted the old object. With `create_before_destroy` the old one stays until the new one exists. That does not work between a CNAME and another type of the same name, which cannot exist together.

**Data sources** read what something else manages: `cadastre_zone` by `name`, and `cadastre_record_set` by `zone_id`, `name` and `type`. Both show the [owner](#owners) in `owner.kind` and `owner.name`, and `owner` is null for an object without one.

**Import** what already exists by its names. Write a space in a record set's name or zone as `\032`, because spaces separate the parts:

```sh
tofu import cadastre_zone.home home.example
tofu import cadastre_record_set.www 'home.example www.home.example A'
tofu import cadastre_api_token.dashboard dashboard
```

An ID works in place of the name of a zone or token, and a record set's ID in place of its name and type. An imported token has no `value`. With `import` blocks, `tofu plan -generate-config-out=FILE` writes the configuration too.

The provider never adopts an object that exists: creating it again is refused until you import it. This also happens when a node created an object but its answer was lost, in a timeout for example. After you rename a resource's block, add a `moved` block, or OpenTofu deletes the object and creates it again.

## Logs

The node logs JSON lines to standard error. `API listening` and `DNS listening` give each address. `node ready` says that the node has loaded its zones. Until then it leaves DNS queries waiting, and answers 503 to API requests that use a token or are about zones or tokens. `a DNS response could not be packed` names a question that got SERVFAIL, usually because its answer is larger than a DNS message can be. `the replicated state stopped` means that the node met a change it cannot read, usually from a newer version of Cadastre. It does not start with such a change in `data_dir`: run the newer version.
