# 14 — Members and Forget

## Purpose

A host stays a member of its node as long as its record is in the state table
(`10_networking.md`). A box that is destroyed without warning, such as one replaced
when a cluster is reprovisioned, keeps its record until the TTL passes: two
weeks by default. Until then peers still list it (`anchor_hosts`) and savers
still write it a copy (`anchor_facts`).

Two commands let the operator fix this from any host, with the binary, config
and credentials already on it:

| Command | Does |
|---|---|
| `anchor members [NODE]` | lists a node's hosts and when each last ran |
| `anchor forget HOST...` | deletes hosts from the fleet |

Equivalent of Puppet's `puppet node deactivate`. Anchor has no server, so the
commands run on a host.

Hosts are identified by id, and named by hostname or id
(`13_host_identity.md`). A reprovisioned box usually keeps its hostname, so the
dead one and its replacement share a name; `members` shows what tells them
apart, and `forget` takes the short id it shows.

## Invocation

```bash
sudo anchor members [-config PATH] [-l] [NODE]
sudo anchor forget  [-config PATH] [-node NODE] HOST [HOST...]
```

- The command comes first, its flags after it. The existing invocation,
  `anchor [-config PATH] [--daemon | --dry]`, is unchanged.
- `-config` defaults to `/etc/anchor/anchor.toml`, as for the daemon. The table,
  region and credentials come from it; the facts table name is derived from it
  (`12_host_key.md`).
- `NODE` and `-node` default to this host's own node, `[daemon].node`.
- Both are one-shot. Neither is coordinated with a running daemon, and neither
  needs it stopped.
- `--daemon` or `--dry` with a command is a usage error.

## `members`

Lists every record whose `node` is `NODE`, from one `Query` on `node-index`
(paginated).

```
HOSTNAME  ID       IP         FIRST RUN         LAST RUN          STATUS   VERSION
es-01     3f9a2c1  10.0.1.17  2026-12-28 09:40  2026-12-29 10:41  success  0.6.0
es-01     8be0d47  10.0.1.11  2026-11-02 14:02  2026-12-14 09:00  success  0.5.0
es-02     c41d9e0  10.0.1.18  2026-12-28 09:41  2026-12-29 10:40  success  0.6.0
```

- `ID` is the short id (`13_host_identity.md`): 7 characters, more where two
  hosts of the listing share the first 7. With `-l`, the full id.
- `IP` is `networking.ip.default`; `-` when the record has none.
- `FIRST RUN` is `first_run_time`, `LAST RUN` is `apply_time`, both UTC to the
  minute.
- Sorted by hostname, then `first_run_time`.
- Every record of the node is listed, as the table holds it. Anchor does not judge
  which hosts are alive: an old `LAST RUN` is the hint.
- A record whose id is not the hash of its `public_key` is not listed. `members`
  prints one warning per such record on stderr, with its full id, which
  `forget` accepts.
- A node with no records prints `no hosts in NODE` and exits `0`.

Read-only: never writes anything.

## `forget`

### Which host

Each `HOST` is a host reference (`13_host_identity.md`):

| `HOST` | Looked up | Matches |
|---|---|---|
| a full id (64 hex characters) | `GetItem`, anywhere in the fleet | that host, or none |
| a hostname or a shorter id prefix | `Query` on `node-index` for `-node NODE` | the hosts of that node it matches |

- **One match:** that host is forgotten.
- **Several matches:** an error that lists them with their short ids. Pass the id
  of the one to forget.
- **No match:** reported, not an error. A full id with no record still has its
  facts cleaned (steps 2 and 3 below), to clean up after a host whose record
  already expired. A hostname or prefix with no match cleans nothing: without a
  record there is no id.

All `HOST`s are resolved before anything is deleted. If any is ambiguous,
nothing is deleted.

### Steps

For each host, in the order given, with `ID` its full id:

1. **Delete its state record** (`DeleteItem`, key `id`). This is what removes it
   from its node: peers stop listing it on their next run, and savers stop
   writing it a copy and delete the ones they wrote (`anchor_facts`).
2. **Delete the copies it saved** for other hosts. Its own copies are the items
   in its partition (`reader = ID`) whose `fact` ends in `#ID`; each holds the
   `readers` map that names the other copies. Delete (`reader`, `fact`) for every
   reader in it.
3. **Delete its partition** in the facts table: every item with `reader = ID`
   (`Query`, then `BatchWriteItem`), its own copies last.

Steps 2 and 3 clean up what would otherwise stay forever: the facts table has no
TTL. Step 1 alone already makes the fleet correct.

It prints one line per `HOST`:

```
forgot es-01 8be0d47: state record, 2 facts saved, 3 copies held
es-09: no host in home/production/es matches
```

### Rules

- **No confirmation prompt, no check that the host is dead.** A host that is
  still running writes its record again on its next run and rejoins its node, so
  forgetting a live host by mistake undoes itself. Its id is the same; its
  `first_run_time` restarts. A dead host never writes again.
- **Any host can be forgotten from any host**, the one running the command
  included (it rejoins on its next run).
- **Re-running is safe.** Every step deletes only what is still there; a host
  already forgotten is a "no match".
- **Batch writes retry their unprocessed items**, like the collection does.
- **Nothing is decrypted.** `forget` reads keys and the `readers` map only, so it
  needs no host key. It relies on the facts table layout defined by the
  collection (`ansible-collection-anchor/specs/02_anchor_facts.md`): partition
  `reader` = reader id, sort `fact` = `<node>#<name>#<saver id>`, and `readers`
  on the saver's own copy, keyed by reader id.
- **The local `state.json` and `host.key` of the forgotten host are not
  touched**: they are on that host, which is usually gone.

## Permissions

The hosts' IAM policy gains one action:

| Table | Action | For |
|---|---|---|
| State table | `DeleteItem` | `forget` step 1 |

Everything else is already granted: `Query` on `node-index` and `GetItem` on the
state table (resolving hosts, `members`), and `Query` and `BatchWriteItem` on the
facts table (`forget` steps 2 and 3).

This gives a host almost no new power: its `UpdateItem` already applies to every
record in the table, not only its own.

## Exit Codes

| Exit | Meaning |
|---|---|
| `0` | Done: every host forgotten or not matched; members listed |
| `1` | Usage error (no `HOST`, unknown command, `--daemon`/`--dry` with a command), config error, an ambiguous `HOST`, or an AWS error. `forget` stops at the first AWS error after printing the hosts already done; re-run it |

## Tests

Against a fake of the table access these commands use: a new interface in
`07_interfaces.md`, next to `StateStore`, which only writes.

1. `members NODE` lists only that node's records, sorted by hostname then first
   run, with the columns above; without `NODE` it uses `[daemon].node`; an empty
   node prints the message.
2. Short ids are 7 characters, and longer for two hosts sharing the first 7;
   `-l` shows full ids.
3. A record whose id does not match its `public_key` is left out of `members`,
   with a warning naming it.
4. `forget` resolves a hostname, a short id and a full id; a full id is found in
   another node.
5. A hostname matching two hosts is an error listing both, and nothing is
   deleted, also for the other `HOST`s of the call.
6. `forget H` deletes the state record, the copies H saved for others (from its
   `readers` maps), and H's whole partition; other hosts' items are untouched.
7. `forget` with the full id of a host with no record still cleans its facts, and
   exits `0`; a hostname with no match reports it and exits `0`.
8. A second `forget` of the same host succeeds and deletes nothing.
9. Unprocessed batch items are retried.
10. An AWS error exits `1` after reporting the hosts already forgotten.
11. Usage errors: `forget` with no host, an unknown command, `members` or
    `forget` with `--daemon` or `--dry`.
12. The existing `anchor [-config PATH] [--daemon | --dry]` behaves as before.

By hand on the dev VMs: a two-host node, destroy nothing, `forget` the second
host from the first by short id: `members` no longer lists it, a reader's
`anchor_hosts` drops it, and it reappears after its own next run with the same id
and a new first run.
