package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/hashicorp/yamux"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/apiclient"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/wire"
)

// v1Client is a client of the machine's /v1 API over the CLI's connection.
func v1Client(sess *yamux.Session) *apiclient.Client {
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		if leadDown {
			return nil, errors.New("this needs the lead, which is unreachable")
		}
		// The transport closes the connection when a request is canceled.
		conn, err := rpc.OpenStream(context.WithoutCancel(ctx), sess, api.V1, struct{}{})
		if err != nil {
			return nil, err
		}
		var ready rpc.Frame
		if err = wire.ReadMax(conn, &ready, wire.MaxRPCFrame); err == nil && ready.Type == rpc.FrameError {
			err = ready.Err()
			if strings.Contains(err.Error(), "unknown method") {
				err = errors.New("the machine's hutchd is older than this command: hutch machine upgrade")
			}
		}
		if err != nil {
			conn.Close()
			return nil, err
		}
		return conn, nil
	}
	return apiclient.New("http://localhost", "", apiclient.WithHTTPClient(&http.Client{
		Transport: &http.Transport{DialContext: dial, DisableKeepAlives: true},
	}))
}

// v1Error is err worded as the machine's other errors are.
func v1Error(err error) error {
	var refused *apiclient.APIError
	if errors.As(err, &refused) {
		kinds := map[int]rpc.Kind{http.StatusBadRequest: rpc.Invalid, http.StatusNotFound: rpc.NotFound, http.StatusConflict: rpc.Conflict, http.StatusForbidden: rpc.Forbidden}
		return rpc.Errorf(kinds[refused.StatusCode], "%s", refused.Message)
	}
	var sent *url.Error
	if errors.As(err, &sent) {
		return sent.Err
	}
	return err
}

func v1Do(ctx context.Context, sess *yamux.Session, method, path string, in, out any) error {
	return v1Error(v1Client(sess).Do(ctx, method, path, in, out))
}

// v1Operation is callOperation for a /v1 route: it prints the operation's output
// and reads its result into out. Ctrl-C stops following; the operation goes on.
func v1Operation(ctx context.Context, sess *yamux.Session, path string, in, out any, stdout *os.File) error {
	var id string
	done, err := v1Client(sess).Operation(ctx, path, in, func(op string) { id = op }, printOutput(stdout))
	if err != nil && ctx.Err() != nil && id != "" {
		return fmt.Errorf("stopped following; the operation keeps running\n  hutch operations %s", id)
	}
	if err != nil || out == nil {
		return v1Error(err)
	}
	return json.Unmarshal(done, out)
}

// printOutput prints an operation's output as it had it: on stdout or stderr.
func printOutput(stdout *os.File) func(stream, text string) {
	return func(stream, text string) {
		w := stdout
		if stream == "stderr" {
			w = os.Stderr
		}
		fmt.Fprint(w, text)
	}
}

// environmentPath is the /v1 path of environment id, or of something of it.
func environmentPath(id string, parts ...string) string {
	path := "/v1/environments/" + url.PathEscape(id)
	for _, p := range parts {
		path += "/" + p
	}
	return path
}
