# 13 — Members and Forget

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

## Invocation

```bash
sudo anchor members [-config PATH] [NODE]
sudo anchor forget  [-config PATH] HOST [HOST...]
```

- The command comes first, its flags after it. The existing invocation,
  `anchor [-config PATH] [--daemon | --dry]`, is unchanged.
- `-config` defaults to `/etc/anchor/anchor.toml`, as for the daemon. The table,
  region and credentials come from it; the facts table name is derived from it
  (`12_host_key.md`).
- Both are one-shot. Neither is coordinated with a running daemon, and neither
  needs it stopped.
- `--daemon` or `--dry` with a command is a usage error.

## `members`

Lists every record whose `node` is `NODE`, from one `Query` on `node-index`
(paginated). Without `NODE`: this host's own node, from `[daemon].node`.

```
HOSTNAME   LAST RUN              AGE   STATUS   VERSION
es-01      2026-12-28T10:02:11Z  4m    success  0.6.0
es-02      2026-12-28T10:01:47Z  5m    success  0.6.0
es-old-1   2026-12-14T09:00:03Z  14d   success  0.5.0
```

- `LAST RUN` is `apply_time`; `AGE` is the time since, rounded down to the largest
  unit (`s`, `m`, `h`, `d`).
- Sorted by hostname.
- Every record of the node is listed, as the table holds it. Anchor does not judge
  which hosts are alive: a large `AGE` is the hint.
- A node with no records prints `no hosts in NODE` and exits `0`.

Read-only: never writes anything.

## `forget`

For each `HOST`, in the order given:

1. **Delete its state record** (`DeleteItem`, key `hostname`). This is what
   removes it from its node: peers stop listing it on their next run, and savers
   stop writing it a copy and delete the ones they wrote (`anchor_facts`).
2. **Delete the copies it saved** for other hosts. Its own copies are the items
   in its partition (`reader = HOST`) whose `fact` ends in `#HOST`; each
   holds the `readers` map that names the other copies. Delete
   (`reader`, `fact`) for every reader in it.
3. **Delete its partition** in the facts table: every item with `reader = HOST`
   (`Query`, then `BatchWriteItem`), its own copies last.

Steps 2 and 3 clean up what would otherwise stay forever: the facts table has no
TTL. Step 1 alone already makes the fleet correct.

It prints one line per host:

```
forgot es-old-1: state record, 2 facts saved, 3 copies held
es-old-9: not in the table; 0 facts saved, 0 copies held
```

### Rules

- **No confirmation prompt, no check that the host is dead.** A host that is
  still running writes its record again on its next run and rejoins its node, so
  forgetting a live host by mistake undoes itself. A dead host never writes again.
- **Any host can be forgotten from any host**, the one running the command
  included (it rejoins on its next run).
- **A host with no record is not an error.** Steps 2 and 3 still run, to clean up
  after a host whose record already expired.
- **Re-running is safe.** Every step deletes only what is still there.
- **Batch writes retry their unprocessed items**, like the collection does.
- **Nothing is decrypted.** `forget` reads keys and the `readers` map only, so it
  needs no host key. It relies on the facts table layout defined by the
  collection (`ansible-collection-anchor/specs/02_anchor_facts.md`): partition
  `reader`, sort `fact` = `<node>#<name>#<saver>`, and `readers` on the saver's
  own copy.
- **The local `state.json` of the forgotten host is not touched**: it is on that
  host, which is usually gone.

## Permissions

The hosts' IAM policy gains one action:

| Table | Action | For |
|---|---|---|
| State table | `DeleteItem` | `forget` step 1 |

Everything else is already granted: `Query` on `node-index` (`members`), and
`Query` and `BatchWriteItem` on the facts table (`forget` steps 2 and 3).

This gives a host almost no new power: its `PutItem` already applies to every
record in the table, not only its own.

## Exit Codes

| Exit | Meaning |
|---|---|
| `0` | Done: every host forgotten or already absent; members listed |
| `1` | Usage error (no command arguments where needed, unknown command, `--daemon`/`--dry` with a command), config error, or an AWS error. `forget` stops at the first error after printing the hosts already done; re-run it |

## Tests

Against a fake of the table access these commands use: a new interface in
`07_interfaces.md`, next to `StateStore`, which only writes.

1. `members NODE` lists only that node's records, sorted, with the columns above;
   without `NODE` it uses `[daemon].node`; an empty node prints the message.
2. `forget H` deletes the state record, the copies H saved for others (from its
   `readers` maps), and H's whole partition; other hosts' items are untouched.
3. `forget H` for a host with no record still cleans its facts, and exits `0`.
4. A second `forget H` succeeds and deletes nothing.
5. Unprocessed batch items are retried.
6. An AWS error exits `1` after reporting the hosts already forgotten.
7. Usage errors: `forget` with no host, an unknown command, `members` or `forget`
   with `--daemon` or `--dry`.
8. The existing `anchor [-config PATH] [--daemon | --dry]` behaves as before.

By hand on the dev VMs: a two-host node, destroy nothing, `forget` the second
host from the first: `members` no longer lists it, a reader's `anchor_hosts` drops
it, and it reappears after its own next run.
