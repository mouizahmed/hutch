package apiclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
)

// Do calls a /v1 route, sending in as JSON unless it is nil, and reads the
// answer into out unless that is nil.
func (c *Client) Do(ctx context.Context, method, path string, in, out any) error {
	return c.doJSON(ctx, method, path, true, in, out)
}

// Operation posts in to a route that runs an operation and follows it: log gets
// its output and started its ID. It returns the operation's result.
func (c *Client) Operation(ctx context.Context, path string, in any, started func(id string), log func(stream, text string)) (json.RawMessage, error) {
	return c.follow(ctx, http.MethodPost, path, in, started, log)
}

// FollowOperation follows an operation that started before, from the start of
// the output kept of it.
func (c *Client) FollowOperation(ctx context.Context, id string, log func(stream, text string)) (json.RawMessage, error) {
	return c.follow(ctx, http.MethodGet, "/v1/operations/"+url.PathEscape(id), nil, func(string) {}, log)
}

func (c *Client) follow(ctx context.Context, method, path string, in any, started func(id string), log func(stream, text string)) (json.RawMessage, error) {
	req, err := c.newRequest(ctx, method, path, true, in)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, decodeAPIError(resp)
	}
	var done json.RawMessage
	err = readSSE(resp.Body, func(_ string, data []byte) error {
		var e struct {
			Type   string `json:"type"`
			ID     string `json:"id"`
			Stream string `json:"stream"`
			Text   string `json:"text"`
			Error  string `json:"error"`
		}
		if err := json.Unmarshal(data, &e); err != nil {
			return err
		}
		switch e.Type {
		case "operation":
			started(e.ID)
		case "log":
			log(e.Stream, e.Text)
		case "error":
			return errors.New(e.Error)
		case "done":
			done = append(done, data...)
		}
		return nil
	})
	if err == nil && done == nil {
		err = errors.New("the connection closed before the operation ended")
	}
	return done, err
}
