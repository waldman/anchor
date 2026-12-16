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

## Not Installed

Collections that only roles need (`amazon.aws`, `ansible.posix`, ...). They
differ per tree and are the tree's concern.
