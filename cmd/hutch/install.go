package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/huh"
	"github.com/hashicorp/yamux"
	"github.com/klauspost/compress/zstd"
	"github.com/spf13/cobra"
	"golang.org/x/crypto/ssh"
	"golang.org/x/term"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/client"
	"github.com/mouizahmed/hutch/internal/config"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/release"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/version"
)

const fcVersion = "v1.17.0"

var fcSHA256 = map[string]string{
	"x86_64":  "06094a1108ae9e82aa4c23a775aa92758f53f1175d422270d9d6162cb9ade558",
	"aarch64": "e351ebe4f7a16b5873bbd51005d2e6767103cff4d5ebc829df2d3f95a93e2256",
}

// gVisor runs every image build step, and gVisor boxes on machines without KVM.
const gvisorVersion = "20261012.0"

var gvisorSHA256 = map[string]string{
	"x86_64":  "21c1f60222826204e57eda551efc68fcdfd94a3ba2ef3e01d2a43d8bc4429e51",
	"aarch64": "bc76435fe7ca56f918d9a61aa27013989fee26d5731ee0ed82b99bb1241faa20",
}

const buildkitVersion = "v0.35.2"

var buildkitSHA256 = map[string]string{
	"x86_64":  "4c4f173e211d644cc02b04f6af5701d570888edcc28509e2b2835fa1cff49b67",
	"aarch64": "57def7822b3159b49843bcce41adde80f5622d0f28352acd5779a082b6ab9eb1",
}

const hutchdUnit = `[Unit]
Description=Hutch
After=network-online.target
Wants=network-online.target
RequiresMountsFor=/var/lib/hutch

[Service]
ExecStart=/usr/local/bin/hutchd run
Restart=always
RestartSec=2
KillMode=process
# A stop waits up to 5 minutes for running operations, then 30 seconds for those
# it cancels to unwind (hutchd's Drain).
TimeoutStopSec=6min

[Install]
WantedBy=multi-user.target
`

// It waits two minutes, as on a busy disk.
const restartHutchd = `sudo systemctl restart hutchd
restarts() { systemctl show -p NRestarts --value hutchd; }
n=$(restarts); end=$((SECONDS+120))
while [ $SECONDS -lt $end ] && [ "$(restarts)" = "$n" ]; do
  [ -S /run/hutch/api.sock ] && exit 0
  sleep 0.2
done
echo 'hutchd did not start:'; sudo journalctl -u hutchd -n 20 --no-pager; exit 1`

type remote struct{ host string }

func (r remote) cmd(script string) *exec.Cmd {
	return r.cmdWith(context.Background(), script)
}

func (r remote) cmdWith(ctx context.Context, script string, sshArgs ...string) *exec.Cmd {
	args := append([]string{"-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=accept-new"}, sshArgs...)
	args = append(args, r.host, "bash -c "+shellQuote("set -euo pipefail; "+script))
	return exec.CommandContext(ctx, "ssh", args...)
}

func (r remote) run(script string) error {
	c := r.cmd(script)
	var out bytes.Buffer
	c.Stdout, c.Stderr = &out, &out
	if err := c.Run(); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(out.String()))
	}
	return nil
}

func (r remote) upload(local, dst string, mode os.FileMode) error {
	f, err := os.Open(local)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	pr, pw := io.Pipe()
	defer pr.Close() // Unblock the compressor if SSH exits before reading stdin.
	go func() {
		enc, err := zstd.NewWriter(pw, zstd.WithEncoderLevel(zstd.SpeedFastest))
		if err != nil {
			pw.CloseWithError(err)
			return
		}
		_, err = io.Copy(enc, f)
		if cerr := enc.Close(); err == nil {
			err = cerr
		}
		pw.CloseWithError(err)
	}()
	// A unique file on the destination filesystem keeps interrupted and concurrent
	// transfers separate. Verify the complete payload before atomic replacement.
	// These are Linux machine paths, including when this CLI runs on Windows.
	c := r.cmd(fmt.Sprintf(`sudo mkdir -p %s
tmp=$(sudo mktemp %s)
trap 'sudo rm -- "$tmp" 2>/dev/null || true' EXIT
zstd -dcq | sudo dd of="$tmp" bs=1M conv=sparse status=none
if ! printf '%%s  %%s\n' %s "$tmp" | sudo sha256sum -c --status; then
  echo 'received file failed checksum verification' >&2; exit 1
fi
sudo chmod %o "$tmp"
sudo mv -T -- "$tmp" %s`,
		shellQuote(path.Dir(dst)), shellQuote(path.Join(path.Dir(dst), ".hutch-upload.XXXXXXXX")),
		shellQuote(hex.EncodeToString(h.Sum(nil))), mode, shellQuote(dst)))
	var out bytes.Buffer
	c.Stdin, c.Stdout, c.Stderr = pr, &out, &out
	if err := c.Run(); err != nil {
		return fmt.Errorf("upload %s: %w: %s", filepath.Base(local), err, strings.TrimSpace(out.String()))
	}
	return nil
}

const probeScript = `
echo "user=$(id -un)"
if [ "$(id -u)" = 0 ]; then echo sudo=root; elif sudo -n true 2>/dev/null; then echo sudo=yes; else echo sudo=no; fi
echo "arch=$(uname -m)"
echo "kernel=$(uname -r)"
if [ -c /dev/kvm ]; then echo kvm=yes; fi
if command -v apt-get >/dev/null; then echo apt=yes; fi
if command -v mkfs.xfs >/dev/null && command -v zstd >/dev/null && command -v curl >/dev/null && command -v git >/dev/null; then echo tools=yes; fi
echo "mem_kb=$(awk '/MemTotal/{print $2}' /proc/meminfo)"
echo "cpus=$(nproc)"
echo "root_free_kb=$(df -Pk / | awk 'NR==2{print $4}')"
echo "hutch_fs=$(findmnt -n -o FSTYPE /var/lib/hutch 2>/dev/null || true)"
lsblk -nrpbo NAME,TYPE,FSTYPE,SIZE,PKNAME,RM,TRAN,MODEL 2>/dev/null | sed 's/^/blk=/' || true
# Cloud VMs' temporary disks, erased when the VM stops: Azure's resource disk, GCP's local SSDs.
for l in /dev/disk/azure/resource* /dev/disk/by-id/google-local-*; do [ -e "$l" ] && echo "eph=$(readlink -f "$l")"; done
echo "hutchd=$(hutchd version 2>/dev/null | awk '{print $2}' || true)"
# An interrupted upload can leave a different binary on disk. Query the running
# executable directly, even if its API protocol is newer than this client.
daemon_pid=$(systemctl show hutchd -p MainPID --value 2>/dev/null || true)
case "$daemon_pid" in
  ''|0|*[!0-9]*) ;;
  *) echo "hutchd_running=$(sudo -n /proc/"$daemon_pid"/exe version 2>/dev/null | awk '{print $2}' || true)" ;;
esac
if sudo -n test -f /var/lib/hutch/images/base/image.json; then echo base=yes; fi
for f in kernel/vmlinux layer/hutch-guest layer/terminfo.tar; do echo "sum_$(basename $f)=$(sudo -n sha256sum /var/lib/hutch/$f 2>/dev/null | cut -c1-64)"; done
if [ -n "$(sudo -n ls /var/lib/hutch/state/hutch.db 2>/dev/null)" ]; then echo state=yes; fi
if [ -n "$(sudo -n ls /var/lib/hutch/link/lead 2>/dev/null)" ]; then echo worker=yes; fi
if sudo -n test -e /var/lib/hutch/no-boxes; then echo noboxes=yes; fi
echo "boxes=$(sudo -n ls /var/lib/hutch/boxes 2>/dev/null | tr '\n' ' ')"
# The link CAs the machine knows, as enrollment tokens name them (sha256 of the
# DER bytes): the one it trusts as a worker, and those of lead state it keeps aside.
cas=""
for f in $(sudo -n sh -c 'ls /var/lib/hutch/link/ca.pem /var/lib/hutch/state/*/ca.pem' 2>/dev/null); do
  cas="$cas $( { sudo -n sed '/-----/d' "$f" | base64 -d | sha256sum | cut -c1-64; } 2>/dev/null || true)"
done
echo "link_ca=$cas"
`

type probe struct {
	values    map[string]string
	blocks    []string
	ephemeral []string // devices the cloud's temporary-disk links point at
}

func (p probe) get(k string) string { return p.values[k] }

func (p probe) kb(k string) int64 {
	n, _ := strconv.ParseInt(p.values[k], 10, 64)
	return n
}

func (r remote) probe() (probe, error) {
	c := r.cmd(probeScript)
	var stderr bytes.Buffer
	c.Stderr = &stderr
	out, err := c.Output()
	if err != nil {
		return probe{}, fmt.Errorf("ssh %s: %w: %s", r.host, err, strings.TrimSpace(stderr.String()))
	}
	p := probe{values: map[string]string{}}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		k, v, _ := strings.Cut(sc.Text(), "=")
		switch k {
		case "blk":
			p.blocks = append(p.blocks, v)
		case "eph":
			p.ephemeral = append(p.ephemeral, v)
		default:
			p.values[k] = v
		}
	}
	return p, nil
}

// The same floor as an image file on /.
const minBlankDisk = 20 << 30

// A whole disk with no filesystem and no partitions.
type blankDisk struct {
	name string
	size int64
	// ephemeral: a cloud VM's temporary disk (Azure's resource or NVMe direct
	// disk, AWS instance store, GCP local SSD), erased when the VM stops.
	ephemeral bool
}

func (d blankDisk) gb() string { return fmt.Sprintf("%d GB", d.size>>30) }

// ephemeralModels are the lsblk MODELs of cloud VMs' temporary disks.
var ephemeralModels = []string{
	"Microsoft NVMe Direct Disk", // Azure's local NVMe (the "d" in alds)
	"Amazon EC2 NVMe Instance Storage",
	"EphemeralDisk", // GCP local SSD over SCSI
}

// blankDisks are whole disks with no filesystem and no partitions, leaving out
// removable ones, floppies, zram and any under minBlankDisk. Each line of
// p.blocks is lsblk -nrpbo NAME,TYPE,FSTYPE,SIZE,PKNAME,RM,TRAN,MODEL.
func (p probe) blankDisks() []blankDisk {
	parentOf, isParent := map[string]string{}, map[string]bool{}
	var rows [][]string
	for _, b := range p.blocks {
		f := strings.SplitN(b, " ", 8)
		if len(f) < 8 {
			continue
		}
		f[7] = strings.TrimSpace(strings.ReplaceAll(f[7], `\x20`, " "))
		if f[4] != "" {
			parentOf[f[0]], isParent[f[4]] = f[4], true
		}
		rows = append(rows, f)
	}
	eph := map[string]bool{}
	for _, e := range p.ephemeral {
		eph[e] = true
		if parent := parentOf[e]; parent != "" {
			eph[parent] = true
		}
	}
	var out []blankDisk
	for _, f := range rows {
		name, base := f[0], filepath.Base(f[0])
		if f[1] != "disk" || f[2] != "" || isParent[name] ||
			f[5] == "1" || strings.HasPrefix(base, "fd") || strings.HasPrefix(base, "zram") {
			continue
		}
		size, _ := strconv.ParseInt(f[3], 10, 64)
		if size < minBlankDisk {
			continue
		}
		d := blankDisk{name: name, size: size, ephemeral: eph[name]}
		model := f[7]
		if model == "nvme_card" { // GCP local NVMe SSD; persistent disks are nvme_card-pd
			d.ephemeral = true
		}
		for _, m := range ephemeralModels {
			if strings.HasPrefix(model, m) {
				d.ephemeral = true
			}
		}
		out = append(out, d)
	}
	return out
}

func check(ok bool, name, detail, fix string, fatal bool) error {
	mark := "✓"
	if !ok {
		mark = "!"
		if fatal {
			mark = "✗"
		}
	}
	line := "  " + mark + " " + name
	if detail != "" {
		line += ": " + detail
	}
	fmt.Println(line)
	if !ok && fix != "" {
		fmt.Println("      fix: " + fix)
	}
	if !ok && fatal {
		return fmt.Errorf("%s: %s", name, fix)
	}
	return nil
}

func kernelAtLeast(release string, major, minor int) bool {
	parts := strings.SplitN(release, ".", 3)
	if len(parts) < 2 {
		return false
	}
	ma, _ := strconv.Atoi(parts[0])
	mi, _ := strconv.Atoi(strings.TrimLeftFunc(parts[1], func(r rune) bool { return r < '0' || r > '9' }))
	return ma > major || (ma == major && mi >= minor)
}

func checkMachine(p probe) error {
	fmt.Println("\nMachine")
	if err := check(p.get("sudo") != "no", "sudo", p.get("user"), "connect as root, or give "+p.get("user")+" passwordless sudo", true); err != nil {
		return err
	}
	arch := p.get("arch")
	if err := check(arch == "x86_64", "architecture", arch, "Hutch machines currently need x86_64; arm64 CLI clients can connect to an x86_64 machine", true); err != nil {
		return err
	}
	if p.get("noboxes") == "yes" {
		fmt.Println("  · boxes: none; it only coordinates (machine.run_boxes = false), so KVM, kernel 6.1, XFS and the box runtimes aren't needed")
		if p.get("apt") != "yes" && p.get("tools") != "yes" {
			return check(false, "packages", "no apt-get", "install git, zstd and curl, then run setup again", true)
		}
		return nil
	}
	if p.get("kvm") == "yes" {
		check(true, "/dev/kvm", "boxes are Firecracker VMs", "", false)
	} else {
		fmt.Println("  · /dev/kvm: none, so boxes are gVisor sandboxes: builds run about 1.5× slower than in a VM, and isolation is gVisor's rather than a VM's")
	}
	if err := check(kernelAtLeast(p.get("kernel"), 6, 1), "kernel", p.get("kernel"), "Linux 6.1 or later", true); err != nil {
		return err
	}
	if p.get("apt") != "yes" && p.get("tools") != "yes" {
		return check(false, "packages", "no apt-get", "install xfsprogs, git, zstd and curl, then run setup again", true)
	}
	mem := p.kb("mem_kb") >> 20
	check(mem >= 8, "memory", fmt.Sprintf("%d GB", mem), "8 GB or more leaves room for a few boxes", false)
	check(p.kb("cpus") >= 2, "CPUs", p.get("cpus"), "2 or more", false)
	return nil
}

type storagePlan struct {
	disk      string // format this blank disk
	imageSize int64  // or make an image file of this many GB
}

func planStorage(p probe, disk string, imageGB int64, yes bool) (storagePlan, error) {
	fmt.Println("\nStorage")
	if fs := p.get("hutch_fs"); fs != "" {
		return storagePlan{}, check(fs == "xfs", "/var/lib/hutch", fs, "/var/lib/hutch must be XFS with reflink; unmount it, then run setup again", true)
	}
	blank := p.blankDisks()
	if disk == "" {
		var lasting []blankDisk
		for _, d := range blank {
			if d.ephemeral {
				fmt.Printf("  %s (%s) is the VM's temporary disk, erased when it stops: not used (--disk %s uses it anyway).\n", d.name, d.gb(), d.name)
			} else {
				lasting = append(lasting, d)
			}
		}
		if len(lasting) == 1 {
			disk = lasting[0].name
		}
	}
	if disk != "" {
		i := slices.IndexFunc(blank, func(d blankDisk) bool { return d.name == disk })
		if i < 0 {
			return storagePlan{}, fmt.Errorf("%s isn't a blank disk of %d GB or more on the machine", disk, minBlankDisk>>30)
		}
		d := blank[i]
		fmt.Printf("  %s (%s) is blank: it becomes /var/lib/hutch, formatted as XFS with reflink.\n", disk, d.gb())
		if d.ephemeral {
			// --yes doesn't cover this: every box on the machine is lost when the VM stops.
			fmt.Printf("  ! %s is the VM's temporary disk: the cloud erases it when the VM stops, is resized or moves host.\n", disk)
			fmt.Println("    Every box on the machine goes with it; only boxes already in the bucket survive.")
			if !term.IsTerminal(int(os.Stdin.Fd())) || !confirm("Put /var/lib/hutch on "+disk+" anyway?") {
				return storagePlan{}, errors.New("cancelled; choose another disk with --disk, or none with --disk none (confirm a temporary disk on a terminal; --yes doesn't)")
			}
		} else if !yes && !confirm("Format "+disk+"?") {
			return storagePlan{}, errors.New("cancelled; choose another disk with --disk, or none with --disk none")
		}
		return storagePlan{disk: disk}, nil
	}
	free := p.kb("root_free_kb") >> 20
	if imageGB == 0 {
		imageGB = free * 8 / 10
	}
	if imageGB < 20 {
		return storagePlan{}, check(false, "disk", fmt.Sprintf("%d GB free", free), "Hutch needs at least 20 GB for /var/lib/hutch: free some space, or attach a blank disk", true)
	}
	fmt.Printf("  No blank disk: /var/lib/hutch becomes an XFS image file of %d GB on / (%d GB free).\n", imageGB, free)
	if !yes && !confirm("Create it?") {
		return storagePlan{}, errors.New("cancelled; set its size with --image-size, or attach a blank disk")
	}
	return storagePlan{imageSize: imageGB}, nil
}

type artifacts struct {
	hutchd, guest, kernel, terminfo string
	downloadDir                     string
}

func (a artifacts) close() {
	if a.downloadDir != "" {
		os.RemoveAll(a.downloadDir)
	}
}

func findArtifacts(ctx context.Context, arch, hutchd, images string) (artifacts, error) {
	goarch := map[string]string{"x86_64": "amd64"}[arch]
	if goarch == "" {
		return artifacts{}, fmt.Errorf("unsupported machine architecture %q", arch)
	}
	explicit := hutchd != "" || images != ""
	if !explicit && release.IsVersion(version.String()) {
		fmt.Printf("Downloading machine files for Hutch %s (%s)...\n", version.String(), goarch)
		dir, err := release.NewClient().Machine(ctx, version.String(), goarch)
		if err != nil {
			return artifacts{}, fmt.Errorf("machine release: %w", err)
		}
		return artifacts{hutchd: filepath.Join(dir, "hutchd"), guest: filepath.Join(dir, "hutch-guest"),
			kernel: filepath.Join(dir, "vmlinux-"+arch), terminfo: filepath.Join(dir, "terminfo.tar"), downloadDir: dir}, nil
	}
	exe, err := selfPath()
	if err != nil {
		return artifacts{}, err
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	dir := filepath.Dir(exe)
	named := hutchd != ""
	if hutchd == "" {
		hutchd = filepath.Join(dir, "linux-"+goarch, "hutchd")
	}
	if images == "" {
		images = filepath.Join(dir, "..", "dist", "images")
	}
	a := artifacts{hutchd: hutchd, guest: filepath.Join(filepath.Dir(hutchd), "hutch-guest"), kernel: filepath.Join(images, "vmlinux-"+arch),
		terminfo: filepath.Join(images, "terminfo.tar")}
	for _, f := range []string{a.hutchd, a.guest, a.kernel, a.terminfo} {
		if _, err := os.Stat(f); err != nil {
			return a, fmt.Errorf("%s: build it with make linux images, or pass --hutchd and --images", f)
		}
	}
	// The binaries found next to this CLI, not ones named with --hutchd.
	if !named {
		for _, f := range []string{a.hutchd, a.guest} {
			if err := sameCommit(f); err != nil {
				return a, err
			}
		}
	}
	return a, nil
}

// A stale make linux would install an older hutchd than this CLI checked the machine against.
func sameCommit(path string) error {
	revision := func(settings []debug.BuildSetting) string {
		for _, s := range settings {
			if s.Key == "vcs.revision" {
				return s.Value
			}
		}
		return ""
	}
	self, ok := debug.ReadBuildInfo()
	bi, err := buildinfo.ReadFile(path)
	if !ok || err != nil {
		return nil
	}
	if mine, theirs := revision(self.Settings), revision(bi.Settings); mine != "" && theirs != "" && mine != theirs {
		return fmt.Errorf("%s was built from commit %.7s and this hutch from %.7s: run make linux (or pass --hutchd)", path, theirs, mine)
	}
	return nil
}

func step(done, doing string, err error) error {
	if err != nil {
		return fmt.Errorf("%s failed: %w", doing, err)
	}
	fmt.Println("  ✓ " + done)
	return nil
}

func install(r remote, p probe, a artifacts, st storagePlan, start bool) error {
	arch := p.get("arch")
	fmt.Println("\nInstalling")
	if p.get("apt") == "yes" {
		if err := step("packages: xfsprogs, git, zstd, curl", "installing xfsprogs, git, zstd and curl", r.run("sudo DEBIAN_FRONTEND=noninteractive apt-get update -qq && sudo DEBIAN_FRONTEND=noninteractive apt-get install -y -qq xfsprogs git zstd curl ca-certificates >/dev/null")); err != nil {
			return err
		}
	}
	fstab := func(src, opts string) string {
		return fmt.Sprintf("sudo mkdir -p /var/lib/hutch && { grep -q ' /var/lib/hutch ' /etc/fstab || echo %s | sudo tee -a /etc/fstab >/dev/null; } && sudo mount /var/lib/hutch",
			shellQuote(src+" /var/lib/hutch xfs "+opts+" 0 2"))
	}
	switch {
	case st.disk != "":
		if err := step("formatted "+st.disk+" as XFS, mounted at /var/lib/hutch", "formatting "+st.disk+" as XFS and mounting it at /var/lib/hutch", r.run(
			fmt.Sprintf("sudo mkfs.xfs -q -L hutch -m reflink=1 %s && ", shellQuote(st.disk))+fstab("LABEL=hutch", "defaults,nofail"))); err != nil {
			return err
		}
	case st.imageSize > 0:
		if err := step(fmt.Sprintf("created /var/lib/hutch.img (%d GB, XFS), mounted at /var/lib/hutch", st.imageSize), "creating /var/lib/hutch.img and mounting it at /var/lib/hutch", r.run(
			fmt.Sprintf("sudo install -m 600 /dev/null /var/lib/hutch.img && sudo truncate -s %dG /var/lib/hutch.img && sudo mkfs.xfs -q -m reflink=1 /var/lib/hutch.img && ", st.imageSize)+fstab("/var/lib/hutch.img", "loop,nofail"))); err != nil {
			return err
		}
	}
	noBoxes := p.get("noboxes") == "yes"
	if noBoxes {
		if err := step("/var/lib/hutch, marked to run no boxes", "marking /var/lib/hutch to run no boxes", r.run("sudo mkdir -p /var/lib/hutch && sudo touch /var/lib/hutch/no-boxes")); err != nil {
			return err
		}
	} else if err := r.run("sudo xfs_info /var/lib/hutch | grep -q reflink=1"); err != nil {
		return check(false, "/var/lib/hutch", "XFS without reflink", "reformat it with mkfs.xfs -m reflink=1", true)
	}
	fc := "/var/lib/hutch/firecracker/" + fcVersion
	tgz := fmt.Sprintf("firecracker-%s-%s.tgz", fcVersion, arch)
	if p.get("kvm") == "yes" && !noBoxes {
		if err := step("Firecracker "+fcVersion, "installing Firecracker "+fcVersion, r.run(fmt.Sprintf(`
if ! sudo test -x %[1]s/firecracker; then
  t=$(mktemp -d); trap 'rm -rf "$t"' EXIT
  curl -fsSL --retry 5 --retry-all-errors -o "$t/fc.tgz" https://github.com/firecracker-microvm/firecracker/releases/download/%[2]s/%[3]s
  echo "%[4]s  $t/fc.tgz" | sha256sum -c --quiet
  tar -C "$t" -xzf "$t/fc.tgz"
  sudo mkdir -p %[1]s
  sudo install -m 755 "$t/release-%[2]s-%[5]s/firecracker-%[2]s-%[5]s" %[1]s/firecracker
  sudo install -m 755 "$t/release-%[2]s-%[5]s/jailer-%[2]s-%[5]s" %[1]s/jailer
fi`, fc, fcVersion, tgz, fcSHA256[arch], arch))); err != nil {
			return err
		}
	}
	if !noBoxes {
		gv := "/var/lib/hutch/gvisor/" + gvisorVersion
		if err := step("gVisor "+gvisorVersion, "installing gVisor "+gvisorVersion, r.run(fmt.Sprintf(`
if ! sudo test -x %[1]s/runsc; then
  t=$(mktemp -d); trap 'rm -rf "$t"' EXIT
  curl -fsSL --retry 5 --retry-all-errors -o "$t/gvisor.tar.zstd" https://storage.googleapis.com/gvisor/releases/release/%[2]s/%[3]s/gvisor.tar.zstd
  echo "%[4]s  $t/gvisor.tar.zstd" | sha256sum -c --quiet
  sudo mkdir -p %[1]s.new && sudo tar -C %[1]s.new --zstd -xf "$t/gvisor.tar.zstd" && sudo mv %[1]s.new %[1]s
fi`, gv, gvisorVersion, arch, gvisorSHA256[arch]))); err != nil {
			return err
		}
		bk := "/var/lib/hutch/buildkit/" + buildkitVersion
		goarch := map[string]string{"x86_64": "amd64", "aarch64": "arm64"}[arch]
		if err := step("BuildKit "+buildkitVersion, "installing BuildKit "+buildkitVersion, r.run(fmt.Sprintf(`
if ! sudo test -x %[1]s/bin/buildkitd; then
  t=$(mktemp -d); trap 'rm -rf "$t"' EXIT
  curl -fsSL --retry 5 --retry-all-errors -o "$t/bk.tgz" https://github.com/moby/buildkit/releases/download/%[2]s/buildkit-%[2]s.linux-%[3]s.tar.gz
  echo "%[4]s  $t/bk.tgz" | sha256sum -c --quiet
  sudo mkdir -p %[1]s.new && sudo tar -C %[1]s.new -xzf "$t/bk.tgz" && sudo mv %[1]s.new %[1]s
fi`, bk, buildkitVersion, goarch, buildkitSHA256[arch]))); err != nil {
			return err
		}
	}
	if err := step("hutchd", "uploading hutchd", r.upload(a.hutchd, "/usr/local/bin/hutchd", 0o755)); err != nil {
		return err
	}
	if !noBoxes {
		files := []struct{ local, path string }{
			{a.guest, "/var/lib/hutch/layer/hutch-guest"},
			{a.terminfo, "/var/lib/hutch/layer/terminfo.tar"},
		}
		if p.get("kvm") == "yes" {
			files = append(files, struct{ local, path string }{a.kernel, "/var/lib/hutch/kernel/vmlinux"})
		}
		guestChanged := false
		for _, f := range files {
			sum, err := fileSHA256(f.local)
			if err != nil {
				return err
			}
			if p.get("sum_"+filepath.Base(f.path)) == sum {
				continue
			}
			if err := r.upload(f.local, f.path, 0o755); err != nil {
				return err
			}
			guestChanged = guestChanged || filepath.Base(f.path) == "hutch-guest"
		}
		if err := r.cmd("sudo rm -f /var/lib/hutch/layer/tmux-x86_64").Run(); err != nil {
			return err
		}
		fmt.Println("  ✓ Hutch's image layer" + map[bool]string{true: " and the guest kernel"}[p.get("kvm") == "yes"])
		if p.get("base") != "yes" || guestChanged {
			fmt.Println("  … the default image (several minutes if the machine has to build it)")
			var out bytes.Buffer
			c := r.cmd("sudo hutchd image build base")
			c.Stdout, c.Stderr = &out, &out
			if err := c.Run(); err != nil {
				return fmt.Errorf("default image: %w\n%s", err, lastLines(out.String(), 30))
			}
			for line := range strings.Lines(out.String()) {
				if strings.HasPrefix(line, api.DefaultImageNotPulled) {
					fmt.Print("  · " + line)
				}
			}
			fmt.Println("  ✓ default image")
		}
	}
	if err := step("group hutch, with "+p.get("user")+" in it", "adding "+p.get("user")+" to group hutch", r.run(`sudo groupadd -f hutch && sudo usermod -aG hutch "$(id -un)"`)); err != nil {
		return err
	}
	unit := "sudo tee /etc/systemd/system/hutchd.service >/dev/null <<'UNIT'\n" + hutchdUnit + "UNIT\nsudo systemctl daemon-reload && sudo systemctl enable -q hutchd"
	if start {
		if p.get("state") == "yes" || p.get("worker") == "yes" {
			// The uploaded binary understands the current checkpoint operation,
			// even when the old daemon predates it. Per-box file locks coordinate
			// this with that daemon's own checkpoints. Failure leaves it running.
			if err := step("checkpointed running boxes", "checkpointing running boxes", r.run("sudo /usr/local/bin/hutchd box checkpoint --running")); err != nil {
				return err
			}
		}
		unit += "\n" + restartHutchd
	}
	return step("hutchd service", "installing the hutchd service", r.run(unit))
}

type installFlags struct {
	yes          bool
	disk, hutchd string
	images       string
	imageSize    int64
	noBucket     bool
	force        bool
	noBoxes      bool
}

func (f *installFlags) register(c *cobra.Command, setup bool) {
	c.Flags().BoolVar(&f.yes, "yes", false, "take every recommended answer without asking")
	c.Flags().StringVar(&f.disk, "disk", "", "blank disk to format for /var/lib/hutch (default: the only blank disk that isn't a cloud VM's temporary disk; none: an image file)")
	c.Flags().Int64Var(&f.imageSize, "image-size", 0, "size in GB of /var/lib/hutch.img when there's no blank disk (default: 80% of free space)")
	c.Flags().StringVar(&f.hutchd, "hutchd", "", "local hutchd binary for the machine (default: download the matching release, or use build output)")
	c.Flags().StringVar(&f.images, "images", "", "local directory with vmlinux-<arch> and terminfo.tar")
	c.Flags().BoolVar(&f.force, "force", false, "install even when the machine runs this or a newer hutchd")
	if setup {
		c.Flags().BoolVar(&f.noBucket, "no-bucket", false, "no bucket for now (add one later with hutch machine bucket)")
		c.Flags().BoolVar(&f.noBoxes, "no-boxes", false, "a machine that only coordinates (machine.run_boxes = false): no KVM, XFS, or box runtimes needed")
	}
}

func prepare(ctx context.Context, host string, f installFlags) (remote, probe, artifacts, storagePlan, error) {
	r := remote{host}
	fmt.Printf("Connecting to %s...\n", host)
	p, err := r.probe()
	if err != nil {
		return r, p, artifacts{}, storagePlan{}, fmt.Errorf("%w\n  fix: make ssh %s work without a password prompt (a key in ~/.ssh, or a Host entry in ~/.ssh/config)", err, host)
	}
	if err := checkDowngrade(p, f.force); err != nil {
		return r, p, artifacts{}, storagePlan{}, err
	}
	if f.noBoxes {
		if p.get("noboxes") != "yes" && (p.get("state") == "yes" || p.get("worker") == "yes" || strings.TrimSpace(p.get("boxes")) != "") {
			return r, p, artifacts{}, storagePlan{}, fmt.Errorf("%s already runs boxes or belongs to a Hutch setup; --no-boxes is for a new machine (hutch config set --on <it> machine.run_boxes false stops new boxes there)", host)
		}
		p.values["noboxes"] = "yes"
	}
	if err := checkMachine(p); err != nil {
		return r, p, artifacts{}, storagePlan{}, err
	}
	a, err := findArtifacts(ctx, p.get("arch"), f.hutchd, f.images)
	if err != nil {
		return r, p, a, storagePlan{}, err
	}
	if p.get("noboxes") == "yes" {
		return r, p, a, storagePlan{}, nil
	}
	disk := f.disk
	if disk == "none" {
		p.blocks, disk = nil, ""
	}
	st, err := planStorage(p, disk, f.imageSize, f.yes)
	if err != nil {
		a.close()
	}
	return r, p, a, st, err
}

func setupCommand() *cobra.Command {
	var f installFlags
	c := &cobra.Command{
		Use:   "setup <ssh-host>",
		Short: "Set up your machine: hutchd, checks, and an optional bucket",
		Long: `Set up a machine you reach over SSH to run your boxes. It checks the machine,
installs what's missing (packages, Firecracker, gVisor, BuildKit, hutchd as a
service, the default image),
makes it your machine, offers a bucket, and ends with
hutch doctor. Run it again to update hutchd; boxes and state are kept.`,
		GroupID: "setup",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			host := args[0]
			r, p, a, st, err := prepare(cmd.Context(), host, f)
			if err != nil {
				return err
			}
			defer a.close()
			if err := install(r, p, a, st, true); err != nil {
				return err
			}
			if name := machineName(host); name != "" {
				// Named as you reach it, unless it was added as a worker with a name.
				if err := r.run(fmt.Sprintf(`f=/var/lib/hutch/state/name
sudo test -e /var/lib/hutch/state/worker-link/name && exit 0
[ "$(sudo cat $f 2>/dev/null)" = %[1]s ] && exit 0
printf %%s %[1]s | sudo tee $f >/dev/null
%[2]s`, shellQuote(name), restartHutchd)); err != nil {
					return fmt.Errorf("naming the machine %s: %w", name, err)
				}
			}
			if err := setUserMachine(host); err != nil {
				return err
			}
			fmt.Printf("  ✓ machine = %q in %s\n", host, config.UserPath())
			sess, err := connectTargetFresh(host)
			if err != nil {
				return err
			}
			defer sess.Close()
			interactive := term.IsTerminal(int(os.Stdin.Fd())) && !f.yes
			if p.get("state") != "yes" && !f.noBucket && interactive {
				if err := offerBucket(cmd, sess); err != nil {
					return err
				}
			}
			d := doctorCommandFor(host, true)
			d.SetContext(cmd.Context())
			return d.RunE(d, nil)
		},
	}
	f.register(c, true)
	return c
}

func offerBucket(cmd *cobra.Command, sess *yamux.Session) error {
	add := true
	err := huh.NewForm(huh.NewGroup(huh.NewSelect[bool]().
		Title("Keep backups of this machine and its boxes in a bucket?").
		Description("Without one, losing this machine loses its boxes, and you can't move them to a new machine.").
		Options(huh.NewOption("Add a bucket (recommended)", true), huh.NewOption("No bucket for now (add one later with hutch machine bucket)", false)).
		Value(&add))).Run()
	if err != nil || !add {
		return err
	}
	cfg, pass, err := bucketForm(bucket.Config{}, true)
	if err != nil {
		return err
	}
	fmt.Println("Checking the bucket and writing the first backup...")
	if err := v1Do(cmd.Context(), sess, http.MethodPut, "/v1/bucket", api.BucketSetParams{Bucket: cfg, Passphrase: pass}, nil); err != nil {
		return err
	}
	fmt.Printf("  ✓ bucket %s: everything durable goes there, encrypted\n    %s\n", cfg.Name, uploadingNote)
	if err := saveRecovery(cfg, pass); err != nil {
		return err
	}
	fmt.Printf("  ✓ its details, sealed with your passphrase, in %s (restoring asks only for the passphrase)\n", recoveryPath())
	return nil
}

// checkDowngrade refuses to install this hutchd over a newer one: its state may
// be newer than this version reads.
func checkDowngrade(p probe, force bool) error {
	for _, machine := range []string{p.get("hutchd"), p.get("hutchd_running")} {
		if !force && version.Older(version.String(), machine) {
			return fmt.Errorf("the machine has hutchd %s, newer than this hutch (%s): upgrade hutch on this computer, or pass --force", machine, version.String())
		}
	}
	return nil
}

func upgradeCommand() *cobra.Command {
	var f installFlags
	c := &cobra.Command{
		Use:   "upgrade",
		Short: "Install this version of hutchd on the lead, then on every other machine, and restart them",
		Long: `Install this version of hutchd on the lead, then on every other machine, and
restart them. Running boxes are checkpointed first and keep running; each
worker reconnects within seconds. A worker that can't be reached over SSH is
skipped and named. Before it restarts a machine it waits for the operations
running (moves, resizes, template builds), and says which; Ctrl-C stops
waiting and restarts nothing. It lists the commands a lead restart will end
and asks before proceeding. Terminals and agents carry on.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			host := machineTarget()
			if host == "" {
				return errors.New("no machine set: hutch setup <ssh-host>")
			}
			if err := waitForIdleLead(cmd.Context(), host); err != nil {
				return err
			}
			if err := upgradeHost(cmd, host, f, "", true); err != nil {
				return err
			}
			// The lead has raised the bucket's format: workers follow without
			// being asked again.
			f.yes = true
			sess, err := connectTarget(host)
			if err != nil {
				return err
			}
			defer sess.Close()
			ws, err := listWorkers(cmd.Context(), sess)
			if err != nil {
				return err
			}
			var skipped []string
			for _, w := range ws {
				if w.Gone || w.Lead {
					continue
				}
				target := sshTarget(w)
				fmt.Printf("\n%s (%s)\n", w.Name, target)
				// A worker refuses the CLI while its lead is up: the lead says
				// what it runs.
				running := ""
				if w.Online {
					running = w.Version
				}
				if err := waitForIdleLead(cmd.Context(), host); err != nil {
					return err
				}
				if err := upgradeHost(cmd, target, f, running, false); err != nil {
					fmt.Printf("  ! %v\n", err)
					skipped = append(skipped, w.Name)
					continue
				}
				if err := waitOnline(cmd.Context(), sess, w.ID, version.String()); err != nil {
					fmt.Printf("  ! %v\n", err)
					skipped = append(skipped, w.Name)
				}
			}
			if len(skipped) > 0 {
				return fmt.Errorf("not upgraded: %s (see above; run hutch machine upgrade again once that's fixed)", strings.Join(skipped, ", "))
			}
			return nil
		},
	}
	f.register(c, false)
	return c
}

// upgradeHost installs this hutchd on the machine at host and restarts it.
// running is the hutchd version the lead reports for it, if it's a worker.
func upgradeHost(cmd *cobra.Command, host string, f installFlags, running string, lead bool) error {
	r := remote{host}
	p, err := r.probe()
	if err != nil {
		return err
	}
	have, want := p.get("hutchd"), version.String()
	if err := checkDowngrade(p, f.force); err != nil {
		return err
	}
	if have == want && want != "dev" && !strings.HasSuffix(want, "-dirty") && !f.force {
		// The file may have been uploaded by an interrupted upgrade while
		// the old process is still running. Ask the actual daemon as well.
		if running == "" {
			running, _ = daemonVersion(cmd.Context(), host)
		}
		if running == want {
			fmt.Printf("It already runs hutchd %s.\n", have)
			return nil
		}
	}
	var hasCommands bool
	if lead {
		sess, err := client.Dial(host, client.Socket)
		if err == nil {
			hasCommands, err = printUpgradeCommands(cmd.Context(), sess, cmd.OutOrStdout())
			sess.Close()
		}
		if cmd.Context().Err() != nil {
			return cmd.Context().Err()
		}
		if err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "  ! can't list the commands a lead restart will end: %v\n", err)
		}
	}
	formatChange := raisesFormat(have, want)
	if formatChange && !f.yes {
		fmt.Printf("hutchd %s → %s raises the bucket's format: v0.1 can't read it afterwards, so the machine can't go back to v0.1. Running boxes keep running.\n", have, want)
	}
	if (formatChange || hasCommands) && !f.yes {
		if !confirm("Upgrade?") {
			return errors.New("upgrade called off; nothing changed (--yes skips this question)")
		}
	}
	a, err := findArtifacts(cmd.Context(), p.get("arch"), f.hutchd, f.images)
	if err != nil {
		return err
	}
	defer a.close()
	fmt.Printf("hutchd %s → %s\n", have, want)
	if err := install(r, p, a, storagePlan{}, true); err != nil {
		return err
	}
	fmt.Println("Upgraded.")
	return nil
}

func printUpgradeCommands(ctx context.Context, sess *yamux.Session, w io.Writer) (bool, error) {
	var commands []api.RunningCommand
	if err := v1Do(ctx, sess, http.MethodGet, "/v1/upgrade", nil, &commands); err != nil {
		return false, err
	}
	if len(commands) == 0 {
		return false, nil
	}
	fmt.Fprintln(w, "Restarting the lead will end these commands:")
	box := ""
	for _, c := range commands {
		if c.Box != box {
			box = c.Box
			fmt.Fprintf(w, "  %s\n", box)
		}
		fmt.Fprintf(w, "    %q", c.Executable)
		if c.ID != "" {
			fmt.Fprintf(w, " (detached, %s)", c.ID)
		}
		fmt.Fprintln(w)
	}
	return true, nil
}

// waitForIdleLead waits until the lead at host runs no operation, since
// restarting a machine cuts off what runs on it. A lead that can't be asked has
// nothing to wait for.
func waitForIdleLead(ctx context.Context, host string) error {
	sess, err := client.Dial(host, client.Socket)
	if err != nil {
		return nil
	}
	defer sess.Close()
	err = waitForOperations(ctx, sess)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		fmt.Printf("  ! can't list the running operations: %v\n", err)
	}
	return nil
}

func waitOnline(ctx context.Context, sess *yamux.Session, id, version string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	for {
		if ws, err := listWorkers(ctx, sess); err == nil {
			for _, w := range ws {
				if w.ID == id && w.Online && w.Version == version {
					fmt.Println("  ✓ reconnected to the lead")
					return nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return errors.New("it hasn't reconnected to the lead with the new hutchd: see journalctl -u hutchd there")
		case <-time.After(2 * time.Second):
		}
	}
}

func daemonVersion(ctx context.Context, host string) (string, error) {
	sess, err := client.Dial(host, client.Socket)
	if err != nil {
		return "", err
	}
	defer sess.Close()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var h api.Handshake
	err = rpc.Call(ctx, sess, api.Hello, api.Handshake{Protocol: api.Protocol, Version: version.String()}, &h)
	return h.Version, err
}

func restoreCommand() *cobra.Command {
	var f installFlags
	c := &cobra.Command{
		Use:   "restore <ssh-host>",
		Short: "Set up a new machine from your bucket: its state, then its boxes as you use them",
		Long: `Set up a new machine and restore your old machine's state onto it from the bucket,
with your recovery passphrase. Boxes come back from their newest backups the
first time you use them. Then the new machine is your machine.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			host := args[0]
			r, p, a, st, err := prepare(cmd.Context(), host, f)
			if err != nil {
				return err
			}
			defer a.close()
			if p.get("state") == "yes" {
				return fmt.Errorf("%s already has Hutch state in /var/lib/hutch/state; restore onto a fresh machine", host)
			}
			cfg, pass, err := recoverBucket(cmd.Context())
			if err != nil {
				return err
			}
			if err := install(r, p, a, st, false); err != nil {
				return err
			}
			body, _ := json.Marshal(api.ServerInitParams{Bucket: cfg, Passphrase: pass})
			c := r.cmd("sudo hutchd restore")
			var out bytes.Buffer
			c.Stdin, c.Stdout, c.Stderr = bytes.NewReader(body), &out, &out
			if err := c.Run(); err != nil {
				return fmt.Errorf("restore: %w: %s", err, strings.TrimSpace(out.String()))
			}
			fmt.Print("  ✓ " + out.String())
			if err := r.run(restartHutchd); err != nil {
				return fmt.Errorf("start hutchd: %w", err)
			}
			// The restored copy of your config is the newest one, but it names the
			// old machine.
			if err := adoptMachine(cmd, host); err != nil {
				return err
			}
			fmt.Printf("  ✓ machine = %q; boxes restore from the bucket when you use them\n", host)
			d := doctorCommandFor(host, true)
			d.SetContext(cmd.Context())
			return d.RunE(d, nil)
		},
	}
	f.register(c, false)
	return c
}

const recoveryAAD = "laptop/bucket"

// recoveryPath is this computer's copy of the bucket's location and credentials,
// sealed with the recovery passphrase, so restoring onto a new machine asks only
// for the passphrase.
func recoveryPath() string { return filepath.Join(filepath.Dir(config.UserPath()), "recovery.json") }

func saveRecovery(cfg bucket.Config, pass string) error {
	plain, _ := json.Marshal(cfg)
	return writeFileAtomic(recoveryPath(), durable.WrapBytes(recoveryAAD, plain, pass).Marshal())
}

// The terminal forms of a restore, which tests answer.
var (
	askPassphrase = passphraseForm
	askBucket     = bucketForm
	askGoOn       = confirm
)

func passphraseForm(desc string) (pass string, err error) {
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return "", errors.New("this needs a terminal: the recovery passphrase is typed, never passed as an argument")
	}
	err = huh.NewForm(huh.NewGroup(huh.NewInput().Title("Recovery passphrase").Description(desc).
		EchoMode(huh.EchoModePassword).Value(&pass))).Run()
	return pass, err
}

// recoverBucket returns the bucket's details and passphrase only once they have
// opened the bucket, so nothing is installed or fenced before that.
func recoverBucket(ctx context.Context) (bucket.Config, string, error) {
	var cfg bucket.Config
	data, err := os.ReadFile(recoveryPath())
	switch {
	case err == nil:
		pass, err := askPassphrase("Unlocks your bucket details saved on this computer, then the bucket.")
		if err != nil {
			return cfg, "", err
		}
		if cfg, err = openRecovery(data, pass); err != nil {
			fmt.Printf("  ! %s, saved on this computer, doesn't open: %v.\n    If you mistyped the passphrase, press Ctrl+C and run this again.\n", recoveryPath(), err)
		} else if b, master, err := openBucket(ctx, cfg, pass); err != nil {
			fmt.Printf("  ! The details saved on this computer don't work: %v.\n", err)
		} else {
			fmt.Printf("  ✓ bucket %s, from %s\n", cfg.Name, recoveryPath())
			return cfg, pass, goOnFromLeft(ctx, b, master)
		}
		fmt.Println("    Type the bucket's current details, or press Ctrl+C to stop.")
	case !errors.Is(err, os.ErrNotExist):
		return cfg, "", err
	}
	for {
		typed, pass, err := askBucket(cfg, false)
		if err != nil {
			return cfg, "", err
		}
		cfg = typed
		b, master, err := openBucket(ctx, cfg, pass)
		if err != nil {
			fmt.Printf("  ! %v.\n    Check the details and try again, or press Ctrl+C to stop.\n", err)
			continue
		}
		if err := saveRecovery(cfg, pass); err != nil {
			return cfg, "", err
		}
		fmt.Printf("  ✓ bucket %s; its details are in %s\n", cfg.Name, recoveryPath())
		return cfg, pass, goOnFromLeft(ctx, b, master)
	}
}

// goOnFromLeft asks before a restore from a bucket that a machine left, saying
// when and for which. A record that's missing or can't be opened says nothing.
func goOnFromLeft(ctx context.Context, b bucket.Bucket, master durable.Key) error {
	ctx, cancel := context.WithTimeout(ctx, bucketWait)
	defer cancel()
	data, err := (&durable.Store{Bucket: b}).GetObject(ctx, master.ServerKey(), api.RetiredKey)
	var left api.RetiredBucket
	if err != nil || json.Unmarshal(data, &left) != nil {
		return nil
	}
	to := "when it was disconnected"
	if left.Bucket != "" {
		to = "for bucket " + left.Bucket
	}
	fmt.Printf("  ! This bucket was left on %s, %s. A restore from it brings back the machine as it was then.\n", left.At.Local().Format(time.DateTime), to)
	if !askGoOn("Restore from it anyway?") {
		return errors.New("stopped: nothing was changed")
	}
	return nil
}

func openRecovery(data []byte, pass string) (cfg bucket.Config, err error) {
	var r durable.Recovery
	if err := json.Unmarshal(data, &r); err != nil {
		return cfg, err
	}
	plain, err := r.UnwrapBytes(recoveryAAD, pass)
	if err != nil {
		return cfg, err
	}
	err = json.Unmarshal(plain, &cfg)
	return cfg, err
}

func saveExistingBucket(cmd *cobra.Command, name string) error {
	cfg, pass, err := bucketForm(bucket.Config{}, false)
	if err != nil {
		return err
	}
	if cfg.Name != name {
		return fmt.Errorf("the machine's bucket is %s, not %s", name, cfg.Name)
	}
	if err := checkPassphrase(cmd.Context(), cfg, pass); err != nil {
		return err
	}
	if err := saveRecovery(cfg, pass); err != nil {
		return err
	}
	fmt.Printf("Saved in %s, sealed with your passphrase: restoring onto a new machine asks only for the passphrase.\n", recoveryPath())
	return nil
}

// Its config, with the machine set to host, is the one to keep.
func adoptMachine(cmd *cobra.Command, host string) error {
	sess, err := client.DialFresh(host, client.Socket)
	if err != nil {
		return err
	}
	defer sess.Close()
	if err := checkVersion(cmd.Context(), sess, host); err != nil {
		return err
	}
	if err := syncUserConfig(cmd.Context(), sess, host, "theirs"); err != nil {
		return err
	}
	if err := setUserMachine(host); err != nil {
		return err
	}
	return syncUserConfig(cmd.Context(), sess, host, "mine")
}

// The user, host, and port an SSH alias stands for.
func machineAddress(target string) string {
	out, err := exec.Command("ssh", "-G", target).Output()
	if err != nil {
		return target
	}
	v := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		if k, val, ok := strings.Cut(line, " "); ok {
			v[k] = val
		}
	}
	addr := v["hostname"]
	if v["user"] != "" {
		addr = v["user"] + "@" + addr
	}
	if p := v["port"]; p != "" && p != "22" {
		return "ssh://" + addr + ":" + p
	}
	return addr
}

func addComputerCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "add-computer [<public key>]",
		Short: "Use the machine from another computer too",
		Long: `Prints the command to run on another computer to use this machine from it. Given
that computer's SSH public key (hutch machine join prints it when it can't connect),
it first lets the key in on the machine.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			target := machineTarget()
			if target == "" {
				return errors.New("no machine set: hutch setup <ssh-host>")
			}
			addr := machineAddress(target)
			if len(args) == 1 {
				key := strings.TrimSpace(args[0])
				if _, _, _, _, err := ssh.ParseAuthorizedKey([]byte(key)); err != nil {
					return fmt.Errorf("not an SSH public key: %w", err)
				}
				q := shellQuote(key)
				if err := (remote{target}).run(`mkdir -p ~/.ssh && chmod 700 ~/.ssh && touch ~/.ssh/authorized_keys && chmod 600 ~/.ssh/authorized_keys && { grep -qxF ` + q + ` ~/.ssh/authorized_keys || echo ` + q + ` >> ~/.ssh/authorized_keys; }`); err != nil {
					return err
				}
				fmt.Printf("Let the key in on %s.\n", target)
			}
			fmt.Printf("On the other computer, install hutch, then run:\n\n  hutch machine join %s\n\n", addr)
			fmt.Println("It checks it can reach the machine (and says what to do if not), takes your config, and saves the bucket details sealed with your passphrase.")
			return nil
		},
	}
}

func joinCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "join <ssh-host>",
		Short: "Use a machine that another of your computers set up",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			host := args[0]
			if err := exec.Command("ssh", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=accept-new", "-o", "ConnectTimeout=10", host, "true").Run(); err != nil {
				fmt.Printf("This computer can't SSH to %s yet.\n", host)
				if key := publicKey(); key != "" {
					fmt.Printf("On a computer that can, run:\n\n  hutch machine add-computer '%s'\n\nthen run this again.\n", key)
				} else {
					fmt.Println("Make it an SSH key first (ssh-keygen -t ed25519), then run this again for the next step.")
				}
				return errors.New("no SSH access yet")
			}
			if err := adoptMachine(cmd, host); err != nil {
				return err
			}
			fmt.Printf("  ✓ machine = %q, with your config from it\n", host)
			sess, err := connect()
			if err != nil {
				return err
			}
			defer sess.Close()
			var info api.BucketInfo
			if err := v1Do(cmd.Context(), sess, http.MethodGet, "/v1/bucket", nil, &info); err != nil {
				return err
			}
			if info.Name != "" {
				if err := saveBucketFrom(cmd, remote{host}, info.Name); err != nil {
					return err
				}
			}
			fmt.Println("Done. This computer uses the machine; clone your repositories here to start boxes from them.")
			return nil
		},
	}
}

func publicKey() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	for _, name := range []string{"id_ed25519.pub", "id_ecdsa.pub", "id_rsa.pub"} {
		if b, err := os.ReadFile(filepath.Join(home, ".ssh", name)); err == nil {
			return strings.TrimSpace(string(b))
		}
	}
	return ""
}

// The details are typed in when this SSH user can't read them.
func saveBucketFrom(cmd *cobra.Command, r remote, name string) error {
	c := r.cmd("sudo -n cat /var/lib/hutch/state/bucket.json")
	out, err := c.Output()
	var cfg bucket.Config
	if err != nil || json.Unmarshal(out, &cfg) != nil || cfg.Name != name {
		fmt.Printf("The machine backs up to %s. Enter its details to save them here.\n", name)
		return saveExistingBucket(cmd, name)
	}
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return errors.New("this needs a terminal: the recovery passphrase is typed, never passed as an argument")
	}
	var pass string
	err = huh.NewForm(huh.NewGroup(huh.NewInput().Title("Recovery passphrase").
		Description("The machine backs up to " + name + ". The passphrase seals its details on this computer, for restoring onto a new machine.").
		EchoMode(huh.EchoModePassword).Value(&pass))).Run()
	if err != nil {
		return err
	}
	if err := checkPassphrase(cmd.Context(), cfg, pass); err != nil {
		return err
	}
	if err := saveRecovery(cfg, pass); err != nil {
		return err
	}
	fmt.Printf("  ✓ bucket %s's details in %s, sealed with your passphrase\n", name, recoveryPath())
	return nil
}

// How long a bucket has to answer before it counts as unreachable.
var bucketWait = 30 * time.Second

func checkPassphrase(ctx context.Context, cfg bucket.Config, pass string) error {
	_, _, err := openBucket(ctx, cfg, pass)
	return err
}

// openBucket is the bucket and the machine's key, once pass has opened it.
func openBucket(ctx context.Context, cfg bucket.Config, pass string) (b bucket.Bucket, master durable.Key, err error) {
	if b, err = bucket.New(cfg); err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, bucketWait)
	defer cancel()
	data, err := b.Get(ctx, "server/master")
	var unreached *url.Error
	switch {
	case errors.As(err, &unreached):
		return b, master, fmt.Errorf("can't reach bucket %s: %w", cfg.Name, err)
	case errors.Is(err, bucket.ErrNotFound):
		return b, master, fmt.Errorf("there's no Hutch backup in bucket %s: check its name and endpoint", cfg.Name)
	case err != nil:
		return b, master, fmt.Errorf("read %s: %w", cfg.Name, err)
	}
	var r durable.Recovery
	if err = json.Unmarshal(data, &r); err != nil {
		return
	}
	if master, err = r.Unwrap(pass); err != nil {
		err = fmt.Errorf("bucket %s doesn't open: %w", cfg.Name, err)
	}
	return
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// The bucket's format is raised from v0.1 to any v0.2 build, which v0.1 refuses to read;
// release candidates included (v0.2.0-0 is the earliest).
func raisesFormat(have, want string) bool {
	return version.Older(have, "v0.2.0-0") && !version.Older(want, "v0.2.0-0")
}
