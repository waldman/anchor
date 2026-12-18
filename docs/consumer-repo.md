# Anchor — Consumer Repo Pattern

How to structure a repository whose contents are pulled by anchor daemons.
The pattern is documented here so a new tree repo can start from a
known-good shape rather than reinvent it.

---

<a name="what-is-a-consumer-repo"></a>
## What a consumer repo is

An anchor consumer repo holds the Ansible tree that anchor daemons apply.
It sits between infrastructure-as-code (which provisions the S3 bucket,
DynamoDB table, IAM users) and the anchor daemons (which pull and execute).

The repo's contract with anchor is only the on-disk tree layout. Anything
outside that — how the tree gets to S3, how you develop locally, which CI
you use — is your choice. This document captures the conventions that have
proven worth reusing.

---

<a name="structure"></a>
## Structure

```
nodes/<location>/<env>/<name>.yml    # node identity
canary/<location>/<env>/<name>.txt   # per-SHA rollout control (optional)
host_vars/<hostname>/main.yml        # per-hostname variable overrides
roles/<name>/                        # standard Ansible roles (nginx, users, ...)
playbooks/<name>/                    # business-layer composition (essentials, ...)
ansible.cfg                          # roles_path = roles:playbooks
```

Three concerns get three top-level trees: `nodes/` (identity), `canary/`
(deployment metadata), `host_vars/` (per-machine data). Full mechanics in
[Architecture — Taxonomy](architecture.md#taxonomy) and
[01_s3_layout.md](https://github.com/waldman/anchor/blob/master/specs/01_s3_layout.md)
in the anchor repo.

### The invariant

A **node** is `nodes/<path>.yml` — role/playbook includes and variables only.
No per-node files, templates, or tasks. If a node appears to need one, the
shape has leaked: push that content into a role (or a parameterised playbook).

This is the Puppet-style roles/profiles/modules discipline. Nodes are
identity; implementation lives in modules and profiles. Constraining the
node file to a single flat `.yml` makes the wrong path uphill.

---

<a name="deploy-pattern"></a>
## Deploy pattern

CI on push to `master`:

```bash
aws s3 sync . "s3://${BUCKET}/commits/${SHA}/" --delete \
  --exclude ".git/*" --exclude ".github/*" --exclude "local-dev/*"
echo "${SHA}" | aws s3 cp - "s3://${BUCKET}/current"
```

Two-step deploy is intentional: the tree exists at `commits/<sha>/` before
`current` is flipped. Daemons polling between the two see the old SHA and
do nothing. See [Operations — Pushing a commit](operations.md#pushing-a-commit)
for the full runbook.

Exclusion list matters:
- `.git/*` — obvious
- `.github/*` — CI config isn't part of what daemons apply
- `local-dev/*` — the local dev VM workflow (below) is workstation-only

---

<a name="local-dev"></a>
## Local dev workflow

A libvirt/KVM
Makefile-driven loop for validating changes against a real anchor daemon on
a real OS before pushing to master.

### Directory shape

```
local-dev/
  cloud-init.<distro>.yml            # per-distro cloud-init template
  meta-data.yml                      # shared, uses __HOSTNAME__ substitution
  profiles/<distro>.env              # per-distro Makefile var overrides
```

Each `profiles/<distro>.env` sets:
- `VM_SSH_USER`, `VM_OS_VARIANT` — cloud image defaults
- `VM_BASE_IMAGE`, `VM_BASE_IMAGE_URL` — path + upstream download URL
- `VM_CLOUD_INIT` — path to the distro's cloud-init template
- `VM_NAME` — libvirt domain name (includes distro suffix for coexistence)

### Suffix pattern rules

Every VM action is `<action>.<distro>`, dispatched via GNU Make pattern rules
that sub-invoke the worker target with `DISTRO=<distro>`:

```make
vm-create.%:    ; @$(MAKE) --no-print-directory _vm-create DISTRO=$*
vm-bootstrap.%: ; @$(MAKE) --no-print-directory _vm-bootstrap DISTRO=$*
# ... etc.
```

The top-level `-include local-dev/profiles/$(DISTRO).env` in the Makefile
loads the right vars when the sub-make runs.

Adding a distro is: cloud-init template + profile + one-time
`make vm-fetch-image.<distro>` — no Makefile changes.

### Workstation-global image cache

Base cloud images live under `$(VM_IMAGE_DIR)` (default
`~/.local/share/anchor-vm-images/`), not inside the repo. Multiple worktrees
share one 500 MB download.

### Per-developer overrides via `.env.local`

`.env.local` (git-ignored) is `-include`'d at the top of the Makefile. Every
config variable uses `?=` so `.env.local` values take precedence. Devs
override `SSH_PUB_KEY_FILE`, `AWS_PROFILE`, `VM_MEMORY`, etc. without
touching the checked-in Makefile.

### Self-contained SSH

All make targets emit `ssh` with explicit `-i` and `-o` flags
(`IdentitiesOnly=yes`, `StrictHostKeyChecking=no`,
`UserKnownHostsFile=/dev/null`) so the Makefile works without any entry in
the operator's `~/.ssh/config`. Personal SSH into a VM (as an
ansible-installed user) works via ssh-agent and doesn't need a special
config block either.
