# mergequeue

`mq` is a batching merge queue for GitHub and GitLab. It tests up to N queued changes with
one full CI run on top of the base branch and merges them when the run passes. When the run
fails, it reruns only the failed tests at each prefix of the batch, in parallel, and removes
the change where they first fail.

The design, including every decision the queue can make, is in [DESIGN.md](DESIGN.md).

## Commands

| Command | Runs in | Does |
|---|---|---|
| `mq tick` | a scheduler | observes the forge, CI and store, takes one action |
| `mq tick --loop` | the tick workflow | ticks until idle or held, or dispatches a successor near the job timeout |
| `mq report` | the end of every test job | uploads JUnit and the job's rerun commands |
| `mq plan` | the replay pipeline | picks the failing tests and the batch commits |
| `mq slot <k>` | the replay pipeline, once per commit | reruns the tests at commit k |
| `mq verdict` | the replay pipeline | judges the slot results |
| `mq status` | an alert | prints queue depth and the last decision time |

Configuration is `mergequeue.toml` at the repository root.
