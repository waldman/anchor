# Spec: Installer

## Purpose

`install.sh` takes a machine with nothing but `curl` and leaves it able to run
Anchor. Anchor cannot do anything without Ansible, so the installer brings it.

## What It Installs

In this order, so everything is in place before the service starts:

| Step | What | How |
|---|---|---|
| 1 | Ansible | `ansible-core` from the distro's packages, only if `ansible-playbook` is missing |
| 2 | boto3 | `python3-boto3` from the distro's packages, only if `python3` cannot import it |
| 3 | Anchor | release binary, as given by `--version` |
| 4 | Config | `/etc/anchor/anchor.toml` |
| 5 | `waldman.anchor` collection | the version pinned in `install.sh`, into `/usr/share/ansible/collections` |
| 6 | systemd service | only with `--setup-systemd` |

`/usr/share/ansible/collections` is on Ansible's default search path for every
user, so the collection does not depend on who runs the installer.

## Rules

- **Never replace an existing Ansible**, whatever its version or origin.
- **Packages come from `apt` or `dnf` only.** On any other system the installer
  warns about what is missing and continues.
- **Enable EPEL only when needed:** on `dnf` systems whose own repositories lack
  `python3-boto3` (AlmaLinux, Rocky).
- **Warn if Ansible is older than 2.14**, the oldest the collection supports.
- **No Ansible, no collection:** skip it with a warning.
- **A failed download or package install stops the installer** with an error.
- Running it again is safe. It is also how a host gets a newer collection.
- **Installing rewrites the config from the flags** every time. To keep it, use
  `--upgrade` (below).

## Upgrading a Host

`--upgrade` puts a newer Anchor on a host that already runs one and keeps its
config. Nothing about the host has to be passed again.

```
curl -fsSL .../install.sh | sudo bash -s -- --upgrade [--version 0.5.0]
```

| Step | Install | Upgrade |
|---|---|---|
| 1 Ansible | only if missing | same |
| 2 boto3 | only if missing | same |
| 3 Anchor | `--version`, default latest | same |
| 4 Config | written from the flags | **kept**: never read, never written |
| 5 Collection | the pinned version | same |
| 6 systemd unit | only with `--setup-systemd` | same |
| 7 Restart | — | if the `anchor` service is running |

### Rules

- **Needs an existing `/etc/anchor/anchor.toml`.** Without it the installer
  stops before changing anything: `nothing to upgrade: /etc/anchor/anchor.toml is
  missing; install first`.
- **Config flags are refused** with `--upgrade`: `--bucket`, `--node`, `--region`,
  `--dynamodb-table`, `--poll-interval`, `--access-key-id`, `--secret-access-key`,
  `--aws-profile`, `--secret-prefix`. The error names the flag:
  `--bucket cannot be used with --upgrade, which keeps the config`. Ignoring it
  would let an operator believe the config changed. To change the config, install
  again or edit the file.
- **Allowed with `--upgrade`:** `--version`, `--install-dir`, `--setup-systemd`.
- **The host key and the local state are not touched**: `/etc/anchor/host.key`
  and `/var/lib/anchor/`. (Installing does not touch them either.)
- **Restart last**, after the binary and the collection are in place, so the
  daemon starts on both new versions at once:
  - the `anchor` service is running: `systemctl restart anchor`. The stop lets
    a run in flight finish (`KillMode=mixed`, `TimeoutStopSec=30min`), so the
    installer may wait for it.
  - with `--setup-systemd`: the unit is rewritten first, then enabled and
    restarted.
  - not running, or no systemd: a warning, `anchor is not running as a service;
    restart it yourself to use v<version>`.
- **No version check**: `--version` is installed as given, older or newer.

### Tests

In `test/install.sh`, on the clean containers CI already uses:

1. `--upgrade` on a host with no config fails, and installs nothing: no binary,
   no Ansible.
2. Install at one version, add a hand-written line to the config, then
   `--upgrade --version <newer>`: the binary changed, the config is
   byte-for-byte the same, the collection loads.
3. `--upgrade --bucket b` fails naming `--bucket`, and changes nothing.
4. A second `--upgrade` succeeds (safe to repeat).

No systemd in the containers, so they cover the warning path. The restart path
is checked by hand on the dev VMs.

## Not Installed

Collections that only roles need (`amazon.aws`, `ansible.posix`, ...). They
differ per tree and are the tree's concern.
