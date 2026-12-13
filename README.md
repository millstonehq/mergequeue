# mergequeue

`mq` is a merge queue for GitHub and GitLab. You label a pull request, and `mq` merges it once
it has passed the full test suite together with everything merged before it. It runs inside your
existing CI and keeps its state in an S3 bucket, so there is no server to operate.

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
    L([pull request labelled]) --> R{its own checks<br/>passed?}
    R -- no --> W([waits])
    R -- yes --> B[build a batch branch:<br/>main + one squashed commit<br/>per change, oldest first]
    B --> CI[full CI run on the batch]
    CI -- passes --> M([merge every change in order])
    CI -- fails --> P[rerun the failed tests at main,<br/>main+A, main+A+B, ...<br/>all in parallel]
    P -- first fail after change k --> E([remove change k,<br/>batch the rest again])
    P -- fail on main itself --> H([hold until main changes])
    P -- pass everywhere --> F([merge the batch,<br/>file a flaky-test issue])
    P -- anything else --> U([remove the whole batch])
```

### Finding the change that broke a test

Each rerun checks out one point in the batch and runs only the failing tests there. The first
point where they fail names the change that broke them.

```mermaid
flowchart LR
    S0["main<br/>passes"]:::pass --> S1["+ #101<br/>passes"]:::pass --> S2["+ #102<br/>fails"]:::fail --> S3["+ #103<br/>fails"]:::fail
    S2 -.- X(["#102 is removed;<br/>#101 and #103 are batched again"])
    classDef pass fill:#d3f9d8,stroke:#2b8a3e,color:#1b1b1b
    classDef fail fill:#ffe3e3,stroke:#c92a2a,color:#1b1b1b
```

A failing test that passes at every point is a flaky test. The batch merges and `mq` files an
issue for the test. Every batch ends in one of five outcomes, and `mq` never tests the same
changes on the same main branch twice, so it cannot loop. [DESIGN.md](DESIGN.md) lists every
decision `mq` can make.

### Where it runs

```mermaid
flowchart LR
    subgraph forge [GitHub or GitLab]
        PR[labelled pull requests]
        CIR[CI runs]
    end
    T["mq tick<br/>(a job in your CI)"]
    S[("S3 bucket<br/>decisions, test reports")]
    PR -- read --> T
    CIR -- read --> T
    T -- push batch branch,<br/>merge, comment --> forge
    T <-- read and write --> S
```

`mq tick` reads the pull requests, CI runs and stored decisions, takes one action and exits. A
tick workflow runs it on labels, on finished checks and on pushes to main, and keeps it looping
once a minute while a batch is open. It works on GitHub-hosted runners with any S3-compatible
bucket.

## Compared with other merge queues

Every queue below tests changes together before merging them. They differ in where they run and
in what a failed batch costs.

| Queue | Runs as | After a failed batch | Licence or plan |
|---|---|---|---|
| [GitHub merge queue](https://docs.github.com/en/repositories/configuring-branches-and-merges-in-your-repository/configuring-pull-request-merges/managing-a-merge-queue) | part of GitHub | removes the failing pull request and rebuilds every group behind it | private repositories need Enterprise Cloud |
| [GitLab merge trains](https://docs.gitlab.com/ci/pipelines/merge_trains/) | part of GitLab | removes the failing merge request and restarts every pipeline behind it | Premium or Ultimate |
| [Mergify](https://docs.mergify.com/merge-queue/batches/), [Trunk](https://docs.trunk.io/merge-queue/optimizations/batching), [Aviator](https://docs.aviator.co/mergequeue/concepts/batching) | hosted service with write access to the repository | splits the batch and runs full CI on the parts | proprietary, per seat |
| [Graphite](https://graphite.com/docs/merge-queue-optimizations) | hosted service | tests every stack in parallel, or bisects | proprietary, per seat |
| [Zuul](https://zuul-ci.org/docs/zuul/latest/gating.html) | servers you run: ZooKeeper, SQL, schedulers, executors | drops the failing change and retests everything behind it | Apache-2.0 |
| [bors-ng](https://github.com/bors-ng/bors-ng) | a server with PostgreSQL | bisects with full CI runs | archived in 2024 |
| mq | a job in your own CI, plus an S3 bucket | reruns only the failed tests, at every point in the batch, in one parallel round | MIT |

Use mq when:

- **CI is the expensive part.** Finding a culprit costs one short round of reruns of the failed
  tests, not more full CI runs.
- **You can't or won't add a hosted service.** Nothing outside your CI and your bucket gets
  access to the repository, and the setup moves with the repository when it changes hands.
- **You use both GitHub and GitLab.** The same binary and configuration format work on both.
- **Bots push to main all the time.** `base_drift_paths` keeps a batch valid when main only
  moved because of, for example, image-updater commits.

Use something else when:

- Your CI is cheap and you are on GitHub: the built-in merge queue needs no setup.
- Your tests can't be rerun one by one. mq still works, but each rerun is the whole failed job.
- You need several batches in flight at once.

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
   forge = "github"
   repository = "owner/name"
   base_branch = "main"
   label = "merge-when-green"
   max_batch = 8

   [admission]
   required_checks = ["PR checks"]

   [ci]
   replay = ".github/workflows/mq-replay.yml"
   tick = ".github/workflows/mq-tick.yml"
   job_timeout = "12m"
   start_limit = "5m"

   [store]
   url = "s3://my-bucket/mq"
   region = "us-east-1"
   ```

2. Add a tick workflow that runs `mq tick --loop` one at a time (a concurrency group with
   `cancel-in-progress: false`). Give it a GitHub App token in `MQ_FORGE_TOKEN`: pushes made with
   the workflow's own token start no workflows, so batch branches would never be tested.
3. End every test job with `mq report`, so a failed batch can rerun just its failed tests.
4. Add a replay workflow that runs `mq plan`, then `mq slot <k>` for each point in the batch,
   then `mq verdict`.

Credentials come from the environment (`MQ_FORGE_TOKEN`, the standard AWS chain), never from
the file. [DESIGN.md](DESIGN.md) has the full configuration and the test-report contract.

## Commands

| Command | Runs in | Does |
|---|---|---|
| `mq tick` | a scheduler | reads the forge, CI and store, takes one action |
| `mq tick --loop` | the tick workflow | ticks until idle or held, and starts a new tick workflow before the job times out |
| `mq report` | the end of every test job | uploads JUnit and the job's rerun commands |
| `mq plan` | the replay workflow | picks the failing tests and the batch commits |
| `mq slot <k>` | the replay workflow, once per commit | reruns the tests at commit k |
| `mq verdict` | the replay workflow | judges the slot results |
| `mq status` | an alert | prints queue depth and the last decision time |

## Limits

- One batch at a time per repository.
- Changes that depend on each other go in one pull request.
- A flaky test during a rerun removes the whole batch; the authors relabel.
- A test must give the same result when its rerun command runs it alone as it does in the full
  job. A test that fails only after another test leaves state behind passes when rerun alone, so
  `mq` reads it as flaky and merges the batch. Leave `--rerun` out of `mq report` for jobs whose
  tests depend on each other, and their reruns run the whole job.
