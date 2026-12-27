# mergequeue design

`mq` tests up to N labeled pull requests together with one CI run on top of main. When the run
passes, the queue publishes by a conditional ref update or through the forge merge API.
When it fails, `mq` dispatches one replay of every failed job at main, main+1, ... main+n.
A culprit is excluded and the rest of the batch is rebuilt.

## Guarantees

Each guarantee names the test that fails when it breaks. A change that weakens one of these
tests in the same commit as the code it checks is refused in review.

| # | Guarantee | Enforced by |
|---|---|---|
| 1 | only a batch that passed required CI or cleared replay can publish. Except for failures confirmed on main, every failing test passed at least once on the tree that lands. Push landing advances main to the tested tree outside ignored paths. API landing merges tested member heads in order and checks the final tree | `TestJudge` checks replay clearance. `TestForgeHasNoMergeCall` pins the push capability. `TestEveryPathEndsIdle` checks Publishing entry and every push target. `TestRenamedIgnoredFileDrops` checks the rebuilt tree. `TestEveryPathEndsIdleAPI`, `TestAPILanding` and the API `merged` e2e check API ordering, recovery and the resulting tree |
| 2 | each batch ends and the queue becomes quiescent after external events stop | `TestEveryPathEndsIdle` and `TestEveryPathEndsIdleAPI` check that the reachable state graph has no cycle and every end state is idle. `TestDeadlineOnFailedRead` checks expiry during a read outage |
| 3 | no GitHub write is needed for the queue to leave any phase | removal is an exclusion in the record; deadline exits only change the record (`TestScenarios`, "GitHub refuses ...") |
| 4 | reporting never stops progress | the reporter returns no error; `TestReportingFailuresDoNotStopTheQueue` runs a batch to merged with every reporting call failing |
| 5 | the same record history always produces the same decisions | `Step` is pure (`TestMachineImportsOnlyStdlib`); every record is a commit on `mq/state`, so the history can be replayed through `Step` |
| 6 | only one tick can advance a particular record | the record moves by non-force update of `mq/state`; the loser gets `ErrNotFastForward` and ends its tick (`TestConcurrentTicks`, `TestReplayRetryLosesRecordRace`, `TestIdenticalRecordRace`) |
| 7 | every failed required job is judged, not only one | `TestJudge`, "job A flaky, job B broken", and `TestReplayJobs` |
| 8 | every request sent to GitHub is valid | forge tests validate each request against GitHub's published OpenAPI description |
| 9 | a change is published to main at most once | `TestEveryPathEndsIdle` fails if a PR lands twice at one head; a main that moved on top of the published head counts as merged (`TestLandedAfterBotCommit`); a squash commit that would change nothing is refused (`TestSquashOfMergedChangeIsRefused`) |
| 10 | a PR pushed after the queue recorded its label is excluded on the first successful read that shows the push, and is never batched again until its label is added again, including when label removal fails or the push lands between a read and an API merge, but not across a record reset | `TestEveryPathEndsIdle` and `TestEveryPathEndsIdleAPI` check it on every transition, with the reporter removing labels, failing once, or failing always. `TestPushMidBatchRemovesThePR` checks the comment, the label removal and that the other member lands |

## CI lint

- **What `mq lint` may check.** A rule reads only a finite, documented structure: the CI provider's workflow schema (GitHub Actions workflow YAML, GitLab's resolved configuration from its CI Lint API) or `mergequeue.toml`. It never reads shell, scripts, Makefiles or anything else Turing-complete, and never tries to recognise the ways a command could be expressed in one. Every rule answers pass or fail; there is no unknown, skip or "cannot verify" state. A requirement that can only be checked by reading shell is not a lint rule: declare it in `mergequeue.toml`, or leave it to runtime.
- **Which rules earn a place.** Each rule is one of two kinds. A requirement mq cannot work without is enforced by default and may justify changing a repository's CI. A practice that makes mq faster and helps the repository's CI anyway is observe by default, so it can be adopted progressively; the queue works without it. A rule assumes no CI layout beyond what mq's documented requirements name (how jobs are grouped into workflows, which jobs a workflow runs, how tests are invoked).
- **Behaviour is runtime.** Whether tests write the declared JUnit, whether ids round-trip, flakiness, isolation, durations and setup time are facts mq observes while running and reports in exclusion reasons. They are not linted.

On GitHub, `batch-trigger` checks required workflow names and batch push filters.
`no-state-ci` checks every workflow's push filters for state and temporary branches.
`replay-fits` checks the dispatch inputs and run title in the file named by `ci.replay`.
`TestReadmeWorkflows` runs the command on the documented configuration and workflows.
`TestNoShellParser` guards the package imports.

On GitLab, `batch-trigger` checks required jobs, shards and failure allowances in the
CI Lint API's resolved jobs and merged YAML. `replay-fits` checks the pipeline name.
`TestGitLabLintCommand` exercises both rules against an API response.

## State machine

The queue's state is one record. `machine.Step(record, observation)` is a pure function that
returns the next record and at most one effect.

```
                active phases before publishing, and push-mode Publishing:
                  main moved, or a member was unlabeled ─► Idle (rebuilt next tick)
                  a member's head changed ─► Idle; that member is excluded at its new head

  Idle ── ready PRs not excluded ─► Building ── pushed ─► Testing ── passed ─► Publishing
   ▲  └─ none: stays Idle            │ conflict on k,        │ failed               │ main is, or contains,
   │                                 │ or k already on main  │                      │ the batch head (push)
   │                                 │ ─► exclude k          ▼                      │ or API landing ends
   │                                 │                    Replaying                 │ ─► Idle
   │                                 │ deadline              │ all jobs clear ──────┘
   │                                 │ ─► undecided          │ culprit k ─► exclude k
   │                                 │                       │ no verdict, or names a change
   │                                 │                       │ outside the batch ─► undecided
   └──────────────── every exit ◄────┴───────────────────────┴─ deadline in any phase ─► undecided

  undecided: exclude every member still at its tested head
```

An exclusion keeps a PR out of batches until it is relabeled or leaves the labeled set. A push
lifts the exclusion only for the admission check below, which excludes the new head again.
Each attempt at a batch has its own key, which includes the time it started, and every
batch commit carries `mq-batch: <key>`. So a batch tried again gets new commits and new runs,
and is never judged by an earlier attempt's results. A result that names no member of the
batch is undecided.

Within one attempt, a retry reuses the commits already on the batch or candidate branch.
Editing a title, body or co-author list after the push cannot change that result
(`TestRetryAfterDescriptionEdit` on both forges). GitHub checks the key trailer on
each commit and follows the first parents back to the requested base.

The label admits a head for readiness checks. The record keeps, for each labeled PR, the
head and label time the queue first saw (`Admitted`). On every successful read, a PR whose head
differs from its admitted head and whose label time is unchanged is excluded at its new head,
and reporting removes its label. A new label time admits the current head. An unknown label
time (a failed label read) keeps the previous admission, and a PR is batched only at its
admitted head, so a PR whose label time was never read waits. This applies whether the PR is
waiting or in a batch; a member's push also ends the batch.

An exclusion records the PR's label time as read when it was excluded (`labeled_at`).
Pruning lifts it only for a label time from the forge later than that one, so a runner clock
ahead of the forge cannot hide a relabel (`TestRelabelWithFastRunnerClock`), and a relabel
made before the exclusion, such as one made while the PR was a batch member, does not lift it
(`TestRelabelAroundExclusion`). When no label time was read at exclusion (the read failed, or
returned none), the exclusion has no `labeled_at` and pruning compares with the exclusion's
own time (`at`) instead.

Upgrade rule: a record written by v0.4.11 or earlier has no `labeled_at` on any exclusion, and
each is pruned against its `at` as that version did (`TestRecordWithoutExclusionLabelTimes`).

Two pushes are taken as the labeled head: one made before the queue first reads the label time, and
one made while the PR is closed or targets another branch, since the PR leaves the labeled set
and its admission with it.

With push landing, a push that races the fast-forward leaves the tested head on main and the PR
excluded at its new head. With API landing, the forge refuses to merge a member whose head
moved, and the PR is excluded. A replay verdict against a member that was not pushed is kept
when another member's push ends the batch. A deadline exit after failed reads keeps any
exclusion a member already had.

`internal/machine/scenarios_test.go` drives `Step` through each scenario below and asserts the
phases and the outcome.

| Scenario | Ends |
|---|---|
| batch passes | Publishing lands the tested batch |
| API refuses member k | earlier members stay merged, k is excluded with the reason, later members requeue |
| main differs outside ignored paths after the last API merge | batch ends and the queue issue reports the difference |
| change k breaks a test | k excluded; the rest rebuilt |
| failures are flaky or already on main | merged |
| required runs never start, or never finish | members excluded, with the reason |
| replay finishes without a verdict, or blames a change outside the batch | members excluded |
| change k conflicts | k excluded; the rest rebuilt |
| change k's squash commit would change nothing (main already has it) | k excluded; the rest rebuilt |
| a bot commits on top of the fast-forward before the next tick | members merged; nothing batched again |
| a commit at ignored paths lands on main while the batch is tested or replayed | batch kept; on a pass it is rebuilt on main and published without CI |
| a person pushes outside ignored paths after such a commit | nothing excluded; rebuilt and tested |
| the rebuild differs outside ignored paths | nothing excluded; rebuilt and tested |
| main reads behind the rebuild's base | no effect that tick |
| GitHub refuses the batch push or the fast-forward until the deadline | members excluded |
| a person pushes to main mid-batch | nothing excluded; rebuilt |
| an author pushes mid-batch, in any active phase | that PR excluded at its new head and its label removed; the rest rebuilt |
| an author pushes to a PR waiting for a batch | that PR excluded at its new head and its label removed |
| an author pushes again after a failed label removal | the PR stays excluded |
| the label is added again after a push | the new head is admitted at the back of the queue |
| the label time reads as unknown on the tick that shows a push | the PR is excluded at its new head |
| a PR's label time has never been read | it is not batched |
| replay names a culprit while another member is pushed | both excluded; the verdict is kept |
| a member is unlabeled mid-batch | nothing excluded; the rest rebuilt |
| an author pushes as the fast-forward lands | the tested change merged; the PR excluded at its new head |

The explorer walks three PRs in batches of at most two, with every modeled build, CI,
replay and publication result, including results that never arrive. A required read can fail
in every phase. Failed reads in Idle that change nothing are omitted from path lengths,
since admission requires a successful read. Active batches must end even if every
subsequent read of main, changes or ancestry fails. Push walks allow a push in every phase,
several pushes from one PR, and a relabel that brings a removed PR back. After each successful
read the reporter removes the label of every PR excluded for a reason other than merged; walks
let it fail once, or always.

| External events | States | Quiescent end states | Longest path (ticks) |
|---|---:|---:|---:|
| one push, unlabel, relabel and main move | 137,274 | 996 | 65 |
| the same, with every label removal failing | 1,631,919 | 31,324 | 61 |
| one push, main move and ignored-path commit | 24,169 | 960 | 58 |
| same events in merge mode | 13,002 | 282 | 58 |
| one push per PR and a relabel | 55,913 | 299 | 54 |
| two pushes from the same PR and a relabel | 55,472 | 900 | 53 |
| two pushes and one failed label removal | 21,947 | 295 | 39 |
| two pushes, two unknown label-time reads and a relabel | 463,014 | 1,697 | 57 |
| API landing with one push (also between a read and a merge), refusal, main move and ignored-path commit | 37,716 | 666 | 46 |

The ignored-path walks include accepted, rejected, malformed, stale and missing rebuild
results. Run all walks with `go test -v ./internal/machine/ -run TestEveryPathEndsIdle -timeout 3h`.

## Verdict

One replay covers every failed required job at main and each batch commit.
The tick calls `machine.Judge` for each job separately, so two jobs can report
the same test id without sharing answers. A job that reported no failing test
ids counts as one test. The first matching row applies to each test.

| Results from main to the tip | Meaning |
|---|---|
| a result is missing, or the test is not found at the tip | undecided |
| fails at main, and main's own required runs failed | main already had it; no change is blamed |
| fails at main, and main's own required runs did not fail | the rerun is unreliable: undecided |
| passes at the tip | no change is blamed, even if the test failed at an earlier prefix |
| fails at the tip | the member after the last slot where the test passed or did not exist is a suspect |

A passing tip can mean an earlier failure was intermittent or a later change fixed it.
It rules out a deterministic failure on the tree that lands, but an intermittent
regression can also pass the rerun.

A job names the earliest suspect among its tests. A missing answer cannot clear
the job or hide a suspect identified by a complete test. `Record.JudgeReplay`
combines the job verdicts once per attempt in this order.

1. If any job names a culprit, exclude the earliest such member in batch order.
2. If every job clears, publish the batch.
3. Otherwise the result is undecided. Retry missing answers when possible,
   then exclude the members still at their tested heads.

## A tick

```
 read mq/state ─► observe ─► Step ─► write mq/state (non-force) ─► effect ─► report
```

1. Read the record and its commit from `mq/state`.
2. Observe main, the labeled PRs, and, for the current phase only, the batch build, the
   required runs or the replay. When the replay has finished, read the slot results from the
   store and compute the verdict with `Record.JudgeReplay`.
3. Call `Step`. If main, the change list or ancestry could not be read, it ignores partial
   observations. Only an expired active phase can change the record. It ends undecided
   and excludes the recorded member heads, preserving prior exclusions. The next
   successful read prunes stale exclusions. The tick returns the read error and skips
   reporting. `TestDeadlineOnFailedRead` covers all three reads.
4. Write the next record as a commit on `mq/state` whose parent is the commit read in step 1.
   Every effect requires this write, even when the record is unchanged. A nonce in
   each update message distinguishes simultaneous writers with identical inputs.
   If `mq/state` moved, another tick acted, so end this tick.
5. Carry out the effect. Each is safe to repeat, and a crash before or after it is recovered by
   the next tick repeating it. `BuildBatch` returns the build, and `BuildCandidate` the
   rebuild. These results and terminal API landing results go to `Step` at once.
6. Report.

The effects are `BuildBatch`, `StartReplay`, `FastForward`, `LandMembers`, and `BuildCandidate`. The push of the batch branch
starts the required runs; nothing dispatches them, so each runs once per batch. `TestEffects` asserts
this list; adding to it changes this section and that test together.

## Admission checks

Every tick lists labeled heads and label times. Only Idle reads readiness. It previews
the same pruning and admission as `Step`, then walks eligible heads in label order
(PR number breaks ties). It reads at most eight concurrently and at most 20 per tick,
stopping at the end or when `max_batch` heads are ready. Results live only in the
observation. `Step` batches ready heads in that order and excludes red heads with a
reason. Pending and unread heads wait. A read error is logged and leaves that head
unread. See `TestReadinessWalk`, `TestActiveTickSkipsReadiness` and `TestReadinessPathsEndIdle`.

GitHub reads a commit by OID with all required names in one query, following overflow
pages. For each name the largest run ID wins after ignoring skipped, cancelled and stale
runs. A completed run other than success or a failure/error status makes the head red.
An unfinished run or a pending status waits. A success from either source suffices when
the other is absent. Both must succeed when present. With neither source, the name waits
until more than `ready_within` has passed since the later of the recorded label time
and the newest run's completion (falling back to its start), then turns red.
Any red name wins over pending. See `TestReadinessRule`.

GitLab reads the merge request, then its approval, reviewers, threads and blocking merge
requests, then the jobs and trigger jobs of its head pipeline. A draft, conflicts, a
`detailed_merge_status` outside the admitted set, missing approval, requested changes, an
unresolved thread or an unmerged blocking merge request waits, and is reported before any job.
Each required name matches its job or all of its parallel shards on the head pipeline. Any
failed job makes the head red with `required check <name> concluded failed`. Otherwise a job
still to run (created, waiting_for_resource, preparing, pending, running, manual, scheduled)
waits with no deadline. Otherwise a name with no job, a missing shard, or a job that ended
canceled or skipped is missing: it waits until more than `ready_within` has passed since the
later of the label time and the newest `finished_at` of the name's jobs (falling back to the
pipeline's `updated_at`, then `created_at`), then turns red. A head with no head pipeline, or
whose head pipeline ran on another commit and is not a merged-results pipeline of the head, has
every name missing from the label time. Any red name wins over pending. See `TestReadinessRed`.

## Reporting

The tick reports from the record and observation when required inputs are available.
Reporting errors are logged and ignored.

When a phase expires, the exclusion reason includes the limit and its configured duration.
Building and waiting for a run to start use `start_limit`. Testing, replay and publishing
use `batch_timeout`, `replay_limit` and `publish_limit` respectively. A replay still running
at its deadline is judged from the answers available. If the batch ends undecided,
the reason names each failed job that left neither a start nor a finish report.
The tick already records these jobs as unavailable when it orders the failed jobs.
`TestExclusionReasons` checks the record and `TestReplayMissingAnswers` checks the comments.

- a `merge queue` status only for PRs read for readiness this tick, batch members and exclusions,
  with a batch link or removal reason when available, and success on each merged member
  even when its PR has already left the labeled set;
- a comment and label removal on each newly excluded PR, and for push-mode squash merges a comment linking
  the commit and closing the PR;
- one pinned `Merge queue` issue rewritten with the current batch and every excluded PR;
- deletion of stale `mq/batch-*` branches and cancellation of their runs.

## Replay

The tick dispatches one replay workflow from the base branch with the batch
key, the commits and all failed jobs. The workflow and the `mq` version that
judge the batch are the ones already on main.

- The record fixes job order across attempts. Jobs reporting failing test ids
  come first, with each group sorted by workflow and job name.
- The replay id is the batch head SHA. Attempts two and three append `-a2` and
  `-a3`. The workflow uses its `head` input in the run name and passes it to
  both commands as `MQ_HEAD`. The `commits` input holds the checkout SHAs.
- `mq plan` reads the reports and writes `replays/<replay-id>/plan.json`.
  It prints a `slots` array with one entry per job and commit. With three
  commits including main, entries 0 through 2 belong to the first job and
  3 through 5 to the second. The workflow controls scheduling and parallelism.
- `mq slot <entry>` checks out the corresponding commit, runs only that job
  with `MQ_TEST_IDS_FILE` naming its file of test ids, and writes
  `replays/<replay-id>/slot-<entry>.json`. A test-selective rerun warns
  about unrequested ids in JUnit and ignores them.
- A missing slot, a command killed by a signal, or a missing or unreadable
  report leaves an answer missing. Retries schedule only job and commit
  pairs still missing answers, up to three attempts total. A job without a
  rerun command gets no retry. The first answer for each job, commit and
  test is retained.
- A readable report that omits a requested test answers "not found". At
  the tip this leaves the job undecided without triggering a retry.

Rerun commands run with no GitHub token. They run the batch's code on the same runner as
`mq slot`, so a replay result is as trustworthy as a CI result on that runner, no more. The
tick, not the replay, computes the verdict.

## Test-result contract

A required job can record its whole-job command before running its work:

```
mq report --start --job "$JOB_NAME" --rerun '<the job command>'
```

The start report is kept separately from the final results so a lost runner leaves its
command available for a whole-job rerun. A job with neither report remains absent.

Every required job ends with, also when it fails:

```
mq report --job "$JOB_NAME" --junit 'reports/**/*.xml' --rerun '<command reading $MQ_TEST_IDS_FILE>' --whole '<the job command>'
```

`report` uploads the JUnit files and both commands to `reports/<run>/<attempt>/<job>/`. A test id
written to JUnit must be exactly the id the rerun command accepts. A test must give the same
result when rerun alone as in the full job; a job whose tests depend on each other omits
`--rerun`, and its reruns run `--whole`.

## Store

S3-compatible object storage holding test reports and replay results. `mq` only adds objects
and never rewrites one, but the bucket's permissions allow overwrites, and the code under test
can write the store, as it can change its own tests. No feature beyond GET, PUT and LIST is
needed. The record is not in the store.

| Key | Written by |
|---|---|
| `reports/<run>/<attempt>/<job>/` | `mq report` |
| `replays/<replay-id>/plan.json`, `slot-<entry>.json` | `mq plan`, `mq slot` |

## Ignored paths

`[ignore] paths` lists globs over file paths. A commit on main that changes only matching files
does not restart the batch under test. With push landing, a passed batch follows this path.

```
 Testing or Replaying, main moved off the base
     │
     ▼
 main descends from the base, and its tree differs from the base's
 only at listed files? ── no ──► Idle, batch rebuilt and tested again
     │ yes
     ▼
 keep testing the tested head ──► passed, or the replay blames no change
     │
     ▼
 Publishing: rebuild the batch on current main without CI (mq/tmp-*)
     │
     ▼
 rebuilt tree differs from the tested tree only at listed files?
     │ yes                                            │ no, or a conflict
     ▼                                                ▼
 fast-forward main to the rebuild                Idle, batch rebuilt and tested again
```

- A glob matches a file's whole path. `*` stays within a path segment and `**` crosses them. A
  glob matching a directory does not match the files under it.
- A difference counts as ignorable only when it is new content, an added file or a removed file
  at a listed path. A mode change, a submodule, or a file replaced by a directory is never
  ignorable, and a tree listing GitHub cuts short is a difference.
- The tested base, head and commits stay in the record. The rebuild is stored beside them, and
  replays, runs and the verdict read only the tested values.
- Main moving again during Publishing rebuilds again, within `publish_limit`.
- A main read that is behind the base being published from takes no action that tick.
- Both merge methods rebuild on current main. In merge mode each rebuilt commit keeps its PR
  head as its second parent, so GitHub can mark the PR merged (`TestContractMerge/merge`).
- With no `[ignore] paths`, a tick makes the same calls and writes the same record as without
  the feature (`TestEmptyIgnoreMakesSameCalls`).

## API landing

With `land = "api"`, Publishing reads each PR or MR in batch order and skips members already
merged into the configured branch. The queue sends the tested head of each remaining member
as the merge precondition. GitHub receives the chosen method and the title and body for the
landing commit. GitLab receives the squash choice and uses the project's merge settings.
The forge writes the commits and sets their authors.

Publishing uses the same record and deadline as push landing. The forge's merged state
recovers the prefix after a crash. A transient error leaves Publishing active for the next
tick. A permanent refusal ends the batch. The queue records earlier members as merged,
excludes the refused head with the forge's reason and requeues later members.
Since main advances with each merge, Publishing checks the final main tree against the tested
tree after all members merge. It reports differences outside ignored paths on the queue issue
and ends the batch. The queue never force-pushes a change branch.

## Record

JSON with explicit field names and `"version": 1`, in the file `record.json` on `mq/state`. Each
commit message includes the tick's reason and the binary's version. A record at any other version,
newer or older, resets the queue: a batch in progress is rebuilt and its CI runs again. The version
changes only when a stored field changes meaning; an added field keeps it.

## Configuration

The repository root holds `mergequeue.toml`. GitHub is the default. For GitLab, see
[GitLab setup](README.md#set-up-on-gitlab).

```toml
repository = "owner/name"
base_branch = "main"
label = "merge-when-green"
max_batch = 8
merge_method = "squash"          # or "merge", or "rebase" with API landing
land = "push"                    # or "api"

[admission]
ready_within = "10m"
required_checks = ["PR checks"]  # a PR is ready when these passed on its head

[ci]
required = ["CI"]                # workflows that must pass on the batch head
replay = ".github/workflows/mq-replay.yml"
tick = ".github/workflows/mq-tick.yml"
start_limit = "5m"               # Building, and Testing while no required run exists
batch_timeout = "40m"            # Testing
replay_limit = "40m"             # Replaying
publish_limit = "5m"             # Publishing

[store]
url = "s3://bucket/prefix"
region = "us-east-1"
# endpoint = "https://s3.example.com"

[ignore]                         # optional
paths = ["deploy/**/images/kustomization.yaml"]
```

Credentials come from the environment: `MQ_FORGE_TOKEN` and `MQ_PUSH_TOKEN` (both required) and
the standard AWS chain. On GitHub, the push token creates the batch commits and moves branches, and its
pushes must start workflows, so it is a GitHub App token with contents and workflows write. The
forge token reads pull requests and runs, reports, and dispatches the replay and tick workflows;
the workflow's own token works, since GitHub starts `workflow_dispatch` runs for it. The queue
reads readiness in one GraphQL request per 50 open labeled pull requests on the base branch.

## GitHub repository requirements

- A ruleset restricts updates to main to the queue's App. A bot that commits to main, such as an
  image updater writing pins, is on the ruleset's bypass list too. With `[ignore] paths` listing
  the files it writes, its commits do not restart the batch under test.
- Only the App may push `mq/*` branches. Record changes and effects commit to `mq/state`.
  Builds use scratch `mq/tmp-*` branches. Filter every `on: push` by branch so no workflow
  runs on state or scratch pushes.
- Every required workflow runs on a push to `mq/batch-*` branches, and every required job runs
  `mq report`.

A person who pushes to main anyway does not break anything: the open batch is rebuilt on the new
main.

## GitHub hosting

`mq tick --loop` runs in a tick workflow, one at a time (a concurrency group with
`cancel-in-progress: false`). It starts on a label, on a finished check, and on a push to main,
and runs every minute while the record is not idle. An error is logged and retried on the next
minute; the loop never exits while the record is not idle. Two minutes before the job timeout
it dispatches the tick workflow again and exits.

Both forge adapters set each batch commit's author from the PR or MR account
and use the queue identity as committer. They use the base commit's committer
date for both timestamps. Other commit authors are credited once by email in
`Co-authored-by:` trailers. The forge tests named `TestBuildCommitAuthorship`
check both identities, trailer deduplication and independent rebuilds in both
merge modes. Push landing publishes these commits. API landing lets the forge
create the commits on main and assign their authors.

## GitLab

With `forge = "gitlab"`, the CLI uses the GitLab REST API for merge requests, statuses and
pipelines, and a local bare Git clone for commits and ref updates. The queue record, decisions
and S3 layout are the same as on GitHub. A missing label-add event leaves the merge request
listed with no label time, so it is not admitted.

The forge builds one commit per member. Its subject comes from the immutable member head and
both dates come from the base commit's committer date. A retry verifies the raw headers, tree, parents,
subject and batch key. It accepts the original co-author trailers if the builder can
reproduce them with the pinned authors, and skips the push when the ref matches.
An unchanged tree counts as already merged only in squash mode. Pushing `mq/batch-<key prefix>` starts batch CI. The queue
skips CI for `mq/state` and scratch branches. It checks ancestry and the expected old ref
before advancing the base branch.

The CI adapter reads the newest batch pipeline for that SHA. It counts attempts per full job
name, including the shard suffix, and reads the latest execution. A report uses the pipeline ID
and the retry count plus one. Every failed required job goes to replay regardless of the
reported failure reason. A skipped downstream job leaves its failed prerequisite to replay.

A replay is an API pipeline on the base branch. Its name is `ci.replay`, a space and the
complete replay ID, for example `mq replay <sha>-a2`. Lookup, dispatch and cancellation
use that exact name. A scheduled `mq tick --loop` job runs in a resource group. With
`[ci] tick_project` and `tick_ref`, that job runs in the tick project, and for handoff the queue
starts a pipeline there on `tick_ref` with `MQ_TICK` set to `ci.tick`. Batch pipelines run merge
request code on protected branches, where every protected variable reaches every job, so the
tokens live only in the tick project (`TestRedispatchStartsTickInTheTickProject`,
`TestGitLabTickProjectRunsTheNextTick`). Without it, the handoff pipeline runs on the base branch
of the queued project.
See [GitLab setup](README.md#set-up-on-gitlab) for permissions and job rules.

## Not handled

| Case | Why |
|---|---|
| several batches at once | one batch at a time keeps one record per head |
| a PR based on another PR's branch | not queued; only PRs based on the base branch are, in label order |

mq keeps its batches out of the GitHub merge queue and GitLab merge trains.
GitHub builds and checks one merge group per queued change with a fixed minimum group
size, so handing off a batch would require reporting untested prefixes as passed or
tracking how to dequeue and fall back.
GitLab merge trains land each change after its own pipeline, so the states reaching main
would be different from the batch state mq tested.
