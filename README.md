# mergequeue

`mq` is a merge queue that runs as a job in your own CI. Pull requests run only quick checks.
`mq` tests labeled pull requests together, in batches, and moves main to the commit that passed.
When a batch fails, `mq` reruns only the failed tests to find the pull request that broke them,
removes it, and merges the rest. Test reports go to an S3 bucket. There is no server to run.

`mq` works with GitHub Actions and [GitLab CI](#set-up-on-gitlab).

## Why

Most repositories run the full test suite on every push to a pull request, and require each
branch to be up to date with main before it merges. Every merge then puts the other pull
requests behind main. Each one must rebase and run the full suite again:

```mermaid
---
title: Without a queue, each merge sends the other pull requests back to CI
---
gitGraph
    commit id: "main"
    branch pr-A
    commit id: "A: CI"
    checkout main
    branch pr-B
    commit id: "B: CI"
    checkout main
    branch pr-C
    commit id: "C: CI"
    checkout main
    merge pr-A id: "A merges"
    checkout pr-B
    merge main id: "B: rebase, CI again"
    checkout pr-C
    merge main id: "C: rebase, CI again"
    checkout main
    merge pr-B id: "B merges"
    checkout pr-C
    merge main id: "C: rebase, CI a third time"
    checkout main
    merge pr-C id: "C merges"
```

Ten waiting pull requests need 10 + 9 + ... + 1 = 55 full runs to merge. With a 20-minute suite
that is more than three hours. If you drop the up-to-date rule, changes that were never tested
together reach main, and main breaks.

`mq` moves the full suite off the pull request:

- The pull request runs only fast checks: lint, format, typecheck, build. Keep them under 60
  seconds, so the author sees the result a minute after pushing.
- The full suite runs once per batch, on the commit that main will become.

```mermaid
---
title: One CI run for the batch, then main moves to the tested commit
---
gitGraph
    commit id: "main"
    branch mq/batch-1
    commit id: "A"
    commit id: "B"
    commit id: "C"
    commit id: "D: CI passes"
    checkout main
    merge mq/batch-1 id: "main moves to D" type: HIGHLIGHT
```

The same ten pull requests, if all pass, need two batch runs (8, then 2): about 40 minutes.

## How it works

```mermaid
flowchart TD
    L([pull request gets the label]) --> R{quick checks<br/>passed?}
    R -- no --> W([waits])
    R -- yes --> B[add it to the next batch]
    B --> CI[full CI on the batch]
    CI -- passes --> M([main moves to the batch])
    CI -- fails --> P[rerun the failed tests<br/>at each commit of the batch]
    P -- one pull request broke them --> E([remove it,<br/>test the rest again])
    P -- main was already broken,<br/>or the test is flaky --> M
    P -- results mixed or missing --> U([remove the whole batch])
```

`mq` never uses the host's merge button. It only moves main forward to a commit that CI tested.

### When a batch fails

`mq` reruns only the failed tests, at main and at each commit of the batch, all at the same
time. The first commit where they start to fail is the one that broke them.

```mermaid
---
title: The rerun fails from C on, so C is removed and the rest merge
---
gitGraph
    commit id: "main: passes"
    branch mq/batch-1
    commit id: "A: passes"
    commit id: "B: passes"
    commit id: "C: fails" type: REVERSE
    commit id: "D: fails" type: REVERSE
    checkout main
    branch mq/batch-2
    commit id: "A"
    commit id: "B"
    commit id: "D: CI passes"
    checkout main
    merge mq/batch-2 id: "main moves to D" type: HIGHLIGHT
```

| Rerun result | What `mq` does |
|---|---|
| passes at main, fails from one pull request on | removes that pull request, tests the rest again |
| passes everywhere | the test is flaky: merges the batch |
| fails at main too, and main's own CI is red | main was already broken: merges the batch |
| fails at main, but main's own CI is green | the reruns disagree with CI: removes the batch |
| fails at one commit, then passes at a later one, such as fail at B, pass at C | cannot tell which pull request broke it: removes the batch |
| no result before the deadline | removes the batch |

So a batch that fixes a broken main still merges. A removed pull request comes back when its
author adds the label again. The pull request gets a comment that says why.

The label enters the current head into the queue. A push after the label removes the pull
request from the queue and removes its label, whether it is waiting or in a batch. A batch it
was in is tested again without it. Add the label again when the new head is ready.

### When a pull request is ready

Every tick lists labeled pull requests. Only an idle queue reads their checks, starting
with the oldest label and reading up to eight heads at once. It stops when it fills
`max_batch`, reaches the end, or reads 20 heads. A pending check or a read error leaves
that pull request waiting. Later ready pull requests can join the batch first.

On GitHub, each name in `[admission] required_checks` must pass. The newest run decides,
ignoring skipped, cancelled and stale runs. A skipped run after a failure cannot hide it.
A queued or running rerun waits. A commit status can supply the result alone. When both
sources report a result, both must pass. A failed check or failure/error status removes
the pull request with a comment explaining why.

On GitLab, each name in `[admission] required_checks` must pass on the merge request's head
pipeline: the job of that name, or every one of its parallel shards. A failed job removes the
merge request with a comment naming the job. A job still to run, including a manual or
scheduled one, waits. A name with no job, or whose job was canceled or skipped, counts as having
no verdict. So does every name when the merge request has no head pipeline, or when its head
pipeline ran on another commit and is not a merged-results pipeline of the head. A draft,
conflicts, missing approval, requested changes, an unresolved thread or a blocking merge request
leaves it waiting, and keeps its label.

Set `[admission] ready_within` to a positive duration such as `"10m"`. This setting is
required. Allow enough time for the whole upstream `needs` chain before a required job
gets a check run. If a name has no verdict, active run or status for longer than that,
`mq` removes the pull request. Time starts at the later of the label and the newest
run's completion (or start if completion is unavailable). On GitLab it starts at the later of
the label and the newest finish of the name's jobs, or the head pipeline's last update when no
job of the name finished. Active runs have no such deadline.

### Order

`mq` queues only pull requests that target main. It tests them in the order they got the label,
each one on top of the ones before it.

- A pull request that targets another pull request's branch is never queued. Change its target
  to main, or combine the two into one pull request.
- If pull request B needs code from pull request A, label A first. If B goes first, it fails
  and is removed.

### Where it runs

```mermaid
flowchart TB
    subgraph gh ["Git host"]
        PR["labeled pull requests"]
        subgraph actions ["CI"]
            TW["tick job<br/>runs mq tick"]
            CI["your CI jobs<br/>end with mq report"]
            RW["replay job<br/>reruns failed tests"]
        end
        ST["mq/state branch<br/>the queue's record"]
        MAIN["main"]
    end
    S3[("S3 bucket<br/>test reports")]
    PR --> TW
    TW -->|"pushes a batch branch"| CI
    CI -->|"test reports"| S3
    TW -->|"after a failed batch"| RW
    RW -->|"rerun results"| S3
    TW -->|"records each step"| ST
    TW -->|"moves main"| MAIN
```

`mq tick` reads the pull requests, the CI runs, the rerun results and the queue's record. Then
it takes the next step, such as starting a batch, starting the reruns or moving main, and exits.
The tick job runs it every minute while a batch is open. The record is a JSON file on the
`mq/state` branch, so the branch history shows every decision. If two ticks run at once, the host
refuses the second one's push, so only one acts.

### Hosts

`mq` reaches the Git host and CI through two small interfaces. One reads pull requests and moves
branches. The other reads CI results and starts the rerun job. The queue logic, the record and
the test reports are the same on every host.

| Host | CI | Status |
|---|---|---|
| GitHub | GitHub Actions | supported |
| GitLab | GitLab CI | [supported](#set-up-on-gitlab) |

## Compared with other merge queues

Most merge queues still run the full suite on every pull request, then run it again in the
queue. Those that skip it still pay for full CI runs when a batch fails: they split the batch
and test each part.

| Queue | On the pull request | When a batch fails | Runs as | Price |
|---|---|---|---|---|
| [GitHub merge queue](https://docs.github.com/en/repositories/configuring-branches-and-merges-in-your-repository/configuring-pull-request-merges/managing-a-merge-queue) | must pass the same required checks as the queue | removes the failing pull request, retests everything behind it | part of GitHub | private repositories need Enterprise Cloud |
| [GitLab merge trains](https://docs.gitlab.com/ci/pipelines/merge_trains/) | a pipeline on every push, then another in the train | removes the failing merge request, restarts every pipeline behind it | part of GitLab | Premium or Ultimate |
| [Mergify](https://docs.mergify.com/merge-queue/rules/) | your choice | splits the batch, full CI on each part | hosted service | per seat |
| [Trunk](https://docs.trunk.io/merge-queue/optimizations/batching) | not documented | splits the batch in half, full CI on each half | hosted service | per seat |
| [Aviator](https://docs.aviator.co/mergequeue/concepts/batching) | full CI (its examples count queue runs on top) | splits the batch, full CI on each part | hosted service | per seat |
| [Graphite](https://graphite.com/docs/merge-queue-optimizations) | not documented | tests each stack, or splits in half | hosted service | per seat |
| [Zuul](https://zuul-ci.org/docs/zuul/latest/tutorials/quick-start.html) | full CI on every upload, then again in the gate | drops the failing change, retests everything behind it | servers you run | Apache-2.0 |
| [bors-ng](https://github.com/bors-ng/bors-ng) | nothing required | splits the batch, full CI on each part | a server you run | archived in 2024 |
| mq | quick checks only | reruns only the failed tests, once, in parallel | a job in your own CI | MIT |

Use `mq` when:

- Your CI is slow or expensive.
- You do not want a hosted service with write access to your repository.

Use something else when:

- Your CI is fast and cheap. GitHub's merge queue needs no setup.
- You merge stacks of pull requests that build on each other's branches.
- You need more than one batch under test at a time.
- People or bots must push to main directly.

## Cost

The tables assume a CI run takes 20 minutes and
200 runner-minutes, a batch holds 8 pull requests, and a rerun of the failed tests takes 4
minutes on each of 9 runners (main plus 8 commits).

| One batch of 8 | All pass | One breaks a test |
|---|---|---|
| one at a time | 1,600 runner-min, 160 min | 1,600 runner-min, 160 min |
| split the batch on failure | 200 runner-min, 20 min | 1,400 runner-min, 80 min |
| `mq` with test ids | 200 runner-min, 20 min | 436 runner-min, 44 min |
| `mq` without test ids (failed job is 15 min) | 200 runner-min, 20 min | 562 runner-min, 58 min |

With one broken pull request, `mq` spends one failed run (200), one replay (36) and one
run of the other 7 (200).

When the queue is always full, cost depends on how many pull requests break a test:

| Pull requests that break a test | `mq`: runner-min per merge | `mq`: merges per hour | One at a time: runner-min per merge | One at a time: merges per hour |
|---|---|---|---|---|
| 2% | 30 | 20 | 204 | 2.9 |
| 10% | 51 | 11.6 | 222 | 2.7 |
| 25% | 104 | 5.7 | 267 | 2.3 |

Merges per hour is the most the queue can merge. If people label pull requests faster than that,
the queue keeps growing.

### How to keep it fast

- **Make the CI changes for fast reruns.** See [Changes to your CI](#changes-to-your-ci).
- **Catch failures before the label.** Each pull request that breaks a test costs one extra full
  CI run. Put the checks that fail most often in `[admission] required_checks`.
- **Keep CI short.** The slowest chain of jobs sets the time of every batch. At 20 minutes, a
  batch of 8 merges at most 24 pull requests an hour. At 60 minutes, at most 8.
- **Make batches smaller if they often hold two broken pull requests.** Each extra broken pull
  request in a batch costs one more full CI run.

## Requirements

- A supported host and its CI (see [Hosts](#hosts)). CI must run on pushes to `mq/batch-*`
  branches.
- An S3 bucket, or any S3-compatible store.
- An account for `mq` that can push branches, and a branch rule that lets only that account
  update main. On GitHub this is a GitHub App and a ruleset.
- The CI changes below.

## Changes to your CI

### Required

1. **Run CI on batch branches.** Every workflow in `[ci] required` must run on pushes to
   `mq/batch-*` branches, with no path filter, and report a conclusion.
   You choose which jobs run inside each workflow.
2. **Do not run CI on `mq/state` or `mq/tmp-*`.** `mq` pushes to these branches on every tick
   and every batch build. `mq/state` holds the queue's record, and `mq/tmp-*` holds commits `mq`
   makes while it builds a batch.
3. **Report each job that can fail a required run.** The job
   needs the `mq` binary, `mergequeue.toml` in its checkout and write access to the S3 bucket.
   Run `mq report` at the end even on failure. Pass the job name as CI shows it to
   `--job` and a command that reruns the entire job to `--whole`.

   **Record the whole-job command before running tests.** After checkout and installing
   `mq`, run `mq report --start --job tests --rerun './run-tests'`. Use the same job name
   in both reports. If the runner stops before the final report, `mq` can rerun the whole
   job. A replay slot that returns no answer can run up to three times. If no culprit is
   found, all failed jobs must have a clear replay verdict for the batch to publish.
   If neither report arrives, `mq` cannot rerun the job and names it in the removal
   reason when the batch ends undecided.

### For fast reruns

Without these, `mq` reruns each failed job in full, once at main and once at each commit of the
batch.

4. **Write a JUnit XML report for every test.** Pass its path or glob to `mq report --junit`.
   `mq` reads the failed tests from it, and reads the rerun results the same way.
5. **Give `mq report` a command that runs only the listed tests.** `mq` writes the failed test
   ids to a file, one per line, and puts its path in `$MQ_TEST_IDS_FILE`. Pass the command as
   `--rerun`.
6. **Make the test ids in the report match what that command accepts.** By default an id is the
   JUnit `classname` and `name` joined by `::`. `--test-id file` uses the `file` attribute and
   `--test-id id` the `id` attribute. Check it once: copy an id from a report into a file and run
   the rerun command on it.
7. **Make each test pass or fail the same way when it runs alone.** No test may depend on data
   or state left by another test, or on the order tests run in. A test that fails only in the
   full job passes in every rerun, `mq` treats it as flaky, and merges the batch. If a job's
   tests depend on each other, leave out `--rerun`, and `mq` reruns that job in full.
8. **Fix flaky tests.** If a test fails at one commit and passes at a later one during the
   reruns, `mq` cannot tell which pull request broke it, and removes the whole batch.
9. **Keep job setup short.** Each rerun repeats checkout and install. A batch of 8 has 9 reruns,
   so 10 minutes of setup costs 90 runner-minutes on every failed batch.

### Test result contract

For a replay by test id, the finish report must supply a rerun command and JUnit
with failing ids. The command must read `$MQ_TEST_IDS_FILE` and write fresh JUnit
to the same paths using the same ids. A missing or unreadable
report leaves an answer missing. A readable report that omits a requested test
answers "not found". At the batch tip that leaves the job undecided without a retry.
Without a failing id or a command
to run by id, `mq` uses the whole-job command when available. A whole job passes
when its command exits zero. These are runtime requirements. `mq lint` checks
workflow structure only.

Save this example as `.github/workflows/ci.yml`. It assumes `mq` is on PATH and
`./run-tests` runs the suite.

```yaml
name: CI
on:
  push:
    branches: [main, 'mq/batch-*']
jobs:
  tests:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      # mq must be on PATH: see Install
      - name: Record the rerun command
        env:
          AWS_ACCESS_KEY_ID: ${{ secrets.MQ_S3_KEY_ID }}
          AWS_SECRET_ACCESS_KEY: ${{ secrets.MQ_S3_SECRET }}
        run: mq report --start --job tests --rerun './run-tests'
      - run: ./run-tests --junit-xml reports/tests.xml
      - name: Report to mq
        if: ${{ !cancelled() }}
        env:
          AWS_ACCESS_KEY_ID: ${{ secrets.MQ_S3_KEY_ID }}
          AWS_SECRET_ACCESS_KEY: ${{ secrets.MQ_S3_SECRET }}
        run: >-
          mq report --job tests
          --junit 'reports/*.xml'
          --whole './run-tests'
          --rerun './run-tests --junit-xml reports/tests.xml --from-file "$MQ_TEST_IDS_FILE"'
```

## Install

There is no release yet. Build `mq` with Go 1.26:

```sh
git clone https://github.com/millstonehq/mergequeue
cd mergequeue
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o mq ./cmd/mq
```

## Set up on GitHub

1. Add `mergequeue.toml` at the repository root:

   ```toml
   repository = "owner/name"
   base_branch = "main"
   label = "merge-when-green"
   max_batch = 8
   merge_method = "squash"          # or "merge", or "rebase" with API landing
   land = "push"                    # or "api"

   [admission]
   ready_within = "10m"
   required_checks = ["PR checks"]  # quick checks that must pass before a pull request is batched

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
3. Add a tick workflow that runs `mq tick --loop`, one at a time (a concurrency group with
   `cancel-in-progress: false`). Give it a `schedule` trigger beside its other triggers. The
   schedule restarts the loop when a tick job is lost before it starts the next one. Record the
   job's start in its first step and pass it to `--job-started`, so the time spent in checkout
   counts toward the handoff.

   ```yaml
   on:
     push:
       branches: [main]
     workflow_dispatch:
     schedule:
       - cron: '*/10 * * * *'

   jobs:
     tick:
       concurrency:
         group: mq-tick
         cancel-in-progress: false
       runs-on: ubuntu-latest
       timeout-minutes: 12
       steps:
         - run: echo "TICK_STARTED=$(date +%s)" >> "$GITHUB_ENV"
         - uses: actions/checkout@v4
         - run: mq tick --loop --job-timeout 12m --job-started "$TICK_STARTED"
           env:
             MQ_FORGE_TOKEN: ${{ github.token }}
             MQ_PUSH_TOKEN: ${{ secrets.MQ_PUSH_TOKEN }}
   ```

   - Put an App token in `MQ_PUSH_TOKEN`. Pushes made with the workflow's own token do not
     start other workflows, so the batch would never be tested.
   - `MQ_FORGE_TOKEN` can be the workflow's own token, with write access to actions, issues,
     pull requests and statuses. The list and per-head check reads use GraphQL.
   - Keep the App secret away from batch CI. A batch branch runs the workflows of the pull
     requests in it, so a pull request can add a step that reads any secret those workflows can
     reach. Put `MQ_PUSH_TOKEN` in an environment whose deployment branch policy allows only
     main, and name that environment in the tick job only. Environments need a public
     repository or a paid plan for private ones. Otherwise run the tick from a separate
     repository that holds the secret and the configuration, as the
     [GitLab tick project](#tick-project) does. `tick_project` is GitLab only: on GitHub
     the handoff dispatches `ci.tick` in the queued repository, so a separate tick repository
     restarts its loop from its own schedule.
4. Make the [changes to your CI](#changes-to-your-ci).
5. Add a replay workflow that runs `mq plan`, then `mq slot <entry>` for each entry in
   the printed `slots` array. Each entry runs one failed job at one commit, including main.
   The workflow controls how many entries run in parallel.

Save this example as `.github/workflows/mq-replay.yml`. Install `mq` on both runners.
The tick finds the run by its title. Keep the title and all four input names as shown.
The slot needs full history to check out each commit.

```yaml
name: Replay
run-name: mq replay ${{ inputs.head }}
on:
  workflow_dispatch:
    inputs:
      key: {required: true, type: string}
      head: {required: true, type: string}
      commits: {required: true, type: string}
      jobs: {required: true, type: string}
permissions:
  contents: read
jobs:
  plan:
    runs-on: ubuntu-latest
    outputs:
      slots: ${{ steps.plan.outputs.slots }}
    steps:
      - uses: actions/checkout@v4
        with:
          persist-credentials: false
      - id: plan
        env:
          AWS_ACCESS_KEY_ID: ${{ secrets.MQ_S3_KEY_ID }}
          AWS_SECRET_ACCESS_KEY: ${{ secrets.MQ_S3_SECRET }}
          MQ_HEAD: ${{ inputs.head }}
          MQ_COMMITS: ${{ inputs.commits }}
          MQ_JOBS: ${{ inputs.jobs }}
        run: mq plan >> "$GITHUB_OUTPUT"
  slot:
    needs: plan
    if: needs.plan.outputs.slots != '[]'
    runs-on: ubuntu-latest
    strategy:
      fail-fast: false
      matrix:
        entry: ${{ fromJSON(needs.plan.outputs.slots) }}
    steps:
      - uses: actions/checkout@v4
        with:
          fetch-depth: 0
          persist-credentials: false
      - env:
          AWS_ACCESS_KEY_ID: ${{ secrets.MQ_S3_KEY_ID }}
          AWS_SECRET_ACCESS_KEY: ${{ secrets.MQ_S3_SECRET }}
          MQ_HEAD: ${{ inputs.head }}
          MQ_SLOT: ${{ matrix.entry }}
        run: mq slot "$MQ_SLOT"
```

### Landing mode

| `land` | `merge_method` | Main moves | PR or MR state |
|---|---|---|---|
| `push` (default) | `squash` | Once per batch | Closed by mq |
| `push` | `merge` | Once per batch | Merged when the forge sees the change head on main |
| `api` | `squash`, `merge`, or `rebase` | Once per member | Merged by the forge |

With `land = "api"`, the forge creates the landing commits by merging each member in batch
order at its tested head. Enable the selected method in GitHub and allow the App in
`MQ_PUSH_TOKEN` to merge into main. GitLab uses its project merge method and squash policy.
The queue requests squash only for `merge_method = "squash"`. For API rebase, batch CI and
replay use one squash commit per member. GitHub rebases the original commits when landing.

Main briefly includes prefixes of the batch that were never tested on their own. If the
forge refuses a merge partway through, earlier members stay merged. The queue removes the
refused change, comments with the reason and requeues later members. Once the last member merges, mq compares main with the tested tree outside
`[ignore] paths` and reports any difference on the queue issue. Restrict other writers to
ignored paths while the queue is publishing.

With `land = "push"`, mq credits the change's author and uses the queue as committer
for both squash and merge commits. Other commit authors appear in `Co-authored-by:`
trailers alongside `mq-batch:`. With `land = "api"`, the forge sets the author and committer.

Tokens come from the environment (`MQ_FORGE_TOKEN`, `MQ_PUSH_TOKEN` and the standard AWS
variables), never from the file. [DESIGN.md](DESIGN.md) has every setting and the test report
format.

### Check the CI configuration

Run `mq lint` from the repository root. It reads `mergequeue.toml` and checks your provider's
CI configuration. Configure a rule with the optional `[lint]` table:

```toml
[lint]
replay-fits = "observe"
```

Use `off` to suppress a rule, `observe` to print findings without failing, or
`enforce` to make findings fail the command. All three rules default to `enforce`.

| Rule | What GitHub Actions lint checks |
|---|---|
| `batch-trigger` | Each required workflow runs on every `mq/batch-*` push without path filters. |
| `no-state-ci` | No workflow runs on pushes to `mq/state` or `mq/tmp-*`. |
| `replay-fits` | The `ci.replay` file declares `workflow_dispatch` inputs `key`, `head`, `commits`, `jobs` and sets `run-name: mq replay ${{ inputs.head }}`. |

Lint reads local workflow YAML. Job conditions, shell commands and job timeouts
are outside these checks. The queue enforces its own phase limits. If one ends a
batch, the removal reason shows the setting and duration.

### Files that bots commit to main

A bot that commits to main, such as an image updater, would restart the batch on every commit.
List the files it writes:

```toml
[ignore]
paths = ["deploy/**/images/kustomization.yaml"]
```

A commit that changes only these files does not restart the batch. When the batch passes, `mq`
rebuilds it on top of the bot's commit and moves main there without a new CI run. It does this
only if every other file is the same as in the tested batch. This works with both merge methods.

```mermaid
---
title: The bot's commit does not restart the batch
---
gitGraph
    commit id: "main"
    branch mq/batch-1
    commit id: "A"
    commit id: "B: CI passes"
    checkout main
    commit id: "bot: image pins"
    branch rebuilt
    commit id: "A again"
    commit id: "B again"
    checkout main
    merge rebuilt id: "main moves, no new CI run" type: HIGHLIGHT
```

- `*` matches within one folder. `**` matches across folders.
- No required check may read these files, because CI never tested their new contents.
- Add the bot to the ruleset's bypass list for main, next to the App.

## Set up on GitLab

Set `forge = "gitlab"` in the project's `mergequeue.toml`. Omitting `forge` selects GitHub.
Use the instance root for `base_url` and the full project path for `repository`.

```toml
forge = "gitlab"
base_url = "https://gitlab.example.org"
repository = "group/subgroup/app"
base_branch = "main"
label = "merge-when-green"
max_batch = 8
merge_method = "merge"            # or "squash"
land = "push"                    # or "api"

[admission]
ready_within = "10m"
required_checks = ["lint"]        # jobs on the merge request
min_approvals = 1                 # approvers other than the author; 0 leaves it to GitLab's rules

[ci]
required = ["unit", "integration"] # jobs on the batch branch
replay = "mq replay"               # pipeline name prefix
tick = "1"                         # value of MQ_TICK
start_limit = "5m"
batch_timeout = "40m"
replay_limit = "40m"
publish_limit = "5m"

[store]
url = "s3://my-bucket/mq"
region = "us-east-1"
```

### Tick project

Run the tick in a separate project whose pipelines never run the queued project's code. A batch
branch runs the `.gitlab-ci.yml` of the merge requests in it, and on every GitLab tier a
protected variable reaches every job on a protected branch, including the protected `mq/*`
branches. A merge request can therefore add a job that reads any token the queued project keeps.
The tick is the only job that uses the tokens, so only the tick project holds them.

1. Create the tick project, for example `group/mq-ticks`. Keep one directory per queued project,
   each with that project's `mergequeue.toml`, and set `[ci] tick_project` and `tick_ref` in it:

   ```toml
   [ci]
   tick = "app"                       # value of MQ_TICK for this queued project
   tick_project = "group/mq-ticks"
   tick_ref = "main"                  # the tick project's branch that runs tick pipelines
   ```

   `mq` reads `./mergequeue.toml`, so the tick job runs `cd targets/app && mq tick`. The tick
   reads only this file, so code merged into the queued project cannot change `base_url`, the
   store or where the tokens go.
2. Use one bot account for both projects, such as a group service account. Make it a member of
   the queued project that may push its protected `main` and `mq/*` branches, and the only
   account allowed to push them. Make it a member of the tick project that may run pipelines
   on `tick_ref`. Its token needs `api` and `write_repository`.
3. Put the token in the tick project's CI variables as `MQ_FORGE_TOKEN` and `MQ_PUSH_TOKEN`,
   masked and protected. The queued project keeps no token.
4. Pin the `mq` binary in the tick project, by image digest or checksum. A new `mq` reaches the
   tick only through a change to the tick project.
5. Give the tick job store access through the tick project's CI identity, for example a GitLab
   ID token whose `sub` is `project_path:group/mq-ticks:ref_type:branch:ref:main`.

Create a pipeline schedule in the tick project on `tick_ref` with `MQ_TICK=app`. The tick job
needs `mq` and Git in its image. Use one resource group per queued project.

```yaml
mq-tick-app:
  resource_group: mq-app
  timeout: 12m
  rules:
    - if: '$CI_COMMIT_BRANCH == "main" && $MQ_TICK == "app" && ($CI_PIPELINE_SOURCE == "schedule" || $CI_PIPELINE_SOURCE == "api")'
  script:
    - cd targets/app && mq tick --loop --job-timeout 12m
```

The loop exits when idle. Before its timeout it creates a pipeline in the tick project on
`tick_ref` with `MQ_TICK` set to `ci.tick`. Keep the schedule, rule and setting in sync.
Replays still run in the queued project, on its base branch.

To move an existing queue to a tick project, delete the queued project's tick schedule first,
then create the tick project's schedule. Two ticks for one queue that read different
configurations must never run at once.

Without `tick_project`, the tick runs in the queued project on its base branch, from a schedule
there with `MQ_TICK=<ci.tick>` and a job like the one above that runs `mq tick` from the
project's own checkout. Any merge request in a batch can then read the token, so use it only
where every merge request author may already push to `main`.

### Queued project CI

In the queued project's `.gitlab-ci.yml`, allow API pipelines on `main` (replays) and pushes to
the batch branches in your workflow rules, and set the workflow name:

```yaml
workflow:
  name: "$MQ_REPLAY_NAME"
```

- Run each required job on pushes to `mq/batch-*`. Leave `allow_failure` off.
  One name such as `unit` covers all its parallel shards. Follow the [report steps](#required)
  using `--job "$CI_JOB_NAME"` for both calls. GitLab 19.3 or later provides
  [`CI_PIPELINE_ID` and `CI_JOB_RETRY_COUNT`](https://docs.gitlab.com/ci/variables/predefined_variables/).
  The first execution has retry count zero.
- Select the replay jobs on API pipelines with `MQ_REPLAY_NAME` set. Keep the workflow name
  shown above so the tick can find the pipeline again. Run `mq plan` once and run `mq slot <entry>`
  in a fresh checkout for each entry it prints. Two failed jobs at main and two batch commits
  give `slots=[0,1,2,3,4,5]`. Fetch the batch branch and its history so all planned commits
  are available. The pipeline supplies `MQ_KEY`, `MQ_HEAD`, `MQ_COMMITS` and `MQ_JOBS`.
- Label an open merge request targeting the base branch after its checks pass. The adapter
  requires GitLab's approval, resolved discussions, no requested changes and no conflicts. It
  also counts approvers other than the author and requires `[admission] min_approvals` of them,
  1 when absent. A project whose required checks already enforce its approval policy can set 0,
  so that the author's own approval is enough when those checks accept it.

### Lint GitLab CI

With `forge = "gitlab"`, `mq lint` uses `MQ_FORGE_TOKEN` to request the resolved configuration
and static job list at `base_branch` from the [GitLab CI Lint API](https://docs.gitlab.com/api/lint/#validate-existing-cicd-configuration).
The command checks the configuration on GitLab. Commit and push CI changes to the configured
branch for them to appear in its findings.

- `batch-trigger` checks that the required jobs exist, including any parallel shards, and
  that their static configuration does not allow failure.
- `replay-fits` checks that `workflow:name` uses `$MQ_REPLAY_NAME`.

#### Not handled

GitLab's CI Lint simulator supports push pipelines on existing refs and has no input for
replay variables. Lint leaves `rules:`, `only:`, `except:` and `workflow:rules` unevaluated.
Jobs with these filters stay in scope for the static checks. The selection portion of
`batch-trigger` (required jobs on a batch push), `no-state-ci` (pipelines on `mq/state` and
`mq/tmp-*`), and the API replay job selection and rule-level overrides are outside the
static checks.

## Commands

| Command | Where it runs | What it does |
|---|---|---|
| `mq tick` | anywhere | reads the host and the queue's record, takes the next step |
| `mq tick --loop` | the tick job | ticks until the queue is empty, and starts a new tick job before this one times out |
| `mq report` | the end of every required job | uploads the test reports and the job's rerun command |
| `mq lint` | repository root | checks the CI configuration mq needs |
| `mq plan` | the replay job | prints matrix entries for job and commit pairs missing answers |
| `mq slot <entry>` | the replay job, once per matrix entry | reruns one failed job at one commit |

## Following the queue

- The `merge queue` status covers pull requests whose checks were read this tick, batch
  members and exclusions. It shows waiting checks, the batch run, a removal reason or a merge.
- A removed pull request gets a comment and loses the label.
- A pinned issue named `Merge queue` shows the current batch and every removed pull request.

## Limits

- **One batch at a time.** A second batch waits until the first one ends.
- **Pull requests must target main.** A pull request stacked on another one is never queued.
- **Order is label order.** Label a pull request after the ones it needs.
- **`mq` must be the only writer to main**, apart from bot commits to the ignored files.
- **Tests that depend on other tests merge broken code.** A test that fails only after another
  test runs passes when rerun alone, and `mq` merges the batch. See item 7 of
  [Changes to your CI](#changes-to-your-ci).
- **Flaky tests remove whole batches.** Every author in the batch must push again or add the
  label again. See item 8 of [Changes to your CI](#changes-to-your-ci).
