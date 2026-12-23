# Triage Labels

The skills speak in terms of five canonical triage roles. This file maps those roles to the actual label strings used in this repo's issue tracker.

| Label in mattpocock/skills | Label in our tracker | Meaning                                  |
| -------------------------- | -------------------- | ---------------------------------------- |
| `needs-triage`             | `needs-triage`       | Maintainer needs to evaluate this issue  |
| `needs-info`               | `needs-info`         | Waiting on reporter for more information |
| `ready-for-agent`          | `ready-for-agent`    | Fully specified, ready for an AFK agent  |
| `ready-for-human`          | `ready-for-human`    | Requires human implementation            |
| `wontfix`                  | `wontfix`            | Will not be actioned                     |

This repo adds two roles of its own:

| Label            | Meaning                                                                                                           |
| ---------------- | ----------------------------------------------------------------------------------------------------------------- |
| `needs-grilling` | Triaged, but needs a deeper design session (the `grilling` skill) with the maintainer before anyone can work on it |
| `backlog`        | Triaged and kept for later: nobody works on it, designs it or brings it up until the maintainer returns to it      |

Use `needs-grilling` instead of `ready-for-human` when the open part is a design or product decision that takes real thought, rather than a small hands-on task. Remove `needs-triage` when you apply it. After the grilling session, relabel the issue `ready-for-agent` or `ready-for-human`.

Use `backlog` only when the maintainer parks an issue as a consideration for later; it is the maintainer's call, never an agent's. It replaces every other triage label on the issue, and no queue or Proposal lists it. When the maintainer takes it up again, remove `backlog` and triage it afresh.

When a skill mentions a role (e.g. "apply the AFK-ready triage label"), use the corresponding label string from this table.

Edit the "Label in our tracker" column to match whatever vocabulary you actually use.

## Harness state labels

The harness sets these labels itself. They are not triage roles and no triage queue lists them:

| Label                | Meaning                                                                                                                                                                                                                                                                                                                                 |
| -------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `needs-review`       | A Worker finished this Ticket: its branch passed the advisory Chainguard Checks run and its handoff is commented on the Ticket. The Ticket awaits review, and it closes once its work lands on the default branch: when its PR merges (`Closes #N`), or, in the Home Repo, when the Supervisor merges its branch (`publish` skill). |
| `needs-verification` | This Ticket's work has landed on the default branch, but it stays open until a check only the real platform can run (a smoke test, say) confirms it. Close it once that check passes.                                                                                                                                                  |

`ws collect` adds `needs-review` and keeps the Supervisor's claim (the assignee), so that a second dispatch refuses. A `needs-review` Ticket needs no Worker, but it still blocks the Tickets it blocks: they join the Frontier only once its work is on the default branch (ADR 0008).

The Supervisor sets `needs-verification` by hand, and only once the Ticket's work is on the default branch:

- **Label it** in place of closing it. In the Home Repo, step 4 of the `publish` skill labels such a Ticket instead of closing it. In a Project Repo, the merged PR's `Closes #N` has closed it, so reopen it first. Either way, drop what `ws collect` left:

  ```sh
  gh issue reopen N -R OWNER/REPO    # only if it was closed
  gh issue edit N -R OWNER/REPO --add-label needs-verification --remove-label needs-review --remove-assignee @me
  ```

- **When the check passes**, close it: `gh issue close N -R OWNER/REPO --comment "Verified on the real platform: <what ran>."`.
- **When the check fails**, the landed work is not enough, so the Ticket needs a Worker again. Drop the label (and any claim or `needs-review` still on it) so it is planned and dispatched afresh, from the default branch, which already holds its earlier work; record what failed on it first:

  ```sh
  gh issue comment N -R OWNER/REPO --body "Real-platform check failed: <what failed>."
  gh issue edit N -R OWNER/REPO --remove-label needs-verification,needs-review --remove-assignee @me
  ```

  Its dependents may already have started, since it stopped blocking them once it landed; bring that to Joe if their work rests on what failed.

A Ticket labelled `needs-verification` needs no Worker: `ws dispatch`, `ws dispatch --resume` and `ws collect` refuse it, as they refuse a closed Ticket, even when a Session is left on it, and the `work-spec` skill never dispatches one. It counts as landed, even beside a leftover `needs-review`, like a closed Ticket, so it no longer blocks the Tickets it blocks: its work has merged to the default branch and only a real-platform check remains, so its dependents may start (ADR 0008). A blocker in another repository is judged by its labels there: `ws` looks it up there, whichever repos the call names, and only a blocker it cannot look up still blocks (ADR 0008). `ws frontier`, `ws tasks` and `ws status` show a landed one as `awaiting verification`, the `work-spec` skill names it for Joe when the Spec is done, and a Proposal lists it under "for you".

The harness creates these labels: onboarding (the Home Repo's `onboard` skill) adds every one a Project Repo lacks, including when run again, and `ws collect` creates `needs-review` if it is still missing.

## Decision labels

A decision label records a call that is Joe's alone. Neither a triage role nor a harness state label: the Supervisor sets it, but only to record his answer, and never on its own judgement:

| Label      | Meaning                                                                                                                                                                                                                                       |
| ---------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `approved` | A Spec Joe has approved: Workers may run on its Tickets until it completes. The Supervisor adds it only when Joe picks the Spec in answer to a Proposal, and removes it once the Spec is complete. It is the only record of his approval. |

- **Label it** when Joe picks the Spec from a Proposal (`proposals` skill), and at no other time. When Joe asks to work a Spec that is not approved, put it to him in a Proposal (`proposals` skill, trigger 3) and label it on his answer. Never label a Spec he did not pick, and never take a Ticket he asked for alone as approval of its Spec. Add it before the first dispatch, so a restart finds it, creating the label first where onboarding has not (`work-spec` skill, "Approval", has both commands).
- **Remove it** once the Spec is complete (every open Ticket `needs-review` or `needs-verification`, `ws frontier` says `complete`), as the `work-spec` skill's last step does: `gh issue edit S -R OWNER/REPO --remove-label approved`. Landing its done Tickets goes on without it; dispatching any of its Tickets again (a new Ticket, or one sent back after a failed check) needs Joe's approval again.

The `proposals` and `work-spec` skills read approval only from this label. Ticket states (`in progress`, `needs review`, `awaiting verification`) and a `work-spec settings:` comment never stand in for it: a Ticket Joe named alone, or one left over from a finished run, can carry those states without the Spec being approved.

Onboarding creates decision labels in every Project Repo with the others.
