package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/hashicorp/yamux"
	"github.com/spf13/cobra"
)

func networkCommand() *cobra.Command {
	var egress, inbound string
	var domains []string
	var asJSON bool
	cmd := &cobra.Command{
		Use:     "network <box>",
		Short:   "Show or change a box's network policy",
		GroupID: "boxes",
		Args:    cobra.ExactArgs(1),
	}
	cmd.RunE = withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
		var raw json.RawMessage
		path := "/v1/boxes/" + url.PathEscape(args[0]) + "/network"
		req := map[string]any{}
		if cmd.Flags().Changed("egress") {
			req["egress"] = egress
		}
		if cmd.Flags().Changed("domains") {
			req["domains"] = domains
		}
		if cmd.Flags().Changed("inbound") {
			req["inbound"] = inbound
		}
		var err error
		if len(req) == 0 {
			err = v1Do(ctx, sess, http.MethodGet, path, nil, &raw)
		} else {
			err = v1Do(ctx, sess, http.MethodPatch, path, req, &raw)
		}
		if err != nil {
			return err
		}
		if asJSON {
			return printJSON(raw)
		}
		var policy struct {
			ID          string            `json:"id"`
			Egress      string            `json:"egress"`
			Domains     []string          `json:"domains"`
			Inbound     string            `json:"inbound"`
			Source      map[string]string `json:"source"`
			LoginsHosts []string          `json:"logins_hosts"`
			Applied     string            `json:"applied"`
		}
		if err := json.Unmarshal(raw, &policy); err != nil {
			return err
		}
		applied := "applied live"
		if policy.Applied == "on_wake" {
			applied = "applies on wake or reconnect"
		}
		fmt.Printf("%s (%s)\n", policy.ID, applied)
		fmt.Printf("  Egress     %s (%s)\n", policy.Egress, policy.Source["egress"])
		fmt.Printf("  Domains    %s (%s)\n", cmp.Or(strings.Join(policy.Domains, ", "), "none"), policy.Source["domains"])
		fmt.Printf("  Inbound    %s (%s)\n", policy.Inbound, policy.Source["inbound"])
		if len(policy.LoginsHosts) > 0 {
			fmt.Printf("  Login hosts  %s\n", strings.Join(policy.LoginsHosts, ", "))
		}
		return nil
	})
	cmd.Flags().StringVar(&egress, "egress", "", "outbound policy (open, allowlist or deny)")
	cmd.Flags().StringSliceVar(&domains, "domains", nil, "comma-separated allowed domains (empty clears the list)")
	cmd.Flags().StringVar(&inbound, "inbound", "", "inbound policy (proxy or locked)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print as JSON")
	return cmd
}
