# Fuzzing Cadastre

Fuzzers send broken and hostile input through the code that reads it. The check `fuzz` runs each of them for 30 seconds on every change. That finds only what is easy to find, so run them for longer now and then, and after an upgrade of the DNS library:

```sh
go run ./internal/fuzz -each 2h
```

It runs every fuzzer of the repo, one after the other, for the time in `-each`, and uses all processors. It goes on after a failure, and ends with an error if there was one.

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
| `FuzzCanonicalText` | A type and the bytes of a value, as a server sends them | A replay writes it as one line that is not empty. A type that Cadastre stores reads back as the same text, or is marked as one that cannot be written. |
| `FuzzAnswerFromUpstream` | An upstream's answer | The client and the cache get only records that belong to the question, and the cache counts about the memory that they take. |
| `FuzzList` | A blocklist file | It is refused, or read within its limits of size, domains and memory, and the same domains are read from every form of list. |
| `FuzzAdvertisement` | A VRRP packet | It is refused, or read as what the same packet says when it is written again. |
| `FuzzJoinRequest` | All that a machine without a certificate sends to the cluster's port over one connection, after the TLS handshake | Without a good join token nothing changes and no token is used up. With one, one node joins. |
| `FuzzChangeFromAnotherNode` | A change that a node of the cluster sends to the leader | It is refused, or every node can apply it, and the state is the same after a restart. |

A new fuzzer needs no registration. Give it these, from `internal/fuzztest`:

- `Errors.Log` as the log of the code under test, and `Errors.Check` after each input. A node recovers from a panic and only logs it, as Go's HTTP server does, so the fuzzer would not notice.
- `EndIfHung` at the start of each input, because Go does not limit how long one takes. It ends one after 10 seconds, so a run must be longer than that to notice.
