# Fuzzing Cadastre

Fuzzers send broken and hostile input through the code that reads it. The check `fuzz` runs each of them for 30 seconds on every change. That finds only what is easy to find, so a change to what a fuzzer covers also needs a long run.

## A long run before a merge

**Before a PR merges that changes what a fuzzer covers, the Supervisor runs its fuzzers for 40 minutes on the laptop,** with the PR's branch checked out, and posts the report as a comment on the PR:

```sh
git fetch origin
go run ./internal/fuzz -each 40m -since origin/main -together -report /tmp/fuzzing.md
gh pr comment <PR> --body-file /tmp/fuzzing.md
```

For a PR on top of another one, `-since` names the branch below it. If nothing that a fuzzer covers changed, the command says so at once and succeeds, and no comment is needed. A run that ends with an error holds the PR until it is fixed and a new run succeeds.

Long runs do not use the allowance of Chainguard Checks, GitHub Actions or Workspaces. So **a Worker does not do one in its Session**. It says in its handoff which fuzzers its change affects. `go run ./internal/fuzz -list -since origin/main` prints them and runs nothing.

After an upgrade of the DNS library or of Go, every fuzzer runs, because `go.mod`, the Go version or `flake.lock` changed.

## The command

`go run ./internal/fuzz -each 2h` runs every fuzzer of the repo, one after the other, for the time in `-each`, and uses all processors. It goes on after a failure, and ends with an error if there was one.

- **`-since <ref>`** leaves out each fuzzer whose test binary is built only from packages that are the same as at the merge base with that ref. What is not committed yet counts as changed. The test files and `testdata` of a package count only for its own fuzzers, because no other binary has them. A change of `go.mod`, `go.sum`, `flake.lock` or the Go version (in `go.mod`, `.chainguard/ci.yaml` or `nix/package.nix`) selects every fuzzer. `flake.lock` counts because it chooses the patch release of Go that builds what is shipped.
- **`-together`** runs them at the same time and shares the processors between them, with at least one worker for each, so the run takes about as long as one fuzzer. Each line of the output begins with the name of its fuzzer, and each says how far it is once a minute.
- **`-report <file>`** writes a report in Markdown: the commit, the base, the machine, what each fuzzer did, each failure with its input, and which fuzzers were left out and why.
- **`-list`** only prints the fuzzers that would run.

**From 5 minutes for each fuzzer on, one that tries fewer than 100 inputs a second fails the run,** on average over the whole run, because it proves nothing. In a shorter run, such as the check `fuzz`, the output and the report only mark it as slow, because a busy machine can be the reason. The slowest healthy one is `FuzzJoinRequest`, with about 2000 on two processors. In the first long run `FuzzJoinRequest` tried 52, and spent nearly all of the time on making a few inputs smaller. So the limit is above what a broken fuzzer did, and far enough below the others for a busy machine. If a fuzzer falls below it, find out what it waits for.

**A run without coverage guidance fails too,** however long it is. Go only warns that the test binary "was not built with coverage instrumentation", and then tries random inputs. The command builds the binaries with it, but one built with `go test -c` and without `-fuzz` does not have it.

## What it keeps

- **An input that failed** goes to `testdata/fuzz/<fuzzer>/` in the fuzzer's package. The output has it too. Commit it with the fix: `go test` then runs it every time.
- **Inputs that reach new code** go to `$(go env GOCACHE)/fuzz`, and the next run goes on from them. `go clean -fuzzcache` removes them.

To run one failed input again, use the command that the output gives, such as `go test -run=FuzzRecordValue/0123456789abcdef ./internal/wire`.

## The fuzzers

| Fuzzer | Input | What must hold |
|---|---|---|
| `FuzzMessageOverUDP` | A packet | A node with zones, a filter and update keys answers, or leaves it for a known reason. The answer can be decoded, belongs to the question and is not too large. |
| `FuzzStreamOverTCP` | All that a client sends over one connection | The same, for every message in it. |
| `FuzzSignedMessage` | A message, which gets a good signature | Every signature in the replies is good. A refused message changes nothing, a transfer is what the zone holds, and a changed zone is the same after a restart. |
| `FuzzSignature` | A message with any signature | It changes nothing, and gets no records. |
| `FuzzDotInsideALabel` | A message | No name that the DNS library decodes comes from other labels than its text says ([ADR 0001](adr/0001-go-with-miekg-dns-v2-behind-our-own-types.md)). |
| `FuzzRecordValue` | A type and a value, as in an API request | It is refused with a reason, or served as an equal value, also after a restart. |
| `FuzzCanonicalText` | A type and the bytes of a value, as a server sends them | A replay writes it as one line of printable characters that is not empty. A type that Cadastre stores reads back as the same text, or is marked as one that cannot be written. |
| `FuzzAnswerFromUpstream` | An upstream's answer | The client and the cache get only records that belong to the question, and the cache counts about the memory that they take. |
| `FuzzList` | A blocklist file | It is refused, or read within its limits of size, domains and memory, and the same domains are read from every form of list. |
| `FuzzAdvertisement` | A VRRP packet | It is refused, or read as what the same packet says when it is written again. |
| `FuzzJoinRequest` | All that a machine without a certificate sends to the cluster's port over one connection, after the TLS handshake. The connection is in memory, because a handshake for each input takes most of the time. | Without a good join token nothing changes and no token is used up. With one, one node joins. |
| `FuzzChangeFromAnotherNode` | A change that a node of the cluster sends to the leader | It is refused, or every node can apply it, and the state is the same after a restart. |

A new fuzzer needs no registration. Give it these, from `internal/fuzztest`:

- `Errors.Log` as the log of the code under test, and `Errors.Check` after each input. A node recovers from a panic and only logs it, as Go's HTTP server does, so the fuzzer would not notice.
- `EndIfHung` at the start of each input, because Go does not limit how long one takes. It ends one after 10 seconds, so a run must be longer than that to notice.

Give it no network and no waiting. Go tries an input that reaches new code tens of thousands of times to make it smaller, for up to 5 seconds, so a millisecond for each input is already too much. What runs in the background makes this worse, because an input then seems to reach new code by chance.
