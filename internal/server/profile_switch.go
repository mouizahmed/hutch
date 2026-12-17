package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// dropSourceProfile removes what a fork's source got from another credential
// profile, before the fork's own user layer is written: its login files, whose
// placeholders the keys proxy won't swap for this box, and its Git identity.
// Left there, an agent or gh would take itself for signed in and fail, and
// commits could be by the other profile's author. Nothing is removed when both
// take the same profile, so a login made by hand in a box stays in its forks.
func (s *Server) dropSourceProfile(ctx context.Context, w *workerConn, box, source string, creds []string) error {
	had, err := s.store.boxCredentials(source)
	if err != nil {
		return err
	}
	// The source's profile as stored: it may have been deleted since.
	from := keys.GrantProfile(had)
	if from == "" || from == keys.GrantProfile(creds) {
		return nil
	}
	set, err := s.adapters()
	if err != nil {
		return err
	}
	whole, shared := loginSources(set)
	if err := s.run(ctx, w, box, api.ExecParams{Argv: append([]string{"sh", "-c", `for p; do
  case "$p" in "~/"*) p="$HOME/${p#"~/"}";; esac
  rm -f -- "$p"
done
git config --global --unset-all user.name
git config --global --unset-all user.email
exit 0`, "sh"}, whole...)}, io.Discard, io.Discard); err != nil {
		return fmt.Errorf("remove the logins of profile %s: %w", from, err)
	}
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
	return nil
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
