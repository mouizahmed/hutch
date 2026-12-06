package apiclient

import (
	"context"

	"github.com/mouizahmed/hutch/internal/mcpserver"
)

type mcpBackend struct {
	client *Client
}

var _ mcpserver.Backend = (*mcpBackend)(nil)

// NewMCPBackend adapts a *Client to the mcpserver.Backend interface.
func NewMCPBackend(c *Client) mcpserver.Backend {
	return &mcpBackend{client: c}
}

func (b *mcpBackend) ListBoxes(ctx context.Context) ([]mcpserver.BoxInfo, error) {
	boxes, err := b.client.ListBoxes(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]mcpserver.BoxInfo, len(boxes))
	for i, box := range boxes {
		out[i] = boxToMCP(box)
	}
	return out, nil
}

func (b *mcpBackend) GetBox(ctx context.Context, id string) (mcpserver.BoxInfo, error) {
	box, err := b.client.GetBox(ctx, id)
	if err != nil {
		return mcpserver.BoxInfo{}, err
	}
	return boxToMCP(box), nil
}

func (b *mcpBackend) CreateBox(ctx context.Context, req mcpserver.CreateBoxRequest) (mcpserver.BoxInfo, error) {
	box, err := b.client.CreateBox(ctx, CreateBoxRequest{
		ID:      req.ID,
		Project: req.Project,
		Image:   req.Image,
		Branch:  req.Branch,
		Worker:  req.Worker,
		VCPUs:   req.VCPUs,
		MemMiB:  req.MemMiB,
	})
	if err != nil {
		return mcpserver.BoxInfo{}, err
	}
	return boxToMCP(box), nil
}

func (b *mcpBackend) WakeBox(ctx context.Context, id string) (mcpserver.BoxInfo, error) {
	box, err := b.client.WakeBox(ctx, id)
	if err != nil {
		return mcpserver.BoxInfo{}, err
	}
	return boxToMCP(box), nil
}

func (b *mcpBackend) SleepBox(ctx context.Context, id string) (mcpserver.BoxInfo, error) {
	box, err := b.client.SleepBox(ctx, id)
	if err != nil {
		return mcpserver.BoxInfo{}, err
	}
	return boxToMCP(box), nil
}

func (b *mcpBackend) RemoveBox(ctx context.Context, id string) error {
	return b.client.RemoveBox(ctx, id)
}

func (b *mcpBackend) Exec(ctx context.Context, req mcpserver.ExecRequest) (mcpserver.ExecResult, error) {
	res, err := b.client.Exec(ctx, req.Box, ExecRequest{
		Command: req.Command,
		Argv:    req.Argv,
		Dir:     req.Dir,
		User:    req.User,
	})
	if err != nil {
		return mcpserver.ExecResult{}, err
	}
	return mcpserver.ExecResult{
		ExitCode: res.ExitCode,
		Stdout:   res.Stdout,
		Stderr:   res.Stderr,
	}, nil
}

func (b *mcpBackend) RunAgent(ctx context.Context, req mcpserver.RunAgentRequest) (mcpserver.RunAgentResult, error) {
	res, err := b.client.Run(ctx, req.Box, RunRequest{
		Prompt:    req.Prompt,
		Agent:     req.Agent,
		Model:     req.Model,
		Autonomy:  req.Autonomy,
		SessionID: req.SessionID,
		Dir:       req.Dir,
		Stream:    false,
	})
	if err != nil {
		return mcpserver.RunAgentResult{}, err
	}
	return mcpserver.RunAgentResult{
		SessionID: res.SessionID,
		Text:      res.Text,
		ToolsUsed: res.ToolsUsed,
		ExitCode:  res.ExitCode,
		IsError:   res.IsError,
		Stderr:    res.Stderr,
	}, nil
}

func (b *mcpBackend) ReadFile(ctx context.Context, box, path string) (mcpserver.FileContent, error) {
	fc, err := b.client.ReadFile(ctx, box, path)
	if err != nil {
		return mcpserver.FileContent{}, err
	}
	return mcpserver.FileContent{
		Path:    fc.Path,
		IsDir:   fc.IsDir,
		Content: fc.Content,
		Entries: fc.Entries,
	}, nil
}

func (b *mcpBackend) WriteFile(ctx context.Context, box, path, content string) error {
	return b.client.WriteFile(ctx, box, path, content)
}

func (b *mcpBackend) GitDiff(ctx context.Context, box string) (mcpserver.GitDiffResult, error) {
	res, err := b.client.GitDiff(ctx, box)
	if err != nil {
		return mcpserver.GitDiffResult{}, err
	}
	return mcpserver.GitDiffResult{
		Branch: res.Branch,
		Status: res.Status,
		Diff:   res.Diff,
	}, nil
}

func boxToMCP(b Box) mcpserver.BoxInfo {
	return mcpserver.BoxInfo{
		ID:       b.ID,
		State:    b.State,
		Machine:  b.Machine,
		Worker:   b.Worker,
		Image:    b.Image,
		Branch:   b.Branch,
		VCPUs:    b.VCPUs,
		MemMiB:   b.MemMiB,
		Changes:  b.Changes,
		Unpushed: b.Unpushed,
	}
}
