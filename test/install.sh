#!/usr/bin/env bash
#
# install.sh — run the installer on a clean container and check the result
#
# Usage: docker run --rm -v "$PWD:/src:ro" ubuntu:24.04 bash /src/test/install.sh
#
set -euo pipefail

fail() { echo "FAIL: $*" >&2; exit 1; }

if ! command -v curl >/dev/null; then apt-get update -qq && apt-get install -y -qq curl; fi
command -v ansible-playbook >/dev/null && fail "the image already has Ansible, nothing to prove"

# Piped, like the documented one-liner: nothing in it may read the script's stdin.
run_installer() {
  cat /src/install.sh | bash -s -- --bucket b --node home/test/node --region us-east-1 --version 0.3.2
}

upgrade() {
  cat /src/install.sh | bash -s -- --upgrade "$@"
}

fingerprint() {
  sha256sum /usr/local/bin/anchor /etc/anchor/anchor.toml
}

# Without credentials the plugin gets as far as AWS only if it and boto3 load.
check() {
  [[ -x /usr/local/bin/anchor && -f /etc/anchor/anchor.toml ]] || fail "anchor or its config is missing"
  ansible-playbook --version | head -n 1
  out=$(AWS_EC2_METADATA_DISABLED=true ansible localhost -m debug \
    -a "msg={{ lookup('waldman.anchor.anchor_hosts', 'home/test/node') }}" \
    -e anchor_state_table=fleet-state -e anchor_aws_region=us-east-1 2>&1 || true)
  grep -q "Unable to locate credentials" <<<"$out" || fail "anchor_hosts did not load: $out"
}

# Upgrade with nothing installed: fails before changing anything.
upgrade --version 0.5.0 2>&1 | tee /tmp/out && fail "--upgrade without a config succeeded"
grep -q "nothing to upgrade" /tmp/out || fail "wrong error for --upgrade without a config"
[[ -e /usr/local/bin/anchor ]] && fail "--upgrade without a config installed anchor"
command -v ansible-playbook >/dev/null && fail "--upgrade without a config installed Ansible"

run_installer
check
before=$(command -v ansible-playbook; ansible-playbook --version)
run_installer
check
[[ "$before" == "$(command -v ansible-playbook; ansible-playbook --version)" ]] || fail "second run changed Ansible"

# Upgrade keeps the config byte for byte, hand-added lines included.
echo "# added by hand" >>/etc/anchor/anchor.toml
config=$(sha256sum </etc/anchor/anchor.toml)
old=$(sha256sum /usr/local/bin/anchor)
upgrade --version 0.5.0 2>&1 | tee /tmp/out
[[ "$old" == "$(sha256sum /usr/local/bin/anchor)" ]] && fail "--upgrade did not replace the binary"
[[ "$config" == "$(sha256sum </etc/anchor/anchor.toml)" ]] || fail "--upgrade changed the config"
grep -q "restart it yourself" /tmp/out || fail "--upgrade did not warn that anchor is not running"
check

# Config flags are refused and change nothing.
before=$(fingerprint)
upgrade --bucket b 2>&1 | tee /tmp/out && fail "--upgrade --bucket succeeded"
grep -q -- "--bucket cannot be used with --upgrade" /tmp/out || fail "wrong error for --upgrade --bucket"
[[ "$before" == "$(fingerprint)" ]] || fail "--upgrade --bucket changed something"

# Safe to repeat.
upgrade --version 0.5.0
[[ "$config" == "$(sha256sum </etc/anchor/anchor.toml)" ]] || fail "second --upgrade changed the config"
check
echo "PASS"
