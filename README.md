# mergequeue

`mq` tests labeled pull requests in batches, on top of main, and merges each batch by
fast-forwarding main to the commit that passed. When a batch fails, it reruns only the failed
tests at every commit in the batch, in one parallel round, and removes the pull request that
broke them. It runs as a job in your own GitHub Actions and keeps test reports in an S3 bucket,
so there is no server to operate.

## Why use a merge queue

Two pull requests can each pass CI and still break the main branch together: one renames a
function, the other adds a new call to the old name. CI on a pull request tests it against the
main branch as it was when CI ran, not against what will be on main when it merges.

A merge queue closes that gap by testing each change on top of everything ahead of it. The
simple way, one change at a time, costs one full CI run per change. With a 20-minute suite that
is three merges an hour.

`mq` tests a batch of changes with one CI run. When the run passes, the whole batch merges.
When it fails, `mq` does not rerun the suite to find out why. It reruns only the tests that
failed, at every step of the batch at once, and removes the change where they start failing.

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

In this example the four changes take 80 minutes one at a time and 44 minutes with `mq`. When
nothing fails, the batch merges after one run: 20 minutes instead of 80.

## How it works

```mermaid
flowchart TD
    L([pull request labeled]) --> R{its own checks<br/>passed?}
    R -- no --> W([waits])
    R -- yes --> B[build a batch branch:<br/>main + one commit per change,<br/>oldest first]
    B --> CI[full CI run on the batch]
    CI -- passes --> M([move main to the tested commit])
    CI -- fails --> P[rerun the failed tests at main,<br/>main+A, main+A+B, ...<br/>all in parallel]
    P -- tests start failing at change k --> E([remove change k,<br/>batch the rest again])
    P -- failures were already on main,<br/>or pass on rerun --> M
    P -- anything else --> U([remove the batch's changes])
```

main only ever moves to a commit that CI tested. `mq` never merges a pull request through the
GitHub API: it fast-forwards main to the batch commit, so what lands is exactly what passed.

### Finding the change that broke a test

Each rerun checks out one point in the batch and runs only the failing tests there. The first
point from which they fail to the end of the batch names the change that broke them.

```mermaid
flowchart LR
    S0["main<br/>passes"]:::pass --> S1["+ #101<br/>passes"]:::pass --> S2["+ #102<br/>fails"]:::fail --> S3["+ #103<br/>fails"]:::fail
    S2 -.- X(["#102 is removed;<br/>#101 and #103 are batched again"])
    classDef pass fill:#d3f9d8,stroke:#2b8a3e,color:#1b1b1b
    classDef fail fill:#ffe3e3,stroke:#c92a2a,color:#1b1b1b
```

A test that fails at main too, while main's own CI is red, was already broken, and a test that
passes at every point is flaky. Neither blames a change, so the batch merges. A test that fails
at main while main's own CI is green means the reruns cannot be trusted, and the batch is
removed rather than merged. A batch that fixes a red main therefore
merges without anyone stepping in.

### How every batch ends

Every batch ends in one of three ways: main moves, one change is removed, or, when CI or the
reruns give no usable answer before a deadline, every change in the batch is removed with the
reason. A removed pull request comes back when its author pushes to it or labels it again. So
the queue never tests the same batch twice and always returns to idle.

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

Every queue below tests changes together before merging them. They differ in where they run and
in what a failed batch costs.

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

- **CI is the expensive part.** Finding a culprit costs one short round of reruns of the failed
  tests, not more full CI runs.
- **You can't or won't add a hosted service.** Nothing outside your Actions and your bucket gets
  access to the repository, and the setup moves with the repository when it changes hands.

Use something else when:

- Your CI is cheap: GitHub's built-in merge queue needs no setup.
- Your tests can't be rerun one by one. mq still works, but each rerun is the whole failed job.
- You need several batches in flight at once.
- Bots or people need to push to main directly. mq expects to be main's only writer.

## Install

Each [release](https://github.com/millstonehq/mergequeue/releases) carries `mq-linux-amd64`,
`mq-linux-arm64` and `SHA256SUMS`. The same binaries are `/mq` in the multi-arch image
`ghcr.io/millstonehq/mergequeue:<version>`.

```sh
version=v0.1.0
curl -fsSLO "https://github.com/millstonehq/mergequeue/releases/download/$version/mq-linux-amd64"
curl -fsSLO "https://github.com/millstonehq/mergequeue/releases/download/$version/SHA256SUMS"
sha256sum -c --ignore-missing SHA256SUMS
install -m 0755 mq-linux-amd64 /usr/local/bin/mq
```

Pin the checksum in CI rather than reading `SHA256SUMS` at run time.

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

A bot that commits to main, such as an image updater writing pins, would otherwise restart the
batch under test on every commit. List the files it writes:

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
- Changes that depend on each other go in one pull request.
- A test that is flaky during the reruns themselves gives no verdict, and the whole batch is
  removed. The authors push or relabel.
- A test must give the same result when its rerun command runs it alone as it does in the full
  job. A test that fails only after another test leaves state behind passes when rerun alone, so
  `mq` reads it as flaky and merges the batch. Leave `--rerun` out of `mq report` for jobs whose
  tests depend on each other, and their reruns run the whole job.
