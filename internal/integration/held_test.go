//go:build runtime && linux

package integration

// What a box holds in TestRandomCrashes: numbered blocks in a file and in a
// process's memory. A block says which write it is from, so what comes back
// shows whether writes were lost, and whether the disk and the memory belong
// together.

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

const heldBlocks = 64 // of 64 KiB, on the disk and as many in memory

// blocksProgram writes and reads the blocks, as "w <stamp> <block>..." and "r". The
// memory is that of a server it starts, from the file, where there is none.
const blocksProgram = `use IO::Socket::INET;
my ($n, $size, $file) = (64, 65536, "$ENV{HOME}/held");
sub block { my $t = "$_[1]:$_[0];"; substr($t x ($size / length($t) + 1), 0, $size) }
sub stamp { my ($i, $d) = @_; $d =~ /^(\d+):(\d+);/ && $2 == $i && $d eq block($i, $1) ? $1 : "x" }
sub disk { open(my $f, "<", $file) or return ("x") x $n; map { sysread($f, my $d, $size); stamp($_, $d) } 0 .. $n - 1 }
if (!-e $file) { open(my $f, ">", "$file.new") or die; syswrite($f, block($_, 0)) for 0 .. $n - 1; $f->sync; rename "$file.new", $file }
sub dial { IO::Socket::INET->new(PeerAddr => "127.0.0.1:19558") }
my $c = dial(); my $cold = $c ? "warm" : "cold";
if (!$c) {
  my $l = IO::Socket::INET->new(Listen => 9, LocalAddr => "127.0.0.1:19558", ReuseAddr => 1) or die "listen: $!";
  if (!fork) {
    require POSIX; POSIX::setsid(); $0 = "held-server"; open STDIN, "</dev/null"; open STDOUT, ">/dev/null"; open STDERR, ">/dev/null";
    my @s = disk(); my @m = map { $s[$_] eq "x" ? "" : block($_, $s[$_]) } 0 .. $n - 1;
    while (1) {
      my $c = $l->accept or next; my ($op, $s, @b) = split " ", <$c> // ""; $op or next;
      if ($op eq "w") {
        open(my $f, "+<", $file) or next;
        for (@b) { sysseek($f, $_ * $size, 0); syswrite($f, block($_, $s)) == $size or next }
        $f->sync or next; syscall(221, fileno($f), 0, 0, 4);
        $m[$_] = block($_, $s) for @b; print $c "written\n";
      } else { print $c join(" ", disk(), map { stamp($_, $m[$_]) } 0 .. $n - 1), "\n" }
    }
  }
  close $l; $c = dial() or die "dial: $!";
}
print $c "@ARGV\n"; my $r = <$c> // die "no answer"; print "$cold $r";`

// held is the stamps of a box's blocks: the disk's, then the memory's.
type held []int

func (h held) String() string {
	var out []string
	for half := range slices.Chunk(h, heldBlocks) {
		var runs []string
		for i := 0; i < len(half); {
			j := i
			for j < len(half) && half[j] == half[i] {
				j++
			}
			runs = append(runs, fmt.Sprintf("%d×%d", half[i], j-i))
			i = j
		}
		out = append(out, strings.Join(runs, " "))
	}
	return "disk[" + strings.Join(out, "] memory[") + "]"
}

// write is h after a write of stamp to blocks.
func (h held) write(stamp int, blocks []int) held {
	out := slices.Clone(h)
	for _, b := range blocks {
		out[b], out[heldBlocks+b] = stamp, stamp
	}
	return out
}

// fits is whether h is what a box held at one of states, or while the next was
// being written. Of a box that lost its memory only the disk counts.
func (h held) fits(states []held, cold bool) bool {
	n := len(h)
	if cold {
		n = heldBlocks
	}
	for i, s := range states {
		next := states[min(i+1, len(states)-1)]
		ok := true
		for b := range n {
			ok = ok && (h[b] == s[b] || h[b] == next[b])
		}
		if ok {
			return true
		}
	}
	return false
}

func heldCommand(args string) string {
	// One cut off, or saved with the box, must not write after this.
	return "pkill -f '[h]eld-client' ; exec -a held''-client perl -e " + quoteRemote(blocksProgram) + " " + args
}

func writeHeld(box string, stamp int, blocks []int) error {
	out, err := sh(box, heldCommand(fmt.Sprintf("w %d %s", stamp, strings.Trim(fmt.Sprint(blocks), "[]"))))
	if err == nil && !strings.HasSuffix(out, "written") {
		err = errorf("the write in %s answered %q", box, out)
	}
	return err
}

func readHeld(box string) (h held, cold bool, err error) {
	out, err := sh(box, heldCommand("r"))
	if err != nil {
		return nil, false, err
	}
	f := strings.Fields(out)
	if len(f) != 1+2*heldBlocks {
		return nil, false, errorf("reading %s answered %q", box, out)
	}
	for _, v := range f[1:] {
		n, err := strconv.Atoi(v)
		if err != nil {
			n = -1 // no block any write made
		}
		h = append(h, n)
	}
	return h, f[0] == "cold", nil
}
