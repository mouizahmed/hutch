package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/charmbracelet/huh"
	"github.com/hashicorp/yamux"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func setupCommands() []*cobra.Command {
	var machineJSON bool
	machineCmd := &cobra.Command{
		Use:     "machine",
		Short:   "Your machines: what they run and how full they are",
		GroupID: "setup",
		Args:    cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			var ws []api.Worker
			if err := rpc.Call(ctx, sess, api.WorkerList, struct{}{}, &ws); err != nil {
				return err
			}
			if machineJSON {
				out := make([]api.Worker, 0, len(ws))
				for _, w := range ws {
					if !w.Gone {
						out = append(out, w)
					}
				}
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(out)
			}
			boxes, err := listBoxes(ctx, sess)
			if err != nil {
				return err
			}
			several := 0
			for _, w := range ws {
				if !w.Gone {
					several++
				}
			}
			first := true
			for _, w := range ws {
				if w.Gone {
					continue
				}
				if !first {
					fmt.Println()
				}
				first = false
				awake, total := 0, 0
				for _, b := range boxes {
					if b.Worker == w.ID && b.Kind != api.BoxVersion {
						total++
						if b.State == api.BoxRunning {
							awake++
						}
					}
				}
				state, disk := "offline since "+w.LastSeen.Local().Format(time.DateTime), "-"
				if w.Online {
					state = "online"
					if w.Disk.Total > 0 {
						disk = fmt.Sprintf("%d%% free of %d GB", 100*w.Disk.Free/w.Disk.Total, w.Disk.Total>>30)
					}
				}
				label := w.Name
				if w.Lead || several == 1 {
					target := machineTarget()
					if target == "" {
						target = "this computer"
					}
					label += " (" + target + ")"
				}
				if w.Draining {
					state += ", draining: takes no new boxes"
				}
				rows := [][2]string{{"Machine", label}}
				if several > 1 {
					role := "worker"
					if w.Lead {
						role = "lead"
					}
					rows = append(rows, [2]string{"Role", role})
				}
				writeTable("", func(tw io.Writer) {
					for _, r := range append(rows, [][2]string{
						{"State", state},
						{"hutchd", w.Version},
						{"Class", w.Class},
						{"CPUs", fmt.Sprint(w.CPUs)},
						{"Memory", fmt.Sprintf("%.1f of %.1f GB reserved by awake boxes", float64(w.ReservedMiB)/1024, float64(w.MemMiB)/1024)},
						{"Disk", disk},
						{"Boxes", fmt.Sprintf("%d, %d awake", total, awake)},
					}...) {
						fmt.Fprintf(tw, "%s\t%s\n", r[0], r[1])
					}
				})
			}
			return nil
		}),
	}
	machineCmd.Flags().BoolVar(&machineJSON, "json", false, "print as JSON")

	var bucketCmd *cobra.Command
	var replaceKey, bucketStatus, bucketJSON bool
	bucketCmd = &cobra.Command{
		Use:   "bucket",
		Short: "Back the machine up to a bucket, and set the recovery passphrase",
		Args:  cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			var info api.BucketInfo
			if err := rpc.Call(ctx, sess, api.BucketGet, struct{}{}, &info); err != nil {
				return err
			}
			if bucketJSON {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(info)
			}
			if bucketStatus {
				printBucketStatus(info)
				return nil
			}
			if replaceKey {
				return replaceBucketKey(ctx, sess, info)
			}
			if info.Name != "" {
				printBucketStatus(info)
				fmt.Printf("\nThe machine already backs up to %s. Enter its details to save them on this computer, for restoring onto a new machine.\n", info.Name)
				return saveExistingBucket(bucketCmd, info.Name)
			}
			cfg, pass, err := bucketForm(true)
			if err != nil {
				return err
			}
			fmt.Println("Checking the bucket and writing the first backup...")
			if err := rpc.Call(ctx, sess, api.ServerInit, api.ServerInitParams{Bucket: cfg, Passphrase: pass}, nil); err != nil {
				return err
			}
			fmt.Printf("Done. Everything durable now goes to %s, encrypted.\n", cfg.Name)
			if err := saveRecovery(cfg, pass); err != nil {
				return err
			}
			fmt.Printf("Its details are in %s, sealed with your passphrase: restoring onto a new machine asks only for the passphrase.\n", recoveryPath())
			return nil
		}),
	}

	bucketCmd.Flags().BoolVar(&replaceKey, "key", false, "give the machine a new access key for its bucket, then revoke the old one at your provider")
	bucketCmd.Flags().BoolVar(&bucketStatus, "status", false, "show the machine's backup bucket status")
	bucketCmd.Flags().BoolVar(&bucketJSON, "json", false, "print the bucket status as JSON")

	gc := &cobra.Command{
		Use:   "gc",
		Short: "Delete old box snapshots and bucket chunks nothing uses",
		Args:  cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			var r api.GCResult
			if err := rpc.Call(ctx, sess, api.ServerGC, struct{}{}, &r); err != nil {
				return err
			}
			fmt.Printf("%d manifests (%d old snapshots pruned); deleted %d of %d chunks (%d MB)\n", r.Manifests, r.Pruned, r.Deleted, r.Chunks, r.Bytes>>20)
			return nil
		}),
	}
	var identity *cobra.Command
	identity = &cobra.Command{
		Use: "identity", Short: "Print the machine's issuer and public keys for verifying box identities", Args: cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			var public keys.PublicIdentity
			if err := rpc.Call(ctx, sess, api.KeysIdentity, struct{}{}, &public); err != nil {
				return err
			}
			enc := json.NewEncoder(identity.OutOrStdout())
			enc.SetIndent("", "  ")
			return enc.Encode(public)
		}),
	}
	machineCmd.AddCommand(machineAddCommand(), machineRmCommand(), machineDrainCommand(true), machineDrainCommand(false), machineLogsCommand(), machineResetCommand(), machineLeadCommand(), forgetStaleCommand(), bucketCmd, gc, upgradeCommand(), restoreCommand(), addComputerCommand(), joinCommand(), identity)
	return []*cobra.Command{setupCommand(), machineCmd}
}

func printBucketStatus(info api.BucketInfo) {
	if !info.Configured && info.Name == "" {
		writeTable("", func(tw io.Writer) {
			fmt.Fprintf(tw, "Bucket\tnone\n")
			if info.Warning != "" {
				fmt.Fprintf(tw, "Warning\t%s\n", info.Warning)
			}
		})
		return
	}
	lock := "off"
	if info.ObjectLock {
		lock = "enabled"
	}
	lastUpload := "none"
	if info.LastUpload != nil && !info.LastUpload.IsZero() {
		lastUpload = fmt.Sprintf("%s (%s)", ago(*info.LastUpload), info.LastUpload.Local().Format(time.DateTime))
	}
	health := "ok"
	if !info.Healthy {
		health = "unhealthy"
	} else if info.Warning != "" {
		health = "warning"
	}
	writeTable("", func(tw io.Writer) {
		fmt.Fprintf(tw, "Bucket\t%s\n", info.Name)
		if info.Provider != "" {
			fmt.Fprintf(tw, "Provider\t%s\n", info.Provider)
		}
		if info.Endpoint != "" {
			fmt.Fprintf(tw, "Endpoint\t%s\n", info.Endpoint)
		}
		if info.Region != "" {
			fmt.Fprintf(tw, "Region\t%s\n", info.Region)
		}
		if info.Versioning != "" {
			fmt.Fprintf(tw, "Versioning\t%s\n", info.Versioning)
		}
		fmt.Fprintf(tw, "Object Lock\t%s\n", lock)
		fmt.Fprintf(tw, "Last upload\t%s\n", lastUpload)
		fmt.Fprintf(tw, "Health\t%s\n", health)
		if info.Warning != "" {
			fmt.Fprintf(tw, "Warning\t%s\n", info.Warning)
		}
	})
}

func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case t.IsZero():
		return ""
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}

// until is how long remains before t, as lists show it; empty without one.
func until(t *time.Time) string {
	if t == nil {
		return ""
	}
	d := time.Until(*t)
	switch {
	case d <= 0:
		return "due"
	case d < time.Minute:
		return "in <1m"
	case d < time.Hour:
		return fmt.Sprintf("in %dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("in %dh", int(d.Hours()))
	default:
		return fmt.Sprintf("in %dd", int(d.Hours()/24))
	}
}

// replaceBucketKey gives the machine a new access key for the bucket it has,
// checked here with the recovery passphrase, and saves it in this computer's
// recovery file.
func replaceBucketKey(ctx context.Context, sess *yamux.Session, info api.BucketInfo) error {
	if info.Name == "" {
		return errors.New("the machine has no bucket: hutch machine bucket")
	}
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return errors.New("this needs a terminal: keys and the recovery passphrase are typed, never passed as arguments")
	}
	cfg := bucket.Config{Name: info.Name, Endpoint: info.Endpoint, Region: info.Region}
	var pass string
	err := huh.NewForm(huh.NewGroup(
		huh.NewInput().Title("New access key").Description("For "+info.Name+": it must read, write, list, and delete there.").Value(&cfg.AccessKey),
		huh.NewInput().Title("Secret key").EchoMode(huh.EchoModePassword).Value(&cfg.SecretKey),
		huh.NewInput().Title("Recovery passphrase").Description("Checks the new key reads the machine's keys, and seals it on this computer.").EchoMode(huh.EchoModePassword).Value(&pass),
	)).Run()
	if err != nil {
		return err
	}
	cfg.AccessKey, cfg.SecretKey = strings.TrimSpace(cfg.AccessKey), strings.TrimSpace(cfg.SecretKey)
	if err := checkPassphrase(ctx, cfg, pass); err != nil {
		return err
	}
	if err := rpc.Call(ctx, sess, api.BucketKey, api.BucketKeyParams{AccessKey: cfg.AccessKey, SecretKey: cfg.SecretKey}, nil); err != nil {
		return err
	}
	if err := saveRecovery(cfg, pass); err != nil {
		return err
	}
	fmt.Printf("The machine uses the new key, and %s has it. Revoke the old key at your provider: until then, any copy of it still works.\n", recoveryPath())
	return nil
}

// bucketForm asks for the bucket and the recovery passphrase; at init the passphrase
// is new, so it is asked twice and its safekeeping confirmed.
func bucketForm(init bool) (bucket.Config, string, error) {
	cfg := bucket.Config{Region: "us-east-1"}
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return cfg, "", fmt.Errorf("this needs a terminal: the recovery passphrase is typed, never passed as an argument")
	}
	var pass, again string
	stored := false
	notEmpty := func(s string) error {
		if strings.TrimSpace(s) == "" {
			return fmt.Errorf("required")
		}
		return nil
	}
	passDesc := "Unlocks the bucket on a new machine if this one is lost."
	if init {
		passDesc = fmt.Sprintf("At least %d characters. Unlocks the bucket on a new machine if this one is lost. Hutch never stores it.", api.MinPassphrase)
	}
	groups := []*huh.Group{
		huh.NewGroup(
			huh.NewInput().Title("Bucket").Description("An S3-compatible bucket with conditional writes, empty at init.").Value(&cfg.Name).Validate(notEmpty),
			huh.NewInput().Title("Endpoint").Description("Blank for AWS S3; otherwise https://host[:port] (R2, MinIO, RustFS).").Value(&cfg.Endpoint),
			huh.NewInput().Title("Region").Value(&cfg.Region).Validate(notEmpty),
			huh.NewInput().Title("Access key").Value(&cfg.AccessKey).Validate(notEmpty),
			huh.NewInput().Title("Secret key").EchoMode(huh.EchoModePassword).Value(&cfg.SecretKey).Validate(notEmpty),
		),
		huh.NewGroup(huh.NewInput().Title("Recovery passphrase").Description(passDesc).EchoMode(huh.EchoModePassword).Value(&pass).
			Validate(func(s string) error {
				if init && len(s) < api.MinPassphrase {
					return fmt.Errorf("at least %d characters", api.MinPassphrase)
				}
				return notEmpty(s)
			})),
	}
	if init {
		groups = append(groups,
			huh.NewGroup(huh.NewInput().Title("Passphrase again").EchoMode(huh.EchoModePassword).Value(&again).
				Validate(func(s string) error {
					if s != pass {
						return fmt.Errorf("doesn't match")
					}
					return nil
				})),
			huh.NewGroup(huh.NewConfirm().Title("Have you stored the passphrase somewhere safe?").
				Description("Without it, losing this machine means the bucket can never be read again.").
				Affirmative("Yes, it's stored").Negative("Cancel").Value(&stored)))
	}
	if err := huh.NewForm(groups...).Run(); err != nil {
		return cfg, "", err
	}
	if init && !stored {
		return cfg, "", fmt.Errorf("cancelled")
	}
	cfg.Name, cfg.Endpoint, cfg.Region, cfg.AccessKey = strings.TrimSpace(cfg.Name), strings.TrimSpace(cfg.Endpoint), strings.TrimSpace(cfg.Region), strings.TrimSpace(cfg.AccessKey)
	return cfg, pass, nil
}
