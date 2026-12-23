# Performance

The Spec's release targets are for a node with 2 vCPUs and 500,000 blocked domains. A benchmark starts a real node with everything in place and measures it over the network:

```sh
go test ./test/benchmark -count=1 -v -run TestReleaseTargets -targets
```

It takes about a minute, needs Linux, and fails if a target is missed. Run it on a machine that does nothing else, because the load comes from the same machine. `-each 30s` makes each measurement at a fixed rate longer than the usual 10 seconds.

## Results

Measured on 2026-12-23, in a virtual machine with 2 CPUs (Intel Xeon 6975P-C) and 8 GB of memory, with Linux 6.18.68 and Go 1.27.5. The node shared both CPUs with the load.

| Measure | Target | Result |
|---|---|---|
| Answers at 20,000 queries/s | 99% under 1 ms | 99% within 0.22 ms, median 0.06 ms, none lost |
| The same, with 50 record changes a second | 99% under 1 ms | 99% within 0.32 ms, median 0.07 ms, none lost |
| Answers as fast as possible, 64 questions at a time | 20,000 queries/s | 139,000 queries/s |
| Memory at most, with a full cache, while the blocklist is replaced | under 1 GB | 509 MiB |
| First answers after a start | under 5 s | 2.4 s |

**While a blocklist is replaced, answers are slower.** With one replacement right after the other, 99% of the answers came within 14 ms and the slowest took 35 ms. No target covers this. A node checks its lists every 6 hours, and replacing this one takes about 0.7 seconds.

**One to two seconds of a start are the wait for a leader.** Raft waits that long before a node elects itself, whatever the node holds.

## What is measured

- The node has metrics and filtering on, a default filtering policy with the blocklist, 2,000 record sets, a full audit history (32 MiB) and a full answer cache (128 MiB).
- The questions are for A records over UDP: 40% for local names, 40% for public names in the cache and 20% for blocked names. Every answer is checked for the right address.
- At a fixed rate, a latency counts from when the question was due. So a pause of the node shows in every question that it delays.
- Changes replace one record set after the other through the API.
- A start counts from starting the process until it has answered about a local and a blocked name. The files are likely to be in the page cache.

## Finding regressions

The check `benchmark` runs on every change:

```sh
go test ./test/benchmark -count=1 -v -run TestCostsHaveNotGrownMuch -regressions
```

It does not look at speed, which depends on the machine. It compares the CPU time that the node takes with that of a very simple DNS server, which has none of Cadastre's code and gets as many questions on the same machine. It does that for queries, for changes and for a start, and it also requires the memory target.

The limits are in `test/benchmark/regression_linux_test.go`, at two to three times what was measured. So it finds only large regressions: run the release targets as well after a change to how queries are answered. If a change is worth its cost, raise the limit in the same change and say why.
