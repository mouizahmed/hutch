// Package apiclient provides a typed HTTP client SDK for the Hutch /v1 API.
package apiclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/mouizahmed/hutch/internal/dirtar"
	"github.com/mouizahmed/hutch/internal/headless"
	"github.com/mouizahmed/hutch/internal/ws"
)

// Option configures a Client.
type Option func(*Client)

// WithHTTPClient sets a custom *http.Client for API requests.
func WithHTTPClient(hc *http.Client) Option {
	return func(c *Client) {
		if hc != nil {
			c.httpClient = hc
		}
	}
}

// Client is a typed HTTP client for Hutch's /v1 HTTP API.
type Client struct {
	baseURL    string
	token      string
	httpClient *http.Client
}

// New constructs a new Client targeting baseURL with the given bearer token.
func New(baseURL, token string, opts ...Option) *Client {
	c := &Client{
		baseURL:    strings.TrimRight(baseURL, "/"),
		token:      token,
		httpClient: &http.Client{},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

// APIError represents a non-2xx HTTP response from the Hutch API.
type APIError struct {
	StatusCode int
	Message    string
	Body       []byte
}

func (e *APIError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("hutch api error (status %d): %s", e.StatusCode, e.Message)
	}
	return fmt.Sprintf("hutch api error (status %d): %s", e.StatusCode, http.StatusText(e.StatusCode))
}

// HealthResponse is returned by GET /v1/health.
type HealthResponse struct {
	Status    string `json:"status"`
	Version   string `json:"version,omitempty"`
	APIListen string `json:"api_listen,omitempty"`
}

// Box describes a Hutch sandbox.
type Box struct {
	ID       string `json:"id"`
	State    string `json:"state"`
	Machine  string `json:"machine,omitempty"`
	Worker   string `json:"worker,omitempty"`
	Image    string `json:"image,omitempty"`
	Branch   string `json:"branch,omitempty"`
	VCPUs    int    `json:"vcpus,omitempty"`
	MemMiB   int    `json:"mem_mib,omitempty"`
	Changes  int    `json:"changes,omitempty"`
	Unpushed int    `json:"unpushed,omitempty"`
	// Profile is the credential profile its logins come from.
	Profile string `json:"profile,omitempty"`
}

// CreateBoxRequest specifies parameters for POST /v1/boxes.
type CreateBoxRequest struct {
	ID          string `json:"id,omitempty"`
	Environment string `json:"environment,omitempty"`
	Image       string `json:"image,omitempty"`
	Branch      string `json:"branch,omitempty"`
	Worker      string `json:"worker,omitempty"`
	VCPUs       int    `json:"vcpus,omitempty"`
	MemMiB      int    `json:"mem_mib,omitempty"`
	DiskBytes   int64  `json:"disk_bytes,omitempty"`
	From        string `json:"from,omitempty"`
	WorkFrom    string `json:"work_from,omitempty"`
	// FromWorktree is the branch of WorkFrom's worktree to copy instead of /workspace.
	FromWorktree string   `json:"from_worktree,omitempty"`
	Egress       string   `json:"egress,omitempty"`
	Domains      []string `json:"domains,omitempty"`
	// Credentials are the logins to grant: nil grants all (a fork keeps its
	// source's), an empty list none.
	Credentials []string `json:"credentials"`
	// Profile is the credential profile they come from: empty keeps a fork
	// source's, else takes the environment's, else the default profile.
	Profile string `json:"profile,omitempty"`
}

// AttachOptions configures a WebSocket PTY attach connection.
type AttachOptions struct {
	Thread int
	Rows   int
	Cols   int
	Shell  bool
}

// ExecRequest specifies parameters for POST /v1/boxes/{id}/exec.
type ExecRequest struct {
	Command string   `json:"command,omitempty"`
	Argv    []string `json:"argv,omitempty"`
	Dir     string   `json:"dir,omitempty"`
	User    string   `json:"user,omitempty"`
}

// ExecResult is returned by POST /v1/boxes/{id}/exec.
type ExecResult struct {
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
}

// RunOnceRequest specifies parameters for POST /v1/run: a command to run in a
// new box, with Archive and then Files copied into /workspace first.
type RunOnceRequest struct {
	Command string            `json:"command,omitempty"`
	Argv    []string          `json:"argv,omitempty"`
	Dir     string            `json:"dir,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	Timeout int               `json:"timeout,omitempty"`
	// Files are text files by path under /workspace.
	Files map[string]string `json:"files,omitempty"`
	// Archive is a tar or gzipped tar; ArchiveDir makes one of a folder.
	Archive []byte `json:"archive,omitempty"`
	// Keep leaves the box when the command ends.
	Keep   bool   `json:"keep,omitempty"`
	From   string `json:"from,omitempty"`
	Image  string `json:"image,omitempty"`
	VCPUs  int    `json:"vcpus,omitempty"`
	MemMiB int    `json:"mem_mib,omitempty"`
	// Egress is open, allowlist or deny; Domains are the allowlist's.
	Egress  string   `json:"egress,omitempty"`
	Domains []string `json:"domains,omitempty"`
	// Credentials are the logins to grant: nil grants all, an empty list none.
	Credentials []string `json:"credentials"`
	// Profile is the credential profile they come from; empty is the default.
	Profile string `json:"profile,omitempty"`
}

// RunOnceResult is returned by POST /v1/run.
type RunOnceResult struct {
	Box      string `json:"box"`
	Kept     bool   `json:"kept"`
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	TimedOut bool   `json:"timed_out"`
}

// RunRequest specifies parameters for POST /v1/boxes/{id}/run.
type RunRequest struct {
	Prompt    string `json:"prompt"`
	Agent     string `json:"agent,omitempty"`
	Model     string `json:"model,omitempty"`
	Autonomy  string `json:"autonomy,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	Dir       string `json:"dir,omitempty"`
	Stream    bool   `json:"stream,omitempty"`
}

// RunResult is returned by POST /v1/boxes/{id}/run when stream is false.
type RunResult struct {
	SessionID string           `json:"session_id,omitempty"`
	Text      string           `json:"text"`
	ToolsUsed []string         `json:"tools_used,omitempty"`
	ExitCode  int              `json:"exit_code"`
	IsError   bool             `json:"is_error,omitempty"`
	Stderr    string           `json:"stderr,omitempty"`
	Usage     *headless.Usage  `json:"usage,omitempty"`
	Events    []headless.Event `json:"events,omitempty"`
}

// FileContent is returned by GET /v1/boxes/{id}/files.
type FileContent struct {
	Path    string   `json:"path"`
	IsDir   bool     `json:"is_dir,omitempty"`
	Content string   `json:"content,omitempty"`
	Entries []string `json:"entries,omitempty"`
}

// SSEEvent represents a single Server-Sent Event frame from GET /v1/events.
type SSEEvent struct {
	Event string          `json:"event,omitempty"`
	Data  json.RawMessage `json:"data"`
}

// RawEvent is an alias for SSEEvent.
type RawEvent = SSEEvent

// Token describes an API token returned by /v1/tokens.
type Token struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Scopes   []string `json:"scopes,omitempty"`
	Boxes    []string `json:"boxes,omitempty"`
	Created  string   `json:"created,omitempty"`
	Expires  string   `json:"expires,omitempty"`
	LastUsed string   `json:"last_used,omitempty"`
}

// CreateTokenRequest specifies parameters for POST /v1/tokens.
type CreateTokenRequest struct {
	Name   string   `json:"name"`
	Scopes []string `json:"scopes,omitempty"`
	Boxes  []string `json:"boxes,omitempty"`
	TTL    string   `json:"ttl,omitempty"`
}

// CreateTokenResponse is returned by POST /v1/tokens.
type CreateTokenResponse struct {
	Token  Token  `json:"token"`
	Secret string `json:"secret"`
}

// Health calls GET /v1/health.
func (c *Client) Health(ctx context.Context) (HealthResponse, error) {
	var out HealthResponse
	err := c.doJSON(ctx, http.MethodGet, "/v1/health", false, nil, &out)
	return out, err
}

// ListBoxes calls GET /v1/boxes.
func (c *Client) ListBoxes(ctx context.Context) ([]Box, error) {
	var out []Box
	err := c.doJSON(ctx, http.MethodGet, "/v1/boxes", true, nil, &out)
	return out, err
}

// GetBox calls GET /v1/boxes/{id}.
func (c *Client) GetBox(ctx context.Context, id string) (Box, error) {
	var out Box
	err := c.doJSON(ctx, http.MethodGet, "/v1/boxes/"+url.PathEscape(id), true, nil, &out)
	return out, err
}

// CreateBox calls POST /v1/boxes.
func (c *Client) CreateBox(ctx context.Context, req CreateBoxRequest) (Box, error) {
	var out Box
	err := c.doJSON(ctx, http.MethodPost, "/v1/boxes", true, req, &out)
	return out, err
}

// WakeBox calls POST /v1/boxes/{id}/wake.
func (c *Client) WakeBox(ctx context.Context, id string) (Box, error) {
	var out Box
	err := c.doJSON(ctx, http.MethodPost, "/v1/boxes/"+url.PathEscape(id)+"/wake", true, nil, &out)
	return out, err
}

// SleepBox calls POST /v1/boxes/{id}/sleep.
func (c *Client) SleepBox(ctx context.Context, id string) (Box, error) {
	var out Box
	err := c.doJSON(ctx, http.MethodPost, "/v1/boxes/"+url.PathEscape(id)+"/sleep", true, nil, &out)
	return out, err
}

// RemoveBox calls DELETE /v1/boxes/{id}. Without force, a box with uncommitted
// files or unpushed commits is refused with a conflict.
func (c *Client) RemoveBox(ctx context.Context, id string, force bool) error {
	path := "/v1/boxes/" + url.PathEscape(id)
	if force {
		path += "?force=true"
	}
	return c.doJSON(ctx, http.MethodDelete, path, true, nil, nil)
}

// Exec calls POST /v1/boxes/{id}/exec.
func (c *Client) Exec(ctx context.Context, boxID string, req ExecRequest) (ExecResult, error) {
	var out ExecResult
	err := c.doJSON(ctx, http.MethodPost, "/v1/boxes/"+url.PathEscape(boxID)+"/exec", true, req, &out)
	return out, err
}

// RunOnce calls POST /v1/run: it creates a box, copies the request's files in,
// runs the command, and removes the box unless req.Keep.
func (c *Client) RunOnce(ctx context.Context, req RunOnceRequest) (RunOnceResult, error) {
	var out RunOnceResult
	err := c.doJSON(ctx, http.MethodPost, "/v1/run", true, req, &out)
	return out, err
}

// ArchiveDir is a tar of dir for RunOnceRequest.Archive: in a Git checkout the
// files .gitignore keeps, elsewhere all but .git.
func ArchiveDir(dir string) ([]byte, error) {
	var buf bytes.Buffer
	if err := dirtar.Dir(&buf, dir); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Run calls POST /v1/boxes/{id}/run with stream=false and returns the aggregated result.
func (c *Client) Run(ctx context.Context, boxID string, req RunRequest) (RunResult, error) {
	req.Stream = false
	var out RunResult
	err := c.doJSON(ctx, http.MethodPost, "/v1/boxes/"+url.PathEscape(boxID)+"/run", true, req, &out)
	return out, err
}

// RunStream calls POST /v1/boxes/{id}/run with stream=true and streams headless.Event
// messages over Server-Sent Events to onEvent.
func (c *Client) RunStream(ctx context.Context, boxID string, req RunRequest, onEvent func(headless.Event) error) error {
	req.Stream = true
	httpReq, err := c.newRequest(ctx, http.MethodPost, "/v1/boxes/"+url.PathEscape(boxID)+"/run", true, req)
	if err != nil {
		return err
	}
	httpReq.Header.Set("Accept", "text/event-stream")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return decodeAPIError(resp)
	}

	return readSSE(resp.Body, func(_ string, data []byte) error {
		var ev headless.Event
		if err := json.Unmarshal(data, &ev); err != nil {
			return fmt.Errorf("decode headless event: %w", err)
		}
		if onEvent != nil {
			return onEvent(ev)
		}
		return nil
	})
}

// ReadFile calls GET /v1/boxes/{id}/files?path=<urlencoded>.
func (c *Client) ReadFile(ctx context.Context, boxID, path string) (FileContent, error) {
	var out FileContent
	endpoint := "/v1/boxes/" + url.PathEscape(boxID) + "/files?path=" + url.QueryEscape(path)
	err := c.doJSON(ctx, http.MethodGet, endpoint, true, nil, &out)
	return out, err
}

// WriteFile calls PUT /v1/boxes/{id}/files.
func (c *Client) WriteFile(ctx context.Context, boxID, path, content string) error {
	payload := struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}{
		Path:    path,
		Content: content,
	}
	return c.doJSON(ctx, http.MethodPut, "/v1/boxes/"+url.PathEscape(boxID)+"/files", true, payload, nil)
}

// Events subscribes to GET /v1/events over SSE and invokes onEvent for each event.
// It returns nil when ctx is canceled.
func (c *Client) Events(ctx context.Context, onEvent func(SSEEvent) error) error {
	httpReq, err := c.newRequest(ctx, http.MethodGet, "/v1/events", true, nil)
	if err != nil {
		return err
	}
	httpReq.Header.Set("Accept", "text/event-stream")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return decodeAPIError(resp)
	}

	err = readSSE(resp.Body, func(eventName string, data []byte) error {
		if onEvent == nil {
			return nil
		}
		raw := make(json.RawMessage, len(data))
		copy(raw, data)
		return onEvent(SSEEvent{
			Event: eventName,
			Data:  raw,
		})
	})
	if err != nil && ctx.Err() != nil {
		return nil
	}
	return err
}

// ListTokens calls GET /v1/tokens.
func (c *Client) ListTokens(ctx context.Context) ([]Token, error) {
	var out []Token
	err := c.doJSON(ctx, http.MethodGet, "/v1/tokens", true, nil, &out)
	return out, err
}

// CreateToken calls POST /v1/tokens.
func (c *Client) CreateToken(ctx context.Context, req CreateTokenRequest) (CreateTokenResponse, error) {
	var out CreateTokenResponse
	err := c.doJSON(ctx, http.MethodPost, "/v1/tokens", true, req, &out)
	return out, err
}

// DeleteToken calls DELETE /v1/tokens/{id}.
func (c *Client) DeleteToken(ctx context.Context, id string) error {
	return c.doJSON(ctx, http.MethodDelete, "/v1/tokens/"+url.PathEscape(id), true, nil, nil)
}

func (c *Client) newRequest(ctx context.Context, method, path string, auth bool, body any) (*http.Request, error) {
	var bodyReader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("marshal request body: %w", err)
		}
		bodyReader = bytes.NewReader(b)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if auth && c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	return req, nil
}

func (c *Client) doJSON(ctx context.Context, method, path string, auth bool, reqBody any, out any) error {
	req, err := c.newRequest(ctx, method, path, auth, reqBody)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return decodeAPIError(resp)
	}

	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}

func decodeAPIError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	apiErr := &APIError{StatusCode: resp.StatusCode, Body: body}

	var envelope struct {
		Error string `json:"error"`
	}
	if len(body) > 0 && json.Unmarshal(body, &envelope) == nil && envelope.Error != "" {
		apiErr.Message = envelope.Error
		return apiErr
	}

	if msg := strings.TrimSpace(string(body)); msg != "" {
		apiErr.Message = msg
	} else {
		apiErr.Message = http.StatusText(resp.StatusCode)
	}
	return apiErr
}

// readSSE parses a Server-Sent Events stream using bufio.Reader (with no 64KB line cap).
func readSSE(r io.Reader, handle func(event string, data []byte) error) error {
	br := bufio.NewReader(r)
	var (
		eventName string
		dataLines []string
	)

	dispatch := func() error {
		if len(dataLines) == 0 {
			eventName = ""
			return nil
		}
		payload := []byte(strings.Join(dataLines, "\n"))
		ev := eventName
		eventName = ""
		dataLines = dataLines[:0]
		return handle(ev, payload)
	}

	for {
		line, err := br.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}

		// Strip trailing CR/LF.
		line = strings.TrimSuffix(line, "\n")
		line = strings.TrimSuffix(line, "\r")

		switch {
		case line == "":
			if err := dispatch(); err != nil {
				return err
			}
		case strings.HasPrefix(line, ":"):
			// Comment / keepalive line; ignore.
		case strings.HasPrefix(line, "event:"):
			eventName = strings.TrimPrefix(strings.TrimPrefix(line, "event:"), " ")
		case strings.HasPrefix(line, "data:"):
			val := strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " ")
			dataLines = append(dataLines, val)
		default:
			// Ignore other SSE fields (id, retry, etc.).
		}

		if errors.Is(err, io.EOF) {
			if err := dispatch(); err != nil {
				return err
			}
			return nil
		}
	}
}

// AttachURL builds the WebSocket URL for GET /v1/boxes/{id}/attach.
func (c *Client) AttachURL(boxID string, opts AttachOptions) string {
	wsBase := c.baseURL
	switch {
	case strings.HasPrefix(wsBase, "https://"):
		wsBase = "wss://" + strings.TrimPrefix(wsBase, "https://")
	case strings.HasPrefix(wsBase, "http://"):
		wsBase = "ws://" + strings.TrimPrefix(wsBase, "http://")
	}
	q := url.Values{}
	if opts.Thread > 0 {
		q.Set("thread", fmt.Sprintf("%d", opts.Thread))
	}
	if opts.Rows > 0 {
		q.Set("rows", fmt.Sprintf("%d", opts.Rows))
	}
	if opts.Cols > 0 {
		q.Set("cols", fmt.Sprintf("%d", opts.Cols))
	}
	if opts.Shell {
		q.Set("shell", "true")
	}
	u := fmt.Sprintf("%s/v1/boxes/%s/attach", wsBase, url.PathEscape(boxID))
	if encoded := q.Encode(); encoded != "" {
		u += "?" + encoded
	}
	return u
}

// AttachWebSocket opens a WebSocket PTY attach session to a box thread or shell.
func (c *Client) AttachWebSocket(ctx context.Context, boxID string, opts AttachOptions) (*ws.Conn, error) {
	hdr := http.Header{}
	if c.token != "" {
		hdr.Set("Authorization", "Bearer "+c.token)
	}
	return ws.Dial(ctx, c.AttachURL(boxID, opts), hdr)
}

// PortProxyURL builds the HTTP reverse-proxy preview URL for a port inside boxID.
func (c *Client) PortProxyURL(boxID string, port int, subPath string) string {
	base := fmt.Sprintf("%s/v1/boxes/%s/ports/%d", c.baseURL, url.PathEscape(boxID), port)
	if subPath == "" || subPath == "/" {
		return base + "/"
	}
	return base + "/" + strings.TrimPrefix(subPath, "/")
}
