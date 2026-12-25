package main

import (
	"bufio"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/hashicorp/yamux"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/config"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// loadConfig resolves every layer for the environment in the current directory.
func loadConfig(ctx context.Context, sess *yamux.Session) (*config.Config, error) {
	return loadConfigIn(ctx, sess, "", ".")
}

// loadConfigOn resolves them with one machine's own machine config, when on names one.
func loadConfigOn(ctx context.Context, sess *yamux.Session, on string) (*config.Config, error) {
	return loadConfigIn(ctx, sess, on, ".")
}

// loadConfigIn is loadConfigOn for the repository at dir.
func loadConfigIn(ctx context.Context, sess *yamux.Session, on, dir string) (*config.Config, error) {
	repo, err := config.FindRepo(dir)
	if err != nil {
		return nil, err
	}
	var e *api.Environment
	if repo != nil && !strings.HasPrefix(repo.ID, "local:") {
		// Without one environment of its own, a repository adds no settings.
		found, err := environmentFor(ctx, sess, repo.ID)
		if err == nil {
			e = &found
		} else if rpc.KindOf(err) == "" {
			return nil, err
		}
	}
	return loadConfigFor(ctx, sess, on, e)
}

// loadConfigFor is loadConfigOn with e's hutch.toml, none when nil.
func loadConfigFor(ctx context.Context, sess *yamux.Session, on string, e *api.Environment) (*config.Config, error) {
	var docs api.Configs
	if err := rpc.Call(ctx, sess, api.ConfigGet, struct{}{}, &docs); err != nil {
		return nil, err
	}
	srv, err := config.Parse(config.Machine, "machine config", []byte(docs.Machine.Content))
	if err != nil {
		return nil, err
	}
	if on != "" {
		d, ok := docs.On[on]
		if !ok {
			return nil, fmt.Errorf("no machine %q (hutch machine lists them)", on)
		}
		own, err := config.Parse(config.Machine, on+"'s machine config", []byte(d.Content))
		if err != nil {
			return nil, err
		}
		srv = config.Overlay(srv, own)
	}
	usr, err := config.ReadFile(config.User, config.UserPath())
	if err != nil {
		return nil, err
	}
	c := config.New(srv, usr)
	if e != nil {
		f, err := readRecipeFile(ctx, sess, e.ID, "hutch.toml", 0)
		if err != nil {
			return nil, err
		}
		environment, err := config.Parse(config.Environment, e.Slug+"'s hutch.toml", []byte(f.Text))
		if err != nil {
			return nil, err
		}
		c = config.New(srv, usr, environment)
		c.EnvironmentID = cmp.Or(e.RootRepo(), e.ID)
	}
	return c, nil
}

// offerGrants asks about what environment ref's hutch.toml asks for beyond your
// grants; declined or unattended, hutchd gives its boxes the granted part. It
// reports whether ref names an environment, whose requests were so shown.
func offerGrants(ctx context.Context, sess *yamux.Session, ref string) (bool, error) {
	if ref == "" || strings.HasPrefix(ref, "local:") {
		return false, nil
	}
	var r api.ConfigExplainResult
	// A repository without one environment of its own asks for nothing.
	if err := v1Do(ctx, sess, http.MethodGet, "/v1/config/explain?environment="+url.QueryEscape(ref), nil, &r); err != nil {
		if rpc.KindOf(err) == "" {
			return false, err
		}
		return false, nil
	}
	var asked []config.Setting
	var shown []api.ConfigSetting
	grantable := true
	for _, s := range r.Settings {
		if s.Withheld == nil {
			continue
		}
		path, err := config.SplitPath(s.Key)
		if err != nil {
			return false, err
		}
		shown = append(shown, s)
		asked = append(asked, config.Setting{Path: s.Key, Key: config.Lookup(path), Requested: s.Withheld})
		// A login named with its profile is refused, granted or not.
		grantable = grantable && !(s.Key == "credentials" && strings.Contains(config.Display(s.Withheld), ":"))
	}
	printWithheld(r.Environment, shown)
	if len(asked) == 0 || !grantable || !term.IsTerminal(int(os.Stdin.Fd())) || !confirm("Grant this?") {
		return true, nil
	}
	path := config.UserPath()
	text, err := readOptional(path)
	if err != nil {
		return false, err
	}
	usr, err := config.Parse(config.User, path, text)
	if err != nil {
		return false, err
	}
	c := config.New(usr)
	c.EnvironmentID = r.Environment
	if text, err = c.Grant(text, asked); err != nil {
		return false, err
	}
	if err := writeUserConfig(text); err != nil {
		return false, err
	}
	return true, syncUserConfig(ctx, sess, machineTarget(), "")
}

// printWithheld says what an environment asked for and its box didn't get.
func printWithheld(environment string, withheld []api.ConfigSetting) {
	if len(withheld) == 0 {
		return
	}
	fmt.Fprintf(os.Stderr, "%s asks for more than you have granted it, and goes without:\n", environment)
	for _, s := range withheld {
		fmt.Fprintf(os.Stderr, "  %s: %s (granted: %s)\n", s.Key, config.Display(s.Withheld), s.Display)
	}
}

func confirm(q string) bool {
	fmt.Fprintf(os.Stderr, "%s [y/N] ", q)
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	a := strings.ToLower(strings.TrimSpace(line))
	return a == "y" || a == "yes"
}

func readOptional(path string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return b, err
}

func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func writeUserConfig(text []byte) error {
	if _, err := config.Parse(config.User, config.UserPath(), text); err != nil {
		return err
	}
	return writeFileAtomic(config.UserPath(), text)
}

// The user config's last synced state, per server, so a sync can tell which side changed.
type syncState struct {
	Version int64  `json:"version"`
	SHA256  string `json:"sha256"`
}

func syncStatePath() string { return filepath.Join(filepath.Dir(config.UserPath()), ".synced.json") }

func sum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// syncUserConfig reconciles the working copy with the machine's authoritative copy:
// whichever side changed since the last sync wins; if both did, it refuses with a diff
// unless resolve is "mine" or "theirs". The machine key stays on each computer, which
// may reach the machine by its own address.
func syncUserConfig(ctx context.Context, sess *yamux.Session, target, resolve string) error {
	path := config.UserPath()
	full, err := readOptional(path)
	if err != nil {
		return err
	}
	local, err := config.Remove(full, []string{"machine"})
	if err != nil {
		return err
	}
	here := ""
	if d, err := config.Parse(config.User, path, full); err == nil {
		here = config.New(d).String("machine")
	}
	states := map[string]syncState{}
	if b, err := os.ReadFile(syncStatePath()); err == nil {
		json.Unmarshal(b, &states)
	}
	st, known := states[target]
	var docs api.Configs
	if err := rpc.Call(ctx, sess, api.ConfigGet, struct{}{}, &docs); err != nil {
		return err
	}
	srv := docs.User
	if text, err := config.Remove([]byte(srv.Content), []string{"machine"}); err == nil {
		srv.Content = string(text)
	}
	localChanged := sum(local) != st.SHA256
	if !known {
		localChanged = len(local) > 0
	}
	// A new machine's empty copy takes this computer's.
	newMachine := strings.TrimSpace(srv.Content) == ""
	serverChanged := srv.Version != st.Version && !newMachine
	if newMachine && len(local) > 0 {
		localChanged = true
	}

	record := func(version int64, text []byte) error {
		states[target] = syncState{Version: version, SHA256: sum(text)}
		b, _ := json.MarshalIndent(states, "", "  ")
		return writeFileAtomic(syncStatePath(), b)
	}
	switch {
	case sum(local) == sum([]byte(srv.Content)) && resolve == "":
		if known && st.Version == srv.Version {
			return nil
		}
		return record(srv.Version, local)
	case resolve == "theirs" || (resolve == "" && !localChanged && serverChanged):
		text := []byte(srv.Content)
		if here != "" {
			if text, err = config.Set(withVersion(text), []string{"machine"}, here); err != nil {
				return err
			}
		}
		if err := writeFileAtomic(path, text); err != nil {
			return err
		}
		return record(srv.Version, []byte(srv.Content))
	case resolve == "mine" || (resolve == "" && localChanged && !serverChanged):
		if _, err := config.Parse(config.User, path, full); err != nil {
			return err
		}
		var res api.ConfigPutResult
		if err := rpc.Call(ctx, sess, api.ConfigPut, api.ConfigPutParams{Name: "user", BaseVersion: srv.Version, Content: string(local)}, &res); err != nil {
			return err
		}
		if res.Conflict {
			return errors.New("the machine's copy of your config changed during the sync; run the command again")
		}
		return record(res.Doc.Version, local)
	case !localChanged && !serverChanged:
		return nil
	}
	return fmt.Errorf("your config changed here and on the machine since this computer last synced:\n%s\n"+
		"keep this computer's: hutch config sync --mine\nkeep the machine's:   hutch config sync --theirs",
		lineDiff(srv.Content, string(local)))
}

// lineDiff shows lines only on the machine (-) or only here (+).
func lineDiff(machine, local string) string {
	a, b := strings.Split(machine, "\n"), strings.Split(local, "\n")
	lcs := make([][]int, len(a)+1)
	for i := range lcs {
		lcs[i] = make([]int, len(b)+1)
	}
	for i := len(a) - 1; i >= 0; i-- {
		for j := len(b) - 1; j >= 0; j-- {
			if a[i] == b[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else {
				lcs[i][j] = max(lcs[i+1][j], lcs[i][j+1])
			}
		}
	}
	var out []string
	i, j := 0, 0
	for i < len(a) || j < len(b) {
		switch {
		case i < len(a) && j < len(b) && a[i] == b[j]:
			i, j = i+1, j+1
		case j < len(b) && (i == len(a) || lcs[i][j+1] >= lcs[i+1][j]):
			out = append(out, "  + "+b[j])
			j++
		default:
			out = append(out, "  - "+a[i])
			i++
		}
	}
	return "  (- machine, + here)\n" + strings.Join(out, "\n")
}

type layerFlags struct {
	environment, user, machine bool
	on                         string
}

func (f *layerFlags) register(c *cobra.Command) {
	c.Flags().BoolVar(&f.environment, "env", false, "hutch.toml in the recipe of this repository's environment")
	c.Flags().BoolVar(&f.user, "user", false, "your config (the default)")
	c.Flags().BoolVar(&f.machine, "machine", false, "the machine config, for every machine")
	c.Flags().StringVar(&f.on, "on", "", "one machine's own machine config, over every machine's")
	c.MarkFlagsMutuallyExclusive("env", "user", "machine", "on")
}

// layer picks the layer to edit: the flag, else user if the key allows it, else the
// key's only layer.
func (f *layerFlags) layer(k *config.Key) config.Layer {
	switch {
	case f.environment:
		return config.Environment
	case f.machine || f.on != "":
		return config.Machine
	case f.user || k == nil:
		return config.User
	}
	for _, l := range k.Layers {
		if l == config.User {
			return l
		}
	}
	return k.Layers[0]
}

// editLayer reads a layer's text (with on, one machine's own machine config),
// applies change, checks the result, and saves it.
func editLayer(ctx context.Context, sess *yamux.Session, layer config.Layer, on string, change func([]byte) ([]byte, error)) error {
	switch layer {
	case config.Machine:
		var docs api.Configs
		if err := rpc.Call(ctx, sess, api.ConfigGet, struct{}{}, &docs); err != nil {
			return err
		}
		doc := docs.Machine
		if on != "" {
			var ok bool
			if doc, ok = docs.On[on]; !ok {
				return fmt.Errorf("no machine %q (hutch machine lists them)", on)
			}
		}
		text, err := change([]byte(doc.Content))
		if err != nil {
			return err
		}
		var res api.ConfigPutResult
		if err := rpc.Call(ctx, sess, api.ConfigPut, api.ConfigPutParams{Name: "machine", On: on, BaseVersion: doc.Version, Content: string(text)}, &res); err != nil {
			return err
		}
		if res.Conflict {
			return errors.New("the machine config changed meanwhile; try again")
		}
		return nil
	case config.User:
		text, err := readOptional(config.UserPath())
		if err != nil {
			return err
		}
		if text, err = change(text); err != nil {
			return err
		}
		if err := writeUserConfig(text); err != nil {
			return err
		}
		return syncUserConfig(ctx, sess, machineTarget(), "")
	default:
		e, err := environmentFor(ctx, sess, "")
		if err != nil {
			return err
		}
		f, err := readRecipeFile(ctx, sess, e.ID, "hutch.toml", 0)
		if err != nil {
			return err
		}
		text, err := change([]byte(f.Text))
		if err != nil {
			return err
		}
		return saveRecipeFile(ctx, sess, e, recipeFile{Path: "hutch.toml", Text: string(text), SHA: f.SHA})
	}
}

func withVersion(text []byte) []byte {
	if len(strings.TrimSpace(string(text))) == 0 {
		return []byte(fmt.Sprintf("version = %d\n", config.Version))
	}
	return text
}

// editInEditor opens text in $VISUAL or $EDITOR until it parses or the user gives up.
func editInEditor(text []byte, layer config.Layer, name string) ([]byte, error) {
	editor := os.Getenv("VISUAL")
	if editor == "" {
		editor = os.Getenv("EDITOR")
	}
	if editor == "" {
		editor = defaultEditor
	}
	f, err := os.CreateTemp("", "hutch-*.toml")
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name())
	f.Write(withVersion(text))
	f.Close()
	for {
		cmd := editorCommand(editor, f.Name())
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("%s: %w", editor, err)
		}
		out, err := os.ReadFile(f.Name())
		if err != nil {
			return nil, err
		}
		_, perr := config.Parse(layer, name, out)
		if perr == nil {
			return out, nil
		}
		fmt.Fprintln(os.Stderr, perr)
		if !confirm("Edit again?") {
			return nil, errors.New("not saved")
		}
	}
}

func configCommands() *cobra.Command {
	cfgCmd := &cobra.Command{Use: "config", Short: "Show and change settings", GroupID: "setup"}

	var getOn string
	var getJSON bool
	get := &cobra.Command{
		Use:   "get <key>",
		Short: "Print a setting's effective value and where it comes from",
		Args:  cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			c, err := loadConfigOn(ctx, sess, getOn)
			if err != nil {
				return err
			}
			s, err := c.Get(args[0])
			if err != nil {
				return err
			}
			if getJSON {
				return printJSON(api.ConfigSettingOf(s))
			}
			fmt.Printf("%s\t(%s)\n", s, from(s))
			if s.Withheld != nil {
				fmt.Printf("withheld: %s (not granted to %s)\n", config.Display(s.Withheld), c.EnvironmentID)
			}
			return nil
		}),
	}

	get.Flags().StringVar(&getOn, "on", "", "as one machine has it")
	get.Flags().BoolVar(&getJSON, "json", false, "print as JSON: the value, and the layer and file it comes from")

	var setLayer layerFlags
	setOnServer := withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
		path, err := config.SplitPath(args[0])
		if err != nil {
			return err
		}
		k := config.Lookup(path)
		if k == nil {
			return fmt.Errorf("unknown key %s", args[0])
		}
		raw, err := k.FromString(args[1])
		if err != nil {
			return fmt.Errorf("%s: %w", args[0], err)
		}
		if _, err := k.Parse(raw); err != nil {
			return fmt.Errorf("%s: %w", args[0], err)
		}
		layer := setLayer.layer(k)
		if setLayer.on != "" && !config.PerMachine(k.Path) {
			return fmt.Errorf("%s is the same on every machine: set it with --machine, not --on", args[0])
		}
		return editLayer(ctx, sess, layer, setLayer.on, func(text []byte) ([]byte, error) {
			return config.Set(withVersion(text), path, raw)
		})
	})
	set := &cobra.Command{
		Use:   "set <key> <value>",
		Short: "Change a setting in one layer (lists are comma-separated)",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			// The machine key says where the machine is, so changing it can't go
			// through the old one, which may be gone.
			if args[0] == "machine" {
				if err := setUserMachine(args[1]); err != nil {
					return err
				}
				// This computer's config, with the new address, is the one to keep.
				sess, err := dial()
				if err != nil {
					fmt.Printf("machine = %q; it isn't reachable yet (%v)\n", args[1], err)
					return nil
				}
				defer sess.Close()
				return syncUserConfig(cmd.Context(), sess, machineTarget(), "mine")
			}
			return setOnServer(cmd, args)
		},
	}
	setLayer.register(set)

	var unsetLayer layerFlags
	unset := &cobra.Command{
		Use:   "unset <key>",
		Short: "Remove a setting from one layer, so the layers below it apply",
		Args:  cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			path, err := config.SplitPath(args[0])
			if err != nil {
				return err
			}
			k := config.Lookup(path)
			if k == nil {
				return fmt.Errorf("unknown key %s", args[0])
			}
			if args[0] == "machine" {
				return errors.New("machine says where the machine is: change it with hutch config set machine")
			}
			if unsetLayer.on != "" && !config.PerMachine(k.Path) {
				return fmt.Errorf("%s is the same on every machine: unset it with --machine, not --on", args[0])
			}
			return editLayer(ctx, sess, unsetLayer.layer(k), unsetLayer.on, func(text []byte) ([]byte, error) {
				return config.Remove(text, path)
			})
		}),
	}
	unsetLayer.register(unset)

	var editFlags layerFlags
	edit := &cobra.Command{
		Use:   "edit",
		Short: "Edit one layer in your editor",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			layer := editFlags.layer(nil)
			change := func(text []byte) ([]byte, error) { return editInEditor(text, layer, layer.String()+" config") }
			// The user config is edited before connecting, so a broken one can be fixed.
			if layer == config.User {
				text, err := readOptional(config.UserPath())
				if err != nil {
					return err
				}
				if text, err = change(text); err != nil {
					return err
				}
				if err := writeUserConfig(text); err != nil {
					return err
				}
				if machineTarget() == "" {
					return nil
				}
			}
			return withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
				if layer == config.User {
					return nil
				}
				return editLayer(ctx, sess, layer, editFlags.on, change)
			})(cmd, nil)
		},
	}
	editFlags.register(edit)

	var explainOn string
	var explainJSON bool
	explain := &cobra.Command{
		Use:   "explain",
		Short: "Print the effective config for this environment, with sources",
		Args:  cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			c, err := loadConfigOn(ctx, sess, explainOn)
			if err != nil {
				return err
			}
			if explainJSON {
				return printJSON(api.ExplainConfig(c, explainOn))
			}
			if c.EnvironmentID != "" {
				fmt.Printf("environment %s\n", c.EnvironmentID)
			}
			if explainOn != "" {
				fmt.Printf("machine %s\n", explainOn)
			}
			if c.EnvironmentID != "" || explainOn != "" {
				fmt.Println()
			}
			return writeTable("KEY\tVALUE\tFROM", func(tw io.Writer) {
				for _, s := range c.All() {
					note := ""
					if s.Withheld != nil {
						note = "  withheld: " + config.Display(s.Withheld)
					}
					fmt.Fprintf(tw, "%s\t%s\t%s%s\n", s.Path, s, from(s), note)
				}
			})
		}),
	}

	explain.Flags().StringVar(&explainOn, "on", "", "as one machine has it")
	explain.Flags().BoolVar(&explainJSON, "json", false, "print as JSON")

	validate := &cobra.Command{
		Use:   "validate",
		Short: "Check every layer against the schema",
		Args:  cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			c, err := loadConfig(ctx, sess)
			if err != nil {
				return err
			}
			for l := config.Machine; l <= config.Environment; l++ {
				if d := c.Doc(l); d != nil {
					fmt.Printf("%-8s ok  %s\n", l, d.Source)
				}
			}
			return c.Unsupported()
		}),
	}

	var revoke bool
	grants := &cobra.Command{
		Use:   "grants [<environment>]",
		Short: "Show what you've granted environments, or revoke it",
		Args:  cobra.MaximumNArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			if revoke {
				if len(args) == 0 {
					return errors.New("which environment? hutch config grants <environment> --revoke")
				}
				return editLayer(ctx, sess, config.User, "", func(text []byte) ([]byte, error) {
					return config.Remove(text, []string{"grants", args[0]})
				})
			}
			c, err := loadConfig(ctx, sess)
			if err != nil {
				return err
			}
			byEnvironment := map[string][]string{}
			for _, s := range c.All() {
				p, _ := config.SplitPath(s.Path)
				if len(p) > 2 && p[0] == "grants" && (len(args) == 0 || p[1] == args[0]) {
					byEnvironment[p[1]] = append(byEnvironment[p[1]], fmt.Sprintf("  %s = %s", config.FormatPath(p[2:]), s))
				}
			}
			if len(byEnvironment) == 0 {
				fmt.Println("no grants")
			}
			environments := make([]string, 0, len(byEnvironment))
			for p := range byEnvironment {
				environments = append(environments, p)
			}
			sort.Strings(environments)
			for _, p := range environments {
				fmt.Println(p)
				fmt.Println(strings.Join(byEnvironment[p], "\n"))
			}
			return nil
		}),
	}
	grants.Flags().BoolVar(&revoke, "revoke", false, "remove everything granted to the environment")

	var mine, theirs bool
	syncCmd := &cobra.Command{
		Use:   "sync",
		Short: "Sync your config with the machine's copy (runs before every command)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			resolve := ""
			switch {
			case mine:
				resolve = "mine"
			case theirs:
				resolve = "theirs"
			}
			sess, err := dial()
			if err != nil {
				return err
			}
			defer sess.Close()
			return syncUserConfig(cmd.Context(), sess, machineTarget(), resolve)
		},
	}
	syncCmd.Flags().BoolVar(&mine, "mine", false, "replace the machine's copy with this computer's")
	syncCmd.Flags().BoolVar(&theirs, "theirs", false, "replace this computer's copy with the machine's")
	syncCmd.MarkFlagsMutuallyExclusive("mine", "theirs")

	cfgCmd.AddCommand(get, set, unset, edit, explain, validate, grants, syncCmd)
	return cfgCmd
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func from(s config.Setting) string {
	if s.Layer == config.Default || s.Layer == config.Flag {
		return s.Layer.String()
	}
	return s.Layer.String() + ": " + s.Source
}

// setUserMachine points this computer's user config at a machine.
func setUserMachine(target string) error {
	path := config.UserPath()
	text, err := readOptional(path)
	if err != nil {
		return err
	}
	p, _ := config.SplitPath("machine")
	if text, err = config.Set(withVersion(text), p, target); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return writeFileAtomic(path, text)
}
