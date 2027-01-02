package main

import (
	"bytes"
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
	"golang.org/x/term"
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
			return printPreviewLink(ctx, sess, v1Path("boxes", args[0], "ports", strconv.Itoa(port), "link"), asJSON)
		}),
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print as JSON")
	return cmd
}

func desktopCommand() *cobra.Command {
	var add, asJSON bool
	var screenshot string
	cmd := &cobra.Command{
		Use:   "desktop <box>",
		Short: "Print a one-time link that opens a box's desktop",
		Long: "Print a one-time link that opens a box's desktop in your own browser, to watch\n" +
			"it or take over. The link expires in two minutes, and opening it wakes the box.\n" +
			"A box has a desktop when its environment's hutch.toml had desktop = true as its\n" +
			"template was built, or once --add has installed one in it: that leaves what runs\n" +
			"in the box alone, and takes about a minute and 230 MB of its disk. Browsers show\n" +
			"a desktop only over HTTPS or on localhost: the link is on the machine's tailnet\n" +
			"name when that has HTTPS.\n\n" +
			"--screenshot saves a picture of the whole screen instead. It doesn't wake the box.",
		GroupID: "boxes",
		Args:    cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			if screenshot != "" {
				var png bytes.Buffer
				if err := v1Do(ctx, sess, http.MethodGet, v1Path("boxes", args[0], "desktop", "screenshot"), nil, &png); err != nil {
					return err
				}
				return os.WriteFile(screenshot, png.Bytes(), 0o600)
			}
			if !add {
				b, err := findBox(ctx, sess, args[0])
				if err != nil {
					return err
				}
				add = !b.Desktop && term.IsTerminal(int(os.Stdin.Fd())) &&
					confirm(b.ID+" has no desktop. Add one? It takes about a minute, and what runs in the box goes on.")
				if !b.Desktop && !add {
					return fmt.Errorf("%[1]s has no desktop: add one with hutch desktop %[1]s --add", b.ID)
				}
			}
			if add {
				if err := v1Operation(ctx, sess, v1Path("boxes", args[0], "desktop", "install"), nil, nil, os.Stderr); err != nil {
					return err
				}
			}
			return printPreviewLink(ctx, sess, v1Path("boxes", args[0], "desktop", "link"), asJSON)
		}),
	}
	cmd.Flags().BoolVar(&add, "add", false, "install a desktop first, in a box without one")
	cmd.Flags().StringVar(&screenshot, "screenshot", "", "save a PNG of the screen to this file, and print no link")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print as JSON")
	cmd.MarkFlagsMutuallyExclusive("screenshot", "add")
	cmd.MarkFlagsMutuallyExclusive("screenshot", "json")
	return cmd
}

func printPreviewLink(ctx context.Context, sess *yamux.Session, path string, asJSON bool) error {
	var preview struct {
		URL  string `json:"url"`
		Note string `json:"note,omitempty"`
	}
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
		// The other machine needn't resolve <port>.<box>.localhost.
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
}
