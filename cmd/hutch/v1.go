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
	"slices"
	"strings"

	"github.com/hashicorp/yamux"
	"golang.org/x/term"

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

// v1Delete prints the server's preview and asks for confirmation when required.
// With force it does neither.
func v1Delete(ctx context.Context, sess *yamux.Session, path string, force, ask bool, skipFlag string) (api.RmResult, error) {
	client := v1Client(sess)
	var plan api.DeletePlan
	var result api.RmResult
	doDelete := func(force bool) error {
		target := path
		if force {
			target += "?force=true"
		}
		return client.Do(ctx, http.MethodDelete, target, nil, &result)
	}
	if force {
		err := doDelete(true)
		return result, v1Error(err)
	}
	if err := client.Do(ctx, http.MethodDelete, path+"?dry_run=true", nil, &plan); err != nil {
		return result, v1Error(err)
	}
	printDeletePlan(plan)
	if plan.Blocked != "" {
		return result, errors.New(plan.Blocked)
	}
	approve := func() error {
		if !term.IsTerminal(int(os.Stdin.Fd())) {
			if skipFlag != "" {
				return fmt.Errorf("not removed (pass %s to skip the question)", skipFlag)
			}
			return errors.New("not removed (confirmation requires a terminal)")
		}
		if !confirm("Delete permanently?") {
			return errors.New("not removed")
		}
		return nil
	}
	if ask || len(plan.Lost) > 0 {
		if err := approve(); err != nil {
			return result, err
		}
	}
	err := doDelete(false)
	var refused *apiclient.APIError
	var now api.DeletePlan
	if errors.As(err, &refused) && refused.StatusCode == http.StatusConflict &&
		json.Unmarshal(refused.Body, &now) == nil && now.Goes != nil {
		if now.Blocked != "" {
			return result, errors.New(now.Blocked)
		}
		if len(now.Lost) > 0 {
			if !slices.Equal(now.Lost, plan.Lost) {
				printDeletePlan(now)
				if err := approve(); err != nil {
					return result, err
				}
			}
			err = doDelete(true)
		}
	}
	return result, v1Error(err)
}

func printDeletePlan(plan api.DeletePlan) {
	for _, lines := range [][]string{plan.Goes, plan.Lost} {
		for _, line := range lines {
			fmt.Fprintln(os.Stderr, line)
		}
	}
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
