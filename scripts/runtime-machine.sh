#!/usr/bin/env bash
# Provision only a fresh GitHub-hosted VM, through the real SSH setup path.
set -euo pipefail
[[ ${GITHUB_ACTIONS:-} == true && ${RUNNER_ENVIRONMENT:-} == github-hosted ]] || {
  echo 'runtime-machine.sh requires a disposable GitHub-hosted runner' >&2; exit 1;
}
[[ ! -e /var/lib/hutch/state/hutch.db ]] || { echo 'refusing existing Hutch state' >&2; exit 1; }
[[ $(findmnt -n -o FSTYPE /) != btrfs ]] || { echo 'refusing loop-mounted XFS on btrfs' >&2; exit 1; }
case ${HUTCH_TEST_BACKEND:?} in
  firecracker)
    [[ -c /dev/kvm ]] || { echo 'Firecracker runtime check requires /dev/kvm on this runner' >&2; exit 1; }
    ;;
  gvisor)
    # This VM is dedicated to this job and has no running boxes yet.
    # The backend follows /dev/kvm, so exercise the real no-KVM setup path.
    sudo rm -f /dev/kvm
    ;;
  *) exit 1 ;;
esac

# Image builds and full-disk tests need extra space. For other jobs, keep the
# Android SDK if the host has 16 GiB free after downloading the artifacts.
ci_cleanup_pid=
if [[ ! -f dist/runtime/base.tar.zst || ${HUTCH_TEST_FULL_DISK:-} == 1 ||
      $(df -B1 --output=avail /var/lib | tail -n 1) -lt $((16 << 30)) ]]; then
  echo 'Freeing disk space for XFS'
  sudo rm -rf /usr/local/lib/android &
  ci_cleanup_pid=$!
fi
# The runner's preinstalled Microsoft repository sometimes answers 403, which fails
# every apt-get update on the machine, including setup's; Hutch needs nothing from it.
sudo rm -f /etc/apt/sources.list.d/microsoft-prod.list /etc/apt/sources.list.d/microsoft-prod.sources
sudo apt-get update -qq
sudo DEBIAN_FRONTEND=noninteractive apt-get install -y -qq openssh-server iproute2 iptables xfsprogs zstd e2fsprogs tcpdump strace >/dev/null
sudo systemctl start ssh
ci_ssh_dir="$RUNNER_TEMP/hutch-ssh"
mkdir -p "$ci_ssh_dir" "$HOME/.ssh"
chmod 700 "$ci_ssh_dir" "$HOME/.ssh"
ssh-keygen -q -t ed25519 -N '' -f "$ci_ssh_dir/id_ed25519"
chmod 600 "$ci_ssh_dir/id_ed25519"
cat "$ci_ssh_dir/id_ed25519.pub" >> "$HOME/.ssh/authorized_keys"
chmod 600 "$HOME/.ssh/authorized_keys"
cat >> "$HOME/.ssh/config" <<SSH

Host hutch-ci
  HostName 127.0.0.1
  User $(id -un)
  IdentityFile $ci_ssh_dir/id_ed25519
  IdentitiesOnly yes
  StrictHostKeyChecking accept-new
  BatchMode yes
SSH
chmod 600 "$HOME/.ssh/config"
chmod +x dist/runtime/hutch dist/runtime/hutchd dist/runtime/hutch-guest
ci_daemon="$PWD/dist/runtime/hutchd"
if [[ ${HUTCH_TEST_PREVIOUS:-} == 1 ]]; then
  chmod +x dist/runtime/hutchd-previous
  ci_daemon="$PWD/dist/runtime/hutchd-previous"
fi
if [[ -n $ci_cleanup_pid ]]; then
  wait "$ci_cleanup_pid"
fi
# Mount before seeding: setup would otherwise hide the files under its XFS mount.
if ! mountpoint -q /var/lib/hutch; then
  sudo truncate -s 32G /var/lib/hutch.img
  sudo mkfs.xfs -q -m reflink=1 /var/lib/hutch.img
  sudo mkdir -p /var/lib/hutch
  sudo mount -o loop /var/lib/hutch.img /var/lib/hutch
fi
if [[ -f dist/runtime/base.tar.zst ]]; then
  # Setup reuses the installed base when the installed guest matches. Seed both
  # layer files from the same artifacts used to build and cache the image.
  sudo tar --zstd -xf dist/runtime/base.tar.zst -C /var/lib/hutch
  sudo install -D -m 755 dist/runtime/hutch-guest /var/lib/hutch/layer/hutch-guest
  sudo install -D -m 755 dist/runtime/terminfo.tar /var/lib/hutch/layer/terminfo.tar
  echo 'Reusing the default image from runtime-files'
fi
sudo mkdir -p /var/lib/hutch/buildkit
printf '%s\n' mirror.gcr.io | sudo tee /var/lib/hutch/buildkit/registry-mirrors >/dev/null

# DNS evidence distinguishes an actual mirror request from config alone.
sudo timeout 20m tcpdump -l -nn -i any 'udp port 53' >"$RUNNER_TEMP/hutch-build-dns.log" 2>&1 &
ci_dns_pid=$!
trap 'sudo kill "$ci_dns_pid" 2>/dev/null || true; wait "$ci_dns_pid" 2>/dev/null || true; grep -E "mirror.gcr.io|registry-1.docker.io" "$RUNNER_TEMP/hutch-build-dns.log" || true' EXIT

dist/runtime/hutch setup hutch-ci --yes --no-bucket --disk none --image-size 32 \
  --hutchd "$ci_daemon" --images "$PWD/dist/runtime"

if [[ ${HUTCH_TEST_PREVIOUS:-} != 1 ]]; then
  dist/runtime/hutch config set --machine machine.registry_mirrors '["mirror.gcr.io"]'
fi
