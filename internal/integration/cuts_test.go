//go:build runtime && linux

package integration

// What TestRandomCrashes does to a machine, and what it lists of one: every
// folder, process, network, mount and lock a box has there.

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/worker"
)

const (
	// systemd gives up on a service started too often, as only this test does.
	uncount    = "systemctl reset-failed hutchd; "
	killHutchd = uncount + "systemctl kill --kill-whom=main --signal=KILL hutchd"
	jailsDir   = "/var/lib/hutch/jail/firecracker/"
	slowDir    = "/run/hutch-suite-slow"
)

// prepareCuts puts the machine's data on a device that can be told to drop
// writes, and in front of the commands hutchd runs one that can be told to wait.
const prepareCuts = `set -e
command -v dmsetup >/dev/null || DEBIAN_FRONTEND=noninteractive apt-get install -y -qq dmsetup >/dev/null
modprobe dm-flakey 2>/dev/null || { DEBIAN_FRONTEND=noninteractive apt-get install -y -qq "linux-modules-extra-$(uname -r)" >/dev/null; modprobe dm-flakey; }
mkdir -p ` + slowDir + `
slow() { # name, where the real one is, what to run
  cat >"$2.new" <<S
#!/bin/sh
for f in ` + slowDir + `/$1.[0-9]; do
  read -r wait verb 2>/dev/null <"\$f" || continue
  case " \$* " in *" \${verb:-\$1} "*) ;; *) continue ;; esac
  mv "\$f" ` + slowDir + `/taken.\$\$ 2>/dev/null || continue
  [ "\$wait" = 0 ] || { : >` + slowDir + `/$1.now; sleep "\$wait"; }
  break
done
exec $3 "\$@"
S
  chmod 755 "$2.new"; mv "$2.new" "$2"
}
trap 'systemctl start hutchd' EXIT
systemctl stop hutchd
systemctl kill --kill-whom=all --signal=KILL hutchd 2>/dev/null || true # BuildKit
slow mount /usr/local/sbin/mount /usr/bin/mount
slow umount /usr/local/sbin/umount /usr/bin/umount
for f in /var/lib/hutch/gvisor/*/runsc /var/lib/hutch/firecracker/*/jailer; do
  [ -e "$f" ] || continue
  [ -e "$f.real" ] || mv "$f" "$f.real"
  slow "${f##*/}" "$f" "$f.real"
done
if ! dmsetup info hutch-cut >/dev/null 2>&1; then
  dev=$(findmnt -no SOURCE /var/lib/hutch)
  file=$(losetup -nO BACK-FILE "$dev" 2>/dev/null || true)
  i=0; until /usr/bin/umount -R /var/lib/hutch 2>/dev/null; do i=$((i+1)); [ $i -lt 50 ]; sleep 0.1; done
  [ -z "$file" ] || dev=$(losetup --find --show "$file")
  dmsetup create hutch-cut --table "0 $(blockdev --getsz "$dev") linear $dev 0"
  /usr/bin/mount /dev/mapper/hutch-cut /var/lib/hutch
fi
sync`

// powerCut drops every write from its first line on, ends all that Hutch runs
// and what a kernel would forget, and starts the machine from what its disk has.
const powerCut = `import glob,os,re,signal,subprocess,time
def run(*a,**k): return subprocess.run(a,capture_output=True,text=True,**k)
def must(*a):
    r=run(*a)
    assert r.returncode==0,(a,r.stderr)
    return r.stdout
root='/var/lib/hutch'
table=must('dmsetup','table','hutch-cut').split()
size,dev=table[1],table[3]
def switch(t):
    must('dmsetup','suspend','--nolockfs','hutch-cut'); must('dmsetup','reload','hutch-cut','--table',t); must('dmsetup','resume','hutch-cut')
# Without power it answers nobody: not that what the disk drops is written.
run('systemctl','kill','--kill-whom=all','--signal=STOP','hutchd')
switch(f'0 {size} flakey {dev} 0 0 3600 1 drop_writes')
run('systemctl','kill','--kill-whom=all','--signal=KILL','hutchd')
run('systemctl','stop','hutchd')
def mounts(): return [l.split()[4] for l in open('/proc/self/mountinfo') if l.split()[4].startswith(root)]
def users():
    for p in glob.glob('/proc/[0-9]*'):
        try:
            links=[os.readlink(p+'/'+l) for l in ('exe','cwd','root')]+[os.readlink(f) for f in glob.glob(p+'/fd/*')]
            line=open(p+'/cmdline').read()
        except OSError: continue
        if any(l.startswith(root+'/') for l in links) or root+'/' in line or line.startswith('runsc-'):
            if int(p[6:])!=os.getpid() and 'import glob,os,re,signal' not in line: yield int(p[6:])
end=time.time()+40
while mounts():
    assert time.time()<end,('still in use',mounts(),[open(f'/proc/{p}/cmdline').read() for p in users()])
    for c in glob.glob('/sys/fs/cgroup/hutch')+glob.glob('/sys/fs/cgroup/firecracker'): open(c+'/cgroup.kill','w').write('1')
    for p in users():
        try: os.kill(p,signal.SIGKILL)
        except ProcessLookupError: pass
    for m in sorted(mounts(),key=len,reverse=True): run('/usr/bin/umount',m)
    time.sleep(.1)
for n in os.listdir('/run/netns') if os.path.isdir('/run/netns') else []:
    if re.fullmatch('hutch[0-9]+b?',n): run('ip','netns','del',n)
for l in os.listdir('/sys/class/net'):
    if re.fullmatch('hv[0-9]+',l): run('ip','link','del',l)
rules=''.join(l for l in must('iptables-save').splitlines(True) if not re.search(' hv[0-9]+ ',l))
subprocess.run(['iptables-restore'],input=rules,text=True,check=True)
for c in glob.glob('/sys/fs/cgroup/hutch/*/')+glob.glob('/sys/fs/cgroup/hutch/.*/')+glob.glob('/sys/fs/cgroup/firecracker/*/'):
    try: os.rmdir(c)
    except OSError: pass
for m in [l.split()[4] for l in open('/proc/self/mountinfo') if l.split()[4].startswith('/run/hutch/')]: run('/usr/bin/umount',m)
run('sh','-c','rm -rf /run/hutch/*')
# A filesystem still open anywhere would keep what the disk lost.
while must('dmsetup','info','-c','--noheadings','-o','open','hutch-cut').strip()!='0':
    assert time.time()<end,'the volume is still open'
    time.sleep(.05)
switch(f'0 {size} linear {dev} 0')
must('/usr/bin/mount','/dev/mapper/hutch-cut',root)
run('systemctl','reset-failed','hutchd')
must('systemctl','start','hutchd')`

// found is what one machine has of its boxes.
type found struct {
	Boxes map[string]struct {
		Record    *worker.Box
		Bad       string   // why the record can't be read
		Snapshots []string // their folders
		Unsynced  []string // those not on disk yet
	}
	Locks   []string
	Running map[string][]int // by box's folder or jail: its VM or sandbox
	Helpers []string         // mount, umount and hutchd box commands under way
	Netns   []string
	Links   []string
	Rules   []string // the links the firewall names
	Mounts  []string // the boxes whose disk is mounted
	Loops   []string // the disks loop devices have open
	Cgroups []string
	Jails   []string
	Empty   []string // jails without a disk, so not of a VM that runs a box
	Runsc   []string
	Paused  []string // sandboxes
}

const findAll = `import glob,json,os,re,subprocess
root='/var/lib/hutch/'
def ls(d):
    try: return sorted(os.listdir(d))
    except FileNotFoundError: return []
def dirs(d): return [n for n in ls(d) if os.path.isdir(d+'/'+n)]
boxes={}
for n in dirs(root+'boxes'):
    s=root+'boxes/'+n+'/snapshots'
    b={'snapshots':ls(s)}
    b['unsynced']=[g for g in b['snapshots'] if os.path.exists(s+'/'+g+'/unsynced')]
    try: b['record']=json.load(open(root+'boxes/'+n+'/box.json'))
    except Exception as e: b['bad']=repr(e)
    boxes[n]=b
running={}; helpers=[]
for p in glob.glob('/proc/[0-9]*'):
    try: a=open(p+'/cmdline').read().split('\0')
    except OSError: continue
    line=' '.join(a)
    if a[0].endswith('/firecracker') or a[0]=='firecracker':
        if '--id' in a: running.setdefault(a[a.index('--id')+1],[]).append(int(p[6:]))
    elif a[0]=='runsc-sandbox':
        m=re.search('/boxes/([^/ ]+)/bundle',line)
        running.setdefault(m[1] if m else line,[]).append(int(p[6:]))
    elif re.search('(^|/)(mount|umount) .*'+root,line) or re.search('^/bin/sh .*/(jailer|runsc) ',line) or a[0].endswith('/runsc.real') and 'checkpoint' in a or re.search('hutchd box ',line) and a[0].endswith('hutchd'): helpers.append(line[:200])
def paused():
    ids=[]
    for f in glob.glob('/run/hutch/runsc/*.state'):
        try: s=json.load(open(f))
        except Exception: continue
        if s.get('status')=='paused': ids.append(s['id'])
    return ids
out=lambda *a: subprocess.run(a,capture_output=True,text=True).stdout
print(json.dumps({'boxes':boxes,'locks':[n[1:-5] for n in ls(root+'boxes') if re.fullmatch(r'\..+\.lock',n) and n!='.slots.lock'],
 'running':running,'helpers':helpers,
 'netns':[n for n in ls('/run/netns') if n.startswith('hutch')],
 'links':[n for n in ls('/sys/class/net') if re.fullmatch('hv[0-9]+',n)],
 'rules':sorted(set(re.findall(' (hv[0-9]+) ',out('iptables-save')))),
 'mounts':[l.split()[4].split('/')[5] for l in open('/proc/self/mountinfo') if l.split()[4].startswith(root+'boxes/')],
 'loops':[l for l in out('losetup','-nO','BACK-FILE').splitlines() if l.startswith(root+'boxes/')],
 'cgroups':[n for n in dirs('/sys/fs/cgroup/hutch') if n!='.save']+dirs('/sys/fs/cgroup/firecracker'),
 'jails':dirs(root+'jail/firecracker'),
 'empty':[n for n in dirs(root+'jail/firecracker') if not os.path.exists(root+'jail/firecracker/'+n+'/root/rootfs.ext4')],
 'runsc':[n[:65] for n in ls('/run/hutch/runsc') if n.endswith('.state')],'paused':paused()}))`

func python(script string) string { return "python3 -c " + quoteRemote(script) }

func findOn(host string) (*found, error) {
	out, err := onHost(host, python(findAll))
	if err != nil {
		return nil, err
	}
	f := &found{}
	return f, json.Unmarshal([]byte(out), f)
}

// leftover is what a listed bug leaves, and what puts it right.
type leftover struct{ cell, what, fix string }

func (f *found) leftovers() (out []leftover) {
	jailed := map[string]bool{}
	for name, b := range f.Boxes {
		jailed[worker.JailID(name)] = b.Record != nil && b.Record.State == worker.Running
		for _, s := range b.Snapshots {
			if path := boxesDir + name + "/snapshots/" + s; strings.HasPrefix(s, ".") {
				out = append(out, leftover{"save-left", path + " was left", "rm -r " + path})
			}
		}
	}
	for _, l := range f.Locks {
		if _, ok := f.Boxes[l]; !ok {
			path := boxesDir + "." + l + ".lock"
			out = append(out, leftover{"lock-left", path + " was left, and there is no such box", "rm " + path})
		}
	}
	for _, j := range f.Empty {
		if !jailed[j] {
			cgroup := "/sys/fs/cgroup/firecracker/" + j
			out = append(out, leftover{"jail-left", fmt.Sprintf("%s was left, with the processes %v, and no such box runs", jailsDir+j, f.Running[j]),
				"if [ -e " + cgroup + " ]; then echo 1 >" + cgroup + "/cgroup.kill; until rmdir " + cgroup + "; do sleep 0.1; done; fi; rm -r " + jailsDir + j})
		}
	}
	for _, id := range f.Paused {
		out = append(out, leftover{"save-paused", "a sandbox stays paused: " + id,
			"/var/lib/hutch/gvisor/*/runsc.real --root /run/hutch/runsc --overlay2=none --net-raw --allow-suid --allow-connected-on-save --host-settings=ignore resume " + id})
	}
	return out
}

// strays is the first other thing on the machine that doesn't go with its
// boxes' records, or nil.
func (f *found) strays() error {
	if len(f.Helpers) > 0 {
		return errorf("still under way: %q", f.Helpers)
	}
	// What a late jailer left is reported by leftovers.
	left := func(id string) bool {
		return slices.ContainsFunc(f.leftovers(), func(l leftover) bool { return strings.HasPrefix(l.what, jailsDir+id+" ") })
	}
	f.Jails, f.Cgroups = slices.DeleteFunc(f.Jails, left), slices.DeleteFunc(f.Cgroups, left)
	var awake, jailed, sandboxes, mounts, loops, netns, links []string
	boxes := map[string]string{} // by the names their processes have
	for name := range f.Boxes {
		boxes[name], boxes[worker.JailID(name)] = name, name
	}
	for id, pids := range f.Running {
		if boxes[id] == "" && !left(id) {
			return errorf("%s runs as %v, and there is no such box", id, pids)
		}
	}
	for name, b := range f.Boxes {
		if strings.HasPrefix(name, ".") {
			return errorf("folder %s was left", name)
		}
		if b.Record == nil {
			return errorf("folder %s has no record that can be read: %s", name, b.Bad)
		}
		newest := ""
		if b.Record.Generation > 0 {
			newest = fmt.Sprint(b.Record.Generation)
		}
		for _, snapshot := range b.Snapshots {
			// The one before stays until the newest is on disk.
			if older := atoi(snapshot) < b.Record.Generation && slices.Contains(b.Unsynced, newest); snapshot != newest && !older && !strings.HasPrefix(snapshot, ".") {
				return errorf("%s is at snapshot %d, and its folder has %q, of which %q aren't on disk", name, b.Record.Generation, b.Snapshots, b.Unsynced)
			}
		}
		if newest != "" && !slices.Contains(b.Snapshots, newest) {
			return errorf("%s is at snapshot %s, and its folder has %q", name, newest, b.Snapshots)
		}
		pids := f.Running[name]
		if len(pids) == 0 {
			pids = f.Running[worker.JailID(name)]
		}
		if b.Record.State != worker.Running {
			if len(pids) > 0 && !left(worker.JailID(name)) {
				return errorf("%s is recorded as %s, and runs as %v", name, b.Record.State, pids)
			}
			continue
		}
		if len(pids) != 1 || pids[0] != b.Record.PID {
			return errorf("%s is recorded as running as %d, and runs as %v", name, b.Record.PID, pids)
		}
		slot := fmt.Sprint(b.Record.Slot)
		netns, links = append(netns, "hutch"+slot), append(links, "hv"+slot)
		if b.Record.GVisor == "" {
			jailed, awake = append(jailed, worker.JailID(name)), append(awake, worker.JailID(name))
			continue
		}
		awake, netns = append(awake, name), append(netns, "hutch"+slot+"b")
		mounts, loops = append(mounts, name), append(loops, "/var/lib/hutch/boxes/"+name+"/rootfs.ext4")
		sandboxes = append(sandboxes, name)
	}
	if len(f.Runsc) != len(sandboxes) {
		return errorf("runsc keeps %d sandboxes, and %q run", len(f.Runsc), sandboxes)
	}
	for _, c := range []struct {
		what       string
		have, want []string
	}{{"networks", f.Netns, netns}, {"links", f.Links, links}, {"links with firewall rules", f.Rules, links}, {"mounted disks", f.Mounts, mounts},
		{"disks on loop devices", f.Loops, loops}, {"cgroups", f.Cgroups, awake}, {"jails", f.Jails, jailed}} {
		slices.Sort(c.have)
		slices.Sort(c.want)
		if !slices.Equal(c.have, c.want) {
			return errorf("%s are %q, where the boxes that run have %q", c.what, c.have, c.want)
		}
	}
	return nil
}

// after is a script that waits until a slowed command starts, or for d.
func after(child string, d time.Duration, then string) string {
	if child == "" {
		return fmt.Sprintf("sleep %.3f; %s", d.Seconds(), then)
	}
	return fmt.Sprintf("i=0; until [ -e %s/%s.now ] || [ $i -ge 100 ]; do i=$((i+1)); sleep 0.05; done; sleep %.3f; %s", slowDir, child, d.Seconds(), then)
}
