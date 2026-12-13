package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/release"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/worker"
)

// DefaultDaemonPath is where hutchd is installed on a machine.
const DefaultDaemonPath = "/usr/local/bin/hutchd"

// UpgradeHooks lets tests override the host binary path, KVM check, base-image
// rebuild, and systemd restart without touching /usr/local/bin or systemd.
type UpgradeHooks struct {
	BinaryPath  string
	HasKVM      func() bool
	RebuildBase func(context.Context, string) error
	Restart     func() error
}

func defaultUpgradeHooks() UpgradeHooks {
	return UpgradeHooks{
		BinaryPath: DefaultDaemonPath,
		HasKVM: func() bool {
			_, err := os.Stat("/dev/kvm")
			return err == nil
		},
		RebuildBase: func(ctx context.Context, bin string) error {
			out, err := exec.CommandContext(ctx, bin, "image", "build", "base").CombinedOutput()
			if err != nil {
				return fmt.Errorf("default image: %w: %s", err, string(out))
			}
			return nil
		},
		Restart: func() error {
			return exec.Command("systemctl", "restart", "--no-block", "hutchd").Run()
		},
	}
}

// InstallUpgradeBundle verifies bundlePath against sum, checkpoints running
// boxes via checkpoint before replacing the hutchd binary, installs the
// extracted machine files atomically, and rebuilds the base image if
// hutch-guest changed.
func InstallUpgradeBundle(ctx context.Context, root, bundlePath, sum, version string, checkpoint func(context.Context) error, hooks *UpgradeHooks) (bool, error) {
	h := defaultUpgradeHooks()
	if hooks != nil {
		if hooks.BinaryPath != "" {
			h.BinaryPath = hooks.BinaryPath
		}
		if hooks.HasKVM != nil {
			h.HasKVM = hooks.HasKVM
		}
		if hooks.RebuildBase != nil {
			h.RebuildBase = hooks.RebuildBase
		}
		if hooks.Restart != nil {
			h.Restart = hooks.Restart
		}
	}

	asset := "hutch-machine_" + version + "_linux_amd64.tar.gz"
	dir, err := release.ExtractBundle(bundlePath, sum, asset)
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(dir)

	// Checkpoint running boxes before replacing binaries or runtime layers so a
	// checkpoint failure aborts the upgrade cleanly.
	if checkpoint != nil {
		if err := checkpoint(ctx); err != nil {
			return false, err
		}
	}

	guestChanged := false
	if !worker.NoBoxes(root) {
		newGuest := filepath.Join(dir, "hutch-guest")
		dstGuest := filepath.Join(root, "layer", "hutch-guest")
		guestChanged = !sameFileSHA256(newGuest, dstGuest)
		if guestChanged {
			if err := installFileAtomic(newGuest, dstGuest, 0o755); err != nil {
				return false, err
			}
		}
		newTerminfo := filepath.Join(dir, "terminfo.tar")
		dstTerminfo := filepath.Join(root, "layer", "terminfo.tar")
		if !sameFileSHA256(newTerminfo, dstTerminfo) {
			if err := installFileAtomic(newTerminfo, dstTerminfo, 0o644); err != nil {
				return false, err
			}
		}
		if h.HasKVM() {
			newKernel := filepath.Join(dir, "vmlinux-x86_64")
			dstKernel := filepath.Join(root, "kernel", "vmlinux")
			if !sameFileSHA256(newKernel, dstKernel) {
				if err := installFileAtomic(newKernel, dstKernel, 0o755); err != nil {
					return false, err
				}
			}
		}
	}

	if err := installFileAtomic(filepath.Join(dir, "hutchd"), h.BinaryPath, 0o755); err != nil {
		return false, err
	}

	if guestChanged && !worker.NoBoxes(root) {
		if err := h.RebuildBase(ctx, h.BinaryPath); err != nil {
			return true, err
		}
	}
	return guestChanged, nil
}

func sameFileSHA256(a, b string) bool {
	sa, err := fileSHA256(a)
	if err != nil {
		return false
	}
	sb, err := fileSHA256(b)
	if err != nil {
		return false
	}
	return sa == sb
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

func installFileAtomic(src, dst string, mode os.FileMode) error {
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	tmp, err := os.CreateTemp(dir, ".hutch-upgrade-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		tmp.Close()
		if cleanup {
			os.Remove(tmpPath)
		}
	}()
	if _, err := io.Copy(tmp, in); err != nil {
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func handleWorkerUpgrade(ctx context.Context, w *worker.Worker, params json.RawMessage, conn net.Conn, hooks *UpgradeHooks) error {
	defer conn.Close()
	var p api.WorkerUpgradeParams
	if err := rpc.Decode(params, &p); err != nil {
		return err
	}
	const maxBundle = 1 << 30
	if p.Size <= 0 || p.Size > maxBundle || !release.IsVersion(p.Version) {
		_ = json.NewEncoder(conn).Encode(api.WorkerUpgradeResult{Error: "invalid upgrade bundle parameters"})
		return nil
	}
	tmp, err := os.CreateTemp("", "hutch-worker-upgrade-*.tar.gz")
	if err != nil {
		_ = json.NewEncoder(conn).Encode(api.WorkerUpgradeResult{Error: err.Error()})
		return nil
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	n, err := io.Copy(tmp, io.LimitReader(conn, p.Size))
	cerr := tmp.Close()
	if err != nil {
		_ = json.NewEncoder(conn).Encode(api.WorkerUpgradeResult{Error: fmt.Sprintf("read bundle: %v", err)})
		return nil
	}
	if cerr != nil {
		_ = json.NewEncoder(conn).Encode(api.WorkerUpgradeResult{Error: cerr.Error()})
		return nil
	}
	if n != p.Size {
		_ = json.NewEncoder(conn).Encode(api.WorkerUpgradeResult{Error: fmt.Sprintf("truncated bundle: got %d of %d bytes", n, p.Size)})
		return nil
	}

	guestChanged, err := InstallUpgradeBundle(ctx, w.Root, tmpPath, p.SHA256, p.Version, w.CheckpointRunning, hooks)
	if err != nil {
		_ = json.NewEncoder(conn).Encode(api.WorkerUpgradeResult{Error: err.Error()})
		return nil
	}
	if err := json.NewEncoder(conn).Encode(api.WorkerUpgradeResult{
		Version:      p.Version,
		GuestChanged: guestChanged,
	}); err != nil {
		return err
	}

	restart := defaultUpgradeHooks().Restart
	if hooks != nil && hooks.Restart != nil {
		restart = hooks.Restart
	}
	time.AfterFunc(150*time.Millisecond, func() {
		_ = restart()
	})
	return nil
}

// RestartDaemon triggers a non-blocking systemd restart of hutchd.
func RestartDaemon() error {
	if _, err := exec.LookPath("systemctl"); err != nil {
		return errors.New("systemctl not found")
	}
	return exec.Command("systemctl", "restart", "--no-block", "hutchd").Run()
}
