# One real run, from issue to merged PR

This page shows what sushisoup recorded for one real run, so you can judge the design without installing PostgreSQL, Herdr, or the coding CLIs. Every figure below was read from the runner's PostgreSQL history. Nothing was re-run or reconstructed for this page.

The run changed sushisoup itself. It happened in the private repository this project was developed in before the public release, when the project was named `uuter`. Issue and PR numbers and commit SHAs therefore refer to that repository and do not resolve here. The resulting code is in this repository at [`internal/pmservice/observation.go`](../internal/pmservice/observation.go). The issue was written in Japanese; its contract is translated below.

## Summary

| | |
| --- | --- |
| Date | 2026-11-15 (times are UTC) |
| Issue → PR | #331 → #332 |
| Engineer | `claude`, `claude-opus-5-5`, effort high |
| PM and Reviewers | `codex`, `gpt-6.1-sol`, effort low or medium |
| Claim to ready-to-merge | 22 min 44 s |
| Local review rounds | 2 (one repair) |
| Reviewer findings | 3 raised, 2 accepted as must-fix, 1 rejected |
| PR-comment repairs, CI repairs | 0, 0 |
| Human actions | Wrote the issue, added `status:ready`, merged |
| After merge | 7-day escape window closed with no revert and no follow-up fix |

## 1. The issue contract

The issue body is the work contract. sushisoup stored a snapshot of it when it claimed the issue (SHA-256 `1cffb9a7…3a1`), so later edits cannot change what the run was judged against.

**Title:** Let the Engineer leave out-of-scope points it notices as candidate issues that are not queued for execution.

**Purpose.** While working, the Engineer notices things outside the issue's scope that may be worth fixing: duplication, unused code, code that could be merged. It must not fix them. It may record one as a candidate issue, and the owner decides whether to adopt it.

**Conditions the owner set:**

1. A candidate issue never gets `status:ready`. It gets the label `observation`.
2. No duplicates. Before creating one, look at the open issues labeled `observation` in the same repository. If one covers the same point, add a comment to it and create nothing.
3. At most one per run, however many repair rounds the run has.
4. The content is three points: location, concern, and the benefit of fixing it.
5. Writing one is optional.

**Requested changes (abridged).** An optional `--observation` argument on the Engineer's submission command. The runner, not the Engineer, writes to GitHub during PR preparation, and a failed write must not stop the run. One new `run_events` kind enforces the one-per-run limit. `provision-labels` creates the `observation` label.

**Out of scope.** Turning Reviewers' optional findings into candidate issues. Queuing, closing, or prioritizing candidates automatically. Deciding similarity mechanically.

**Not done if.** The Engineer fixes the point it noticed. A candidate issue gets `status:ready` or is claimed. The Engineer creates the issue itself. A submission is refused for lacking an observation.

## 2. Timeline

| Time | Status | What happened |
| --- | --- | --- |
| 09:45:56 | `claimed` | Launcher claimed the issue and stored the issue snapshot. |
| 09:46:36 | `engineering` | PM prepared the assignment. The Engineer started in its own worktree. |
| 09:57:18 | | Engineer submitted commit `ab2a3f4` with its verification evidence. |
| 09:57:48 | `reviewing` | Review 1: three Reviewers, then a manager call. 112 s. |
| 09:59:47 | `fixing` | Two must-fix findings went back to the Engineer. |
| 10:02:31 | | Engineer submitted commit `7deb281`. |
| 10:03:08 | `reviewing` | Review 2, on the repair. 67 s. Clean. |
| 10:05:26 | `pr_open` | PM pushed the branch and opened the PR. |
| 10:06:26 | `pr_watching` | PR watcher checked the PR's 2 commits: 0 came from outside the run. |
| 10:08:40 | `ready_to_merge` | The PR watcher found nothing to repair. The owner was notified. |
| 10:09:17 | | The owner merged. |
| 10:09:47 | `done` | Worktree removed. |

## 3. The diff the Reviewers saw

The Engineer's first commit changed 19 files, +380 −11. Ten of them are tests or generated mocks.

Reviewers do not read the worktree as it happens to be. sushisoup builds the review input from the committed diff and binds it by SHA-256. A review result is accepted only for the input it was produced from.

| | Review 1 | Review 2 |
| --- | --- | --- |
| Reviewed commit | `ab2a3f4` | `7deb281` |
| Diff size | 35,202 bytes | 11,686 bytes |
| Request SHA-256 | `5758e8d1…e6c5` | `24c9fc87…baa1` |
| Result SHA-256 | `370cf0c6…eda3` | `02987d65…ee87` |
| Lenses run | requirements, correctness, security | requirements, correctness, security |
| Lenses skipped | 7 optional lenses, not selected for this change | the same 7 |
| Outcome | `fix_required` | `clean` |

Reviewers had read-only access to the commit. See [the review sandbox contract](noninteractive-reviews.md#headless-filesystem-sandbox).

## 4. What the Reviewers raised, and what was kept

Review 1 produced three findings. A manager call then decided each one against the issue contract. The reasons below are the recorded text.

### Accepted as must-fix: the duplicate check could miss an existing candidate

- **Lens:** requirements. **Severity:** medium. **Location:** `internal/pmservice/assets/completion.txt:11`
- **Finding:** The instruction given to the Engineer listed candidates with `gh issue list`, which returns at most 30 issues by default. With more than 30 open candidates, the matching one can fall outside the list, and the run creates a duplicate.
- **Contract cited:** condition 2, no duplicates.
- **Reason recorded:** "Confirmed the new canonical command truncates at 30. A matching open observation outside that subset is reachable as candidates accumulate, causing duplicate creation in violation of condition 2."

### Accepted as must-fix: the runner would comment on any issue number it was given

- **Lens:** security. **Severity:** medium. **Location:** `internal/pmservice/observation.go:31`
- **Finding:** The runner checked only that the Engineer-supplied issue number was a positive integer. A wrong or stale number would make the runner comment, under its own identity, on a closed or unrelated issue.
- **Contract cited:** condition 2 limits comments to open issues labeled `observation`.
- **Reason recorded:** "Confirmed the newly introduced runner comment path accepts an unchecked positive target number. Wrong or stale submissions can publish to closed or unrelated non-observation Issues, outside condition 2's target boundary."

### Rejected: the same truncation defect, reported by a second Reviewer

- **Lens:** correctness. **Severity:** medium. **Location:** `internal/pmservice/assets/completion.txt:11`
- **Reason recorded:** "Substantively duplicates the accepted discovery-truncation finding, with the same source location, reachable condition, impact, and repair. Rejected only as a duplicate; its causal premise was independently confirmed."

The Engineer received two fixes to make, not three.

## 5. The repair

The second commit changed 4 files, +56 −15. It did two things:

- The instruction now lists every open candidate with a paginated API call.
- Before commenting, the runner reads the target issue and refuses the write unless the issue is open and labeled `observation`.

Review 2 looked at this repair and returned `clean` with no findings: "The prior repairs satisfy the contract; no remaining in-scope defect or required local evidence gap was identified."

## 6. What this run cost

Model calls by the PM and the Reviewers, as recorded per call:

| | Calls | Fresh input tokens | Cached input tokens | Output tokens |
| --- | --- | --- | --- | --- |
| PM | 5 | 122,484 | 0 | 775 |
| Reviewers and manager | 8 | 447,547 | 1,153,152 | 8,229 |
| Total | 13 | 570,031 | 1,153,152 | 9,004 |

At OpenAI's standard API list prices on 2026-12-17 for this model ($2.00 fresh input, $0.10 cached input, $10.00 output per 1M tokens), these calls come to $1.35. The run used a CLI subscription, so this is what the same tokens would cost on metered billing, not what was paid.

The Engineer's own tokens are not in this table. At the time of this run, sushisoup did not record them.

## A rejection on scope, from another run

In the run above, the only rejected finding was a duplicate. This excerpt from a different run (issue #77, 2026-09-15) shows the other case: a finding that is reasonable engineering advice and still does not block the PR.

The issue asked for a monitor that reads workflow state and alerts on slow runs. Its contract said the monitor "may write only its own notification-deduplication records" and "must not update run status". After two repair rounds, a Reviewer raised a new finding in the third review:

- **Lens:** security. **Severity:** high. **Title:** Monitor retains workflow-control database authority.
- **Finding:** The monitor connects with the shared database credential. Give it a dedicated PostgreSQL role that can write only its own table.
- **Disposition:** rejected.
- **Reason recorded:** "The inspected monitor implementation does not mutate workflow state, and the contract does not explicitly require database-role isolation. A dedicated least-privilege credential would reduce compromise and future-defect impact, but that is defense-in-depth hardening outside the issue's required scope and cannot become a new blocking follow-up finding absent a demonstrated regression or reachable mutation defect."

The review ended `clean`, and the summary kept the residual risk on record: "shared database credentials provide broader authority than the monitor currently exercises."

Without this rule, each review round can add requirements the issue never asked for, and the repair loop does not end. See [Finding admission](noninteractive-reviews.md#finding-admission) for the rule.

## How much this varies by project

The run above is one of the short ones. The table shows every run sushisoup claimed between 2026-11-07 and 2026-12-11 in three repositories: sushisoup itself and two private product repositories, named A and B here. Cancelled and blocked runs are counted. Two more repositories with 2 runs each are left out.

| | sushisoup | Project A | Project B |
| --- | --- | --- | --- |
| Runs claimed | 55 | 40 | 8 |
| PRs merged | 49 | 38 | 8 |
| Runs cancelled | 4 | 1 | 0 |
| Runs blocked at least once | 12 (22%) | 12 (30%) | 2 (25%) |
| Repairs per run: mean / median / max | 1.6 / 1 / 10 | 1.4 / 1 / 8 | 3.1 / 2.5 / 8 |
| PM and review cost per merged PR, at list prices | $2.37 | $1.49 | $3.42 |
| Merged PRs reverted or reopened, as recorded by 2026-12-11 | 0 | 0 | 0 |

A repair is one return to the Engineer, whether a Reviewer, a PR comment, CI, or a merge conflict caused it. The cost row divides all PM and review tokens in the repository, including those of cancelled runs, by the merged PRs, at the list prices given above. It leaves out the Engineer's tokens and CI.

These projects are private, so you cannot reproduce the figures. The codebases and the kinds of issues differ, and Project B has only 8 runs. Read the table as the spread you might see, and do not compare the columns as if the same work had been done in each.

## What this page does not show

- The detailed run was chosen because it is short enough to read. Neither it nor the table above is a benchmark: no other tool or workflow was run on the same issues.
- The Engineer's token use is missing, as noted above.
- CI cost and the time the owner spent writing the issue and reading the PR are not recorded in the run history.
