package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/userlayer"
)

// Read-only /v1 inspector for the synced user layer. Writes happen from the
// workstation via `hutch user sync` (user.put_config RPC). Sealed MCP and
// gateway values never leave hutchd: views name the sealed fields only.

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
	Name         string         `json:"name"`
	DisplayName  string         `json:"display_name,omitempty"`
	DisplayOrder int            `json:"display_order,omitempty"`
	Agent        bool           `json:"agent"`
	Sources      []string       `json:"sources"`
	Files        []userFileView `json:"files"`
	MCP          *userMCPView   `json:"mcp,omitempty"`
}

type userView struct {
	Version   int64             `json:"version"`
	GitName   string            `json:"git_name"`
	GitEmail  string            `json:"git_email"`
	UserSetup string            `json:"user_setup"`
	Adapters  []userAdapterView `json:"adapters"`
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
func sourceFor(a *agents.Adapter, p string) agents.Source {
	if !strings.HasPrefix(p, "~/") || strings.HasSuffix(p, "/") || path.Clean(p) != p || strings.Contains(p, "/../") {
		return agents.Source{}
	}
	for _, src := range a.Config {
		if src.File == p {
			return src
		}
		if strings.HasSuffix(src.File, "/") && strings.HasPrefix(p, src.File) {
			return agents.Source{File: p}
		}
	}
	return agents.Source{}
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

// mcpConfigFile selects the synced MCP config file to summarize for an adapter.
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
	set := agents.Builtin()
	mcpSec, _, err := s.layerSecrets()
	if err != nil {
		writeErr(w, err)
		return
	}
	out := userView{Version: v, GitName: l.GitName, GitEmail: l.GitEmail, UserSetup: l.UserSetup, Adapters: []userAdapterView{}}
	for _, a := range set.Sorted() {
		av := userAdapterView{Name: a.Name, DisplayName: a.DisplayName, DisplayOrder: a.DisplayOrder, Agent: a.Agent(), Sources: []string{}, Files: []userFileView{}}
		for _, src := range a.Config {
			av.Sources = append(av.Sources, src.File)
		}
		for _, f := range l.Files[a.Name] {
			src := sourceFor(a, f.Path)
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
	a := agents.Builtin()[q.Get("adapter")]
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
	src := sourceFor(a, f.Path)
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
