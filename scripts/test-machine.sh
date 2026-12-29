#!/usr/bin/env bash
# A throwaway Azure machine, ready for the suite in internal/integration.
set -euo pipefail
usage() {
  cat >&2 <<'USAGE'
usage: scripts/test-machine.sh <name> firecracker|gvisor [run]   make one, from the newest green run on main or this one
       scripts/test-machine.sh <name> install                   put the checkout's hutch, hutchd and hutch-guest on it
       scripts/test-machine.sh <name> test <pattern> [VAR=value]...   run the checkout's tests on it
       scripts/test-machine.sh <name> delete
HUTCH_TEST_REGION (eastus2), HUTCH_TEST_SIZE (Standard_F2alds_v7) and HUTCH_TEST_HOURS (3), after which it
deletes itself, change the defaults.
USAGE
  exit 2
}
[[ $# -ge 2 && $1 =~ ^[a-z0-9-]+$ ]] || usage
cd "$(dirname "$0")/.."
name=$1 what=$2 group=hutch-test-$1 timer=reap-$1
dir=${XDG_CACHE_HOME:-$HOME/.cache}/hutch-test-machines/$name
ssh=(ssh -F "$dir/ssh" machine)
say() { printf '%4ds %s\n' "$SECONDS" "$*"; }

case $what in
  delete)
    az group delete -n "$group" --yes --no-wait
    systemctl --user stop "$timer.timer" 2>/dev/null || true
    rm -rf "$dir"
    exit ;;
  install)
    CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w -X github.com/mouizahmed/hutch/internal/version.Version=$(git describe --always --dirty)" \
      -o "$dir/bin/" ./cmd/hutch ./cmd/hutchd ./cmd/hutch-guest
    # With a new database: the one there may be of another build.
    # Images built from now on have the new guest; the default one keeps its own.
    tar -C "$dir/bin" -cz hutch hutchd hutch-guest | "${ssh[@]}" "tar -xz -C /mnt/work/dist/runtime && sudo install /mnt/work/dist/runtime/hutchd /usr/local/bin/hutchd.new &&
      sudo install /mnt/work/dist/runtime/hutch-guest /var/lib/hutch/layer/hutch-guest &&
      sudo mv /usr/local/bin/hutchd.new /usr/local/bin/hutchd && sudo systemctl stop hutchd &&
      sudo sh -c 'rm -f /var/lib/hutch/state/hutch.db*' && sudo systemctl start hutchd && hutchd version"
    exit ;;
  test)
    [[ $# -ge 3 ]] || usage
    pattern=$3; shift 3
    go test -tags runtime -c -o "$dir/suite.test" ./internal/integration
    scp -q -F "$dir/ssh" "$dir/suite.test" machine:/mnt/work/suite.test.new
    # Detached, so that a connection lost on the way doesn't end it.
    "${ssh[@]}" bash -s <<REMOTE
cd /mnt/work && mv suite.test.new suite.test && . ./env && rm -f result
export $(printf '%q ' "${@:-_=}")
setsid sh -c './suite.test -test.v -test.count=1 -test.timeout=24h -test.run "\$0" >test.log 2>&1; echo \$? >result' $(printf '%q' "$pattern") </dev/null >/dev/null 2>&1 &
sleep 1; tail -n +1 -F --pid=\$! test.log 2>/dev/null
exit \$(cat result)
REMOTE
    exit ;;
  firecracker|gvisor) ;;
  *) usage ;;
esac

[[ ! -e $dir ]] || { echo "$name is there already: delete it first" >&2; exit 1; }
if [[ -x ~/.cache/azure-credit.sh ]]; then ~/.cache/azure-credit.sh; fi
# A run on main whose code had passed in its pull request builds no files.
for run in ${3:-$(gh run list --workflow runtime.yml --branch main --status success --limit 20 --json databaseId --jq '.[].databaseId')}; do
  artifact=$(gh api "repos/{owner}/{repo}/actions/runs/$run/artifacts?name=runtime-files" --jq '.artifacts[0] | select(.expired | not) | .id // empty')
  [[ -z $artifact ]] || break
done
[[ -n ${artifact:-} ]] || { echo "no run with runtime-files" >&2; exit 1; }

# The timer is there before anything that costs.
systemd-run --user --quiet --unit="$timer" --on-active="${HUTCH_TEST_HOURS:-3}h" "$(command -v az)" group delete -n "$group" --yes
mkdir -p "$dir"
trap 'echo "failed: scripts/test-machine.sh $name delete removes what there is" >&2' ERR
ssh-keygen -q -t ed25519 -N '' -C '' -f "$dir/key"
me=$(curl -fsS https://api.ipify.org)
az group create -n "$group" -l "${HUTCH_TEST_REGION:-eastus2}" -o none
az network nsg create -g "$group" -n ssh -o none
az network nsg rule create -g "$group" --nsg-name ssh -n ssh --priority 100 --access Allow --protocol Tcp \
  --source-address-prefixes "$me" --destination-port-ranges 22 -o none
ip=$(az network public-ip create -g "$group" -n machine --sku Standard --query publicIp.ipAddress -o tsv)
# Azure says a machine is made about a minute after it answers.
az vm create -g "$group" -n machine --image Canonical:ubuntu-26_04-lts:server:latest --size "${HUTCH_TEST_SIZE:-Standard_F2alds_v7}" \
  --admin-username tester --ssh-key-values "$dir/key.pub" --nsg ssh --public-ip-address machine --no-wait -o none
cat >"$dir/ssh" <<SSH
Host machine
  HostName $ip
  User tester
  IdentityFile $dir/key
  IdentitiesOnly yes
  BatchMode yes
  ConnectTimeout 5
  StrictHostKeyChecking accept-new
  UserKnownHostsFile $dir/known_hosts
  ServerAliveInterval 15
SSH
until "${ssh[@]}" true 2>/dev/null; do sleep 2; done
say "$name is up at $ip"

# A link that works for a few minutes: no login goes to the machine.
url=$(curl -sS -o /dev/null -w '%{redirect_url}' -H @- \
  "https://api.github.com/repos/$(gh repo view --json nameWithOwner --jq .nameWithOwner)/actions/artifacts/$artifact/zip" \
  <<<"Authorization: Bearer $(gh auth token)")
scp -q -F "$dir/ssh" scripts/runtime-machine.sh machine:
"${ssh[@]}" "BACKEND=$what bash -euo pipefail -s" <<REMOTE
url=$(printf '%q' "$url")
$(cat <<'SETUP'
# The local disk: the artifacts on one part, Hutch's data on the other.
disk=$(lsblk -dnpo NAME,MODEL | awk '/Direct Disk/{print $1; exit}')
[[ -n $disk ]]
printf 'size=16G\n,\n' | sudo sfdisk -q "$disk"
sudo udevadm settle
sudo mkfs.ext4 -q "${disk}p1"; sudo mkfs.xfs -q -f -m reflink=1 "${disk}p2"
sudo mkdir -p /mnt/work /var/lib/hutch
sudo mount "${disk}p1" /mnt/work; sudo mount "${disk}p2" /var/lib/hutch
sudo chown "$USER" /mnt/work
cd /mnt/work
mkdir -p dist/runtime scripts
mv ~/runtime-machine.sh scripts/
curl -fsS "$url" -o files.zip
python3 -m zipfile -e files.zip dist/runtime
rm files.zip
cat >env <<ENV
export GITHUB_ACTIONS=true HUTCH_MACHINE=hutch-ci HUTCH_TEST_DISPOSABLE=1 HUTCH_TEST_BACKEND=$BACKEND HUTCH_TEST_FILES=/mnt/work/dist/runtime
ENV
GITHUB_ACTIONS=true RUNNER_ENVIRONMENT=github-hosted RUNNER_TEMP=/mnt/work HUTCH_TEST_BACKEND=$BACKEND bash scripts/runtime-machine.sh
SETUP
)
REMOTE
say "$name is ready: scripts/test-machine.sh $name test <pattern>, or ssh -F $dir/ssh machine"
