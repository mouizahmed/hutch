package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// setBoxProfile moves a box to another credential profile. Its grants change
// first, so what the first profile's logins left in the box stops working before
// the new ones are written: it never holds two profiles' access. From then on
// the box is in the new profile, and a failure to write its files is put right
// by the same call again or its next wake, which for a sleeping box is the only
// write there is.
func (s *Server) setBoxProfile(ctx context.Context, id, profile string) (api.BoxProfileResult, error) {
	b, err := s.store.box(id)
	if err != nil {
		return api.BoxProfileResult{}, err
	}
	if b.Kind == api.BoxTemplate {
		return api.BoxProfileResult{}, rpc.Errorf(rpc.Conflict, "%s is a template box, which takes its environment's profile when it's built: change the environment's profile", b.ID)
	}
	if err := notVersion(b); err != nil {
		return api.BoxProfileResult{}, err
	}
	if b.State == api.BoxRunning {
		if _, err := s.worker(b.Worker); err != nil {
			return api.BoxProfileResult{}, err
		}
	}
	from, to, err := s.moveGrants(b.ID, profile)
	if err != nil {
		return api.BoxProfileResult{}, err
	}
	// The move is made: a caller that stops waiting doesn't leave it half done.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	s.pushKeys(ctx, nil)
	if from != to {
		s.store.event(b.ID, api.BoxProfile, from+" to "+to)
		s.changed()
	}
	// As it is now: a box that fell asleep meanwhile gets its logins on waking.
	if b, err = s.store.box(b.ID); err != nil {
		return api.BoxProfileResult{}, err
	}
	if b.State == api.BoxRunning {
		w, err := s.worker(b.Worker)
		if err == nil {
			err = s.writeLogins(ctx, w, b.ID)
		}
		if err != nil {
			return api.BoxProfileResult{}, fmt.Errorf("%s is in profile %s now, but its logins couldn't be written (%w); do this again, or let the box sleep and wake", b.ID, to, err)
		}
	}
	res := api.BoxProfileResult{Box: b.ID, Profile: to, Asleep: b.State.Sleeping(), Restart: []api.Thread{}}
	for _, t := range b.Threads {
		// An archived box boots afresh, so its agents start again anyway.
		if t.Agent != "" && t.State != api.ThreadExited && b.State != api.BoxArchived {
			res.Restart = append(res.Restart, t)
		}
	}
	return res, nil
}

// moveGrants puts a box's grants in profile, keeping which logins they are.
func (s *Server) moveGrants(box, profile string) (from, to string, err error) {
	s.keysMu.Lock()
	defer s.keysMu.Unlock()
	creds, err := s.store.boxCredentials(box)
	if err != nil {
		return "", "", err
	}
	if from = keys.GrantProfile(creds); from == "" {
		return "", "", rpc.Errorf(rpc.Conflict, "%s was made without logins, so it has no credential profile to change", box)
	}
	if to = strings.TrimSpace(profile); to == "" {
		return "", "", rpc.Errorf(rpc.Invalid, "profile is required")
	}
	if to, err = s.resolveProfile(to); err != nil || from == to {
		return from, to, err
	}
	if creds, err = qualifyGrants(unqualifiedGrants(creds), to); err != nil {
		return "", "", err
	}
	return from, to, s.store.switchBoxCredentials(box, creds)
}

// addGrant grants a box one more login, of the profile it's in, unless ctx's
// token may not grant it.
func (s *Server) addGrant(ctx context.Context, box, login string) error {
	if s.isolatedBox(box) {
		return rpc.Errorf(rpc.Forbidden, "%s is in an isolated environment, which takes no logins", box)
	}
	s.keysMu.Lock()
	defer s.keysMu.Unlock()
	creds, err := s.store.boxCredentials(box)
	if err != nil {
		return err
	}
	prof, _ := splitProfLogin(login)
	if err := s.allowGrant(ctx, prof); err != nil {
		return err
	}
	if now := keys.GrantProfile(creds); now != "" && now != prof {
		return rpc.Errorf(rpc.Conflict, "%s changed credential profile meanwhile; try again", box)
	}
	return s.store.setBoxCredentials(box, append(creds, login))
}

// dropOtherLogins removes the agent logins Hutch wrote into a box that creds
// don't give it: another credential profile's, from before a move or fork,
// or an inactive sign-in. An agent would take itself for signed in and
// fail, since the keys proxy won't swap their placeholders. Those placeholders
// are how they're found, so it holds for a disk older than the box's grants (a
// save), and a login made by hand in the box stays. What's left of a login
// without its tokens goes too: Claude Code empties them when they're refused.
// GitHub's login isn't a profile's: writeGitHub replaces it.
func (s *Server) dropOtherLogins(ctx context.Context, w *workerConn, box string, creds []string) error {
	set := s.adapters()
	var of []*agents.Adapter
	var srcs []agents.Source
	argv := []string{"sh", "-c", `for p; do
  case "$p" in "~/"*) p="$HOME/${p#"~/"}";; esac
  if [ -f "$p" ]; then cat "$p"; fi
  printf '\0'
done`, "sh"}
	for _, a := range set.Sorted() {
		for _, src := range a.Credentials {
			if len(src.Secrets) > 0 {
				of, srcs, argv = append(of, a), append(srcs, src), append(argv, src.File)
			}
		}
	}
	var cur bytes.Buffer
	if err := s.run(ctx, w, box, api.ExecParams{Argv: argv}, &cur, io.Discard); err != nil {
		return fmt.Errorf("read the box's logins: %w", err)
	}
	stale := agents.Set{}
	for i, data := range bytes.Split(cur.Bytes(), []byte{0}) {
		if i == len(srcs) {
			break
		}
		var ours []string
		profile := keys.GrantProfile(creds)
		if login := profLogin(profile, of[i].Name); granted(creds, login) {
			s.keysMu.Lock()
			inUse, err := s.signInInUse(profile, set, of[i])
			secrets, secretErr := s.loginSecrets(profile, of[i].Name)
			s.keysMu.Unlock()
			if err != nil {
				return err
			}
			if secretErr != nil {
				return secretErr
			}
			if !inUse {
				secrets = nil
			}
			for _, sec := range secrets {
				ours = append(ours, sec.Placeholders...)
			}
		}
		found := keys.Find(srcs[i].File, data, srcs[i].Secrets)
		if len(found) == 0 && len(srcs[i].Keys) > 0 {
			if left, err := agents.JSONKeys(data, srcs[i].Keys); err == nil && left != nil {
				stale[of[i].Name] = of[i]
			}
		}
		for v := range found {
			if keys.IsPlaceholder(v) && !slices.Contains(ours, v) {
				stale[of[i].Name] = of[i]
			}
		}
	}
	if len(stale) == 0 {
		return nil
	}
	whole, shared := loginSources(stale)
	// The files with placeholders go last, for another try to find them if this
	// one fails part way.
	slices.SortStableFunc(shared, func(a, b agents.Source) int { return cmp.Compare(len(a.Secrets), len(b.Secrets)) })
	for _, src := range shared {
		var cur bytes.Buffer
		if err := s.run(ctx, w, box, api.ExecParams{Argv: []string{"sh", "-c",
			`p="$HOME/${1#"~/"}"; if [ -f "$p" ]; then cat "$p"; fi`, "sh", src.File}}, &cur, io.Discard); err != nil {
			return fmt.Errorf("read %s: %w", src.File, err)
		}
		data, changed := withoutKeys(cur.Bytes(), src.Keys)
		if !changed {
			continue
		}
		if err := rpc.Call(ctx, w.sess, api.BoxFiles, api.FilesParams{ID: box, Files: guestproto.Files{Files: []guestproto.File{
			{Path: src.File, Mode: 0o600, Data: data}}}}, nil); err != nil {
			return fmt.Errorf("remove the login in %s: %w", src.File, err)
		}
	}
	if len(whole) == 0 {
		return nil
	}
	if err := s.run(ctx, w, box, api.ExecParams{Argv: append([]string{"sh", "-c", `for p; do
  case "$p" in "~/"*) p="$HOME/${p#"~/"}";; esac
  rm -f -- "$p"
done`, "sh"}, whole...)}, io.Discard, io.Discard); err != nil {
		return fmt.Errorf("remove another profile's logins: %w", err)
	}
	return nil
}

// profileIDEnv is the line of a box's environment that tells processes started
// in its profile from ones of a profile it left. A renamed profile keeps its ID.
func (s *Server) profileIDEnv(creds []string) string {
	id := int64(0)
	if c, err := s.profileCatalog(); err == nil {
		if i := c.find(keys.GrantProfile(creds)); i >= 0 {
			id = c.Profiles[i].Created.UnixNano()
		}
	}
	return fmt.Sprintf("HUTCH_PROFILE_ID=%d", id)
}

// stopServersScript stops the background servers that Codex's and OpenCode's
// terminals share when they were started with another profile or Codex login
// method. They outlive the terminals and hold their login in memory. One from before boxes had the
// variable is left, unless it has a key's placeholder the box no longer gets.
const stopServersScript = `env=/etc/hutch/env
[ -f "$env" ] || exit 0
for d in /proc/[0-9]*; do
  set -- $(tr '\0' ' ' 2>/dev/null <"$d/cmdline")
  case "${1##*/} $2" in "codex app-server"|"opencode serve") ;; *) continue;; esac
  had=$(tr '\0' '\n' 2>/dev/null <"$d/environ" | grep -E '^HUTCH_PROFILE_ID=|_API_KEY=.*hutch') || continue
  id=$(echo "$had" | grep '^HUTCH_PROFILE_ID=') || id=$had
  stale=
  if [ "${1##*/} $2" = "codex app-server" ]; then
    old=$(tr '\0' '\n' 2>/dev/null <"$d/environ" | grep '^HUTCH_CODEX_AUTH=')
    want=$(grep '^HUTCH_CODEX_AUTH=' "$env")
    # Before this marker, Codex's key was identifiable by its placeholder.
    if [ -z "$old" ] && [ -n "$want" ]; then
      case "$had" in *OPENAI_API_KEY=*) old=HUTCH_CODEX_AUTH=auth/primary;; *) old=HUTCH_CODEX_AUTH=login/primary;; esac
    fi
    [ "$old" = "$want" ] || stale=1
  fi
  for v in $id; do grep -qxF -- "$v" "$env" || stale=1; done
  [ -n "$stale" ] || continue
  kill "${d#/proc/}"
  # Gone before the agent starts, which would connect to it.
  n=0
  while grep -q . "$d/cmdline"; do
    n=$((n+1)); [ $n -lt 50 ] || { kill -9 "${d#/proc/}"; break; }
    sleep 0.1
  done
done 2>/dev/null
:`

// readyAgent readies a box's login for an agent about to start there. A failure
// is logged and the agent starts anyway, and says itself what's wrong.
func (s *Server) readyAgent(ctx context.Context, w *workerConn, box, agent string) {
	// After the old servers stop, which would take the listing with them.
	defer s.recordSignInModels(w, box, agent)
	if agent != "codex" && agent != "opencode" {
		return
	}
	if err := s.run(ctx, w, box, api.ExecParams{Argv: []string{"sh", "-c", stopServersScript}}, io.Discard, io.Discard); err != nil {
		log.Printf("credentials: stop %s's old servers in %s: %v", agent, box, err)
	}
	if agent == "opencode" {
		s.importOpenCodeLogin(ctx, w, box)
	}
}

// loginSources splits the adapters' login files into those that hold only a
// login, and the JSON files whose named keys do, next to other settings.
func loginSources(set agents.Set) (whole []string, shared []agents.Source) {
	for _, a := range set.Sorted() {
		for _, src := range a.Credentials {
			if len(src.Keys) == 0 {
				whole = append(whole, src.File)
			} else if strings.HasPrefix(src.File, "~/") && strings.HasSuffix(src.File, ".json") {
				shared = append(shared, src)
			}
		}
	}
	return whole, shared
}

// withoutKeys is a JSON object without some top-level keys, and whether it had any.
func withoutKeys(data []byte, names []string) ([]byte, bool) {
	var doc map[string]json.RawMessage
	if json.Unmarshal(data, &doc) != nil {
		return nil, false
	}
	n := len(doc)
	for _, k := range names {
		delete(doc, k)
	}
	if len(doc) == n {
		return nil, false
	}
	out, err := json.MarshalIndent(doc, "", "  ")
	return out, err == nil
}
