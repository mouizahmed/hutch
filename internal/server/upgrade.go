package server

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/agent"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/release"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/version"
)

type upgradeHTTPRequest struct {
	Version string `json:"version,omitempty" doc:"Target release version (e.g. v0.3.0). Defaults to the lead's version."`
	Force   bool   `json:"force,omitempty" doc:"Reinstall even when a machine already runs the target version."`
}

func (s *Server) httpUpgrade(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	req, err := decodeBody[upgradeHTTPRequest](r, true)
	if err != nil {
		writeJSONErrorCode(w, http.StatusBadRequest, "invalid", err.Error())
		return
	}
	target := strings.TrimSpace(req.Version)
	if target == "" {
		target = version.String()
	}
	if !release.IsVersion(target) {
		writeJSONErrorCode(w, http.StatusBadRequest, "invalid", fmt.Sprintf("target version %q is not a release tag (expected e.g. v0.3.0)", target))
		return
	}
	cur := version.String()
	if !req.Force && release.IsVersion(cur) && version.Older(target, cur) {
		writeJSONErrorCode(w, http.StatusBadRequest, "invalid", fmt.Sprintf("target version %s is older than lead %s; pass force=true to downgrade", target, cur))
		return
	}

	s.runOp(w, r, api.OpUpgrade, "", http.StatusOK, func(ctx context.Context, out *rpc.Out) (opDoneHTTPResponse, error) {
		res, err := s.runUpgrade(ctx, target, req.Force, out)
		if err != nil {
			return opDoneHTTPResponse{}, err
		}
		return opDoneHTTPResponse{Upgrade: &res}, nil
	})
}

func (s *Server) runUpgrade(ctx context.Context, target string, force bool, out *rpc.Out) (api.UpgradeResult, error) {
	stdout, _ := out.Writers()
	emit := func(status, machine, workerID, detail string) {
		s.events.send(api.Event{
			Type: api.EventUpgrade,
			Upgrade: &api.UpgradeEvent{
				Version:  target,
				Machine:  machine,
				WorkerID: workerID,
				Status:   status,
				Detail:   detail,
			},
		})
	}
	emit("started", "", "", fmt.Sprintf("upgrading fleet to %s", target))
	fmt.Fprintf(stdout, "fetching release %s\n", target)

	rc := s.releaseClient
	if rc == nil {
		rc = release.NewClient()
	}
	arch := runtime.GOARCH
	bundlePath, sum, err := rc.FetchBundle(ctx, target, arch)
	if err != nil {
		emit("error", "", "", err.Error())
		return api.UpgradeResult{}, err
	}
	defer os.Remove(bundlePath)
	st, err := os.Stat(bundlePath)
	if err != nil {
		emit("error", "", "", err.Error())
		return api.UpgradeResult{}, err
	}
	size := st.Size()

	wsAny, err := s.workerList(ctx, nil, nil)
	if err != nil {
		emit("error", "", "", err.Error())
		return api.UpgradeResult{}, err
	}
	ws := wsAny.([]api.Worker)

	res := api.UpgradeResult{
		Version:  target,
		Upgraded: []string{},
	}

	// Upgrade connected workers over their existing link connections first,
	// skipping and naming any unreachable worker.
	for _, w := range ws {
		if w.Gone || w.ID == s.local {
			continue
		}
		if !w.Online {
			reason := "unreachable (offline)"
			fmt.Fprintf(stdout, "skipping %s: %s\n", w.Name, reason)
			emit("skipped", w.Name, w.ID, reason)
			res.Skipped = append(res.Skipped, api.UpgradeSkipped{ID: w.ID, Name: w.Name, Reason: reason})
			continue
		}
		if w.Version == target && !force {
			fmt.Fprintf(stdout, "%s: already on %s\n", w.Name, target)
			continue
		}
		wk, err := s.worker(w.ID)
		if err != nil {
			reason := fmt.Sprintf("unreachable (%v)", err)
			fmt.Fprintf(stdout, "skipping %s: %s\n", w.Name, reason)
			emit("skipped", w.Name, w.ID, reason)
			res.Skipped = append(res.Skipped, api.UpgradeSkipped{ID: w.ID, Name: w.Name, Reason: reason})
			continue
		}
		fmt.Fprintf(stdout, "%s: checkpointing running boxes and upgrading to %s\n", w.Name, target)
		emit("upgrading", w.Name, w.ID, "checkpointing running boxes and installing release")
		if err := s.upgradeWorker(ctx, wk, target, bundlePath, sum, size); err != nil {
			reason := err.Error()
			fmt.Fprintf(stdout, "skipping %s: %s\n", w.Name, reason)
			emit("skipped", w.Name, w.ID, reason)
			res.Skipped = append(res.Skipped, api.UpgradeSkipped{ID: w.ID, Name: w.Name, Reason: reason})
			continue
		}
		fmt.Fprintf(stdout, "%s: upgraded to %s\n", w.Name, target)
		emit("upgraded", w.Name, w.ID, "")
		res.Upgraded = append(res.Upgraded, w.Name)
	}

	// Upgrade the lead itself last (if behind target or forced), checkpointing
	// its own running boxes first, then scheduling a restart after the operation
	// finishes so the response and completion event flush cleanly.
	leadName := s.localName(ws)
	if version.String() != target || force {
		fmt.Fprintf(stdout, "%s (lead): checkpointing running boxes and upgrading to %s\n", leadName, target)
		emit("upgrading", leadName, s.local, "checkpointing running boxes and installing release")
		root := filepath.Dir(s.cfg.Dir)
		if _, err := agent.InstallUpgradeBundle(ctx, root, bundlePath, sum, target, s.checkpointLocalRunning, s.upgradeHooks); err != nil {
			emit("error", leadName, s.local, err.Error())
			return api.UpgradeResult{}, err
		}
		res.Upgraded = append(res.Upgraded, cmp.Or(leadName, "lead"))
		res.LeadRestarting = true
		fmt.Fprintf(stdout, "%s (lead): upgraded to %s, restarting hutchd\n", leadName, target)
		emit("upgraded", leadName, s.local, "restarting hutchd")
		if s.cfg.Restart != nil {
			time.AfterFunc(200*time.Millisecond, s.cfg.Restart)
		}
	} else if leadName != "" {
		fmt.Fprintf(stdout, "%s (lead): already on %s\n", leadName, target)
	}

	emit("done", "", "", fmt.Sprintf("upgraded %d, skipped %d", len(res.Upgraded), len(res.Skipped)))
	return res, nil
}

func (s *Server) localName(ws []api.Worker) string {
	for _, w := range ws {
		if w.ID == s.local {
			return w.Name
		}
	}
	return s.local
}

func (s *Server) upgradeWorker(ctx context.Context, wk *workerConn, target, bundlePath, sum string, size int64) error {
	f, err := os.Open(bundlePath)
	if err != nil {
		return err
	}
	defer f.Close()

	conn, err := rpc.OpenStream(ctx, wk.sess, api.WorkerUpgrade, api.WorkerUpgradeParams{
		Version: target,
		SHA256:  sum,
		Size:    size,
	})
	if err != nil {
		return err
	}
	if _, err := io.Copy(conn, f); err != nil {
		conn.Close()
		return fmt.Errorf("stream bundle: %w", err)
	}
	var resp api.WorkerUpgradeResult
	err = json.NewDecoder(conn).Decode(&resp)
	conn.Close()
	if err != nil {
		return fmt.Errorf("worker upgrade reply: %w", err)
	}
	if resp.Error != "" {
		return fmt.Errorf("%s", resp.Error)
	}
	return s.waitWorkerVersion(ctx, wk.id, target)
}

func (s *Server) waitWorkerVersion(ctx context.Context, id, target string) error {
	timeout := s.upgradeWaitTimeout
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		if wk, err := s.worker(id); err == nil && wk.info.Version == target {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("timed out waiting for %s to reconnect on %s", id, target)
		case <-tick.C:
		}
	}
}

func (s *Server) checkpointLocalRunning(ctx context.Context) error {
	if s.local == "" {
		return nil
	}
	wk, err := s.worker(s.local)
	if err != nil {
		return nil
	}
	boxes, err := s.store.boxes()
	if err != nil {
		return err
	}
	for _, b := range boxes {
		if b.Worker == s.local && b.State == api.BoxRunning {
			if err := rpc.Call(ctx, wk.sess, api.BoxSnapshot, api.IDParams{ID: b.ID}, nil); err != nil {
				return fmt.Errorf("checkpoint %s: %w", b.ID, err)
			}
		}
	}
	return nil
}
