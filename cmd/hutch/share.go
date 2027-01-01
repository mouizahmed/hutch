package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/hashicorp/yamux"
	"github.com/spf13/cobra"

	"github.com/mouizahmed/hutch/internal/api"
)

func shareCommand() *cobra.Command {
	var (
		expires    string
		createJSON bool
	)
	cmd := &cobra.Command{
		Use:   "share <box> <port>",
		Short: "Share a box's port with a link anyone can open, until it expires or you revoke it",
		Long: `Share a box's port: print a link that opens that one port, and nothing else, for whoever has it: no console, no
/v1, no other port or box. A request through it wakes the box if it sleeps.

The link is shown only now. It works until --expires passes (at most 30d) or
hutch share rm revokes it, which also ends every browser it was opened in.
For your own browser, use hutch preview.
Shares are refused while the box's inbound is locked.

Each shared port has a port of its own on the machine, from api.preview_ports,
for as long as the share lasts. Making that reachable from outside your network
is up to you: point a tunnel or proxy at it, one for each app you share. See
docs/networking.md.`,
		GroupID: "boxes",
		Args:    cobra.ExactArgs(2),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			port, err := strconv.Atoi(args[1])
			if err != nil || port < 1 || port > 65535 {
				return fmt.Errorf("invalid port %q: want 1-65535", args[1])
			}
			var res api.ShareCreateResult
			if err := v1Do(ctx, sess, http.MethodPost, v1Path("boxes", args[0], "ports", strconv.Itoa(port), "shares"), map[string]string{"expires_in": expires}, &res); err != nil {
				return err
			}
			res.URL = shareURL(res.URL, machineHostname)
			if createJSON {
				return writeJSON(os.Stdout, res)
			}
			fmt.Printf("Shared %s:%d as %s on the machine's port %d, until %s (%s).\n", res.Share.Box, res.Share.Port, res.Share.ID, res.Share.MachinePort, res.Share.Expires.Local().Format("2006-01-02 15:04"), until(&res.Share.Expires))
			fmt.Printf("  %s\n", res.URL)
			if res.Note != "" {
				fmt.Printf("\n%s\n", res.Note)
			}
			fmt.Printf("\nThis link is shown only now. Revoke it with: hutch share rm %s %s\n", res.Share.Box, res.Share.ID)
			return nil
		}),
	}
	cmd.Flags().StringVar(&expires, "expires", "24h", "how long the link works, such as 1h, 24h or 7d (at most 30d)")
	cmd.Flags().BoolVar(&createJSON, "json", false, "print as JSON")

	var lsJSON bool
	lsCmd := &cobra.Command{
		Use:     "ls <box>",
		Aliases: []string{"list"},
		Short:   "List a box's share links",
		Args:    cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			var shares []api.PortShare
			if err := v1Do(ctx, sess, http.MethodGet, v1Path("boxes", args[0], "shares"), nil, &shares); err != nil {
				return err
			}
			if lsJSON {
				return writeJSON(os.Stdout, shares)
			}
			if len(shares) == 0 {
				fmt.Printf("No share links for %s. Share a port with: hutch share %s <port>\n", args[0], args[0])
				return nil
			}
			err := writeTable("ID\tPORT\tMACHINE PORT\tCREATED\tEXPIRES\tLAST USED", func(w io.Writer) {
				for _, s := range shares {
					used := "-"
					if s.LastUsed != nil {
						used = ago(*s.LastUsed)
					}
					fmt.Fprintf(w, "%s\t%d\t%d\t%s\t%s\t%s\n", s.ID, s.Port, s.MachinePort, ago(s.Created), until(&s.Expires), used)
				}
			})
			for _, s := range shares {
				if s.Problem != "" {
					fmt.Printf("%s: %s\n", s.ID, s.Problem)
				}
			}
			return err
		}),
	}
	lsCmd.Flags().BoolVar(&lsJSON, "json", false, "print as JSON")

	rmCmd := &cobra.Command{
		Use:     "rm <box> <share>",
		Aliases: []string{"revoke"},
		Short:   "Revoke a share link, and end every browser it was opened in",
		Args:    cobra.ExactArgs(2),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			if err := v1Do(ctx, sess, http.MethodDelete, v1Path("boxes", args[0], "shares", args[1]), nil, nil); err != nil {
				return err
			}
			fmt.Printf("Revoked share %s.\n", args[1])
			return nil
		}),
	}

	cmd.AddCommand(lsCmd, rmCmd)
	return cmd
}

// A share's port may be on every address, so the link names something a browser can reach.
func shareURL(link string, machine func() string) string {
	u, err := url.Parse(link)
	if err != nil {
		return link
	}
	host, port, err := net.SplitHostPort(u.Host)
	if err != nil {
		return link
	}
	if ip := net.ParseIP(host); host != "" && (ip == nil || !ip.IsUnspecified()) {
		return link
	}
	name := machine()
	if name == "" {
		return link
	}
	u.Host = net.JoinHostPort(strings.Trim(name, "[]"), port)
	return u.String()
}

func machineHostname() string {
	if t := machineTarget(); t != "" {
		return sshHostname(t)
	}
	name, _ := os.Hostname()
	return name
}
