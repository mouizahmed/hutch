package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/userlayer"
)

// The web console's user layer editor. Files are edited one at a time, and
// MCP and gateway secrets are split out of them here exactly as hutch user
// sync splits them on the user's computer, so boxes only get placeholders.
// Sealed values never leave hutchd: views name the sealed fields only.

const maxEditedFileBytes = 1 << 20

// userInputError is an edit refused before anything is stored.
type userInputError struct{ error }

func userInputErrorf(format string, a ...any) error {
	return userInputError{fmt.Errorf(format, a...)}
}

func writeUserErr(w http.ResponseWriter, err error) {
	switch {
	case errors.As(err, new(userInputError)):
		writeJSONError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, errLayerChanged):
		writeJSONError(w, http.StatusConflict, "the user layer changed since this page loaded; reload and try again")
	default:
		writeErr(w, err)
	}
}

type userFileView struct {
	Path   string `json:"path"`
	Size   int    `json:"size"`
	Kind   string `json:"kind"` // file, mcp, or gateway
	Binary bool   `json:"binary,omitempty"`
}

type mcpServerView struct {
	Name   string         `json:"name"`
	Config map[string]any `json:"config"`
	// Sealed names the secret fields hutchd holds for it; their values stay there.
	Sealed []string `json:"sealed,omitempty"`
}

type userMCPView struct {
	File         string           `json:"file"`
	Key          string           `json:"key"`
	SecretFields []string         `json:"secret_fields"`
	Fields       agents.MCPFields `json:"fields"`
	Servers      []mcpServerView  `json:"servers"`
}

type userAdapterView struct {
	Name    string         `json:"name"`
	Agent   bool           `json:"agent"`
	Sources []string       `json:"sources"`
	Files   []userFileView `json:"files"`
	MCP     *userMCPView   `json:"mcp,omitempty"`
}

type userView struct {
	Version   int64             `json:"version"`
	GitName   string            `json:"git_name"`
	GitEmail  string            `json:"git_email"`
	UserSetup string            `json:"user_setup"`
	Adapters  []userAdapterView `json:"adapters"`
	// Custom adapter files from ~/.config/hutch/agents, by file name.
	CustomAdapters []string `json:"custom_adapters,omitempty"`
}

// layerSecrets reads every adapter's sealed MCP and gateway files.
func (s *Server) layerSecrets() (mcp, gateway map[string][]guestproto.File, err error) {
	parts, err := s.store.layerParts(credentialsPrefix)
	if err != nil {
		return nil, nil, err
	}
	mcp, gateway = map[string][]guestproto.File{}, map[string][]guestproto.File{}
	for name, p := range parts {
		part := strings.TrimPrefix(name, credentialsPrefix)
		var files []guestproto.File
		if a, ok := strings.CutSuffix(part, "/mcp"); ok {
			if err := json.Unmarshal(p.content, &files); err != nil {
				return nil, nil, fmt.Errorf("%s: %w", name, err)
			}
			mcp[a] = files
		} else if a, ok := strings.CutSuffix(part, "/gateway"); ok {
			if err := json.Unmarshal(p.content, &files); err != nil {
				return nil, nil, fmt.Errorf("%s: %w", name, err)
			}
			gateway[a] = files
		}
	}
	return mcp, gateway, nil
}

func fileAt(files []guestproto.File, p string) int {
	for i, f := range files {
		if f.Path == p {
			return i
		}
	}
	return -1
}

// sourceFor finds the adapter config source a path belongs to: the file
// itself, or a file under one of its directories.
func sourceFor(a *agents.Adapter, p string) (agents.Source, bool) {
	if !strings.HasPrefix(p, "~/") || strings.HasSuffix(p, "/") || path.Clean(p) != p || strings.Contains(p, "/../") {
		return agents.Source{}, false
	}
	for _, src := range a.Config {
		if src.File == p {
			return src, true
		}
		if strings.HasSuffix(src.File, "/") && strings.HasPrefix(p, src.File) {
			return agents.Source{File: p}, true
		}
	}
	return agents.Source{}, false
}

func fileKind(a *agents.Adapter, src agents.Source) string {
	switch {
	case a.MCP != nil && a.MCP.Matches(src.File):
		return "mcp"
	case len(src.Gateway) > 0:
		return "gateway"
	}
	return "file"
}

// sealedFields names which of fields hold a value in doc.
func sealedFields(doc map[string]any, fields []string) []string {
	var out []string
	for _, f := range fields {
		if _, ok := agents.MCPField(doc, f); ok {
			out = append(out, f)
		}
	}
	return out
}

// mcpConfigFile selects a file for the single-file MCP editor. The ordinary
// file editor still exposes every synced config file.
func mcpConfigFile(mcp *agents.MCP, files []guestproto.File) string {
	if fileAt(files, mcp.File) < 0 {
		for _, path := range mcp.AlternateFiles {
			if fileAt(files, path) >= 0 {
				return path
			}
		}
	}
	return mcp.File
}

func mcpServerMap(f guestproto.File, key string) map[string]any {
	doc, err := userlayer.DecodeConfig(f)
	if err != nil || doc == nil {
		return nil
	}
	collection, _ := agents.MCPField(doc, agents.MCPServerKey(doc, key))
	servers, _ := collection.(map[string]any)
	return servers
}

func (s *Server) httpUserGet(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	l, v, err := s.userLayer()
	if err != nil {
		writeErr(w, err)
		return
	}
	set, err := agents.Load(l.Adapters)
	if err != nil {
		writeErr(w, err)
		return
	}
	mcpSec, _, err := s.layerSecrets()
	if err != nil {
		writeErr(w, err)
		return
	}
	out := userView{Version: v, GitName: l.GitName, GitEmail: l.GitEmail, UserSetup: l.UserSetup, Adapters: []userAdapterView{}}
	for name := range l.Adapters {
		out.CustomAdapters = append(out.CustomAdapters, name)
	}
	for _, a := range set.Sorted() {
		av := userAdapterView{Name: a.Name, Agent: a.Agent(), Sources: []string{}, Files: []userFileView{}}
		for _, src := range a.Config {
			av.Sources = append(av.Sources, src.File)
		}
		for _, f := range l.Files[a.Name] {
			src, _ := sourceFor(a, f.Path)
			av.Files = append(av.Files, userFileView{Path: f.Path, Size: len(f.Data), Kind: fileKind(a, src), Binary: !utf8.Valid(f.Data)})
		}
		if a.MCP != nil {
			path := mcpConfigFile(a.MCP, l.Files[a.Name])
			mv := &userMCPView{File: path, Key: a.MCP.Key, Fields: a.MCP.Fields, SecretFields: a.MCP.SecretFields(), Servers: []mcpServerView{}}
			var sealed map[string]any
			if files := mcpSec[a.Name]; len(files) > 0 {
				if i := fileAt(files, path); i >= 0 {
					sealed = mcpServerMap(files[i], a.MCP.Key)
				}
			}
			if i := fileAt(l.Files[a.Name], path); i >= 0 {
				for name, cfg := range mcpServerMap(l.Files[a.Name][i], a.MCP.Key) {
					sv := mcpServerView{Name: name}
					sv.Config, _ = cfg.(map[string]any)
					if sec, ok := sealed[name].(map[string]any); ok {
						sv.Sealed = sealedFields(sec, a.MCP.SecretFields())
					}
					mv.Servers = append(mv.Servers, sv)
				}
			}
			sortServers(mv.Servers)
			av.MCP = mv
		}
		out.Adapters = append(out.Adapters, av)
	}
	writeJSON(w, http.StatusOK, out)
}

func sortServers(v []mcpServerView) {
	for i := 1; i < len(v); i++ {
		for j := i; j > 0 && v[j].Name < v[j-1].Name; j-- {
			v[j], v[j-1] = v[j-1], v[j]
		}
	}
}

type userFileHTTPResponse struct {
	Path    string   `json:"path"`
	Kind    string   `json:"kind"`
	Content string   `json:"content"`
	Sealed  []string `json:"sealed,omitempty"`
}

// httpUserFile returns one config file's text. Sealed values aren't in it;
// sealed names the fields hutchd holds for a gateway file.
func (s *Server) httpUserFile(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	q := r.URL.Query()
	l, _, err := s.userLayer()
	if err != nil {
		writeErr(w, err)
		return
	}
	set, err := agents.Load(l.Adapters)
	if err != nil {
		writeErr(w, err)
		return
	}
	a := set[q.Get("adapter")]
	if a == nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("no adapter %q", q.Get("adapter")))
		return
	}
	i := fileAt(l.Files[a.Name], q.Get("path"))
	if i < 0 {
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("%s has no %s in the user layer", a.Name, q.Get("path")))
		return
	}
	f := l.Files[a.Name][i]
	if !utf8.Valid(f.Data) {
		writeJSONError(w, http.StatusUnsupportedMediaType, "not a text file")
		return
	}
	src, _ := sourceFor(a, f.Path)
	res := userFileHTTPResponse{Path: f.Path, Kind: fileKind(a, src), Content: string(f.Data)}
	if len(src.Gateway) > 0 {
		if _, gw, err := s.layerSecrets(); err == nil {
			if j := fileAt(gw[a.Name], f.Path); j >= 0 {
				if doc, err := userlayer.DecodeConfig(gw[a.Name][j]); err == nil {
					res.Sealed = sealedFields(doc, src.Gateway)
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, res)
}

// putLayerFile replaces (data non-nil) or removes one config file of an
// adapter, splitting secrets out as hutch user sync does. Sealed values the
// editor never shows are kept: an MCP server keeps its secrets unless the edit
// gives it new ones, and a gateway file keeps its sealed fields unless the edit
// sets them again. It returns the new version and what was left out.
func (s *Server) putLayerFile(ctx context.Context, base int64, adapter, p string, data []byte) (int64, []string, error) {
	l, v, err := s.userLayer()
	if err != nil {
		return 0, nil, err
	}
	if base != v {
		return 0, nil, errLayerChanged
	}
	set, err := agents.Load(l.Adapters)
	if err != nil {
		return 0, nil, err
	}
	a := set[adapter]
	if a == nil {
		return 0, nil, userInputErrorf("no adapter %q", adapter)
	}
	src, ok := sourceFor(a, p)
	if !ok {
		return 0, nil, userInputErrorf("%s isn't among %s's config files", p, a.Name)
	}
	mcpSec, gwSec, err := s.layerSecrets()
	if err != nil {
		return 0, nil, err
	}
	if l.Files == nil {
		l.Files = map[string][]guestproto.File{}
	}
	files := append([]guestproto.File(nil), l.Files[a.Name]...)
	i := fileAt(files, p)
	isMCP := a.MCP != nil && a.MCP.Matches(p)
	var notes []string

	if data == nil {
		if i < 0 {
			return 0, nil, userInputErrorf("%s has no %s in the user layer", a.Name, p)
		}
		files = append(files[:i], files[i+1:]...)
		if j := fileAt(mcpSec[a.Name], p); j >= 0 {
			mcpSec[a.Name] = append(mcpSec[a.Name][:j], mcpSec[a.Name][j+1:]...)
		}
		if j := fileAt(gwSec[a.Name], p); j >= 0 {
			gwSec[a.Name] = append(gwSec[a.Name][:j], gwSec[a.Name][j+1:]...)
		}
	} else {
		if len(data) > maxEditedFileBytes {
			return 0, nil, userInputErrorf("%s is over %d KB", p, maxEditedFileBytes>>10)
		}
		if !utf8.Valid(data) {
			return 0, nil, userInputErrorf("%s isn't text", p)
		}
		f := guestproto.File{Path: p, Mode: 0o644, Data: data}
		if i >= 0 {
			f.Mode = files[i].Mode
		}
		if len(src.Keys) > 0 {
			subset, err := agents.JSONKeys(data, src.Keys)
			if err != nil {
				return 0, nil, userInputErrorf("%s: %v", p, err)
			}
			if subset == nil {
				subset = []byte("{}")
			}
			f.Data, f.Merge = subset, true
		}
		if strings.HasSuffix(p, ".json") || strings.HasSuffix(p, ".toml") || isMCP || len(src.Gateway) > 0 {
			if _, err := userlayer.DecodeConfig(f); err != nil {
				return 0, nil, userInputErrorf("%s: %v", p, err)
			}
		}
		if len(src.Gateway) > 0 {
			var note string
			if f, note, err = userlayer.DropLocalGateway(f, src.Gateway); err != nil {
				return 0, nil, userInputErrorf("%s: %v", p, err)
			}
			if note != "" {
				notes = append(notes, note)
			}
			if f, note, err = userlayer.DropEnvSecrets(f, src.Gateway); err != nil {
				return 0, nil, userInputErrorf("%s: %v", p, err)
			}
			if note != "" {
				notes = append(notes, note)
			}
			var secret *guestproto.File
			if f, secret, note, err = userlayer.SplitGatewaySecrets(f, src.Gateway); err != nil {
				return 0, nil, userInputErrorf("%s: %v", p, err)
			}
			if note != "" {
				notes = append(notes, note)
			}
			if secret != nil {
				if j := fileAt(gwSec[a.Name], p); j >= 0 {
					gwSec[a.Name][j] = *secret
				} else {
					gwSec[a.Name] = append(gwSec[a.Name], *secret)
				}
			}
		}
		if isMCP {
			var secret *guestproto.File
			if f, secret, err = userlayer.SplitMCPSecrets(f, a.MCP.Key, a.MCP.SecretFields()); err != nil {
				return 0, nil, userInputErrorf("%s: %v", p, err)
			}
			merged, err := mergeMCPSecrets(a, f, secret, mcpSec[a.Name])
			if err != nil {
				return 0, nil, err
			}
			if j := fileAt(mcpSec[a.Name], p); j >= 0 {
				mcpSec[a.Name] = append(mcpSec[a.Name][:j], mcpSec[a.Name][j+1:]...)
			}
			if merged != nil {
				mcpSec[a.Name] = append(mcpSec[a.Name], *merged)
			}
		}
		if i >= 0 {
			files[i] = f
		} else {
			files = append(files, f)
		}
	}
	if len(mcpSec[a.Name]) == 0 {
		delete(mcpSec, a.Name)
	}
	if len(gwSec[a.Name]) == 0 {
		delete(gwSec, a.Name)
	}
	l.Files[a.Name] = files
	st, err := s.putUserLayer(ctx, api.UserPutConfigParams{BaseVersion: v, Layer: l, Secrets: mcpSec, GatewaySecrets: gwSec})
	if err != nil {
		return 0, nil, err
	}
	return st.Version, notes, nil
}

// mergeMCPSecrets is the sealed MCP file after an edit: a server the edit gave
// secrets takes them, one it didn't keeps what it had, and a removed server's
// go with it.
func mergeMCPSecrets(a *agents.Adapter, layerFile guestproto.File, fresh *guestproto.File, old []guestproto.File) (*guestproto.File, error) {
	present := mcpServerMap(layerFile, a.MCP.Key)
	var oldServers, newServers map[string]any
	if i := fileAt(old, layerFile.Path); i >= 0 {
		oldServers = mcpServerMap(old[i], a.MCP.Key)
	}
	if fresh != nil {
		newServers = mcpServerMap(*fresh, a.MCP.Key)
	}
	out := map[string]any{}
	for name := range present {
		if v, ok := newServers[name]; ok {
			out[name] = v
		} else if v, ok := oldServers[name]; ok {
			out[name] = v
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	doc, err := userlayer.DecodeConfig(layerFile)
	if err != nil {
		return nil, err
	}
	sealed := map[string]any{}
	agents.SetMCPField(sealed, agents.MCPServerKey(doc, a.MCP.Key), out)
	data, err := userlayer.EncodeConfig(layerFile.Path, sealed)
	if err != nil {
		return nil, err
	}
	return &guestproto.File{Path: layerFile.Path, Mode: 0o600, Data: data, Merge: true}, nil
}

type userFilePutHTTPRequest struct {
	BaseVersion int64   `json:"base_version"`
	Adapter     string  `json:"adapter"`
	Path        string  `json:"path"`
	Content     *string `json:"content"`
}

type userFileSavedHTTPResponse struct {
	Version int64    `json:"version"`
	Notes   []string `json:"notes"`
}

// userVersionHTTPResponse answers a change to the user layer with its new version.
type userVersionHTTPResponse struct {
	Version int64 `json:"version"`
}

func (s *Server) httpUserPutFile(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	body, err := decodeBody[userFilePutHTTPRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.Content == nil {
		writeJSONError(w, http.StatusBadRequest, "content is required")
		return
	}
	v, notes, err := s.putLayerFile(r.Context(), body.BaseVersion, body.Adapter, body.Path, []byte(*body.Content))
	if err != nil {
		writeUserErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, userFileSavedHTTPResponse{Version: v, Notes: notes})
}

func (s *Server) httpUserDeleteFile(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	q := r.URL.Query()
	base, err := strconv.ParseInt(q.Get("base_version"), 10, 64)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "base_version is required")
		return
	}
	v, _, err := s.putLayerFile(r.Context(), base, q.Get("adapter"), q.Get("path"), nil)
	if err != nil {
		writeUserErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, userVersionHTTPResponse{Version: v})
}

var mcpNameRE = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,63}$`)

// putMCPServer sets (server non-nil) or removes one MCP server in the
// adapter's MCP file, then stores the file through putLayerFile.
func (s *Server) putMCPServer(ctx context.Context, base int64, adapter, name string, server map[string]any) (int64, error) {
	if !mcpNameRE.MatchString(name) {
		return 0, userInputErrorf("invalid MCP server name %q", name)
	}
	l, _, err := s.userLayer()
	if err != nil {
		return 0, err
	}
	set, err := agents.Load(l.Adapters)
	if err != nil {
		return 0, err
	}
	a := set[adapter]
	if a == nil || a.MCP == nil {
		return 0, userInputErrorf("%q has no MCP servers", adapter)
	}
	path := mcpConfigFile(a.MCP, l.Files[a.Name])
	f := guestproto.File{Path: path}
	if i := fileAt(l.Files[a.Name], path); i >= 0 {
		f = l.Files[a.Name][i]
	}
	doc := map[string]any{}
	if len(f.Data) > 0 {
		if doc, err = userlayer.DecodeConfig(f); err != nil {
			return 0, err
		}
	}
	key := agents.MCPServerKey(doc, a.MCP.Key)
	collection, exists := agents.MCPField(doc, key)
	if !exists && key == "mcp" {
		key = "mcp.servers"
	}
	servers, _ := collection.(map[string]any)
	if servers == nil {
		servers = map[string]any{}
	}
	if server == nil {
		if _, ok := servers[name]; !ok {
			return 0, userInputErrorf("%s has no MCP server %q", a.Name, name)
		}
		delete(servers, name)
	} else {
		servers[name] = server
	}
	agents.SetMCPField(doc, key, servers)
	data, err := userlayer.EncodeConfig(path, doc)
	if err != nil {
		return 0, err
	}
	v, _, err := s.putLayerFile(ctx, base, a.Name, path, data)
	return v, err
}

type userMCPPutHTTPRequest struct {
	BaseVersion int64          `json:"base_version"`
	Adapter     string         `json:"adapter"`
	Name        string         `json:"name"`
	Server      map[string]any `json:"server"`
}

func (s *Server) httpUserPutMCP(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	body, err := decodeBody[userMCPPutHTTPRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.Server == nil {
		writeJSONError(w, http.StatusBadRequest, "server is required")
		return
	}
	v, err := s.putMCPServer(r.Context(), body.BaseVersion, body.Adapter, body.Name, body.Server)
	if err != nil {
		writeUserErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, userVersionHTTPResponse{Version: v})
}

func (s *Server) httpUserDeleteMCP(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	q := r.URL.Query()
	base, err := strconv.ParseInt(q.Get("base_version"), 10, 64)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "base_version is required")
		return
	}
	v, err := s.putMCPServer(r.Context(), base, q.Get("adapter"), q.Get("name"), nil)
	if err != nil {
		writeUserErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, userVersionHTTPResponse{Version: v})
}

type userIdentityPutHTTPRequest struct {
	BaseVersion int64  `json:"base_version"`
	GitName     string `json:"git_name"`
	GitEmail    string `json:"git_email"`
	UserSetup   string `json:"user_setup"`
}

// httpUserPutIdentity sets the git identity and user-setup.sh every box gets.
func (s *Server) httpUserPutIdentity(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	body, err := decodeBody[userIdentityPutHTTPRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.ContainsAny(body.GitName+body.GitEmail, "\r\n\x00") || len(body.GitName) > 200 || len(body.GitEmail) > 200 {
		writeJSONError(w, http.StatusBadRequest, "git name and email must be one short line each")
		return
	}
	if len(body.UserSetup) > maxEditedFileBytes || !utf8.ValidString(body.UserSetup) {
		writeJSONError(w, http.StatusBadRequest, "user-setup.sh must be text under 1 MB")
		return
	}
	l, v, err := s.userLayer()
	if err != nil {
		writeErr(w, err)
		return
	}
	if body.BaseVersion != v {
		writeUserErr(w, errLayerChanged)
		return
	}
	l.GitName, l.GitEmail, l.UserSetup = strings.TrimSpace(body.GitName), strings.TrimSpace(body.GitEmail), body.UserSetup
	st, err := s.putUserLayer(r.Context(), api.UserPutConfigParams{BaseVersion: v, Layer: l, KeepSecrets: true})
	if err != nil {
		writeUserErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, userVersionHTTPResponse{Version: st.Version})
}
