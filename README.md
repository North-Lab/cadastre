# Cadastre

> **Status: early development.** A node answers DNS for the zones created through its API or its OpenTofu provider, takes signed DNS updates for them, sends them by zone transfer, forwards other names over DNS over TLS, DNS over HTTPS or plain DNS, to upstreams that can differ by domain, caches the answers, answers private and other special names itself, and blocks names by client group, with its own entries and with blocklists that it downloads. It has metrics for Prometheus and an optional query log. Several nodes can form a cluster, in which each takes changes and gives the same answers, and share a virtual IP that moves to a node that answers. Nodes take snapshots on a schedule, from which a new cluster can be created. A NixOS module runs a node without root.

Cadastre is DNS, DHCP and IPAM (DDI) as one system, in one binary with no outside dependencies. It runs on a single node, or as a cluster of three that keeps answering and accepting changes when any one node is lost.

It is built for one homelab, by one person who makes every decision. It may be published later, but it is not a community project.

## Milestones

1. **DNS.** Local zones, forwarding, filtering, a three-node cluster with a virtual IP, and an API with an OpenTofu provider: enough to replace Technitium.
2. **Later.** Web UI, DHCP, IPAM, per-client views, recursion with DNSSEC validation, webhooks, and integrations such as UniFi Network.

Public authoritative DNS is not a goal.

## Where things are

- `GLOSSARY.md`: the words this project uses.
- `docs/adr/`: the decisions, and why.
- `docs/operating.md`: how to run it, how to manage it with OpenTofu, and how to compare it with the server it replaces.
- `flake.nix` and `nix/`: the packages, the NixOS module and its tests. `nix flake check` runs them, and is slow without KVM. After a change to `go.mod`, it prints the new `vendorHash` for `nix/package.nix`.
- `docs/fuzzing.md`: how to look for input that breaks a node.
- `model/`: TLA+ models of how nodes join, leave and are upgraded, and how to check them.
- `docs/performance.md`: how fast a node is, and how to measure it.
- `test/differences_test.go`: where Cadastre's answers differ from those of NSD, and why. The test that compares them needs `nsd` on the `PATH`.
- `api/openapi.yaml`: the API, generated from the code by `go generate ./...`.
- GitHub Issues: the Spec for the current milestone, and its Tickets.
