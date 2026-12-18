# 06 — State

## Two State Stores

| Store | Purpose | Audience |
|---|---|---|
| Local `state.json` | Per-machine current state | `systemctl status`, local ops |
| DynamoDB | Fleet-wide current state | Operators, dashboards |

## Local State File

**Location:** `working_dir/state.json`

```json
{
  "hostname": "web-01.example.com",
  "node": "home/production/acme_webserver",
  "sha": "abc1234def5678",
  "status": "success",
  "apply_time": "2026-08-10T14:23:01Z",
  "duration_s": 47,
  "trigger": "reconcile",
  "changed_count": 0,
  "daemon_version": "1.2.3",
  "error": "",
  "networking": {
    "ip":      {"default": "10.0.1.15",   "eth0": "10.0.1.15"},
    "prefix":  {"default": 24,            "eth0": 24},
    "network": {"default": "10.0.1.0/24", "eth0": "10.0.1.0/24"}
  },
  "public_key": "base64 of the 32-byte X25519 public key"
}
```

Written after every run (success, failed) and every `skipped` event. Overwritten
in place. With `reconcile = true` that is once per tick.
Human-readable via `cat /var/lib/anchor/state.json`.

`error` is empty string on success/skipped. Contains the error message on failure.

## DynamoDB Table

**Table name:** from `state.dynamodb_table` in config.

**Partition key:** `hostname` (String). No sort key.

One record per machine. `PutItem` on every apply — overwrites the previous record.
Table size equals fleet size, permanently.

### Record Schema

| Attribute | Type | Notes |
|---|---|---|
| `hostname` | String | PK — `web-01.example.com` |
| `node` | String | `home/production/acme_webserver` |
| `sha` | String | sha that was applied (or candidate sha for `skipped`) |
| `status` | String | `success` / `failed` / `skipped` |
| `apply_time` | String | ISO8601 UTC |
| `duration_s` | Number | 0 for `skipped` |
| `trigger` | String | `sha_change` / `reconcile`. Absent on `skipped` (no run) |
| `changed_count` | Number | `changed=N` from the Ansible recap. Absent on `skipped`, and when the recap could not be read |
| `daemon_version` | String | semver |
| `error` | String | empty unless `status=failed` |
| `networking` | Map | `ip` / `prefix` / `network` maps keyed by interface name plus `default` (see `10_networking.md`). Absent when collection failed or nothing was found |
| `public_key` | String | The host's X25519 public key, base64 (see `12_host_key.md`). Absent only from older daemons |
| `ttl` | Number | Unix timestamp — `apply_time + ttl_days * 86400` |

### TTL

DynamoDB TTL attribute: `ttl`. Set to `apply_time + ttl_days * 86400` (seconds).
Default: 15 days. Configurable via `state.ttl_days` in config.

If a machine is decommissioned and stops writing, its record auto-purges after
`ttl_days` days with no daemon action required.

### Write Behaviour

- **Success:** write `status=success`, `sha=<sha run>`, `duration_s=<n>`,
  `trigger`, `changed_count`
- **Failed:** write `status=failed`, `sha=<sha run>`, `error=<message>`,
  `trigger`, `changed_count`
- **Skipped:** write `status=skipped`, `sha=<candidate sha>`, `duration_s=0`

Every record, whatever its status, carries `networking`, collected fresh just
before the write (`10_networking.md`), and `public_key` (`12_host_key.md`).

`<sha run>` is the new sha for `trigger=sha_change` and `last_sha` for
`trigger=reconcile`.

With `reconcile = true` every host writes one record per tick. At
`poll_interval = 5m` that is 288 `PutItem` calls per host per day.

DynamoDB write failure is **non-fatal**. Log the error and continue. The apply
already completed; losing the fleet record is an observability loss, not an
operational failure.

## Fleet-Wide Queries

All queries are simple Scan operations — adequate for any fleet size where
operators are managing records per-machine interactively.

**Convergence check (all machines on current sha):**
```
Scan → filter sha == <expected sha>
```

**Drifted machines (a reconcile run had to change something):**
```
Scan → filter trigger == "reconcile" AND changed_count > 0
```

The table holds only the latest record per host, so this shows drift corrected
on the most recent tick. The daemon log (`warn`) keeps the history.

**Failed machines:**
```
Scan → filter status == "failed"
```

**Stale machines (not seen recently):**
```
Scan → filter apply_time < <threshold>
```
