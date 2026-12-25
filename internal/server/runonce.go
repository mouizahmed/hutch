package server

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/mcpserver"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// runOnceHTTPRequest is POST /v1/run: a command to run in a new box with files
// copied in first, after which the box is removed unless Keep.
type runOnceHTTPRequest struct {
	Command string            `json:"command" doc:"Shell command, run with sh -lc when argv is empty"`
	Argv    []string          `json:"argv"`
	Dir     string            `json:"dir" doc:"Folder under /workspace to run in"`
	Env     map[string]string `json:"env" doc:"Environment variables for the command only; never stored or logged"`
	Timeout int               `json:"timeout" doc:"Seconds before the command is killed: 300 by default, at most 3600"`
	// Files are text files to write, by path under /workspace.
	Files map[string]string `json:"files" doc:"Text files to write, by path under /workspace"`
	// Archive is a tar, or a gzipped tar, unpacked into /workspace before Files.
	Archive []byte `json:"archive" doc:"A tar or gzipped tar unpacked into /workspace before files"`
	Keep    bool   `json:"keep" doc:"Leave the box when the command ends"`

	From      string   `json:"from" doc:"Sleeping box to fork instead of the base image"`
	Image     string   `json:"image"`
	VCPUs     int      `json:"vcpus"`
	MemMiB    int      `json:"mem_mib"`
	DiskBytes int64    `json:"disk_bytes"`
	Worker    string   `json:"worker"`
	Egress    string   `json:"egress"`
	Domains   []string `json:"domains"`
	// Credentials are the logins the box is granted; [] grants none.
	Credentials []string `json:"credentials" doc:"Logins the box is granted. Unset grants none for non-admin tokens; explicit grants (including *) require logins scope. Admins and console sessions default to all (a fork keeps its source's); [] grants none, so egress deny then reaches nothing."`
	Profile     string   `json:"profile,omitempty" doc:"Credential profile the box's logins come from; empty keeps a fork source's, else the default profile"`
}

type runOnceHTTPResponse struct {
	Box      string `json:"box"`
	Kept     bool   `json:"kept"`
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	TimedOut bool   `json:"timed_out"`
	// Withheld is, as a created box's, what its environment asks for and it
	// didn't get.
	Withheld []api.ConfigSetting `json:"withheld,omitempty"`
	// Warnings are what failed or was skipped when the box was set up.
	Warnings []string `json:"warnings,omitempty"`
}

// runOnceGrace is how much longer than its command a run-once box may live:
// the lead removes it then even if hutchd lost track of it mid-run.
const runOnceGrace = 15 * time.Minute

// runOnceRemoveTimeout bounds removing the box after the run.
const runOnceRemoveTimeout = 2 * time.Minute

// runOnceTar is req's Archive and Files as one plain tar.
func runOnceTar(req runOnceHTTPRequest) ([]byte, error) {
	if len(req.Archive) == 0 && len(req.Files) == 0 {
		return nil, nil
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if len(req.Archive) > 0 {
		var r io.Reader = bytes.NewReader(req.Archive)
		if bytes.HasPrefix(req.Archive, []byte{0x1f, 0x8b}) {
			zr, err := gzip.NewReader(r)
			if err != nil {
				return nil, rpc.Errorf(rpc.Invalid, "archive: %v", err)
			}
			r = zr
		}
		tr := tar.NewReader(r)
		for {
			h, err := tr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return nil, rpc.Errorf(rpc.Invalid, "archive: not a tar: %v", err)
			}
			if err := tw.WriteHeader(h); err != nil {
				return nil, err
			}
			if _, err := io.Copy(tw, tr); err != nil {
				return nil, rpc.Errorf(rpc.Invalid, "archive: %v", err)
			}
		}
	}
	names := make([]string, 0, len(req.Files))
	for name := range req.Files {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		clean := path.Clean(strings.TrimPrefix(name, "/workspace/"))
		if name == "" || path.IsAbs(clean) || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
			return nil, rpc.Errorf(rpc.Invalid, "files: %q is not a path under /workspace", name)
		}
		content := req.Files[name]
		if err := tw.WriteHeader(&tar.Header{Name: clean, Mode: 0o644, Size: int64(len(content)), Typeflag: tar.TypeReg, ModTime: time.Now()}); err != nil {
			return nil, err
		}
		if _, err := io.WriteString(tw, content); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// runOnce creates a box, copies req's files into /workspace, runs the command
// there and removes the box unless req.Keep: when the command ends, times out,
// or the caller goes away.
func (s *Server) runOnce(ctx context.Context, tok *api.APIToken, req runOnceHTTPRequest) (runOnceHTTPResponse, int, error) {
	if !tok.HasScope("exec") {
		return runOnceHTTPResponse{}, http.StatusForbidden, errors.New("forbidden: token lacks exec scope")
	}
	cmd := execHTTPRequest{Command: req.Command, Argv: req.Argv, Env: req.Env, Timeout: req.Timeout, User: "dev"}
	if err := cmd.bound(); err != nil {
		return runOnceHTTPResponse{}, 0, err
	}
	cmd.Dir = "/workspace"
	if d := strings.Trim(req.Dir, "/"); d != "" {
		if clean := path.Clean(d); clean == ".." || strings.HasPrefix(clean, "../") {
			return runOnceHTTPResponse{}, http.StatusBadRequest, fmt.Errorf("dir %q is outside /workspace", req.Dir)
		}
		cmd.Dir = path.Join("/workspace", d)
	}
	if _, err := cmd.params("check"); err != nil {
		return runOnceHTTPResponse{}, 0, err
	}
	archive, err := runOnceTar(req)
	if err != nil {
		return runOnceHTTPResponse{}, 0, err
	}
	create := createBoxHTTPRequest{From: req.From, Image: req.Image, VCPUs: req.VCPUs, MemMiB: req.MemMiB, DiskBytes: req.DiskBytes,
		Worker: req.Worker, Egress: req.Egress, Domains: req.Domains, Credentials: req.Credentials, Profile: req.Profile}
	if !req.Keep {
		create.TTL = (time.Duration(cmd.Timeout)*time.Second + runOnceGrace).String()
	}
	box, status, err := s.createBoxFromReq(ctx, tok, create)
	if err != nil {
		return runOnceHTTPResponse{}, status, err
	}
	res := runOnceHTTPResponse{Box: box.ID, Kept: req.Keep, Withheld: box.Withheld, Warnings: box.Warnings}
	if !req.Keep {
		defer func() {
			rm, cancel := context.WithTimeout(context.WithoutCancel(ctx), runOnceRemoveTimeout)
			defer cancel()
			if err := s.removeBox(rm, box.ID); err != nil {
				log.Printf("run: removing %s: %v", box.ID, err)
			}
		}()
	}
	if len(archive) > 0 {
		var stderr bytes.Buffer
		code, _, err := s.runExec(ctx, api.ExecParams{ID: box.ID, User: "dev", Argv: []string{"sh", "-c", "mkdir -p /workspace && exec tar -xf - -C /workspace"}}, archive, 0, io.Discard, &stderr)
		if err != nil {
			return res, 0, fmt.Errorf("copying files into %s: %w", box.ID, err)
		}
		if code != 0 {
			return res, 0, fmt.Errorf("copying files into %s: tar exited %d: %s", box.ID, code, strings.TrimSpace(stderr.String()))
		}
	}
	p, err := cmd.params(box.ID)
	if err != nil {
		return res, 0, err
	}
	var stdout, stderr bytes.Buffer
	code, timedOut, err := s.runExec(ctx, p, nil, time.Duration(cmd.Timeout)*time.Second, &stdout, &stderr)
	if err != nil {
		return res, 0, err
	}
	res.ExitCode, res.Stdout, res.Stderr, res.TimedOut = code, stdout.String(), stderr.String(), timedOut
	return res, http.StatusOK, nil
}

func (s *Server) httpRunOnce(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	req, err := decodeBody[runOnceHTTPRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	res, status, err := s.runOnce(r.Context(), tok, req)
	if err != nil {
		if status != 0 {
			writeJSONError(w, status, err.Error())
			return
		}
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// RunOnce is hutch_run_once: POST /v1/run for MCP.
func (b *tokenMCPBackend) RunOnce(ctx context.Context, req mcpserver.RunOnceRequest) (mcpserver.RunOnceResult, error) {
	if err := b.checkScope("boxes:write"); err != nil {
		return mcpserver.RunOnceResult{}, err
	}
	res, _, err := b.s.runOnce(ctx, b.tok, runOnceHTTPRequest{
		Command: req.Command, Argv: req.Argv, Dir: req.Dir, Env: req.Env, Timeout: req.Timeout,
		Files: req.Files, Keep: req.Keep, From: req.From, Image: req.Image,
		Egress: req.Egress, Domains: req.Domains, Credentials: req.Credentials, Profile: req.Profile,
	})
	if err != nil {
		return mcpserver.RunOnceResult{}, err
	}
	return mcpserver.RunOnceResult{Box: res.Box, Kept: res.Kept, ExitCode: res.ExitCode, Stdout: res.Stdout, Stderr: res.Stderr, TimedOut: res.TimedOut, Withheld: res.Withheld, Warnings: res.Warnings}, nil
}
