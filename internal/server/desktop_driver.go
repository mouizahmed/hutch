package server

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/mcpserver"
	"github.com/mouizahmed/hutch/internal/rpc"
)

const (
	maxDesktopAnswer = 32 << 20
	maxDesktopArgs   = 512 << 10 // the driver takes lines of up to 1 MiB
)

// desktopDriver is a connection to a CUA driver started in a box for it. The
// driver counts its views from 1 each time it starts, so what names one is the
// session and the number.
type desktopDriver struct {
	session string
	ctx     context.Context // done once it has stopped
	stop    func()
	in      io.WriteCloser
	out     *bufio.Reader
	idle    *time.Timer
	calls   int
}

func (s *Server) startDriver(w *workerConn, box string, argv ...string) *desktopDriver {
	ctx, cancel := context.WithCancel(withoutWake(context.Background(), box))
	stdin, in := io.Pipe()
	out, stdout := io.Pipe()
	d := &desktopDriver{session: randomHex(8), ctx: ctx, in: in, out: bufio.NewReader(out)}
	d.stop = func() {
		cancel()
		in.Close()
		out.Close()
	}
	d.idle = time.AfterFunc(s.waits.desktopIdle, d.stop)
	go func() {
		_, err := s.exec(ctx, w, api.ExecParams{ID: box, Argv: argv, Quiet: true,
			Env: []string{"DO_NOT_TRACK=1", "CUA_DRIVER_RS_TELEMETRY_ENABLED=false"}}, stdin, stdout, io.Discard)
		stdout.CloseWithError(cmp.Or(err, io.EOF))
		stdin.Close()
		cancel()
		d.idle.Stop()
		s.desktops.CompareAndDelete(box, d)
	}()
	return d
}

type desktopAnswer struct {
	Content []mcpserver.ToolContent `json:"content"`
	IsError bool                    `json:"isError"`
}

// call stops the driver if ctx ends first, and with it what the call had left to do.
func (d *desktopDriver) call(ctx context.Context, tool string, args any) (a desktopAnswer, err error) {
	defer context.AfterFunc(ctx, d.stop)()
	defer func() {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		if err != nil {
			d.stop()
		}
	}()
	var send bytes.Buffer
	lines := json.NewEncoder(&send)
	if d.calls == 0 {
		_ = lines.Encode(map[string]any{"jsonrpc": "2.0", "id": 0, "method": "initialize", "params": map[string]any{
			"protocolVersion": mcpserver.ProtocolVersion, "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "hutch", "version": "1"}}})
		_ = lines.Encode(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	}
	d.calls++
	if err := lines.Encode(map[string]any{"jsonrpc": "2.0", "id": d.calls, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": args}}); err != nil {
		return a, rpc.Errorf(rpc.Invalid, "arguments: %w", err)
	}
	if _, err := d.in.Write(send.Bytes()); err != nil {
		return a, err
	}
	for {
		line, err := d.readLine()
		if err != nil {
			return a, err
		}
		var reply struct {
			ID     json.RawMessage
			Result desktopAnswer
			Error  *struct{ Message string }
		}
		if err := json.Unmarshal(line, &reply); err != nil {
			return a, fmt.Errorf("its answer isn't MCP: %w", err)
		}
		if string(reply.ID) != strconv.Itoa(d.calls) {
			continue
		}
		if reply.Error != nil {
			return a, errors.New(rpc.Printable(reply.Error.Message))
		}
		return reply.Result.checked()
	}
}

func (d *desktopDriver) readLine() (line []byte, err error) {
	for {
		part, err := d.out.ReadSlice('\n')
		if len(line)+len(part) > maxDesktopAnswer {
			return nil, fmt.Errorf("its answer is over %d MiB", maxDesktopAnswer>>20)
		}
		line = append(line, part...)
		if !errors.Is(err, bufio.ErrBufferFull) {
			return line, err
		}
	}
}

func (a desktopAnswer) checked() (desktopAnswer, error) {
	out := desktopAnswer{Content: []mcpserver.ToolContent{}, IsError: a.IsError}
	for _, c := range a.Content {
		switch c.Type {
		case "text":
			out.Content = append(out.Content, mcpserver.ToolContent{Type: "text", Text: c.Text})
		case "image":
			data, err := base64.StdEncoding.DecodeString(c.Data)
			if is := http.DetectContentType(data); err != nil || is != c.MimeType || is != "image/png" && is != "image/jpeg" {
				return a, errors.New("its picture isn't a PNG or JPEG")
			}
			out.Content = append(out.Content, mcpserver.ToolContent{Type: "image", Data: c.Data, MimeType: c.MimeType})
		}
	}
	return out, nil
}

type desktopHTTPRequest struct {
	Tool      string          `json:"tool" doc:"apps or computer"`
	Arguments json.RawMessage `json:"arguments" doc:"The tool's arguments, as CUA's driver takes them"`
	Session   string          `json:"session" doc:"The session of the answer that had the view; required with actions"`
}

type desktopHTTPResponse struct {
	Session string                  `json:"session" doc:"Names the driver that answered: its views are good only with it"`
	Content []mcpserver.ToolContent `json:"content" doc:"The driver's answer, as MCP content: texts, and pictures in base64"`
	IsError bool                    `json:"is_error" doc:"The driver refused the call, or an action failed: a text says which"`
}

func (s *Server) httpDesktop(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	req, err := decodeBody[desktopHTTPRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := s.useDesktop(r.Context(), r.PathValue("id"), req)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// allowedDesktop refuses a token limited to other credential profiles than the box's:
// what the box is signed in to is on its screen.
func (s *Server) allowedDesktop(ctx context.Context, id string) (api.Box, error) {
	b, err := s.desktopBox(id)
	if profile := s.boxProfile(id); err == nil && profile != "" {
		err = s.allowProfile(ctx, profile)
	}
	return b, err
}

func (s *Server) useDesktop(ctx context.Context, id string, req desktopHTTPRequest) (res desktopHTTPResponse, err error) {
	args := map[string]json.RawMessage{}
	switch {
	// The driver runs more tools than the two it lists.
	case req.Tool != "apps" && req.Tool != "computer":
		return res, rpc.Errorf(rpc.Invalid, "tool is apps or computer")
	case len(req.Arguments) > maxDesktopArgs:
		return res, rpc.Errorf(rpc.Invalid, "arguments are over %d KiB", maxDesktopArgs>>10)
	}
	if len(req.Arguments) > 0 {
		if err := json.Unmarshal(req.Arguments, &args); err != nil || args == nil {
			return res, rpc.Errorf(rpc.Invalid, "arguments is an object")
		}
	}
	if _, err := s.allowedDesktop(ctx, id); err != nil {
		return res, err
	}
	w, err := s.awake(ctx, id)
	if err != nil {
		return res, err
	}
	tctx, cancel := context.WithTimeout(ctx, s.waits.desktop)
	defer cancel()
	unlock, err := s.driving.lockContext(tctx, id)
	if err != nil {
		return res, cmp.Or(ctx.Err(), rpc.Errorf(rpc.Unavailable, "another caller is using the desktop of %s: try again", id))
	}
	defer unlock()
	had, _ := s.desktops.Load(id)
	d, _ := had.(*desktopDriver)
	fresh := d == nil || d.ctx.Err() != nil
	if args["actions"] != nil && (fresh || req.Session != d.session) {
		return res, rpc.Errorf(rpc.Conflict, "nothing was sent: actions need the view and the session of the last look at the desktop of %s, and this session isn't the one it has now: look again", id)
	}
	if fresh {
		d = s.startDriver(w, id, "hutch-desktop-mcp")
		s.desktops.Store(id, d)
	}
	a, err := d.call(tctx, req.Tool, args)
	d.idle.Reset(s.waits.desktopIdle)
	switch {
	case err == nil:
		return desktopHTTPResponse{Session: d.session, Content: a.Content, IsError: a.IsError}, nil
	case ctx.Err() != nil:
		return res, ctx.Err()
	}
	return res, driverErr(id, err, "; what it was asked may be done in part: look again")
}

func driverErr(box string, err error, then string) error {
	switch {
	case rpc.KindOf(err) != "":
		return err
	case errors.Is(err, context.DeadlineExceeded):
		err = errors.New("it didn't answer in time")
	case errors.Is(err, io.EOF):
		err = errors.New("its driver stopped")
	}
	return rpc.Errorf(rpc.Unavailable, "the desktop of %s: %w%s", box, err, then)
}

const screenshotTimeout = 15 * time.Second

// A page asks for this every few seconds: it never wakes the box, and isn't use of it.
func (s *Server) httpDesktopScreenshot(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id, args := r.PathValue("id"), map[string]any{}
	if v := r.URL.Query().Get("max_size"); v != "" {
		n, err := strconv.ParseUint(v, 10, 16)
		if err != nil || n == 0 {
			writeJSONError(w, http.StatusBadRequest, "max_size is a number of pixels, from 1 to 65535")
			return
		}
		args["max_image_dimension"] = n
	}
	b, err := s.allowedDesktop(r.Context(), id)
	if err != nil {
		writeErr(w, err)
		return
	}
	kind, _ := s.kindOf(id)
	asleep := b.State != api.BoxRunning || kind != holdOpen
	var png []byte
	if !asleep {
		png, err = s.screenshot(r.Context(), b, args)
		asleep = err != nil && s.wentToSleep(r.Context(), id)
	}
	if asleep {
		writeJSONErrorCode(w, http.StatusConflict, "box_asleep", fmt.Sprintf("box %q isn't awake, and a screenshot doesn't wake it", id))
		return
	}
	if err != nil {
		writeErr(w, driverErr(id, err, ""))
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; sandbox")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(png)
}

// A machine puts an idle box to sleep by itself, and says so a moment later.
func (s *Server) wentToSleep(ctx context.Context, id string) bool {
	ctx, cancel := context.WithTimeout(ctx, s.waits.slept)
	defer cancel()
	for {
		if b, err := s.store.box(id); err == nil && b.State.Sleeping() {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func (s *Server) screenshot(ctx context.Context, b api.Box, args map[string]any) ([]byte, error) {
	w, err := s.worker(b.Worker)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, screenshotTimeout)
	defer cancel()
	unlock, err := s.driving.lockContext(ctx, "screenshot of "+b.ID)
	if err != nil {
		return nil, err
	}
	defer unlock()
	// Not hutch-desktop-mcp, which counts a call as use of the desktop.
	d := s.startDriver(w, b.ID, "cua-driver", "mcp")
	defer func() {
		d.in.Close() // it ends by itself then
		d.idle.Reset(5 * time.Second)
	}()
	a, err := d.call(ctx, "get_desktop_state", args)
	if err != nil {
		return nil, err
	}
	said := "it sent no picture"
	for _, c := range a.Content {
		if c.MimeType == "image/png" {
			return base64.StdEncoding.DecodeString(c.Data)
		}
		said = cmp.Or(rpc.Printable(c.Text), said)
	}
	return nil, errors.New(said[:min(len(said), 300)])
}
