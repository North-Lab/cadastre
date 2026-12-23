# cadastre

## Home Repo

Conventions, owned skills and cross-project decisions come from the Home Repo, [North-Lab/workstation](https://github.com/North-Lab/workstation): follow its `AGENTS.md`, `GLOSSARY.md` and `docs/adr/` where this repo is silent.

## Agent skills

### Issue tracker

GitHub Issues on North-Lab/cadastre via `gh`; PRs via `gh pr`. See `docs/agents/issue-tracker.md`.

### Triage labels

The five canonical labels plus `needs-grilling` and `backlog`, the harness state labels and the decision labels. See `docs/agents/triage-labels.md`.

### Domain docs

`GLOSSARY.md` and `docs/adr/`, with the shared ADR front-matter. See `docs/agents/domain.md`.

## Models

`model/` has TLA+ models of joining, leaving and upgrading. A change to `internal/cluster` that alters a step in the tables of `model/README.md` changes the model too, in the same pull request.
