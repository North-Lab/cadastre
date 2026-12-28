# Performance

The Spec's release targets are for a node with 2 vCPUs and 500,000 blocked domains. A benchmark starts a real node with everything in place and measures it over the network:

```sh
go test ./test/benchmark -count=1 -v -run TestReleaseTargets -targets
```

It takes about a minute, needs Linux, and fails if a target is missed or the machine has more than 2 CPUs. On a larger one, put `taskset -c 0,1` before the command, which limits the node and the load to two. Run it on a machine that does nothing else, because the load comes from the same machine. `-each 30s` makes each measurement at a fixed rate longer than the usual 10 seconds, up to 50 seconds.

## Results

Measured on 2026-12-23, in a virtual machine with 2 CPUs (Intel Xeon 6975P-C) and 8 GB of memory, with Linux 6.18.68 and Go 1.27.5. The node shared both CPUs with the load.

| Measure | Target | Result |
|---|---|---|
| Answers at 20,000 queries/s | 99% under 1 ms | 99% within 0.16 ms, median 0.06 ms, none lost |
| The same, with 50 changes to record sets a second | 99% under 1 ms | 99% within 0.39 ms, median 0.06 ms, none lost |
| Answers as fast as possible, 64 questions at a time | 20,000 queries/s | 140,000 queries/s |
| Memory at most, with a full cache, while the blocklist is replaced | under 1 GB | 526 MiB |
| First answers after a start | under 5 s | 2.1 s |

**While a blocklist is replaced, answers are slower.** With one replacement right after the other, 99% of the answers came within 14 ms, the slowest took 29 ms, and none was lost. Other runs were up to twice as slow. No target covers this. A node checks its lists every 6 hours, and replacing this one takes about 0.7 seconds.

**Queries wait in a buffer of the system while the node pauses.** The usual size lasts for about 25 ms at 20,000 queries/s. [Operating Cadastre](operating.md#lost-queries-on-a-busy-node) says how to see that it is too small, and how to raise it.

**One to two seconds of a start are the wait for a leader.** Raft waits that long before a node elects itself, whatever the node holds.

## What is measured

- The node has metrics and filtering on, a default filtering policy with the blocklist, 2,000 record sets, a full audit history (32 MiB) and a full answer cache (128 MiB).
- The questions are for A records over UDP: 40% for names in the zone, 40% for public names in the cache and 20% for blocked names. Every answer is checked for the right address.
- At a fixed rate, a latency counts from when the question was due. So a pause of the node shows in every question that it delays.
- Changes replace the values of one record set again and again through the API. The benchmark fails if it cannot make as many as it says.
- A start counts from starting the process until it has answered about a local and a blocked name. The files are likely to be in the page cache.

## A change to a large zone

A benchmark applies DNS updates to a zone with 1,000, 10,000 and 100,000 record sets, as every node does with an entry of the log. Each update gives one name another address. It is not a check, because its result depends on the machine:

```sh
go test ./internal/cluster -run '^$' -bench UpdateToALargeZone -count 6
```

## Finding regressions

The check `benchmark` runs on every change:

```sh
go test ./test/benchmark -count=1 -v -run TestCostsHaveNotGrownMuch -regressions
```

It never requires a speed, because that depends on the machine. A very simple DNS server, with none of Cadastre's code, gets as many questions on the same machine, and the check compares what the two take:

| Compared with the simple server | Measured | Limit |
|---|---|---|
| CPU time for queries | 2.0 times | 5 times |
| Time for queries, as fast as possible | 1.6 to 2.6 times | 4 times |
| CPU time for a start with a full audit history | 8 to 10 times | 20 times |
| CPU time for 1,000 changes, against 60,000 queries | 0.3 times | 1.2 times |

It also requires the memory target, with a full cache and a full audit history. The limits are in `test/benchmark/regression_linux_test.go`.

So it finds only large regressions, and none that makes a change or a start wait without using the CPU, such as a slow disk. Measure the release targets as well after a change to how queries are answered. If a change is worth its cost, raise the limit in the same change and say why.
