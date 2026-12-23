# Operating Cadastre

Cadastre does not serve DNS yet. A node runs as a cluster of one and answers its management API.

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

   [emergency_admin]
   password_hash_file = "/etc/cadastre/admin.hash"
   ```

5. Run `cadastre serve`, or `cadastre serve -bootstrap FILE` for a file elsewhere.

## The bootstrap file

Every setting is required, and every path is absolute. An unknown or invalid setting stops the start with a message naming it. Changes need a restart.

| Setting | Meaning |
|---|---|
| `data_dir` | Where the node keeps its state. Created if missing. One process can use it at a time. |
| `encryption_key_file` | A file with 32 random bytes in base64. |
| `node.id` | The node's name in the cluster: letters, digits, dots, hyphens and underscores. It cannot change once `data_dir` holds state. |
| `api.listen` | IP addresses and ports for the API, such as `192.0.2.1:8443` or `[::]:8443`. Names are not accepted, because a node must start without DNS. |
| `api.certificate_file`, `api.private_key_file` | The API's TLS certificate chain and key, in PEM. |
| `emergency_admin.password_hash_file` | A file with the output of `cadastre hash-password`. |

## Renew the certificate

Replace the certificate and key files. New connections use them at once, with no restart. If the new pair cannot be used, the node logs an error and keeps the last good one.

## Use the API

`api/openapi.yaml` describes the API, which answers only over HTTPS. Log in as the emergency admin with HTTP basic authentication and the user name `admin`:

```sh
curl --user admin https://dns-1.example.com:8443/v1/status
```

`/v1/health` and `/v1/version` need no credentials. Health is about the node itself: a node without a leader still answers from its last known state, so it is healthy. `/v1/status` leaves out `leader_id` while there is no leader. Every other request without valid credentials answers 401.

## Logs

The node logs JSON lines to standard error. `API listening` gives each address, and `node ready` says that the cluster has a leader.
