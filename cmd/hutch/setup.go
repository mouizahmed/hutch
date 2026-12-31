package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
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
)

func setupCommands() []*cobra.Command {
	var machineJSON bool
	machineCmd := &cobra.Command{
		Use:     "machine",
		Short:   "Your machines: what they run and how full they are",
		GroupID: "setup",
		Args:    cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			ws, err := listWorkers(ctx, sess)
			if err != nil {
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
				rows := machineRows(w, boxes, several, machineTarget())
				writeTable("", func(tw io.Writer) {
					for _, r := range rows {
						fmt.Fprintf(tw, "%s\t%s\n", r[0], r[1])
					}
				})
			}
			return nil
		}),
	}
	machineCmd.Flags().BoolVar(&machineJSON, "json", false, "print as JSON")

	var bucketCmd *cobra.Command
	var replaceKey, newPass, checkPass, bucketStatus, bucketJSON, change, disconnect bool
	bucketCmd = &cobra.Command{
		Use:   "bucket",
		Short: "Back the machine up to a bucket, and set the recovery passphrase",
		Args:  cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			var info api.BucketInfo
			if err := v1Do(ctx, sess, http.MethodGet, "/v1/bucket", nil, &info); err != nil {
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
			if newPass {
				return changePassphrase(ctx, sess, info)
			}
			if checkPass {
				return checkBucketPassphrase(ctx, sess, info)
			}
			if disconnect {
				return disconnectBucket(ctx, sess, info)
			}
			if change && info.Name == "" {
				return errors.New("the machine has no bucket to change from: hutch machine bucket")
			}
			if info.Name != "" && !change {
				printBucketStatus(info)
				fmt.Printf("\nThe machine already backs up to %s. Enter its details to save them on this computer, for restoring onto a new machine.\n", info.Name)
				return saveExistingBucket(bucketCmd, info.Name)
			}
			cfg, pass, err := bucketForm(bucket.Config{}, true)
			if err != nil {
				return err
			}
			fmt.Println("Checking the bucket and writing the first backup...")
			if err := v1Do(ctx, sess, http.MethodPut, "/v1/bucket", api.BucketSetParams{Bucket: cfg, Passphrase: pass, Replace: change}, nil); err != nil {
				return err
			}
			fmt.Printf("Done. Everything durable now goes to %s, encrypted.\n%s\n", cfg.Name, uploadingNote)
			if change {
				fmt.Printf("hutchd is restarting; boxes keep running. Keep %s until --status no longer says to.\n", info.Name)
			}
			if err := saveRecovery(cfg, pass); err != nil {
				return err
			}
			fmt.Printf("Its details are in %s, sealed with your passphrase: restoring onto a new machine asks only for the passphrase.\n", recoveryPath())
			return nil
		}),
	}

	bucketCmd.Flags().BoolVar(&replaceKey, "key", false, "give the machine a new access key for its bucket, then revoke the old one at your provider")
	bucketCmd.Flags().BoolVar(&newPass, "passphrase", false, "change the recovery passphrase")
	bucketCmd.Flags().BoolVar(&checkPass, "check-passphrase", false, "check that you have the right recovery passphrase")
	bucketCmd.Flags().BoolVar(&bucketStatus, "status", false, "show the machine's backup bucket status")
	bucketCmd.Flags().BoolVar(&bucketJSON, "json", false, "print the bucket status as JSON")
	bucketCmd.Flags().BoolVar(&change, "change", false, "move the backups to another bucket: every box is uploaded again")
	bucketCmd.Flags().BoolVar(&disconnect, "disconnect", false, "stop backing up to the bucket; nothing in it is deleted")
	bucketCmd.MarkFlagsMutuallyExclusive("key", "passphrase", "check-passphrase", "status", "change", "disconnect")
	bucketCmd.MarkFlagsMutuallyExclusive("key", "passphrase", "check-passphrase", "json", "change", "disconnect")

	gc := &cobra.Command{
		Use:   "gc",
		Short: "Delete old box backups and bucket chunks nothing uses",
		Args:  cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			var r api.GCResult
			if err := callOperation(ctx, sess, api.ServerGC, struct{}{}, &r, os.Stderr, os.Stderr); err != nil {
				return err
			}
			fmt.Printf("%d manifests (%d old backups pruned); deleted %d of %d chunks (%d MB)\n", r.Manifests, r.Pruned, r.Deleted, r.Chunks, r.Bytes>>20)
			return nil
		}),
	}
	var identity *cobra.Command
	identity = &cobra.Command{
		Use: "identity", Short: "Print the machine's issuer and public keys for verifying box identities", Args: cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			var public keys.PublicIdentity
			if err := v1Do(ctx, sess, http.MethodGet, "/v1/keys/identity", nil, &public); err != nil {
				return err
			}
			enc := json.NewEncoder(identity.OutOrStdout())
			enc.SetIndent("", "  ")
			return enc.Encode(public)
		}),
	}
	machineCmd.AddCommand(machineAddCommand(), machineRmCommand(), machineDrainCommand(true), machineDrainCommand(false), machineLogsCommand(), machineResetCommand(), machineLeadCommand(), forgetStaleCommand(), bucketCmd, gc, upgradeCommand(), restoreCommand(), addComputerCommand(), joinCommand(), machineTailnetCommand(), identity)
	return []*cobra.Command{setupCommand(), machineCmd}
}

const uploadingNote = "Your boxes are uploading now. See how many are backed up with hutch machine bucket --status, or on the console's Backups tab."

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
	} else if info.Versioning == "unknown" {
		lock = "unknown"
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
		if b := info.Backups; b != nil {
			for _, row := range []struct {
				name string
				n    api.BackupCount
			}{{"Boxes", b.Boxes}, {"Snapshots", b.Snapshots}, {"Template versions", b.TemplateVersions}} {
				fmt.Fprintf(tw, "%s\t%d of %d backed up\n", row.name, row.n.BackedUp, row.n.Total)
			}
		}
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
	if err := v1Do(ctx, sess, http.MethodPut, "/v1/bucket/key", api.BucketKeyParams{AccessKey: cfg.AccessKey, SecretKey: cfg.SecretKey}, nil); err != nil {
		return err
	}
	if err := saveRecovery(cfg, pass); err != nil {
		return err
	}
	fmt.Printf("The machine uses the new key, and %s has it. Revoke the old key at your provider: until then, any copy of it still works.\n", recoveryPath())
	return nil
}

func disconnectBucket(ctx context.Context, sess *yamux.Session, info api.BucketInfo) error {
	if info.Name == "" {
		return errors.New("the machine has no bucket: hutch machine bucket")
	}
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return errors.New("this needs a terminal: you type the bucket's name")
	}
	var name string
	if err := huh.NewForm(huh.NewGroup(huh.NewInput().Title("Type " + info.Name + " to disconnect it").
		Description("Nothing is backed up after this, and losing the machine loses its boxes. The bucket is left as it is.").
		Value(&name))).Run(); err != nil {
		return err
	}
	if strings.TrimSpace(name) != info.Name {
		return errors.New("cancelled: that isn't the bucket's name")
	}
	if err := v1Do(ctx, sess, http.MethodDelete, "/v1/bucket", nil, nil); err != nil {
		return err
	}
	fmt.Printf("Disconnected from %s. hutchd is restarting; boxes keep running.\n", info.Name)
	fmt.Printf("Bucket details saved on this computer are left: they still open %s.\n", info.Name)
	return nil
}

func notEmpty(s string) error {
	if strings.TrimSpace(s) == "" {
		return fmt.Errorf("required")
	}
	return nil
}

func newPassphraseGroups(title string, pass *string, stored *bool) []*huh.Group {
	var again string
	return []*huh.Group{
		huh.NewGroup(huh.NewInput().Title(title).
			Description(fmt.Sprintf("At least %d characters. Unlocks the bucket on a new machine if this one is lost. Hutch never stores it.", api.MinPassphrase)).
			EchoMode(huh.EchoModePassword).Value(pass).
			Validate(func(s string) error {
				if len(s) < api.MinPassphrase {
					return fmt.Errorf("at least %d characters", api.MinPassphrase)
				}
				return notEmpty(s)
			})),
		huh.NewGroup(huh.NewInput().Title("Passphrase again").EchoMode(huh.EchoModePassword).Value(&again).
			Validate(func(s string) error {
				if s != *pass {
					return fmt.Errorf("doesn't match")
				}
				return nil
			})),
		huh.NewGroup(huh.NewConfirm().Title("Have you stored the passphrase somewhere safe?").
			Description("Without it, losing this machine means the bucket can never be read again.").
			Affirmative("Yes, it's stored").Negative("Cancel").Value(stored)),
	}
}

func changePassphrase(ctx context.Context, sess *yamux.Session, info api.BucketInfo) error {
	if info.Name == "" {
		return errors.New("the machine has no bucket: hutch machine bucket")
	}
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return errors.New("this needs a terminal: the recovery passphrase is typed, never passed as an argument")
	}
	var pass string
	stored := false
	if err := huh.NewForm(newPassphraseGroups("New recovery passphrase", &pass, &stored)...).Run(); err != nil {
		return err
	}
	if !stored {
		return errors.New("cancelled")
	}
	if err := v1Do(ctx, sess, http.MethodPut, "/v1/bucket/passphrase", api.BucketPassphraseParams{Passphrase: pass}, &info); err != nil {
		return err
	}
	fmt.Println("The recovery passphrase is changed.")
	fmt.Println("Bucket details saved on other computers still open with the old one: run hutch machine bucket there.")
	fmt.Println("If the old passphrase leaked, replace the access key too: hutch machine bucket --key.")
	if info.Versioning != "off" {
		fmt.Println("If the bucket keeps versions, older ones still hold the key locked with the old passphrase.")
	}
	resealRecovery(info, pass)
	return nil
}

// The machine never gives out the bucket's secret, so re-sealing this computer's
// details takes the old passphrase.
func resealRecovery(info api.BucketInfo, pass string) {
	const again = "To save the bucket's details on this computer with the new passphrase, run hutch machine bucket."
	data, err := os.ReadFile(recoveryPath())
	if err != nil {
		fmt.Println(again)
		return
	}
	var cfg bucket.Config
	old, err := askPassphrase("The old one: it opens the bucket details saved on this computer, to lock them with the new one. Leave empty to skip.")
	if err == nil {
		cfg, err = openRecovery(data, old)
	}
	if err == nil && (cfg.Name != info.Name || cfg.Endpoint != info.Endpoint) {
		err = fmt.Errorf("they are for another bucket, %s", cfg.Name)
	}
	if err == nil {
		err = saveRecovery(cfg, pass)
	}
	if err != nil {
		fmt.Printf("The details in %s weren't changed (%v). %s\n", recoveryPath(), err, again)
		return
	}
	fmt.Printf("%s now opens with the new passphrase.\n", recoveryPath())
}

func checkBucketPassphrase(ctx context.Context, sess *yamux.Session, info api.BucketInfo) error {
	if info.Name == "" {
		return errors.New("the machine has no bucket: hutch machine bucket")
	}
	pass, err := passphraseForm("Checks it against the bucket's keys.")
	if err != nil {
		return err
	}
	var got api.BucketPassphraseCheck
	if err := v1Do(ctx, sess, http.MethodPost, "/v1/bucket/passphrase/check", api.BucketPassphraseParams{Passphrase: pass}, &got); err != nil {
		return err
	}
	if !got.OK {
		return errors.New("that isn't the recovery passphrase. To set a new one: hutch machine bucket --passphrase")
	}
	fmt.Println("That's the recovery passphrase.")
	return nil
}

// At init the passphrase is new, so it is asked twice and its safekeeping confirmed.
func bucketForm(cfg bucket.Config, init bool) (bucket.Config, string, error) {
	cfg.SecretKey = ""
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return cfg, "", fmt.Errorf("this needs a terminal: the recovery passphrase is typed, never passed as an argument")
	}
	var pass string
	stored := false
	nameDesc := "The bucket the machine backs up to."
	if init {
		nameDesc = "An S3-compatible bucket with conditional writes, empty at init."
	}
	groups := []*huh.Group{
		huh.NewGroup(
			huh.NewInput().Title("Bucket").Description(nameDesc).Value(&cfg.Name).Validate(notEmpty),
			huh.NewInput().Title("Endpoint").Description("Blank for AWS S3; otherwise https://host[:port] (R2, MinIO, RustFS).").Value(&cfg.Endpoint),
			huh.NewInput().Title("Region").Value(&cfg.Region).Validate(notEmpty),
			huh.NewInput().Title("Access key").Value(&cfg.AccessKey).Validate(notEmpty),
			huh.NewInput().Title("Secret key").EchoMode(huh.EchoModePassword).Value(&cfg.SecretKey).Validate(notEmpty),
		),
	}
	if init {
		groups = append(groups, newPassphraseGroups("Recovery passphrase", &pass, &stored)...)
	} else {
		groups = append(groups, huh.NewGroup(huh.NewInput().Title("Recovery passphrase").
			Description("Unlocks the bucket on a new machine if this one is lost.").
			EchoMode(huh.EchoModePassword).Value(&pass).Validate(notEmpty)))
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
