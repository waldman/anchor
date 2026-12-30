# Anchor — Documentation

## What it is

Anchor is a pull-based configuration management daemon. Each managed machine runs
the daemon, which polls an S3 bucket for a desired-state Ansible tree. When the
SHA changes, it downloads the tree and runs `ansible-playbook` locally; between
changes it re-applies the last good tree every poll, reverting manual drift.

No master server. No agent-to-server network dependency. No proprietary DSL.
Ansible everywhere, with S3 as the control plane.

## When to use

**Fit:**
- Fleets of any size, from a single machine to hundreds of thousands, where Ansible is
  already the config-management language.
- Machines that must be self-reliant — can apply config even when the operator's
  laptop is offline.
- Environments where firewall rules make inbound push difficult (home lab, behind
  NAT, cloud VMs with no inbound).
- Situations where a full CM platform (Puppet, Chef, Salt) is overkill.

**Poor fit:**
- Fleets needing real-time convergence feedback (use Salt or AWX instead).
- Machines without outbound S3 access.
- Teams that need Windows support (Anchor is Linux-only, Ansible constraint).

## Stack

| Component | Choice |
|---|---|
| Language | Go — single static binary |
| Config format | TOML |
| Control plane | AWS S3 (sha pointer + commit tree) |
| Fleet visibility | AWS DynamoDB (one record per machine) |
| CM engine | `ansible-playbook` subprocess |
| Process supervisor | systemd |

## Reading order

1. **[architecture.md](architecture.md)** — read first. Design decisions and the
   mental model behind them. Understanding the WHY prevents misuse.
2. **[operations.md](operations.md)** — deployment and day-two operations.
   Installation, config reference, S3 workflow, canary, troubleshooting.
3. **[consumer-repo.md](consumer-repo.md)** — how to structure a repo whose
   contents anchor daemons pull. Covers directory shape, the CI deploy
   pattern, and the multi-distro local-dev VM workflow. Read before starting
   a new tree repo.
4. **[secrets.md](secrets.md)** — the convention for delivering secrets to
   a node via AWS Secrets Manager. One JSON bundle per node, path derived
   from node identity, `amazon.aws.aws_secret` lookups. Read before writing
   any role that touches credentials.
5. **[peers.md](peers.md)** — how a role finds the other hosts of its node and
   their IPs. Read before writing a role for anything clustered.
6. **[facts.md](facts.md)** — how one host hands a value it created (a key, a
   cluster id, join details) to other hosts, encrypted for each reader. Read
   before writing a role whose hosts depend on each other's state.
7. **[identity.md](identity.md)** — how hosts are told apart (by key, not by
   hostname) and named (hostname or short id). Read before running hosts that
   share a hostname, or upgrading to v0.6.0.

**AWS setup** (bucket, tables, index, permissions) is in
[operations.md](operations.md#aws-setup).

**For AI agents:** read every file in this folder before setting Anchor up or
proposing changes. The pages are self-contained. The exact contracts (config
fields, record schema, extra-vars) are the specs in [`../specs/`](../specs/).

## Non-goals

- **No orchestration** — Anchor applies one node's config. Cross-node sequencing
  (rolling restart, leader-first) is out of scope.
- **No first-class secrets in the daemon** — the daemon does not fetch,
  cache, or materialize secrets. Ansible handles retrieval natively via
  `amazon.aws.aws_secret`. See [secrets.md](secrets.md) for the wired
  convention: `[secrets].prefix` config, `anchor_node` + `anchor_secret_prefix`
  extra-vars, and the one-bundle-per-node standard.
- **No rollback** — Anchor does not revert a failed apply. The operator flips
  `current` back to a known-good SHA.
- **No inventory management** — static, single-node inventory. Not designed for
  dynamic fleets where node membership changes frequently.
