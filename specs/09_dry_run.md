# 09 — Dry Run (`--dry`)

## Purpose

Answer, without changing anything: **"what would applying this host's desired
state change right now?"** Shows drift before the daemon corrects it, and
previews a new sha before it goes live on the host. Equivalent of Puppet's
`--noop`.

## Invocation

```bash
anchor -config /etc/anchor/anchor.toml --dry
```

One-shot only. `--dry` together with `--daemon` is a usage error: print a
message, exit `1`, do nothing. There is no daemon-level check-only mode.

## Which Sha Is Checked

The **desired state for this host**, decided exactly as a daemon tick would
choose its tree (see `03_daemon_loop.md`):

| Situation | Sha checked |
|---|---|
| `current` differs from `last_sha` and the canary admits this host | `current` |
| `current` equals `last_sha`, or the canary skips this host | `last_sha` |
| No `last_sha` and the canary skips this host | nothing — print "no desired state for this host", exit `0` |
| `current` unreadable (S3 error) | nothing — print the error, exit `1` |

`[daemon].reconcile` does not affect `--dry`: it controls whether the daemon
*acts* on drift, not what the desired state is.

## Procedure

1. Resolve the sha as above. `last_sha` comes from `current/.anchor_sha`.
2. Download `commits/<sha>/` into a scratch directory
   `working_dir/dry/<sha>/` and write its `inventory` (same as a fetch).
3. Run `ansible-playbook --check --diff` in it (see `05_runner.md`), streaming
   Ansible's output to stdout so the operator sees the diff.
4. Delete the scratch directory, whatever the outcome.

## Guarantees

- Never changes the host (beyond what Ansible's check mode itself does).
- Never touches `current/`, `staging/` or `current/.anchor_sha`.
- Never writes `state.json` or DynamoDB.
- Not coordinated with a running daemon: a dry run may overlap a daemon run.
  Check mode is read-only, so this is safe, but the result reflects the host
  at the moment the check ran.

## Exit Codes

Modelled on `terraform plan -detailed-exitcode`:

| Exit | Meaning |
|---|---|
| `0` | In sync: `ansible-playbook` exited `0` and the recap shows `changed=0` |
| `2` | Would change: `ansible-playbook` exited `0` and the recap shows `changed>0` |
| `1` | Error: usage error, S3/download error, `ansible-playbook` non-zero exit, or no recap found (cannot tell) |

## Limits of Check Mode

These are Ansible's, not Anchor's, and apply to every `--check` run:

- `command` / `shell` tasks are skipped unless they set `check_mode: false`.
- A task that depends on an earlier task's change (install a package, then
  template its config) can fail or report misleadingly in check mode.
- A role that is not idempotent shows `changed` even when the host is in sync,
  so `--dry` exits `2`. Idempotency is already Anchor's core invariant
  (`00_overview.md`); `--dry` makes violations visible.
