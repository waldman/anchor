# 03 — Daemon Loop

## Two Kinds of Run

Every poll tick ends in at most one `ansible-playbook` run. A run has a
**trigger**:

| Trigger | When | Tree applied |
|---|---|---|
| `sha_change` | `current` differs from `last_sha` and the canary admits this host | `current` sha, freshly downloaded |
| `reconcile` | `[daemon].reconcile = true` and no `sha_change` run happens this tick | `last_sha`, already on disk in `current/` |

`last_sha` is the sha of the last **successful** run. Reconcile re-applies it on
every tick, so manual changes on the host (an edited file, a stopped service)
are reverted within one `poll_interval` (plus splay). This is drift correction:
the same model as Puppet re-converging every run interval.

`reconcile = false` restores the pre-reconcile behaviour: no run when the sha is
unchanged.

## State Machine

```
┌─────────┐
│  Idle   │◄──────────────────────────────────────────────┐
└────┬────┘                                               │
     │ poll_interval + splay elapsed                      │
     ▼                                                    │
┌─────────┐  sha unchanged,                               │
│ Polling │  or canary skip,  ──► reconcile = true  ─┐    │
└────┬────┘  or S3 error         and last_sha set    │    │
     │                           otherwise ──────────┼───►│
     │ sha changed, canary admits                    │    │
     │ (download failure → Reconcile)                │    │
     ▼                                               ▼    │
┌──────────┐                                  ┌───────────┐
│ Fetching │                                  │ Reconcile │
└────┬─────┘                                  └─────┬─────┘
     │ tree downloaded to staging/<sha>/            │ apply current/
     ▼                                              │
┌──────────┐  success → promote, last_sha = sha     │
│ Applying │  failure → delete staging              │
└────┬─────┘                                        │
     └──────────────────────────────────────────────┴────►│
```

## Concurrency Rule

The loop is serial: the next tick's timer starts only after the current tick
(poll + run + state write) finishes. **At most one run executes at any time**,
whatever its trigger. No queue, no cancellation, no parallel runs.

## Splay

Each wait between ticks is `poll_interval` plus a random duration in
`[0, poll_interval / 10)`, drawn fresh for every wait. Hosts booted together
drift apart after the first tick, so a fleet does not hit S3 and package
repositories in the same second. Not configurable.

The first tick after startup runs immediately (no splay), so a fresh host
converges without waiting.

## Poll Cycle Detail

1. **Read `current`** from S3: `GET <prefix>/current`.
   On error → go to step 7 (reconcile).
2. **Compare** to `last_sha`. Equal → go to step 7 (reconcile).
3. **Check canary**: `GET <prefix>/commits/<sha>/canary/<node>.txt`
   (see `04_canary.md`). Skip → go to step 7 (reconcile), or write `skipped`
   when reconcile cannot run.
4. **Download tree**: copy `commits/<sha>/` to `working_dir/staging/<sha>/`.
   Verify it contains `nodes/<node>.yml`. Write `<staging>/inventory` with the
   local hostname (single line; needed for Ansible's `host_vars/` discovery).
   On failure → delete staging, go to step 7 (reconcile).
5. **Apply** (`trigger=sha_change`): run `ansible-playbook` with the working
   directory `staging/<sha>/` (see `05_runner.md`).
6. **On success, promote**: write `<staging>/.anchor_sha` containing the sha,
   remove `current/`, rename `staging/<sha>/` to `current/`, set
   `last_sha = sha`.
   **On failure**: delete `staging/<sha>/`; `current/` and `last_sha` are
   untouched. The next tick retries the same sha (`sha_change` again).
   Go to step 8.
7. **Reconcile** (`trigger=reconcile`), only if `[daemon].reconcile = true` and
   `last_sha` is set: run `ansible-playbook` with the working directory
   `current/`. No download, no canary check, no promotion. `last_sha` never
   changes on a reconcile run, success or failure.
   Otherwise: no run (back to Idle, writing `skipped` only for a canary skip).
8. **Write state**: local `state.json` and DynamoDB (see `06_state.md`).

A host whose new sha keeps failing retries that sha every tick and does not
reconcile in between: the retry already converges toward the desired state.

## Working Directory Layout

```
/var/lib/anchor/
  current/                  # tree of last_sha — only ever a successfully applied tree
    .anchor_sha             # the sha of this tree (written at promotion)
    inventory               # local hostname
    nodes/ roles/ ...       # the downloaded sha tree
  staging/
    <sha>/                  # downloaded, being applied; promoted on success, deleted on failure
  state.json                # local state (see 06_state.md)
```

**Invariant: `current/` holds the tree of the last successful run.** A failed
tree never reaches `current/`, so reconcile always re-applies known-good state.
Staging is always cleaned up. The daemon never leaves partial trees behind.

## Startup Behaviour

At startup the daemon reads `last_sha` from `current/.anchor_sha`. Missing
(fresh host, or a tree from before reconcile existed) → `last_sha` is empty.

With an empty `last_sha` the first tick applies `current` as a `sha_change` run
(if the canary admits the host). There is no special first-boot mode.

A restart does **not** force a re-apply of the same sha as a `sha_change` run;
with `reconcile = true` the first tick reconciles instead.

## One-Shot Mode

`anchor -config <path>` (no `--daemon`) runs exactly one tick, with the same
rules, then exits: non-zero if the run failed or `current` was unreadable
and no reconcile ran.

## Shutdown

On `SIGTERM` or `SIGINT`:
- If idle: exit immediately
- If a run is in progress: let it finish, write its state, then exit

No in-flight run is killed. Ansible mid-run is not safe to interrupt.

Two things make this hold:

- **The run and its state write ignore the shutdown signal.** They use a
  context detached from it. Only the wait between ticks, S3 polling and
  downloads are cancelled; none of those change the host.
- **The systemd unit signals the daemon only.** `KillMode=mixed` sends the stop
  `SIGTERM` to the daemon process alone, not to `ansible-playbook` in the same
  cgroup. `TimeoutStopSec=30min` bounds the wait: a run still going after
  30 minutes is killed with the rest of the cgroup.

A Ctrl-C on an interactive one-shot run reaches `ansible-playbook` directly
(same terminal process group); that is the operator's explicit choice.

## Error Handling

| Error | Action |
|---|---|
| S3 `current` unreachable | Log; reconcile `last_sha` if enabled (the tree is on disk), else back to Idle |
| Canary file S3 error | Log, treat as canary skip (safe default) |
| Download failure | Log, delete staging; reconcile `last_sha` if enabled |
| `ansible-playbook` non-zero exit | Log, write `failed` state; `last_sha` and `current/` unchanged |
| DynamoDB write failure | Log, continue — state write is best-effort |

State write failure is non-fatal. The run already happened; losing the DynamoDB
record is an observability loss, not an operational failure.
