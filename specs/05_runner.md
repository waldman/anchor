# 05 — Runner

## Responsibility

The runner executes `ansible-playbook` as a subprocess within a sha tree,
captures output, and returns success or failure plus the number of changed
tasks read from the recap. It has two modes: **apply** (daemon runs) and
**check** (`--dry`, see `09_dry_run.md`).

## Invocation

```bash
ansible-playbook \
  -i inventory \
  -e ansible_connection=local \
  -e anchor_node=<node> \
  -e anchor_state_table=<table> \
  -e anchor_aws_region=<region> \
  [-e anchor_secret_prefix=<prefix>] \
  [-e anchor_host_key=<path>] \
  -e anchor_facts_table=<table>-facts \
  nodes/<node>.yml
```

Working directory: the root of the sha tree being run — `staging/<sha>/` for a
`sha_change` run, `current/` for a reconcile run, `dry/<sha>/` for `--dry`
(see `03_daemon_loop.md`).

Check mode adds `--check --diff` to the same invocation; nothing else differs.
`ansible.cfg` at the tree root is picked up automatically by Ansible.

## Injected Extra-Vars

| Var | Present when | Value |
|---|---|---|
| `ansible_connection` | always | `local` |
| `anchor_node` | always | `[daemon].node` from anchor.toml — the node identity |
| `anchor_state_table` | always | `[state].dynamodb_table` — where the `anchor_hosts` lookup reads (`10_networking.md`) |
| `anchor_aws_region` | always | `[aws].region` — the region of that table |
| `anchor_secret_prefix` | `[secrets].prefix` is set | Verbatim from `[secrets].prefix` |
| `anchor_host_key` | the host key file exists (every run but a `--dry` on a host without one) | `/etc/anchor/host.key`, the host's private key (`12_host_key.md`) |
| `anchor_facts_table` | always | `[state].dynamodb_table` + `-facts` — where the `anchor_facts` module and lookup save and read (`12_host_key.md`) |

`anchor_node` is exposed to Ansible so playbooks and roles can self-reference
the machine's node identity (naming, tagging, deriving secret paths). See
spec 08 for the secrets convention that consumes both variables.

The runner does not introspect or transform these values. Adding new
extra-vars is a spec change, not a runtime option.

## Inventory File

The daemon writes an `inventory` file at the tree root at fetch time — a single
line containing `os.Hostname()`. This is deliberate: an inventory *file* (rather
than inline `-i <host>,`) makes Ansible resolve `host_vars/<hostname>/` relative
to `inventory_dir`, which is the tree root — so top-level `host_vars/` gets picked
up automatically.

The hostname must be the machine's real hostname (not `localhost`) so it matches
the `host_vars/<hostname>/` directory in the tree and the canary hostname list.

## `ansible.cfg` in the Tree

```ini
[defaults]
roles_path = roles:playbooks
host_key_checking = False
```

The runner does not set `ANSIBLE_ROLES_PATH` or other Ansible env vars — the tree's
`ansible.cfg` is the authoritative configuration.

## Output Handling

- stdout and stderr are both captured and logged as structured fields at `info`
  level during the run (streamed, not buffered)
- On failure: full stdout + stderr included in the log at `error` level
- On success: summary line logged at `info` level, including `changed_count`
- In check mode the output is also streamed to stdout, so the operator sees the
  diff

## Recap Parsing

After the run the runner reads the `PLAY RECAP` block and takes `changed=N`
from the host line:

```
PLAY RECAP *********************************************************
web-01.example.com : ok=12 changed=1 unreachable=0 failed=0 skipped=2 ...
```

The inventory holds exactly one host, so there is one host line. `changed_count`
is recorded for successful **and** failed runs (a failed run may have changed
things before failing).

Failure is still decided by the exit code alone; `failed=N` is not recorded
(Ansible exits non-zero whenever it is above zero).

If no recap line is found (for example the tree's `ansible.cfg` selects a
stdout callback that prints none, such as `json`), `changed_count` is
**unknown**: omitted from state, and a warning is logged. The runner does not
override the tree's callback.

A `reconcile` run with `changed_count > 0` is **drift**: the host had diverged
from `last_sha` and the run corrected it. The daemon logs it at `warn` level.

## Exit Code Interpretation

| Exit code | Meaning | Anchor action |
|---|---|---|
| `0` | Success | Record `success`; promote and update `last_sha` on a `sha_change` run |
| `1` | Error | Record `failed`, keep previous sha |
| `2` | Error (unreachable hosts) | Record `failed`, keep previous sha |
| `4` | Error (task failed) | Record `failed`, keep previous sha |
| `8` | Error (unreachable + failed) | Record `failed`, keep previous sha |

Any non-zero exit code is treated as failure.

## Timeout

No apply timeout in v1. Ansible manages its own timeouts via `ansible.cfg`
(`timeout`, `command_timeout`). Anchor does not kill a running apply.

## Environment

Ansible gets the daemon's environment, plus the AWS region and credentials
configured in `anchor.toml`, so lookups in roles use the same region and identity
as the daemon:

| `[aws]` in `anchor.toml` | Added to Ansible's environment |
|---|---|
| `region` | `AWS_DEFAULT_REGION`; a lookup that names a region still wins |
| `access_key_id` and `secret_access_key` | `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` |
| otherwise `profile` | `AWS_PROFILE` |
| neither keys nor profile | no credentials: Ansible finds the instance profile or `~/.aws` by itself |

Never pass credentials as extra-vars: command arguments are visible to every user
on the host.

Secret retrieval itself happens inside Ansible via the `amazon.aws.aws_secret`
lookup plugin — see spec 08 for the convention.
