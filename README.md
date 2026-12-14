# mergequeue

`mq` tests labeled pull requests in batches, on top of main, and merges each batch by
fast-forwarding main to the commit that passed. When a batch fails, it reruns only the failed
tests at every commit in the batch, in one parallel round, and removes the pull request that
broke them. It runs as a job in your own GitHub Actions and keeps test reports in an S3 bucket,
so there is no server to operate.

## Why

The usual setup runs the full test suite on every push to a pull request and requires a branch
to be up to date with main before it merges. Each rule costs a full run every time it fires, and
the runs multiply with the number of open pull requests:

- A pull request pushed five times during review runs the suite five times, and its author waits
  the length of the suite for each verdict.
- Every merge puts every other open pull request behind main. Each one rebases and runs the
  suite again, and only one of them merges next. Ten waiting pull requests take
  10 + 9 + ... + 1 = 55 full runs to land. With a 20-minute suite using 200 runner-minutes, that
  is 11,000 runner-minutes and 200 minutes, with authors rebasing throughout.
- Dropping the up-to-date rule lands combinations that were never tested together, and main
  breaks.

`mq` takes the full suite off the pull request:

- On the pull request, run only static checks: lint, format, typecheck, build. Keep them under
  60 seconds, so the author gets a verdict while still looking at the change. List them in
  `[admission] required_checks`.
- In the queue, the full suite runs once per batch, on the commit main will become. The same ten
  pull requests, all passing, take two batch runs of 8 and 2: 400 runner-minutes and 40 minutes.

When a change in a batch breaks a test, `mq` finds it by rerunning only the failed tests:

```mermaid
gantt
    title Four pull requests, 20-minute CI, change C breaks a test
    dateFormat HH:mm
    axisFormat %H:%M
    section One at a time
    A          :a1, 00:00, 20m
    B          :a2, after a1, 20m
    C fails    :crit, a3, after a2, 20m
    D          :a4, after a3, 20m
    section mq
    A B C D together, fails   :crit, b1, 00:00, 20m
    rerun failed tests at 5 points  :b2, after b1, 4m
    A B D together, merge     :b3, after b2, 20m
```

## How it works

```mermaid
flowchart TD
    L([pull request labeled]) --> R{its own checks<br/>passed?}
    R -- no --> W([waits])
    R -- yes --> B[build a batch branch:<br/>main + one commit per change,<br/>in label order]
    B --> CI[full CI run on the batch]
    CI -- passes --> M([move main to the tested commit])
    CI -- fails --> P[rerun the failed tests at main,<br/>main+A, main+A+B, ...<br/>all in parallel]
    P -- tests start failing at change k --> E([remove change k,<br/>batch the rest again])
    P -- failures were already on main,<br/>or pass on rerun --> M
    P -- anything else --> U([remove the batch's changes])
```

`mq` never calls GitHub's merge API. main moves only by fast-forward, to a commit CI tested.

### Order, and pull requests that depend on each other

`mq` queues only pull requests whose base is main, in the order they were labeled, and tests
each one on top of everything labeled before it. It knows nothing about stacks:

- A pull request based on another pull request's branch is never queued. Retarget it to main,
  or merge the two as one pull request.
- A pull request that needs another one's code without containing it must be labeled after it.
  Labeled first, it fails at its own point in the batch and is removed.

### Finding the change that broke a test

```mermaid
flowchart LR
    S0["main<br/>passes"]:::pass --> S1["+ #101<br/>passes"]:::pass --> S2["+ #102<br/>fails"]:::fail --> S3["+ #103<br/>fails"]:::fail
    S2 -.- X(["#102 is removed;<br/>#101 and #103 are batched again"])
    classDef pass fill:#d3f9d8,stroke:#2b8a3e,color:#1b1b1b
    classDef fail fill:#ffe3e3,stroke:#c92a2a,color:#1b1b1b
```

| Failed test, rerun at main | At the batch's commits | Result |
|---|---|---|
| passes | fails from change k on | change k removed, the rest batched again |
| passes | passes everywhere | flaky: the batch merges |
| fails, and main's own CI is red | any | already broken on main: the batch merges |
| fails, and main's own CI is green | any | reruns not trusted: the batch is removed |

A batch that fixes a red main therefore merges with nobody stepping in.

### How a batch ends

When CI or the reruns give no usable answer before the phase's deadline, every pull request in
the batch is removed, with the reason. A removed pull request comes back when its author pushes
to it or labels it again.

```mermaid
stateDiagram-v2
    [*] --> Idle
    Idle --> Building: ready pull requests
    Building --> Testing: batch branch pushed
    Building --> Idle: conflict or already on main, change removed
    Testing --> Publishing: CI passed
    Testing --> Replaying: CI failed
    Replaying --> Publishing: no change to blame
    Replaying --> Idle: culprit removed
    Publishing --> Idle: main reached the batch head
    Building --> Idle: deadline
    Testing --> Idle: deadline
    Replaying --> Idle: deadline or no verdict
    Publishing --> Idle: deadline
```

If someone pushes to main or to a pull request in the batch, the batch is dropped and rebuilt on
the next tick, with nothing removed. The decision logic is one pure function, and a test walks
every state it can reach with three pull requests, every CI result and every outside push: it
finds no loop, and every path ends idle. [DESIGN.md](DESIGN.md) lists each guarantee and the test
that enforces it.

### Where it runs

```mermaid
flowchart LR
    subgraph github [GitHub]
        PR[labeled pull requests]
        CIR[Actions runs]
        ST["mq/state branch<br/>the queue's state"]
    end
    T["mq tick<br/>(a job in your Actions)"]
    S[("S3 bucket<br/>test reports, reruns")]
    PR -- read --> T
    CIR -- read --> T
    T -- push batch branch,<br/>move main, comment --> github
    T <-- read and write --> ST
    T <-- read and write --> S
```

`mq tick` reads the pull requests, the Actions runs and the queue's state, takes one action and
exits. The state is one JSON file on the `mq/state` branch, and each change to it is a commit,
so the branch history is the queue's decision log. Two ticks cannot both act: the second one's
push is not a fast-forward and GitHub refuses it.

A tick workflow runs `mq tick --loop` on labels, on finished checks and on pushes to main, and
keeps looping once a minute while a batch is open. It works on GitHub-hosted runners with any
S3-compatible bucket.

## Compared with other merge queues

| Queue | Runs as | After a failed batch | License or plan |
|---|---|---|---|
| [GitHub merge queue](https://docs.github.com/en/repositories/configuring-branches-and-merges-in-your-repository/configuring-pull-request-merges/managing-a-merge-queue) | part of GitHub | removes the failing pull request and rebuilds every group behind it | private repositories need Enterprise Cloud |
| [GitLab merge trains](https://docs.gitlab.com/ci/pipelines/merge_trains/) | part of GitLab | removes the failing merge request and restarts every pipeline behind it | Premium or Ultimate |
| [Mergify](https://docs.mergify.com/merge-queue/batches/), [Trunk](https://docs.trunk.io/merge-queue/optimizations/batching), [Aviator](https://docs.aviator.co/mergequeue/concepts/batching) | hosted service with write access to the repository | splits the batch and runs full CI on the parts | proprietary, per seat |
| [Graphite](https://graphite.com/docs/merge-queue-optimizations) | hosted service | tests every stack in parallel, or bisects | proprietary, per seat |
| [Zuul](https://zuul-ci.org/docs/zuul/latest/gating.html) | servers you run: ZooKeeper, SQL, schedulers, executors | drops the failing change and retests everything behind it | Apache-2.0 |
| [bors-ng](https://github.com/bors-ng/bors-ng) | a server with PostgreSQL | bisects with full CI runs | archived in 2024 |
| mq | a job in your own Actions, plus an S3 bucket | reruns only the failed tests, at every point in the batch, in one parallel round | MIT |

Use mq when:

- CI is expensive. Finding a culprit costs one round of reruns of the failed tests, not more
  full CI runs.
- No hosted service may have write access to the repository. Nothing outside your Actions and
  your bucket does.

Use something else when:

- Your CI is cheap: GitHub's built-in merge queue needs no setup.
- You merge stacks of pull requests built on each other's branches. mq queues only pull requests
  based on main.
- Your tests can't be rerun one by one. mq still works, but each rerun is the whole failed job.
- You need several batches in flight at once.
- Bots or people need to push to main directly. mq expects to be main's only writer.

## Cost

These numbers are arithmetic, not measurements. They assume a full CI run takes 20 minutes from
push to result (its longest chain of jobs) and 200 runner-minutes in total. A batch holds 8 pull requests. A replay slot spends 3 minutes
checking out and setting up, then 1 minute on the failed tests. All 9 slots (main plus 8
commits) get a runner at once.

### One batch of 8

| Strategy | All 8 pass | One breaks a test |
|---|---|---|
| one at a time | 1,600 runner-minutes, 160 minutes | 1,600 runner-minutes, 160 minutes |
| split the batch, full CI on both halves each round | 200 runner-minutes, 20 minutes | 1,400 runner-minutes, 80 minutes |
| `mq`, failed tests rerun by id | 200 runner-minutes, 20 minutes | 436 runner-minutes, 44 minutes |
| `mq`, no test ids (each failed job rerun whole, 15 minutes) | 200 runner-minutes, 20 minutes | 562 runner-minutes, 58 minutes |

With one broken change, `mq` spends one failed run (200), one replay (9 slots of 4 minutes, 36)
and one run of the other 7 (200). Splitting needs three rounds of two full runs to isolate one
change in 8.

### A busy queue

With the queue always full, each pull request that breaks a test costs one failed run and one
replay; every other pull request costs an eighth of a passing run. Per merged pull request:

| Pull requests that break a test | `mq` runner-minutes | `mq` merges an hour | one at a time runner-minutes | one at a time merges an hour |
|---|---|---|---|---|
| 2% | 30 | 20 | 204 | 2.9 |
| 10% | 51 | 11.6 | 222 | 2.7 |
| 25% | 104 | 5.7 | 267 | 2.3 |

At 10% without test ids, `mq` spends 65 runner-minutes per merged pull request and merges 8.9
an hour.

The merges-an-hour column is the queue's capacity. Label pull requests faster than that for
long and the queue grows without limit.

### Tuning

- Report test ids. Each replay slot then runs only the failed tests, not every failed job in
  full: 436 runner-minutes against 562 in the batch table.
- Put the checks that fail most often in `[admission] required_checks`, so a pull request is
  batched only after they pass. Each pull request that breaks a test in a batch costs a full CI
  run, because a replay removes one change.
- Keep the longest chain of jobs short. It sets the time of every batch: at 20 minutes a batch
  of 8 merges at most 24 pull requests an hour, at 60 minutes at most 8. Split a long job
  rather than raise `batch_timeout`.
- Keep job setup short. Every replay slot repeats checkout, toolchain install and cache
  restore, and a batch of 8 has 9 slots: 10 minutes of setup is 90 runner-minutes per failed
  batch before any test runs.
- Fix flaky tests. A test that is flaky during the replay gives no verdict, and the whole batch
  is removed.
- Lower `max_batch` when batches often hold more than one broken change. A larger batch costs
  less per pull request when it passes, and needs one more full run for each extra broken
  change when it fails.

## Requirements

- GitHub Actions for the required workflows, run on every push to `mq/batch-*`.
- An S3-compatible bucket for test reports and replay results.
- A GitHub App that can write contents and workflows, and a ruleset making it main's only
  writer.
- Recommended: JUnit reports whose test ids your rerun command accepts. The rerun command runs
  the ids listed one per line in `$MQ_TEST_IDS_FILE`. An id is `classname::name` by default;
  `mq report --test-id file` or `--test-id id` builds it from the test case's `file` or `id`
  attribute instead. Without ids, each failed job is rerun whole.

## Install

No release is published yet. Build `mq` with Go 1.26:

```sh
git clone https://github.com/millstonehq/mergequeue
cd mergequeue
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o mq ./cmd/mq
```

## Set up a repository

1. Add `mergequeue.toml` at the repository root:

   ```toml
   repository = "owner/name"
   base_branch = "main"
   label = "merge-when-green"
   max_batch = 8
   merge_method = "squash"          # or "merge"

   [admission]
   required_checks = ["PR checks"]  # a pull request is ready when these passed on its head

   [ci]
   required = ["CI"]                # workflows that must pass on the batch
   replay = ".github/workflows/mq-replay.yml"
   tick = ".github/workflows/mq-tick.yml"
   start_limit = "5m"
   batch_timeout = "40m"
   replay_limit = "40m"
   publish_limit = "5m"

   [store]
   url = "s3://my-bucket/mq"
   region = "us-east-1"
   ```

2. Create a GitHub App that can write contents and workflows. Add a ruleset so that only the
   App can update main and `mq/*` branches.
3. Add a tick workflow that runs `mq tick --loop` one at a time (a concurrency group with
   `cancel-in-progress: false`). Put an App token in `MQ_PUSH_TOKEN`: pushes made with the
   workflow's own token start no workflows, so batch branches would never be tested.
   `MQ_FORGE_TOKEN` can be the workflow's own token with actions, issues, pull requests and
   statuses write; it is limited to 1,000 requests an hour, which covers about four labeled
   pull requests ticking every minute. Use an App token there too for a busier queue.
4. Every required workflow runs on a push to `mq/batch-*` with no path filter, and no workflow
   runs on pushes to `mq/state` or `mq/tmp-*`.
5. End every required job with `mq report`, so a failed batch can rerun just its failed tests.
6. Add a replay workflow that runs `mq plan`, then `mq slot <k>` for each point in the batch.

### Files that bots commit to main

Each commit a bot makes to main, such as an image updater writing pins, restarts the batch
under test. List the files it writes:

```toml
[ignore]
paths = ["deploy/**/images/kustomization.yaml"]
```

A commit on main that changes only listed files leaves the batch under test alone. When the
batch passes, `mq` rebuilds it on current main without running CI and publishes that rebuild,
provided its files outside the listed paths are identical to the tested ones. Otherwise the
batch is tested again on the new main.

- Globs match a file's whole path: `*` stays within one directory, `**` crosses directories.
- No required check may read a listed file, since the published commit has contents CI did not
  test there.
- Put the bot on the ruleset's bypass list for main, beside the App.
- Needs `merge_method = "squash"`.

With `merge_method = "merge"`, main gets one merge commit per pull request and GitHub marks each
one merged. With `squash`, main gets one commit per pull request and `mq` closes each one with a
link to its commit.

Credentials come from the environment (`MQ_FORGE_TOKEN`, `MQ_PUSH_TOKEN`, the standard AWS
chain), never from the file. [DESIGN.md](DESIGN.md) has the full configuration and the
test-report contract.

## Commands

| Command | Runs in | Does |
|---|---|---|
| `mq tick` | anywhere | reads GitHub and the queue's state, takes one action |
| `mq tick --loop` | the tick workflow | ticks until idle, and starts a new tick workflow before the job times out |
| `mq report` | the end of every required job | uploads JUnit and the job's rerun commands |
| `mq plan` | the replay workflow | picks the failing tests and the batch commits |
| `mq slot <k>` | the replay workflow, once per commit | reruns the tests at commit k |

## Following the queue

- Each labeled pull request gets a `merge queue` commit status: its position, in the batch
  (with a link to the run), or removed and why.
- A removed pull request gets a comment and loses the label.
- One pinned issue titled `Merge queue` shows the current batch and every removed pull request.

## Limits

- One batch at a time per repository.
- Pull requests are tested in label order, and only those based on main
  ([Order](#order-and-pull-requests-that-depend-on-each-other)).
- A test that is flaky during the reruns themselves gives no verdict, and the whole batch is
  removed. The authors push or relabel.
- A test must give the same result when its rerun command runs it alone as it does in the full
  job. A test that fails only after another test leaves state behind passes when rerun alone, so
  `mq` reads it as flaky and merges the batch. Leave `--rerun` out of `mq report` for jobs whose
  tests depend on each other, and their reruns run the whole job.
