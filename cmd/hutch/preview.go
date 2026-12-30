package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/hashicorp/yamux"
	"github.com/spf13/cobra"
)

func previewCommand() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "preview <box> <port>",
		Short: "Print a one-time preview link to a box's port",
		Long: "Print a one-time preview link to a box's port for your own browser. The link\n" +
			"expires in two minutes. Use hutch share to give someone else access.",
		GroupID: "boxes",
		Args:    cobra.ExactArgs(2),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			port, err := strconv.Atoi(args[1])
			if err != nil || port < 1 || port > 65535 {
				return fmt.Errorf("invalid port %q: want 1-65535", args[1])
			}
			var preview struct {
				URL  string `json:"url"`
				Note string `json:"note,omitempty"`
			}
			path := fmt.Sprintf("/v1/boxes/%s/ports/%d/link", url.PathEscape(args[0]), port)
			if err := v1Do(ctx, sess, http.MethodGet, path, nil, &preview); err != nil {
				return err
			}
			link, err := url.Parse(preview.URL)
			if err != nil {
				return errors.New("the machine returned an invalid preview link")
			}
			if !link.IsAbs() {
				return errors.New("preview needs the preview listener: enable api.listen or set api.preview_listen on the machine")
			}
			if preview.Note != "" {
				fmt.Fprintln(os.Stderr, preview.Note)
			}
			host := link.Hostname()
			loopback := host == "localhost" || strings.HasSuffix(host, ".localhost") || net.ParseIP(host).IsLoopback()
			if target := machineTarget(); target != "" && loopback {
				// The other machine needn't resolve <box>.localhost.
				if strings.HasSuffix(host, ".localhost") {
					host = "localhost"
				}
				forward := fmt.Sprintf("%s:%s", link.Port(), net.JoinHostPort(host, link.Port()))
				fmt.Fprintf(os.Stderr, "SSH tunnel: ssh -N -L %s %s\n", shellQuote(forward), shellQuote(target))
			}
			if asJSON {
				return printJSON(preview)
			}
			fmt.Println(preview.URL)
			return nil
		}),
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print as JSON")
	return cmd
}
