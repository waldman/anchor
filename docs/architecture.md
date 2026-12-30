# Anchor — Architecture

Design decisions and the reasoning behind them.

---

<a name="pull-vs-push"></a>
## Pull vs push

**Decision:** daemon polls S3; operator does not push to machines.

Push-based systems (Ansible ad-hoc, Salt push) require the operator's machine to
reach every target over SSH or a dedicated port. This breaks in three common
scenarios: NAT/firewall, offline machines, and laptops that travel. Every machine
must be reachable at apply time, which means apply time is constrained by the
worst-connected machine.

Pull inverts this. Each machine reaches outbound to S3 — a single, well-known
AWS endpoint. Machines apply config on their own schedule. Offline machines simply
miss polls and converge when they come back online. The operator never needs direct
access to the machine for a config push.

The tradeoff: convergence is eventually-consistent, not instantaneous. For
infrastructure changes, this is acceptable. For "I need this fixed in 30 seconds,"
use SSH directly.

---

<a name="s3-control-plane"></a>
## S3 as control plane

**Decision:** S3 hosts the config tree; a single `current` file holds the active SHA.

Alternatives considered: git server, HTTP file server, dedicated CM server (Puppet
master, Salt master).

S3 wins on:
- **No server to manage** — S3 is serverless; no daemon to keep alive, patch, or HA.
- **AWS-native auth** — IAM policies for access control; no separate credential system.
- **Versioning built-in** — every object version is recoverable; accidental overwrites
  are not permanent.
- **Atomic pointer flip** — writing `current` is a single S3 `PutObject`; daemons
  see a consistent sha or nothing. No partial-state window during deploy.
- **Price** — near-zero for small trees polled every few minutes.

The `current` file is the only coordination primitive. Multiple operators can write
new commit trees independently; whoever writes `current` last wins. That's enough
for a single-operator fleet.

---

<a name="sha-deployment"></a>
## SHA-based deployment

**Decision:** commit tree lives at `commits/<sha>/`; `current` is a pointer.

This separates upload from deployment. The operator uploads a full tree at any pace
(large sync, multi-part upload, interrupted transfers) and only makes it live by
writing to `current`. Daemons that poll during the upload see the old SHA and do
nothing. The new tree goes live atomically from the daemon's perspective.

SHA collision is the theoretical risk. `git rev-parse --short HEAD` is the
recommended source — 7+ hex chars, collision probability negligible for small fleets.
A timestamp or content hash also works.

---

<a name="taxonomy"></a>
## Taxonomy: Role → Playbook → Node

**Decision:** three-layer hierarchy, locked.

```
Role (roles/)  →  Playbook (playbooks/)  →  Node (nodes/)
```

| Layer | Directory | Unit of reuse |
|---|---|---|
| Role | `roles/` | One technology (`nginx`, `postgresql`, `ntp`) |
| Playbook | `playbooks/` | Business-layer composition — assembles roles for a purpose |
| Node | `nodes/<location>/<environment>/<name>.yml` | Machine identity — one file per machine, includes + variables only |

**Why not two layers (role → node)?** Without the playbook layer, either roles
accumulate business logic (making them hard to reuse) or node definitions become
long lists of roles with no semantic grouping. The playbook layer is the "this
set of roles means web server" definition.

**Why not "profile" instead of "playbook"?** "Profile" is Puppet-specific
vocabulary and implies a module hierarchy. "Playbook" maps directly to Ansible's
own concept, with no impedance mismatch.

**One node per machine, always.** A machine's identity is its node path. There is
no mechanism for a machine to apply two nodes simultaneously. Composition happens
at the playbook level, not at the node level.

**Node is a single file, always.** A node is `nodes/<path>.yml` — role/playbook
includes and variables only. No per-node files, templates, or tasks. If a node
appears to need one, the shape has leaked: move that content into a role (or a
playbook that parameterises a role) and reference it from the node file. Nodes
are identity; implementation lives in modules and profiles.

**Node path format:** `<location>/<environment>/<name>` — e.g., `home/production/web_server`.
Lowercase, underscores. Three segments exactly.

---

<a name="canary"></a>
## Canary mechanism

**Decision:** per-node `canary/<node>.txt` file with three semantics. Lives at
a top-level `canary/` tree — sibling to `nodes/`, not inside it. Canary is
deployment-time metadata about a specific SHA rollout, not part of node identity.

| State | Behavior |
|---|---|
| File absent | All machines apply |
| File present, empty | No machines apply (emergency block) |
| File present, non-empty | Only machines whose hostname or id appears apply |

This covers three deployment patterns with a single mechanism:
- **Standard deploy**: upload tree, no `canary.txt`, flip `current` — all apply.
- **Staged rollout**: add `canary.txt` with one hostname, flip `current` — only
  that machine applies. Validate. Add more hostnames. Eventually remove the file
  for full rollout.
- **Emergency halt**: write an empty `canary.txt` to the active commit — all
  machines skip next poll. Remove to resume.

Canary uses exact hostname match (`hostname -f`), or an id prefix of 7 or more
characters ([identity.md](identity.md#canary)). No glob, no regex — a wrong entry
silently excludes a machine, which is safe (it misses a deploy) rather than
dangerous (it applies the wrong config).

---

<a name="reconcile"></a>
## Drift correction (reconcile)

**Decision:** every poll tick that applies no new sha re-applies the last
successfully applied tree. On by default since v0.4.0; `[daemon].reconcile = false`
restores apply-on-sha-change only.

A pull daemon that runs only on a sha change enforces state once, at deploy
time. A file edited by hand, a deleted sudoers drop-in or a stopped service
stays that way until the next deploy. Reconcile turns Anchor into a convergence
loop, the same model as Puppet re-applying the catalog every run interval:
manual drift is reverted within one `poll_interval` (plus splay).

Each run has a **trigger**:

| Trigger | When | Tree applied |
|---|---|---|
| `sha_change` | `current` differs from the last applied sha and the canary admits the host | the new sha, freshly downloaded |
| `reconcile` | no `sha_change` run this tick | the last applied sha, already on disk |

**Only known-good state is ever reconciled.** A new sha is downloaded to
`staging/<sha>/` and applied from there; only a successful run promotes it to
`current/` (with its sha written to `current/.anchor_sha`). A failed tree is
deleted and retried on the next tick; it never becomes what reconcile
re-applies. The last applied sha survives restarts because it is read back from
`current/.anchor_sha`.

**Reconcile is the fallback for every non-apply path:**

- sha unchanged → reconcile.
- canary holds the host back → reconcile the sha it already has (its fleet record
  shows the old sha with `trigger=reconcile`).
- S3 unreachable, or the download of a new sha fails → reconcile from the tree
  on disk. A host keeps enforcing its state through a control-plane outage.

**Splay.** Each wait between ticks adds a random `[0, poll_interval/10)`, drawn
per wait, so a fleet booted together does not hit S3 and package mirrors in the
same second. The first tick after startup runs immediately. Not configurable.

**Cost of the decision:**

- **Roles must be idempotent.** Every task runs on every tick. A `command` or
  `shell` task without `changed_when` reports `changed` every time and looks
  like permanent drift. This was always Anchor's invariant; reconcile enforces it.
- **One full `ansible-playbook` run per host per tick**, and one DynamoDB
  `UpdateItem` (288 per day at `poll_interval = 5m`). `poll_interval` is now the
  drift-correction latency, not just deploy latency; size it with both in mind.

---

<a name="dry-run"></a>
## Dry run

**Decision:** `anchor -config ... --dry` runs `ansible-playbook --check --diff`
once against this host's desired state, prints the diff and changes nothing
(v0.4.0+). The Anchor counterpart of `puppet agent --noop`.

The desired state is chosen exactly as a daemon tick would choose its tree: the
new sha if `current` changed and the canary admits the host, else the last
applied sha. So `--dry` answers both "what drift would the next reconcile
correct?" and "what would this new sha change on this host?".

Exit codes follow `terraform plan -detailed-exitcode`: `0` in sync, `2` would
change, `1` error. That makes it scriptable as a drift check.

- **One-shot only.** `--dry --daemon` is a usage error. A check-only daemon would
  be a monitoring system; the fleet record's `changed_count` already reports drift.
- **No side effects.** The tree is fetched into a scratch `dry/<sha>/` directory
  and deleted afterwards. `current/`, `staging/`, `state.json` and DynamoDB are
  never touched.
- **Not coordinated with the daemon.** A dry run may overlap a daemon run;
  check mode is read-only, so this is safe.
- **Check mode's limits are Ansible's.** `command`/`shell` tasks are skipped,
  tasks that depend on an earlier change may fail, and a non-idempotent role
  exits `2` on an in-sync host.

---

<a name="single-run-vs-daemon"></a>
## Single-run vs daemon mode

**Decision:** `anchor -config ...` applies once and exits; `--daemon` flag enables
continuous polling for systemd.

This mirrors the `puppet agent -t` vs `puppet agent --enable` mental model that
Puppet users already have. Single-run is useful for:
- Testing a new config manually before enabling the daemon.
- CI/CD verification: apply once, check exit code, done.
- Debugging: run with debug logging, see exactly what happened.

The daemon mode is the production path. Systemd restarts the process if it crashes;
the poll loop inside Anchor handles normal operation.

---

<a name="unsandboxed-unit"></a>
## Unsandboxed systemd unit

**Decision:** the systemd unit carries no sandboxing: no `ProtectSystem`,
`ProtectHome`, `NoNewPrivileges` or similar. Deliberate since v0.3.1.

systemd confinement applies to the service *and every process it spawns*.
Anchor's children are `ansible-playbook` runs whose whole job is to write
anywhere on the host (`/etc`, `/usr`, `/var`, home directories, `~/.ansible`).
Up to v0.3.0 the unit set `ProtectSystem=strict` + `ProtectHome=true`; every
apply failed before its first task with a read-only filesystem.

- **Hardening and purpose exclude each other.** No sandboxed configuration of a
  CM daemon can apply a role, so there is no opt-in `--harden` flag either.
- **`NoNewPrivileges` buys nothing** for a root daemon and blocks SELinux domain
  transitions on enforcing hosts (e.g. AlmaLinux 9).
- **The trust boundary is write access to the S3 bucket**, not the unit file.
  Whoever can publish a tree controls the host; protect the bucket and the
  `cicd` identity (see [IAM requirements](operations.md#iam)).

Same category as sshd: nobody sandboxes the daemon whose purpose is to change
the machine.

---

<a name="shutdown"></a>
## Shutdown never kills a run

**Decision:** on `SIGTERM`/`SIGINT` an idle daemon exits at once; a daemon in
the middle of a run lets `ansible-playbook` finish, writes the run's record,
then exits (v0.4.0+).

Ansible interrupted mid-run leaves the host half-configured, and the run's
record is lost. Up to v0.3.2 `systemctl stop` (and every package upgrade or
reboot) did exactly that: the playbook was killed and the DynamoDB write failed
with `context canceled`.

Two pieces make the guarantee hold:

- **In the daemon:** the run and its state write use a context detached from the
  shutdown signal. Only the wait between ticks, S3 polling and downloads are
  cancelled; none of those change the host.
- **In the unit:** `KillMode=mixed` sends the stop `SIGTERM` to the daemon only,
  not to `ansible-playbook` in the same cgroup. `TimeoutStopSec=30min` bounds
  the wait; a run still going after 30 minutes is killed with the cgroup.

Consequence for operators: `systemctl stop anchor` can take as long as the run
in progress. That is the design, not a hang.

A Ctrl-C on an interactive one-shot run reaches `ansible-playbook` directly
(same terminal process group); that is the operator's explicit choice.

---

<a name="concurrency"></a>
## Concurrency model

**Decision:** the poll loop is serial. No queue, no parallel runs.

The timer for the next tick starts only after the current tick (poll, run, state
write) has finished. The invariant: **at most one `ansible-playbook` subprocess
at any time**, whatever its trigger. A long playbook delays the next tick; it
never overlaps or stacks up a backlog.

The effective cycle is therefore *run time + `poll_interval` + splay*. A short
`poll_interval` with a long playbook is safe, but the host spends most of its
time running Ansible.

---

<a name="fleet-state"></a>
## Fleet state via DynamoDB

**Decision:** every daemon writes one record to DynamoDB after each run (with
reconcile on, once per tick).

```
id              (PK)   SHA-256 of the host's public key   (v0.6.0+; was hostname)
hostname               web-01.example.com
first_run_time         2026-08-01T09:12:44Z      (first write of this record; v0.6.0+)
node                   home/production/web_server
sha                    abc1234def5678
status                 success | failed | skipped
apply_time             2026-08-10T14:23:01Z
duration_s             47
trigger                sha_change | reconcile    (absent on skipped)
changed_count          3                         (changed=N from the Ansible recap)
daemon_version         0.1.0
error                  (empty unless failed)
networking             IPv4 per interface        (v0.4.0+)
public_key             the host key's public half (v0.5.0+)
ttl                    (auto-purged after ttl_days, default 15)
```

State lives in DynamoDB rather than a central log aggregator because:
- **No extra dependency** — the S3 control plane already requires AWS credentials;
  DynamoDB is the same account.
- **Simple scan** — `aws dynamodb scan --table-name fleet-state` gives a full
  fleet snapshot in one call.
- **TTL auto-purge** — stale records for decommissioned machines clean themselves
  up without a maintenance job.

The tradeoff: no historical timeline (only the latest apply per host). If
timeline history matters, forward to CloudWatch Logs or a SIEM separately.

One record per machine, replaced on every write (an `UpdateItem` that keeps only
`first_run_time`). This is intentional — the table is a fleet status board, not
an audit log.

**Drift is a record, not a separate signal:** `trigger = reconcile AND
changed_count > 0` means the last tick found the host diverged and corrected it.
The daemon also logs each correction at `warn` (`drift corrected`), which is the
history the table does not keep. `changed_count` is absent when the tree's
`ansible.cfg` selects a stdout callback that prints no `PLAY RECAP`.

---

<a name="cluster-members"></a>
## Cluster members

**Decision:** hosts publish their IPs in their state record, and an Ansible lookup
(`anchor_hosts`) returns the hosts of a node (v0.4.0+).
Usage is in [peers.md](peers.md).

- **Membership is the node path.** Hosts that run the same node are the same
  cluster. There is no second list to keep in step.
- **Every interface is published**, plus `default`. The role picks one; nothing to
  configure on the host.
- **Reads go through an index on `node`** (`node-index`), so a lookup costs the size
  of the cluster, never of the fleet. A full scan on every host would not survive a
  large fleet. The index doubles the cost of each write.
- **No health check.** A host is a member while its record exists. Whether a service
  is up is for the clustered application to judge.
- **The plugin lives in its own collection**, not in the daemon. Finding members is
  Ansible work, for the same reason as [secrets](#secrets-contract).

---

<a name="host-identity"></a>
## Host identity

**Decision:** a host is identified by the hash of its public key, not its hostname
(v0.6.0+). Usage is in [identity.md](identity.md).

- **Hostnames are not unique.** Auto-scaled groups often give every instance one
  name, and rebuilt machines keep theirs. Keyed by hostname, such hosts overwrote
  each other's record and only one was ever a member.
- **The key already existed** (for [fact hand-off](#fact-hand-off)), so the id costs
  nothing to allocate and is unique without coordination.
- **People type hostnames; ids flow through data.** Canary lists and `host=` take a
  hostname, or a git-style short id when names repeat. Roles compare `anchor_id` with
  ids from a lookup instead of typing them.
- **Oldest first.** `anchor_hosts` sorts by `first_run_time`, so "the first host" is
  stable: a host that joins later never takes over a job created once.
- **A record must match its key.** Readers ignore a record whose id is not the hash
  of its `public_key`, so a writer cannot claim another host's id.
- **Cost:** the state table had to be recreated, and the collection's results
  changed shape (collection v0.3.0).

---

<a name="forget"></a>
## Removing dead hosts

**Decision:** `anchor members` and `anchor forget`, two one-shot commands of the
daemon binary, run on any host of the fleet (v0.6.0+). Usage is in
[operations.md](operations.md#forget).

- **On a host, not on a laptop.** Anchor has no server, and every host already has
  the binary, the config and the credentials. Nothing to install for the operator,
  and no second set of credentials to give out.
- **Delete, never deactivate.** The table is a status board: a forgotten host that
  is still alive writes its record again on its next run and rejoins. So no prompt
  and no liveness check: a mistake undoes itself.
- **The facts too.** The facts table has no TTL, so a forgotten host's copies are
  deleted with it, found through the `readers` map of the copies it saved.
- **Ambiguity stops everything.** A hostname that matches two hosts is an error
  before anything is deleted: a reprovisioned node's dead box and its replacement
  usually share a name.
- **Cost:** hosts get `DeleteItem` on the state table. Little new power: their
  `UpdateItem` already reaches every record.

---

<a name="fact-hand-off"></a>
## Fact hand-off

**Decision:** every host has a key pair, publishes the public key in its state
record, and hands values to other hosts through a second table, one encrypted copy
per reader. The daemon only creates the key; saving and reading are two plugins in
the collection. Usage is in [facts.md](facts.md).

- **The key is part of bootstrapping, like SSH host keys.** The daemon creates
  `/etc/anchor/host.key` on first start, always, with no setting. A feature that is
  on for some hosts and off for others fails exactly where a cluster needs it.
- **No configuration.** The facts table is the state table's name plus `-facts`.
  Settings stay in `anchor.toml`, none in the tree, and hosts that share a state
  table cannot disagree on the facts table.
- **A separate table, not a field on the host record.** One item per value, saving
  host and reader: flat, namespaced by the reader, each item written by one host
  only, and no 400 KB item ceiling on the number of readers. A reader finds its
  copies with one query on its own partition.
- **Encrypted per reader.** Values are often secret (keys, join tokens). Each copy
  is sealed for one reader and authenticated as coming from its saving host
  (X25519, HKDF-SHA256, ChaCha20-Poly1305), so read access to the table reveals no
  value, and write access to it forges none.
- **Readers are node paths, resolved on every run.** Hosts that join, leave or are
  rebuilt are handled on the saving host's next run, without a list to keep in step.
- **The state table is the trust boundary.** Readers trust the public key in the
  saving host's state record. IAM on the state table is the sysadmin's decision.
- **The plugins live in the collection,** for the same reason as
  [cluster members](#cluster-members).

---

<a name="secrets-contract"></a>
## Secrets contract

**Decision:** the daemon does not implement secrets. It provides the
plumbing (two extra-vars into `ansible-playbook`) and delegates fetching to
Ansible's native `amazon.aws.aws_secret` lookup.

Alternatives considered: a first-class `secrets:` block in the node file
with daemon-driven prefetch; a materialised on-disk `secrets/` tree; a
per-key sub-path scheme (`anchor/<node>/<key>`).

Passthrough wins on:
- **Uses what the tool already provides.** Ansible ships a mature SM
  lookup — adding a parallel mechanism inside the daemon would duplicate it
  and split the mental model.
- **CM daemon stays out of the CM tool's job.** Same argument as sshd not
  managing sshd: the daemon is a prerequisite of the CM run, not a
  deliverable of it. Secret delivery is CM work.
- **No new failure modes in Go.** The daemon does not gain SM error
  handling, retry logic, cache invalidation, or rotation timers. Ansible's
  lookup path already handles those and is well-understood by operators.

Convention (enforced by docs and review, not code):

- **One SM secret per node**, name = `<prefix>/<anchor_node>`.
- Value is a flat JSON object, `UPPER_SNAKE_CASE` string keys.
- IAM policy scoped to `<prefix>/*` (uniform across envs — node paths
  themselves carry the env, so IAM scoping is not the primary defense).
- Every task touching a secret value uses `no_log: true`.

Full details in [secrets.md](secrets.md).
