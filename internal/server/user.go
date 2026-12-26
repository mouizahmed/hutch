package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/config"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

const credentialsPrefix = "credentials/"

// userFilesPart holds the user layer's synced config files, apart from the rest
// of it in "config": they run to tens of MB, and most requests only need the
// adapters, Git identity and setup script.
const userFilesPart = "config/files"

// userMCPPart holds each adapter's MCP config files, a copy of theirs in
// userFilesPart: the keys table reads them on every push, and they're small.
const userMCPPart = "config/mcp"

// mcpFilesOf is l's MCP config files, by adapter.
func mcpFilesOf(l api.UserLayer, set agents.Set) map[string][]guestproto.File {
	out := map[string][]guestproto.File{}
	for name, files := range l.Files {
		a := set[name]
		if a == nil || a.MCP == nil {
			continue
		}
		for _, f := range files {
			if a.MCP.Matches(f.Path) {
				out[name] = append(out[name], f)
			}
		}
	}
	return out
}

// userMCPFiles is the adapters' MCP config files without reading the rest of
// the layer's files.
func (s *Server) userMCPFiles() (map[string][]guestproto.File, error) {
	p, err := s.store.layerPart(userMCPPart)
	if err != nil || p.version == 0 {
		return nil, err
	}
	var out map[string][]guestproto.File
	return out, json.Unmarshal(p.content, &out)
}

// userLayer is the whole user layer, config files included.
func (s *Server) userLayer() (api.UserLayer, int64, error) {
	l, v, err := s.userLayerMeta()
	if err != nil || v == 0 {
		return l, v, err
	}
	p, err := s.store.layerPart(userFilesPart)
	if err != nil || p.version == 0 {
		return l, v, err
	}
	return l, v, json.Unmarshal(p.content, &l.Files)
}

// userLayerMeta is the user layer without its config files.
func (s *Server) userLayerMeta() (api.UserLayer, int64, error) {
	var l api.UserLayer
	p, err := s.store.layerPart("config")
	if err != nil || p.version == 0 {
		return l, p.version, err
	}
	return l, p.version, json.Unmarshal(p.content, &l)
}

// splitLayer is l's parts as stored: the layer without its files, and the
// parts beside it (its files, and their MCP config files apart).
func splitLayer(l api.UserLayer) (meta []byte, also map[string][]byte, err error) {
	set := agents.Builtin()
	files, err := json.Marshal(l.Files)
	if err != nil {
		return nil, nil, err
	}
	mcp, err := json.Marshal(mcpFilesOf(l, set))
	if err != nil {
		return nil, nil, err
	}
	l.Files = nil
	meta, err = json.Marshal(l)
	return meta, map[string][]byte{userFilesPart: files, userMCPPart: mcp}, err
}

// adapters is the built-in adapters whose logins credential profiles hold:
// every one but GitHub's, which has accounts (github.go).
func (s *Server) adapters() agents.Set {
	set := agents.Builtin()
	delete(set, githubAdapter)
	return set
}

func (s *Server) credentials() ([]api.Credentials, error) {
	parts, err := s.store.layerParts(credentialsPrefix)
	if err != nil {
		return nil, err
	}
	var out []api.Credentials
	for name, p := range parts {
		c := api.Credentials{Part: strings.TrimPrefix(name, credentialsPrefix), Version: p.version, Updated: p.updated}
		if err := json.Unmarshal(p.content, &c.Files); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b api.Credentials) int { return strings.Compare(a.Part, b.Part) })
	return out, nil
}

func (s *Server) userGet(ctx context.Context, _ json.RawMessage, _ *rpc.Out) (any, error) {
	l, v, err := s.userLayer()
	if err != nil {
		return nil, err
	}
	creds, err := s.credentials()
	if err != nil {
		return nil, err
	}
	// The default profile's logins, by agent, as a part named for the agent.
	if prof, err := s.resolveProfile(""); err == nil {
		logins, err := s.profileLogins(prof)
		if err != nil {
			return nil, err
		}
		for _, a := range slices.Sorted(maps.Keys(logins)) {
			creds = append(creds, logins[a])
		}
	}
	for i := range creds {
		if strings.HasSuffix(creds[i].Part, "/mcp") || strings.HasSuffix(creds[i].Part, "/gateway") {
			creds[i].Digest = api.SecretsDigest(creds[i].Files)
		}
		for j := range creds[i].Files {
			creds[i].Files[j].Data = nil
		}
	}
	return api.UserState{Version: v, Layer: l, Credentials: creds}, nil
}

func (s *Server) userPutConfig(ctx context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.UserPutConfigParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	return s.putUserLayer(ctx, p)
}

// errLayerChanged is a user layer write based on an older version.
var errLayerChanged = errors.New("the user layer changed since you looked; run hutch user sync again")

// putUserLayer stores the user layer and, unless p.KeepSecrets, replaces every
// adapter's MCP and gateway secrets with p's.
func (s *Server) putUserLayer(ctx context.Context, p api.UserPutConfigParams) (api.UserState, error) {
	meta, also, err := splitLayer(p.Layer)
	if err != nil {
		return api.UserState{}, err
	}
	v, conflict, err := s.store.putLayerPartWith("config", p.BaseVersion, meta, also)
	if err != nil {
		return api.UserState{}, err
	}
	if conflict {
		return api.UserState{}, errLayerChanged
	}
	if p.KeepSecrets {
		return api.UserState{Version: v, Layer: p.Layer}, nil
	}
	existing, err := s.store.layerParts(credentialsPrefix)
	if err != nil {
		return api.UserState{}, err
	}
	set := agents.Builtin()
	s.keysMu.Lock()
	for name := range existing {
		part := strings.TrimPrefix(name, credentialsPrefix)
		if a, ok := strings.CutSuffix(part, "/mcp"); ok && p.Secrets[a] == nil {
			s.store.deleteLayerPart(name)
			s.store.deleteLayerPart(keysPrefix + a + "/mcp")
		}
		if a, ok := strings.CutSuffix(part, "/gateway"); ok && p.GatewaySecrets[a] == nil {
			s.store.deleteLayerPart(name)
			s.store.deleteLayerPart(keysPrefix + a + "/gateway")
		}
	}
	for a, files := range p.Secrets {
		data, _ := json.Marshal(files)
		if _, _, err = s.store.putLayerPart(credentialsPrefix+a+"/mcp", -1, data); err != nil {
			break
		}
		if set[a] != nil {
			if err = s.syncMCP(set[a], files); err != nil {
				break
			}
		}
	}
	if err == nil {
		for a, files := range p.GatewaySecrets {
			data, _ := json.Marshal(files)
			if _, _, err = s.store.putLayerPart(credentialsPrefix+a+"/gateway", -1, data); err != nil {
				break
			}
			if set[a] != nil {
				if err = s.syncGateway(set[a], p.Layer, files); err != nil {
					break
				}
			}
		}
	}
	s.keysMu.Unlock()
	if err != nil {
		return api.UserState{}, err
	}
	s.pushKeys(ctx, nil)
	return api.UserState{Version: v, Layer: p.Layer}, nil
}

// granted reports whether a box with these credentials grants gets adapter a's logins.
func granted(creds []string, a string) bool {
	return keys.Granted(creds, a)
}

// forkLogins is conservative about snapshot contents: older guests, unsupported
// MCP credentials, and processes started before capture can still hold real
// credentials. Proxy grants cannot remove those files or memory from a clone.
// Until snapshots record which credentials are absent, a fork cannot reduce its
// source's login grants. Unknown provenance requires all grants or a fresh build.
func (s *Server) forkLogins(source string, creds []string) error {
	had, err := s.store.boxCredentials(source)
	if err != nil {
		return err
	}
	if err := inheritedLogins(had, creds); err != nil {
		return fmt.Errorf("cannot fork %s: %w; rebuild and snapshot a template with the intended credentials, or fork with the source's grants", source, err)
	}
	return nil
}

// inheritedLogins compares grants without their profiles: a fork may take
// another profile than its source, since its source's files hold only
// placeholders for logins the fork isn't granted.
func inheritedLogins(had, creds []string) error {
	had, creds = unqualifiedGrants(had), unqualifiedGrants(creds)
	if granted(creds, "*") {
		return nil
	}
	if had == nil {
		return fmt.Errorf("its credential history is unknown")
	}
	for _, a := range had {
		if !granted(creds, a) {
			return fmt.Errorf("its snapshot may contain real credentials for %s that this box is not granted", a)
		}
	}
	return nil
}

// applyUserLayer writes the user layer into a running box: its keys proxy, config,
// the granted logins (as placeholders), then each agent's first-run seeds, then its
// GitHub account's login and commit identity.
func (s *Server) applyUserLayer(ctx context.Context, w *workerConn, box string, creds []string) error {
	l, _, err := s.userLayer()
	if err != nil {
		return err
	}
	set := agents.Builtin()
	// At this point the requested grants have been resolved: nil means none,
	// rather than the unknown history of an older or imported snapshot.
	if creds == nil {
		creds = []string{}
	}
	if err := s.grantBox(ctx, box, creds); err != nil {
		return err
	}
	s.pushKeys(ctx, nil)
	boxEnvironment := ""
	if b, err := s.store.box(box); err == nil {
		boxEnvironment = b.Environment
	}
	if s.isolatedEnvironment(boxEnvironment) {
		l = api.UserLayer{}
	}
	sharedFiles, sharedNames, err := s.sharedMCPFiles(keys.GrantProfile(creds), boxEnvironment, set)
	if err != nil {
		return fmt.Errorf("shared MCP servers: %w", err)
	}
	var files []guestproto.File
	for _, a := range set.Sorted() {
		for _, f := range l.Files[a.Name] {
			// The template holds Claude's locally generated install records.
			if a.Name != "claude" || !claudePluginRecord(f) {
				files = append(files, stripMCPServers(a, f, sharedNames))
			}
		}
	}
	proxied := s.proxied(ctx, w, box)
	if proxied {
		if err := s.boxKeys(ctx, w, box); err != nil {
			return fmt.Errorf("point %s at its keys proxy: %w", box, err)
		}
		logins, err := s.boxFiles(creds)
		if err != nil {
			return err
		}
		for _, f := range logins {
			for _, a := range set.Sorted() {
				if a.MCP != nil && a.MCP.Matches(f.Path) {
					f = stripMCPServers(a, f, sharedNames)
					break
				}
			}
			files = append(files, f)
		}
	}
	files = append(files, sharedFiles...)
	dirs := []string{workspace}
	if b, err := s.store.box(box); err == nil && b.Path != "" {
		dirs = append(dirs, b.Path)
	}
	// Some seeds depend on what the box's hutch-guest can do; one that can't
	// say speaks no version.
	var guest int
	if err := rpc.Call(ctx, w.sess, api.BoxGuestVersion, api.IDParams{ID: box}, &guest); err != nil {
		guest = 0
	}
	for _, a := range set.Sorted() {
		for _, seed := range a.Seed {
			if !seed.For(guest) {
				continue
			}
			data, err := seedData(seed, dirs)
			if err != nil {
				return fmt.Errorf("adapter %s: seed %s: %w", a.Name, seed.File, err)
			}
			files = append(files, guestproto.File{Path: seed.File, Mode: 0o600, Data: data, Merge: true})
		}
	}
	// Guest frames are limited to 4 MB, and file data travels base64-encoded (a third
	// larger), so batches stay under 2 MB of data.
	for len(files) > 0 {
		n, size := 0, 0
		for n < len(files) && (n == 0 || size+len(files[n].Data) < 2<<20) {
			size += len(files[n].Data)
			n++
		}
		err := rpc.Call(ctx, w.sess, api.BoxFiles, api.FilesParams{ID: box, Files: guestproto.Files{Files: files[:n]}}, nil)
		if err != nil && strings.Contains(err.Error(), "unsupported request type") {
			// A box from before the user layer keeps what it has.
			return nil
		}
		if err != nil {
			return fmt.Errorf("write user layer: %w", err)
		}
		files = files[n:]
	}
	if err := s.writeGitHub(ctx, w, box, true, proxied); err != nil {
		return fmt.Errorf("write the GitHub account of %s: %w", box, err)
	}
	if proxied {
		s.recordBoxSignInModels(w, box)
	}
	return nil
}

// gitHubHelper signs git in to GitHub over HTTPS with the box's gh login. Images
// without gh get it from the token in that login.
const gitHubHelper = `if command -v gh >/dev/null; then gh auth setup-git; else
git config --global credential.https://github.com.helper '!f() { echo username=x-access-token; echo "password=$(sed -n "s/^ *oauth_token: *//p" ~/.config/gh/hosts.yml | head -1)"; }; f'
fi`

// grantBox records a box's grants, unless their profile was deleted or renamed
// while the box was being made, or the request's token may not grant them now.
func (s *Server) grantBox(ctx context.Context, box string, creds []string) error {
	if len(creds) > 0 && s.isolatedBox(box) {
		return rpc.Errorf(rpc.Forbidden, "%s is in an isolated environment, which takes no logins", box)
	}
	s.keysMu.Lock()
	defer s.keysMu.Unlock()
	if prof := keys.GrantProfile(creds); prof != "" {
		if _, err := s.resolveProfile(prof); err != nil {
			return err
		}
		if err := s.allowGrant(ctx, prof); err != nil {
			return err
		}
	}
	return s.store.setBoxCredentials(box, creds)
}

// seedData encodes a seed for merging: JSON or TOML by the file's extension. A
// "{workspace}" key stands for each directory the box's threads may run in.
func seedData(seed agents.Seed, dirs []string) ([]byte, error) {
	merge := expandWorkspace(seed.Merge, dirs)
	switch {
	case strings.HasSuffix(seed.File, ".json"):
		return json.Marshal(merge)
	case strings.HasSuffix(seed.File, ".toml"):
		var b bytes.Buffer
		err := toml.NewEncoder(&b).Encode(merge)
		return b.Bytes(), err
	}
	return nil, errors.New("seeds must be .json or .toml files")
}

func expandWorkspace(m map[string]any, dirs []string) map[string]any {
	out := map[string]any{}
	for k, v := range m {
		if sub, ok := v.(map[string]any); ok {
			v = expandWorkspace(sub, dirs)
		}
		if k != "{workspace}" {
			out[k] = v
			continue
		}
		for _, d := range dirs {
			out[d] = v
		}
	}
	return out
}

// agentsToInstall is every agent adapter with an installer, built-in or the
// user's own, so every box has every agent. The agents setting narrows it
// ("*" or names); skipped are the ones it leaves out.
// toml is the hutch.toml of the environment they're installed for, whose agents
// setting wins over yours; none outside one. It parsed when its network was
// settled.
func (s *Server) agentsToInstall(set agents.Set, toml ...[]byte) (install, skipped []*agents.Adapter) {
	var explicit []string
	if cfg, cerr := s.settings(); cerr == nil {
		if len(toml) > 0 && len(toml[0]) > 0 {
			if doc, err := config.Parse(config.Environment, "hutch.toml", toml[0]); err == nil {
				cfg = config.New(cfg.Doc(config.Machine), cfg.Doc(config.User), doc)
			}
		}
		explicit = cfg.List("agents")
	}
	all := len(explicit) == 0 || slices.Contains(explicit, "*")
	for _, a := range set.Sorted() {
		if a.Install == "" || !a.Agent() {
			continue
		}
		if all || slices.Contains(explicit, a.Name) {
			install = append(install, a)
		} else {
			skipped = append(skipped, a)
		}
	}
	return install, skipped
}

// installAgents runs each active agent adapter's install command, the tools
// agents use (agents.Tools), and the user's user-setup.sh in a template box, as dev.
func (s *Server) installAgents(ctx context.Context, w *workerConn, box string, toml []byte, stdout, stderr io.Writer) error {
	l, _, err := s.userLayer()
	if err != nil {
		return err
	}
	if s.isolatedBox(box) {
		l = api.UserLayer{}
	}
	set := agents.Builtin()
	toInstall, skipped := s.agentsToInstall(set, toml)
	if len(skipped) > 0 {
		names := make([]string, len(skipped))
		for i, a := range skipped {
			names[i] = a.Name
		}
		fmt.Fprintf(stdout, "skipping agents the agents setting leaves out: %s\n", strings.Join(names, ", "))
	}
	for _, a := range toInstall {
		// An image that has the agent's command keeps its own.
		if s.hasCommand(ctx, w, box, a.Start) {
			fmt.Fprintf(stdout, "%s: the image has it\n", a.Name)
			continue
		}
		if check := imageNeeds[a.Needs]; check != "" && !s.boxSays(ctx, w, box, check) {
			s.warnBox(box, stdout, "%s wasn't installed: it needs %s, which the image lacks", a.Name, a.Needs)
			continue
		}
		step(stdout, "install %s", a.Name)
		if err := s.runInstall(ctx, w, box, a, stdout, stderr); err != nil {
			return fmt.Errorf("install %s: %w", a.Name, err)
		}
	}
	step(stdout, "install agent-browser and tuistory")
	for _, user := range []string{"root", "dev"} {
		if err := s.runStep(ctx, w, box, api.ExecParams{User: user, Argv: []string{"sh", "-ec", string(agents.Tools)}}, stdout, stderr); err != nil {
			return fmt.Errorf("install agent-browser and tuistory: %w", err)
		}
	}
	if l.UserSetup != "" {
		step(stdout, "user-setup.sh (as dev)")
		if err := s.runStep(ctx, w, box, api.ExecParams{Argv: []string{"bash", "-eo", "pipefail", "-c", l.UserSetup}}, stdout, stderr); err != nil {
			return fmt.Errorf("user-setup.sh: %w", err)
		}
	}
	for _, a := range toInstall {
		if a.RestoreClaudePlugins {
			s.restoreClaudePlugins(ctx, w, box, l.Files[a.Name], stdout, stderr)
		}
	}
	return nil
}

// installWaits are the waits before an agent's install is tried again: its
// maker's site may answer with an error once.
var installWaits = []time.Duration{5 * time.Second, 20 * time.Second}

// runInstall runs a's install command, again after each wait while it exits
// non-zero. The tries share one stepStall, so a hung one isn't tried again.
func (s *Server) runInstall(ctx context.Context, w *workerConn, box string, a *agents.Adapter, stdout, stderr io.Writer) error {
	e := api.ExecParams{ID: box, Argv: []string{"bash", "-eo", "pipefail", "-c", a.Install}}
	return bounded(ctx, stepStall, stdout, stderr, func(ctx context.Context, out, errOut io.Writer) error {
		for try := 0; ; try++ {
			tail := &tailBuffer{max: 400}
			// An error means the command didn't run to its end: cancelled, or
			// the box is gone.
			code, err := s.exec(ctx, w, e, nil, io.MultiWriter(out, tail), io.MultiWriter(errOut, tail))
			if err != nil || code == 0 {
				return err
			}
			why := fmt.Sprintf("exit %d", code)
			if lines := strings.FieldsFunc(tail.String(), func(r rune) bool { return r == '\n' || r == '\r' }); len(lines) > 0 {
				why += ": " + lines[len(lines)-1]
			}
			if try == len(installWaits) {
				return errors.New(why)
			}
			// Not to out: our own words aren't the install's progress.
			step(stdout, "install %s failed (%s): trying again", a.Name, why)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(installWaits[try]):
			}
		}
	})
}

// pushLogin writes adapter's login in profile into every running box granted it.
func (s *Server) pushLogin(ctx context.Context, profile, adapter string) {
	login := profLogin(profile, adapter)
	boxes, err := s.store.boxes()
	if err != nil {
		log.Printf("credentials: %v", err)
		return
	}
	for _, b := range boxes {
		if b.State != api.BoxRunning {
			continue
		}
		creds, err := s.store.boxCredentials(b.ID)
		if err != nil || !granted(creds, login) {
			continue
		}
		w, err := s.worker(b.Worker)
		if err != nil {
			continue
		}
		if !s.proxied(ctx, w, b.ID) {
			continue
		}
		if err := s.pushLoginTo(ctx, w, b.ID, login); err != nil {
			log.Printf("credentials: push %s to %s: %v", adapter, b.ID, err)
		}
	}
}

// pushLoginTo writes one login into a box, unless it has left the login's
// profile since.
func (s *Server) pushLoginTo(ctx context.Context, w *workerConn, box, login string) error {
	var changed bool
	unlock := s.loginWrites.lock(box)
	defer func() {
		unlock()
		if changed {
			s.pushKeys(context.WithoutCancel(ctx), nil)
		}
	}()
	if creds, err := s.store.boxCredentials(box); err != nil || !granted(creds, login) {
		return err
	}
	files, changed, err := s.storedBoxFiles([]string{login})
	if err != nil || len(files) == 0 {
		return err
	}
	return rpc.Call(ctx, w.sess, api.BoxFiles, api.FilesParams{ID: box, Files: guestproto.Files{Files: files}}, nil)
}

// refreshTimeout bounds what a wake does in the box.
const refreshTimeout = 2 * time.Minute

// refreshCredentials points a box that just woke at its keys proxy and writes its
// granted logins and its GitHub account, which may have changed while it slept.
func (s *Server) refreshCredentials(ctx context.Context, w *workerConn, box string) {
	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	proxied := s.refreshLogins(ctx, w, box)
	if err := s.writeGitHub(ctx, w, box, false, proxied); err != nil {
		log.Printf("github: update %s after wake: %v", box, err)
	}
}

// refreshLogins does refreshCredentials' part but GitHub's, and reports whether
// the box can use its keys proxy. The box may have changed profile in its sleep.
func (s *Server) refreshLogins(ctx context.Context, w *workerConn, box string) (proxied bool) {
	creds, err := s.store.boxCredentials(box)
	if err != nil || len(creds) == 0 || !s.proxied(ctx, w, box) {
		return false
	}
	if err := s.writeLogins(ctx, w, box); err != nil {
		log.Printf("credentials: refresh %s after wake: %v", box, err)
	}
	return true
}

// writeLogins points a box at its keys proxy and makes its login files those of
// the profile it's in. Writes to one box are ordered, so the last one has its
// latest profile. A box put to sleep meanwhile gets them when it wakes.
func (s *Server) writeLogins(ctx context.Context, w *workerConn, box string) (err error) {
	ctx = withoutWake(ctx, box)
	var changed bool
	unlock := s.loginWrites.lock(box)
	defer func() {
		unlock()
		if changed {
			s.pushKeys(context.WithoutCancel(ctx), nil)
		}
		if err == nil {
			s.recordBoxSignInModels(w, box)
		}
	}()
	creds, err := s.store.boxCredentials(box)
	if err != nil {
		return err
	}
	if err := s.dropOtherLogins(ctx, w, box, creds); err != nil {
		return err
	}
	if err := s.boxKeys(ctx, w, box); err != nil {
		return fmt.Errorf("point it at its keys proxy: %w", err)
	}
	files, changed, err := s.storedBoxFiles(creds)
	if err != nil {
		return err
	}
	if err := s.writeFiles(ctx, w, box, files); err != nil {
		return err
	}
	return s.finishProviderBoxRewrite(box)
}

// hasCommand reports whether a box has the program a command line starts with.
func (s *Server) hasCommand(ctx context.Context, w *workerConn, box, command string) bool {
	f := strings.Fields(command)
	return len(f) > 0 && s.boxSays(ctx, w, box, "command -v "+f[0])
}

// boxSays reports whether a shell test passes in box, as dev.
func (s *Server) boxSays(ctx context.Context, w *workerConn, box, test string) bool {
	// A box that doesn't answer says no: what runs next says why.
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	return s.run(ctx, w, box, api.ExecParams{Argv: []string{"sh", "-c", test}}, io.Discard, io.Discard) == nil
}

// imageNeeds tests for what an agent's install needs (agents.Adapter.Needs).
var imageNeeds = map[string]string{"npm": "command -v npm", "glibc": "getconf GNU_LIBC_VERSION"}

// agentTools are what Hutch, agents and their installers expect in a template's
// box: bash for recipe scripts, downloads, process listing (Codex's background
// server uses ps), git, and the dev user's sudo.
var agentTools = map[string]string{"bash": "bash", "curl": "curl", "ps": "procps", "git": "git", "sudo": "sudo"}

// ensureTools installs the agent tools an image lacks, with its own package manager.
func (s *Server) ensureTools(ctx context.Context, w *workerConn, box string, stdout, stderr io.Writer) error {
	var missing []string
	for cmd, pkg := range agentTools {
		if !s.hasCommand(ctx, w, box, cmd) {
			missing = append(missing, pkg)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	sort.Strings(missing)
	pkgs := strings.Join(missing, " ")
	step(stdout, "install %s (the image lacks them)", pkgs)
	script := `if command -v apt-get >/dev/null; then apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends ca-certificates $0 >/dev/null
elif command -v apk >/dev/null; then apk add -q ca-certificates libstdc++ $0
elif command -v dnf >/dev/null; then dnf install -yq ca-certificates $0
elif command -v microdnf >/dev/null; then microdnf install -y ca-certificates $0
else
  # Without a package manager, the dev user just has no sudo.
  need=; for p in $0; do [ $p = sudo ] || need="$need $p"; done
  [ -z "$need" ] || { echo "the image lacks$need and has no apt-get, apk or dnf to install with: add them to the image" >&2; exit 1; }
fi || exit
# Red Hat's sudo is execute-only, which gVisor can't run for someone who can't read it.
! command -v sudo >/dev/null || chmod a+r "$(command -v sudo)"`
	return s.run(ctx, w, box, api.ExecParams{User: "root", Argv: []string{"sh", "-c", script, pkgs}}, stdout, stderr)
}
