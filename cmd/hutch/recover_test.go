//go:build linux

package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/huh"
	"github.com/spf13/cobra"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/durable"
)

// A restore opens the bucket before it installs or fences anything, whatever is
// wrong with the details saved on this computer.
func TestRestoreWithOldSavedDetails(t *testing.T) {
	const pass = "the current passphrase"
	fake := bucket.NewFakeS3()
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	current := fake.Config
	current.Endpoint = srv.URL
	if err := fake.Put(t.Context(), "server/master", durable.Wrap(durable.NewKey(), pass).Marshal(), true); err != nil {
		t.Fatal(err)
	}
	closed := httptest.NewServer(fake)
	closed.Close()
	silent := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	t.Cleanup(silent.Close)
	oldWait, oldAsk, oldForm := bucketWait, askPassphrase, askBucket
	t.Cleanup(func() { bucketWait, askPassphrase, askBucket = oldWait, oldAsk, oldForm })
	bucketWait = 2 * time.Second

	// ssh answers the probe and ssh -G, and logs every command that would change a
	// machine. An install stops at its first one.
	bin := t.TempDir()
	log := filepath.Join(bin, "log")
	ssh := `#!/bin/sh
[ "$1" = -G ] && { echo "hostname 10.0.0.5"; exit; }
for last; do :; done
case $last in
*root_free_kb*) printf 'arch=x86_64\nkernel=6.8.0\napt=yes\nkvm=yes\nhutch_fs=xfs\n' ;;
*) echo "$last" >>` + log + `; case $last in *"hutchd "*) ;; *) exit 1 ;; esac ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(ssh), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"hutchd", "hutch-guest", "vmlinux-x86_64", "terminfo.tar"} {
		if err := os.WriteFile(filepath.Join(bin, f), nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HUTCH_MACHINE", "oldlead")

	with := func(change func(*bucket.Config)) bucket.Config {
		c := current
		change(&c)
		return c
	}
	cases := []struct {
		name      string
		saved     bucket.Config
		savedPass string // seals the saved file
		typed     string // for the saved file
		says      string
	}{
		{"old access key", with(func(c *bucket.Config) { c.AccessKey = "old-key" }), pass, pass, "the bucket refused the access key"},
		{"old passphrase", current, "the old passphrase", "the old passphrase", "bucket fake doesn't open: wrong recovery passphrase"},
		{"saved file doesn't open", current, "the old passphrase", pass, "If you mistyped the passphrase, press Ctrl+C and run this again."},
		{"bucket refuses connections", with(func(c *bucket.Config) { c.Endpoint = closed.URL }), pass, pass, "can't reach bucket fake"},
		{"bucket doesn't answer", with(func(c *bucket.Config) { c.Endpoint = silent.URL }), pass, pass, "can't reach bucket fake"},
		{"no backup in the bucket", with(func(c *bucket.Config) { c.Name = "other" }), pass, pass, "there's no Hutch backup in bucket other"},
	}
	commands := []struct {
		name string
		run  func(*testing.T) (string, error)
		// The first command that changes a machine.
		first string
	}{
		{"restore", func(t *testing.T) (string, error) {
			return runHutch(t, "machine", "restore", "newhost", "--hutchd", filepath.Join(bin, "hutchd"), "--images", bin)
		}, "apt-get"},
		// lead --from-backup, without its wait for the new lead to answer.
		{"lead --from-backup", func(t *testing.T) (string, error) {
			return captureStdout(t, func() error {
				cmd := &cobra.Command{}
				cmd.SetContext(t.Context())
				return promote(cmd, "newhost", false)
			})
		}, "hutchd fence"},
	}
	for _, command := range commands {
		for _, c := range cases {
			for _, give := range []string{"the current details", "nothing"} {
				t.Run(command.name+"/"+c.name+"/"+give, func(t *testing.T) {
					t.Setenv("HOME", t.TempDir())
					t.Setenv("XDG_CONFIG_HOME", t.TempDir())
					if err := os.MkdirAll(filepath.Dir(recoveryPath()), 0o700); err != nil {
						t.Fatal(err)
					}
					if err := saveRecovery(c.saved, c.savedPass); err != nil {
						t.Fatal(err)
					}
					saved, _ := os.ReadFile(recoveryPath())
					os.Remove(log)
					untouched := func() {
						if ran, _ := os.ReadFile(log); len(ran) != 0 {
							t.Errorf("changed a machine before the bucket opened: %s", ran)
						}
					}
					askPassphrase = func(string) (string, error) { return c.typed, nil }
					forms := 0
					askBucket = func(known bucket.Config, init bool) (bucket.Config, string, error) {
						forms++
						untouched()
						// The file that didn't open has nothing to fill the form with.
						if forms == 1 && c.typed == c.savedPass && known != c.saved {
							t.Errorf("form filled with %+v, want %+v", known, c.saved)
						}
						switch {
						case give == "nothing":
							return known, "", huh.ErrUserAborted
						case forms == 1: // a typo, so the form comes back with it
							return with(func(c *bucket.Config) { c.AccessKey = "typo" }), pass, nil
						case known.AccessKey != "typo":
							t.Errorf("second form filled with %+v", known)
						}
						return current, pass, nil
					}
					out, err := command.run(t)
					if !strings.Contains(out, c.says) {
						t.Errorf("output doesn't say %q:\n%s", c.says, out)
					}
					if strings.Contains(out, current.SecretKey) || strings.Contains(out, pass) {
						t.Errorf("output has a secret:\n%s", out)
					}
					if give == "nothing" {
						untouched()
						if !errors.Is(err, huh.ErrUserAborted) {
							t.Errorf("err = %v", err)
						}
						if now, _ := os.ReadFile(recoveryPath()); string(now) != string(saved) {
							t.Error("saved details changed without a bucket that opened")
						}
						return
					}
					if ran, _ := os.ReadFile(log); !strings.Contains(string(ran), command.first) {
						t.Errorf("didn't go on to %q: %v\n%s", command.first, err, ran)
					}
					data, _ := os.ReadFile(recoveryPath())
					if got, err := openRecovery(data, pass); err != nil || got != current {
						t.Errorf("saved %+v, %v; want what worked", got, err)
					}
				})
			}
		}
	}
}

// Details that still work are asked for once, by their passphrase.
func TestRestoreWithCurrentSavedDetails(t *testing.T) {
	fake := bucket.NewFakeS3()
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	cfg := fake.Config
	cfg.Endpoint = srv.URL
	if err := fake.Put(t.Context(), "server/master", durable.Wrap(durable.NewKey(), "the passphrase").Marshal(), true); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := os.MkdirAll(filepath.Dir(recoveryPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := saveRecovery(cfg, "the passphrase"); err != nil {
		t.Fatal(err)
	}
	oldAsk, oldForm := askPassphrase, askBucket
	t.Cleanup(func() { askPassphrase, askBucket = oldAsk, oldForm })
	askPassphrase = func(string) (string, error) { return "the passphrase", nil }
	askBucket = func(bucket.Config, bool) (bucket.Config, string, error) {
		t.Fatal("asked for the details again")
		return bucket.Config{}, "", nil
	}
	got, pass, err := recoverBucket(t.Context())
	if err != nil || got != cfg || pass != "the passphrase" {
		t.Fatalf("%+v, %q, %v", got, pass, err)
	}
}

// The saved details are re-sealed only when they are this bucket's.
func TestResealRecovery(t *testing.T) {
	cfg := bucket.Config{Name: "backups", Region: "us-east-1", AccessKey: "key", SecretKey: "secret"}
	oldAsk := askPassphrase
	t.Cleanup(func() { askPassphrase = oldAsk })
	for _, c := range []struct {
		typed, bucket string
		resealed      bool
	}{
		{"the old passphrase", "backups", true},
		{"a mistyped passphrase", "backups", false},
		{"", "backups", false},
		{"the old passphrase", "another", false},
	} {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		if err := os.MkdirAll(filepath.Dir(recoveryPath()), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := saveRecovery(cfg, "the old passphrase"); err != nil {
			t.Fatal(err)
		}
		askPassphrase = func(string) (string, error) { return c.typed, nil }
		out, err := captureStdout(t, func() error {
			resealRecovery(api.BucketInfo{Name: c.bucket}, "the new passphrase")
			return nil
		})
		if err != nil || strings.Contains(out, cfg.SecretKey) {
			t.Fatalf("%q, %s: %v: %s", c.typed, c.bucket, err, out)
		}
		data, _ := os.ReadFile(recoveryPath())
		pass := "the old passphrase"
		if c.resealed {
			pass = "the new passphrase"
		}
		if got, err := openRecovery(data, pass); err != nil || got != cfg {
			t.Errorf("%q, %s: saved file doesn't open with %q: %v\n%s", c.typed, c.bucket, pass, err, out)
		}
	}
}

// A bucket a machine left says so, and a restore from it asks before going on.
func TestRestoreFromALeftBucket(t *testing.T) {
	const pass = "the current passphrase"
	fake := bucket.NewFakeS3()
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	cfg := fake.Config
	cfg.Endpoint = srv.URL
	master := durable.NewKey()
	if err := fake.Put(t.Context(), "server/master", durable.Wrap(master, pass).Marshal(), true); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	oldAsk, oldForm, oldGoOn := askPassphrase, askBucket, askGoOn
	t.Cleanup(func() { askPassphrase, askBucket, askGoOn = oldAsk, oldForm, oldGoOn })
	askPassphrase = func(string) (string, error) { return pass, nil }
	askBucket = func(bucket.Config, bool) (bucket.Config, string, error) { return cfg, pass, nil }
	var asked bool
	var yes bool
	askGoOn = func(string) bool { asked = true; return yes }
	restore := func() (string, error) {
		return captureStdout(t, func() error { _, _, err := recoverBucket(t.Context()); return err })
	}

	// Without a record, or with one that the server key didn't seal, nothing is asked.
	for _, record := range [][]byte{nil, []byte(`{"at":"2026-01-02T03:04:05Z"}`)} {
		if record != nil {
			if err := fake.Put(t.Context(), api.RetiredKey, record, false); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := restore(); err != nil || asked {
			t.Fatalf("restore = %v, asked %v", err, asked)
		}
	}
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	data, err := json.Marshal(api.RetiredBucket{At: at, Bucket: "newer"})
	if err != nil {
		t.Fatal(err)
	}
	if err := (&durable.Store{Bucket: fake}).PutObject(t.Context(), master.ServerKey(), api.RetiredKey, data); err != nil {
		t.Fatal(err)
	}
	// From the saved details, and from typed ones.
	for _, typed := range []bool{false, true} {
		if typed {
			if err := os.Remove(recoveryPath()); err != nil {
				t.Fatal(err)
			}
		}
		yes, asked = false, false
		said, err := restore()
		if err == nil || !asked || !strings.Contains(said, at.Local().Format(time.DateTime)) || !strings.Contains(said, "for bucket newer") {
			t.Fatalf("typed %v: %v, asked %v, said %q", typed, err, asked, said)
		}
		yes = true
		if _, err := restore(); err != nil {
			t.Fatalf("typed %v, going on: %v", typed, err)
		}
	}
}
