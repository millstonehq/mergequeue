# mergequeue design

`mq` is a batching merge queue for GitHub and GitLab repositories. It tests up to N queued
changes together with one full CI run on top of the base branch. When that run passes, it
merges them. When the run fails, it reruns only the failed tests at each prefix of the batch,
in parallel, and removes the change where they first fail.

## Guarantees

1. The base branch only receives changes from a batch whose full CI run passed, or whose
   failed tests passed at every prefix when rerun (a flake, reported as an issue).
2. Every batch whose CI run completes ends in one outcome from a fixed set (see Outcomes).
   No outcome leaves the same batch to be tested again.
3. The same records always produce the same decision. `decide` is a pure function of a
   snapshot read from the forge and the store, so a test can replay any recorded tick.
4. Changes to the queue itself (its code, its workflows, its version pin) are queued like any
   other change (see The queue's own changes).
5. Nothing waits on a person or an agent. The queue holds only while the base branch itself
   fails or CI cannot start, and it resumes by itself when the base branch moves or CI
   starts. An alert fires when no batch has finished for 30 minutes while changes are queued.

## Flow

```
 change labelled ─► change's own checks pass ─► admitted
                                                  │
           every minute: mq tick (observe ─► decide ─► act, one action)
                                                  │
                                                  ▼
             build batch: base + one squash commit per change, oldest label first, at most N
                                                  │
                                          full CI run on the batch branch
                                                  │
                        passes ◄──────────────────┴──────────────────► fails
                          │                                              │
            merge each change in order                replay: the first failed job's failing tests
            at its tested head                        at base, base+1, base+1+2 ... in parallel
                                                                         │
                ┌─────────────────────┬──────────────────────┬──────────┴──────────┐
        first fails at change k   fail at the base    pass at every commit     anything else
                │                     │                      │                     │
         eject change k;        hold until the base   merge the batch,        eject every change
         the rest re-batch      branch moves          file a flake issue      in the batch
```

## Components

```
              ┌──────────── core (pure, no I/O) ─────────────┐
  snapshot ─► │ decide(snapshot) → one action                │ ─► action
              │ verdict(slot results) → one verdict          │
              └──────────────────────────────────────────────┘
      ▲                                                            │
      │ observe                                               act  ▼
  ┌───┴──────────────────────────── adapters ─────────────────────┴───┐
  │ forge: github | gitlab      ci: actions | gitlab-ci     store: s3 │
  └───────────────────────────────────────────────────────────────────┘
  host: anything that runs `mq tick` once a minute, one at a time
```

| Package | Does | I/O |
|---|---|---|
| `internal/core` | snapshot and action types, `Decide`, `Verdict`, `BatchKey` | none |
| `internal/tick` | builds the snapshot from the adapters, calls `Decide`, carries out the action | through the interfaces only |
| `internal/forge` | interface, plus `github` and `gitlab` implementations | forge API, git |
| `internal/ci` | interface, plus `actions` and `gitlabci` implementations | CI API |
| `internal/store` | interface, plus `s3` and `dir` (local and tests) implementations | object storage |
| `internal/junit` | parses JUnit XML into test ids and results | files |
| `internal/config` | reads `mergequeue.toml` | file |
| `cmd/mq` | `tick`, `report`, `plan`, `slot`, `verdict`, `status` | |

## Batch key

A batch is identified by `BatchKey = sha256(base SHA, then each member's change id and head
SHA in batch order)`. The batch branch is `mq/batch-<first 16 hex of the key>`.

The store keeps one decision record per key that reached an outcome. Before building, the
tick computes the key of the batch it would build. If a decision exists for that key, the
tick applies the recorded decision again instead of building. A recorded ejection ejects
again, and a recorded base failure holds. This rule is what stops loops: the queue never
tests the same changes on the same base twice. Any new push to a member, any change to the
membership, or any move of the base branch produces a new key.

## Snapshot

| Field | Source |
|---|---|
| `Now` | clock |
| `Base` | base branch head SHA |
| `Changes` | changes carrying the queue label: id, head SHA, label time, `Ready` (the newest run of each of the change's required checks passed or was skipped on this head) |
| `Batch` | the open batch branch, if any: key, base SHA, members (change id, head SHA, squash commit SHA), creation time |
| `BaseDrift` | for an open batch whose base differs from `Base`: whether every path changed on the base branch since the batch base matches `base_drift_paths` |
| `CI` | every run the CI system started for the batch head SHA, combined into one: running while any runs, passed only when all passed or were skipped, started at the first start, finished at the last finish, reruns pending if any has them |
| `Replay` | the replay run for that CI run, with the same fields |
| `Verdict` | the replay verdict record from the store, if written |
| `Decision` | the decision record for the open batch's key, or for the candidate key when no batch is open |
| `BaseFails` | whether a `base-fails` decision exists for the current `Base` |
| `Limit` | 3 × the slowest of the last 20 completed batch CI runs + the CI job timeout |

## Decision table

`Decide` returns exactly one action. Rows are checked top to bottom.

| # | Snapshot | Action |
|---|---|---|
| 1 | no batch, `BaseFails` | `Wait(base fails)` |
| 2 | no batch, no ready change | `Wait(idle)` |
| 3 | no batch, the candidate key has a decision | `Apply(decision)`: repeat its ejections or hold; never build |
| 4 | no batch | `Build(candidate)`: create the branch and start CI. A change whose squash conflicts is ejected with the conflict marker, and the batch is built without it |
| 5 | batch, a member lost the label or its head moved | `Discard(member changed)` |
| 6 | batch, the base moved and `BaseDrift` is false | `Discard(base moved)` |
| 7 | batch, no CI run, older than `start_limit` | `Discard(CI did not start)` |
| 8 | batch, no CI run | `StartCI` |
| 9 | CI not done, or reruns pending | `Wait(CI running)`, or `Discard(limit)` past `Limit` |
| 10 | CI passed | `Publish(merged)` |
| 11 | CI failed, no replay run | `StartReplay` (or `Discard(replay did not start)` past `start_limit`) |
| 12 | replay not done, or reruns pending, or no verdict record | `Wait(replay running)`, or `Discard(limit)` past `Limit` |
| 13 | verdict `culprit k` | `Eject([k], culprit)` |
| 14 | verdict `base-fails` | `Record(base-fails)` and file or update one issue |
| 15 | verdict `tip-passes` | `Publish(flake)` and file or update one flake issue per test |
| 16 | verdict `undecided` | `Eject(all members, undecided)` |

`Discard` deletes the batch branch and writes no decision: the next tick builds again from
what the forge shows. It is used only where the batch did not produce a result. Every row
that writes a decision deletes the batch branch in the same action.

`Publish` merges each member in order through the forge's merge call, squashing, with the
tested head SHA as a precondition. A member that is already merged is skipped, so an
interrupted publish finishes on the next tick. Publishing stops at the first member the
forge refuses (required review missing, branch rule, head moved). That member is ejected
with the forge's reason, as a squash conflict is at build. The decision is recorded with
the members merged so far and the refused member in `Ejected`, and the branch is deleted.
The remaining members re-batch under a new key, because the membership changed. The base
branch therefore only receives a prefix of a passing batch.

## Replay

`mq plan` runs in the replay pipeline. It reads the failed batch run, takes the failed job
whose workflow and job name sort first, and reads that job's report (see Test-result contract). It writes
`runs/<key>/plan.json` with:

- the commits: the base, then one per member;
- the failing test ids. When the job failed without a failing case, the one id
  `job:<workflow>/<job>`, whose result at each commit is the whole-job command's exit status
  (0 is `pass`, anything else `fail`);
- the job's rerun command.

`mq slot <k>` runs once per commit, in parallel. It checks out commit k and writes the test
ids to a file. It runs the rerun command with `MQ_TEST_IDS_FILE` set to that file, or the whole-job
command for a `job:` id. It then writes `runs/<key>/slot-<k>.json` with each
id's result (`pass`, `fail` or `absent`), read from the JUnit the command produced. Test ids
never pass through argv or environment values, which have size limits, and never through
printed output, which build tools rewrite.

On GitHub Actions, a job without a JUnit failure can replay without uploading a report.
Each whole-job slot creates `mq/slot-<key16>-<n>` at its commit, dispatches the original workflow
on that branch and reads the named job's conclusion through the Actions API. This preserves
the original runner and setup. These branches do not match the batch push trigger and are deleted
after observation. A skipped, cancelled or missing job leaves the slot undecided.

`mq verdict` reads every slot file and writes `runs/<key>/verdict.json`. The rules, per
failing test t with results at commits 0..n:

| Condition | Verdict |
|---|---|
| a slot file is missing, or t is `absent` at the tip n | `undecided` |
| any t fails at commit 0 (the base) | `base-fails` |
| no t fails at any commit | `tip-passes` |
| every failing t, once it fails at commit f, fails at every later commit | `culprit` at the smallest such f |
| otherwise | `undecided` |

A test absent at an earlier commit counts as passing there, because the change adding it
has not been applied yet.

## Outcomes

The complete set. A test in `internal/core` asserts it, and the repository's review rule
routes any change to it to the owner.

| Outcome | Base branch | Members | Recorded under the key |
|---|---|---|---|
| `merged` | receives every member | merged | yes |
| `flake` | receives every member | merged; flake issue per test | yes |
| `culprit` | unchanged | member k ejected; the rest re-batch | yes |
| `undecided` | unchanged | all ejected with the runs linked | yes |
| `base-fails` | unchanged | labels stay; queue holds until the base moves | yes |

## Not handled, by design

Every case raised so far maps to an existing row. A new case is handled by an existing row,
not by new code.

| Case | Handled by |
|---|---|
| Two changes that only fail together | `culprit`: the later one is the first commit where the tests fail |
| A flaky test during the replay | `undecided`: a pass after a failure. All members are ejected and relabelled by their authors or agents |
| A runner lost during CI or replay | the CI system's per-job retry; `mq` waits while reruns are pending. A slot that still produces no file makes the verdict `undecided` |
| Dependent changes in separate PRs or MRs | not supported: dependent changes go in one change |
| Image or pin commits landing on the base branch | `base_drift_paths`; any other base move discards the batch |
| The controller crashing mid-action | the next tick observes and repeats; every action is safe to repeat |
| Two ticks running at once | the host runs one tick at a time; merges carry the head SHA precondition |
| Running batches in parallel, or splitting a batch | not supported |

## Test-result contract

Every test job in a repository using `mq` ends with:

```
mq report --job "$JOB_NAME" --junit 'reports/**/*.xml' --rerun '<command that reads $MQ_TEST_IDS_FILE>' --whole '<the job command>'
```

`report` uploads the JUnit files and a `report.json` with both commands to
`reports/<run>/<attempt>/<job>/`, where run is the workflow run or pipeline id and attempt the
run attempt (GitHub Actions) or job retry count + 1 (GitLab CI), read from the CI environment. It runs when the job fails too (`if: always()` in Actions,
`when: always` in GitLab CI). The requirement on the repository is that a test id written to
JUnit is exactly the id its rerun command accepts. `mq report` checks this for pytest-style
ids and refuses ids containing characters a build tool's log scrubber rewrites.

| Ecosystem | JUnit | Rerun reading the ids file |
|---|---|---|
| pytest | `--junitxml` | `pytest $(cat "$MQ_TEST_IDS_FILE")`, or the repository's wrapper |
| Go | `gotestsum --junitfile` | `go test -run` built from the ids |
| vitest, jest, Playwright | their junit reporters | test-name filter built from the ids |
| .NET | JUnit logger | `--filter` built from the ids |
| Gradle (Android) | built in | `--tests` per id |
| Xcode | xcresult converted to JUnit | `-only-testing` per id |

## Configuration

`mergequeue.toml` at the repository root, read by every `mq` command:

```toml
forge = "github"                 # or "gitlab"
repository = "owner/name"        # or the GitLab project path
base_branch = "main"
label = "merge-when-green"
max_batch = 8
base_drift_paths = []            # globs with **; a base move touching only these keeps the batch

[admission]
required_checks = ["PR static checks"]   # GitHub; GitLab uses the MR's head pipeline and approvals

[ci]
batch = []                              # workflows to dispatch on the batch branch; empty: the runs its push starts
replay = ".github/workflows/mq-replay.yml"
tick = ".github/workflows/mq-tick.yml"  # required by mq tick --loop
job_timeout = "12m"
start_limit = "5m"

[store]
url = "s3://bucket/prefix"
region = "<region>"
# endpoint = "https://s3.example.com"
# path_style = true              # defaults to true when endpoint is set
```

Credentials come from the environment (`MQ_FORGE_TOKEN`, the standard AWS chain), never from
the file.

## Forge and CI adapters

On GitHub, `MQ_PUSH_TOKEN` (defaulting to `MQ_FORGE_TOKEN`) handles repository-content writes because pushes by the workflow token start no workflows. Reads, Actions dispatches, and issue writes use `MQ_FORGE_TOKEN`.

| Forge operation | GitHub | GitLab |
|---|---|---|
| list labelled changes with head, label time and readiness | issues and pulls API, check runs on the head | merge requests API, head pipeline, approvals |
| read the base head and changed paths since a SHA | refs, compare | repository branches, compare |
| create the batch branch with squash commits | git push from a temporary clone | same |
| delete a branch | refs API | branches API |
| merge a change at a head SHA, squashing | `PUT /pulls/N/merge` with `sha` | `PUT /merge_requests/N/merge` with `sha` and `squash` |
| eject: remove the label and comment | labels, issue comment | labels, MR note |
| file or update an issue by title | issues API | issues API |

| CI operation | GitHub Actions | GitLab CI |
|---|---|---|
| start the batch run | nothing when the push starts the workflows; otherwise `workflow_dispatch` of each configured workflow | nothing when the push starts the pipeline; otherwise pipeline create |
| read the batch run | every workflow run for the batch head SHA | the pipeline for the batch head SHA |
| read a run: state, conclusion, times, failed jobs | runs and jobs API | pipeline and jobs API |
| reruns pending | a job rerun by the repository's retry service and not finished | a job with `retry` that is retrying |
| retry a job lost to infrastructure | the repository's retry service | `retry: when: [runner_system_failure, stuck_or_timeout_failure]` |

## The queue's own changes

The deployment runs `mq` at a pinned image digest, so a merged change to `mq` does nothing
until the pin moves. A queue too broken to merge its own repair is repaired by merging the
fix, usually the pin's rollback, by hand with the forge's own merge.

A repository's main recovery can also bypass the queue after confirming a revert on the current main head and passing the revert's PR checks.

## Hosting

`mq` needs no host of its own. `mq tick` runs inside the repository's CI, in a tick workflow
(GitHub Actions) or pipeline (GitLab CI) that runs one at a time: a concurrency group with
`cancel-in-progress: false`, or a `resource_group`.

The tick workflow starts when a change is labelled, when a change's checks finish, on a push to
the base branch (which lifts a hold on a failing base), and on a manual dispatch. It needs no
trigger for batch or replay runs: while one is open, `mq tick --loop` is running and polls it. A schedule
every 10 minutes is a backstop for a lost event; GitHub runs schedules best effort and drops
most runs of a frequent one under load, so no recovery may depend on it.

It runs `mq tick --loop`:

```
 tick; while a batch is open or a build is pending: wait 60 s, tick again
 queue idle, or held on a failing base: exit
 within 2 minutes of the job timeout: dispatch the tick workflow again, exit
```

Time limits therefore fire within a minute while there is work, and nothing runs while the
queue is idle. Batch branch pushes and merges use a token whose writes start workflows (a
GitHub App token on GitHub; the workflow's own token does not start push workflows).

Each tick logs one JSON line with the snapshot summary, the action and the outcome.
`mq status --json` prints the last decision time and the queue depth, for the deployment's
alert: no batch finished for 30 minutes while changes are queued.

## Rollout

1. Prove on one GitHub repository, replacing its existing queue. The bar is 14 days with no human step needed to unstick the queue, every
   decision reproduced by replaying the recorded snapshots through `Decide`, and every
   `culprit` confirmed by its tests failing at that member.
2. Then one repository at a time, starting with a single-repository GitLab project that
   already merges on green. Each moves only after the previous one meets the same bar.
3. A repository's rollback is restoring its previous queue configuration. The previous
   queue is retired only after the last repository has run on `mq` for 14 days.

Cross-repository gates (changes in several repositories tested together) are not in this
design. They are designed separately after the single-repository rollout.
