// Package userlayer holds the user layer's config handling shared by
// hutch user sync and hutchd's editor: splitting MCP and gateway secrets out
// of agent config files so boxes only ever get placeholders.
package userlayer

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
)

// SplitMCPSecrets moves the secret fields of MCP servers under key out of a config
// file, into a separate file merged into the same path from the credentials part.
func SplitMCPSecrets(f guestproto.File, key string, fields []string) (guestproto.File, *guestproto.File, error) {
	doc, err := DecodeConfig(f)
	if err != nil {
		return f, nil, err
	}
	servers, _ := doc[key].(map[string]any)
	envs := map[string]any{}
	for name, s := range servers {
		sm, ok := s.(map[string]any)
		if !ok {
			continue
		}
		secret := map[string]any{}
		for _, k := range fields {
			if value, ok := agents.TakeMCPField(sm, k); ok {
				agents.SetMCPField(secret, k, value)
			}
		}
		if len(secret) > 0 {
			envs[name] = secret
		}
	}
	if len(envs) == 0 {
		return f, nil, nil
	}
	if f.Data, err = EncodeConfig(f.Path, doc); err != nil {
		return f, nil, err
	}
	data, err := EncodeConfig(f.Path, map[string]any{key: envs})
	if err != nil {
		return f, nil, err
	}
	return f, &guestproto.File{Path: f.Path, Mode: 0o600, Data: data, Merge: true}, nil
}

func DecodeConfig(f guestproto.File) (map[string]any, error) {
	var doc map[string]any
	if strings.HasSuffix(f.Path, ".toml") {
		_, err := toml.Decode(string(f.Data), &doc)
		return doc, err
	}
	return doc, json.Unmarshal(f.Data, &doc)
}

func EncodeConfig(path string, v any) ([]byte, error) {
	if strings.HasSuffix(path, ".toml") {
		var b bytes.Buffer
		err := toml.NewEncoder(&b).Encode(v)
		return b.Bytes(), err
	}
	return json.MarshalIndent(v, "", "  ")
}

// DropLocalGateway leaves a config file's gateway fields out when one of them is
// a URL on this computer's loopback, which a box can't reach; it says what it left out.
func DropLocalGateway(f guestproto.File, fields []string) (guestproto.File, string, error) {
	doc, err := DecodeConfig(f)
	if err != nil {
		return f, "", err
	}
	local := ""
	for _, field := range fields {
		v, _ := agents.MCPField(doc, field)
		s, _ := v.(string)
		if u, err := url.Parse(s); err == nil && u.Host != "" && LoopbackHost(u.Hostname()) {
			local = fmt.Sprintf("%s points at %s on this computer", field, u.Host)
			break
		}
	}
	if local == "" {
		return f, "", nil
	}
	var left []string
	for _, field := range fields {
		if _, ok := agents.TakeMCPField(doc, field); ok {
			left = append(left, field)
		}
		if parent, _, ok := strings.Cut(field, "."); ok {
			if m, isMap := doc[parent].(map[string]any); isMap && len(m) == 0 {
				delete(doc, parent)
			}
		}
	}
	if f.Data, err = EncodeConfig(f.Path, doc); err != nil {
		return f, "", err
	}
	return f, fmt.Sprintf("%s: %s, so boxes leave out %s and use their own login", f.Path, local, strings.Join(left, ", ")), nil
}

// SplitGatewaySecrets removes secret-looking remote gateway fields (such as
// ANTHROPIC_AUTH_TOKEN, ANTHROPIC_API_KEY, and secret custom headers) from a
// synced config file into a separate sealed merge file so real gateway keys
// never enter boxes. Plain http:// remote gateways are dropped outright because
// the HTTPS keys proxy cannot protect credentials sent over unencrypted HTTP.
func SplitGatewaySecrets(f guestproto.File, fields []string) (guestproto.File, *guestproto.File, string, error) {
	doc, err := DecodeConfig(f)
	if err != nil {
		return f, nil, "", err
	}
	for _, field := range fields {
		v, _ := agents.MCPField(doc, field)
		s, _ := v.(string)
		if u, err := url.Parse(s); err == nil && u.Scheme == "http" && u.Host != "" && !LoopbackHost(u.Hostname()) {
			var left []string
			for _, gf := range fields {
				if _, ok := agents.TakeMCPField(doc, gf); ok {
					left = append(left, gf)
				}
				if parent, _, ok := strings.Cut(gf, "."); ok {
					if m, isMap := doc[parent].(map[string]any); isMap && len(m) == 0 {
						delete(doc, parent)
					}
				}
			}
			if f.Data, err = EncodeConfig(f.Path, doc); err != nil {
				return f, nil, "", err
			}
			return f, nil, fmt.Sprintf("%s: %s uses plain http:// (%s), which the HTTPS keys proxy cannot protect; leaving out %s", f.Path, field, u.Host, strings.Join(left, ", ")), nil
		}
	}
	secretDoc := map[string]any{}
	found := false
	for _, field := range fields {
		v, ok := agents.MCPField(doc, field)
		if !ok {
			continue
		}
		str, ok := v.(string)
		if !ok || strings.TrimSpace(str) == "" {
			continue
		}
		isSecret := false
		if strings.HasSuffix(strings.ToUpper(field), "CUSTOM_HEADERS") {
			for _, line := range strings.Split(str, "\n") {
				if _, val, ok := strings.Cut(line, ":"); ok && keys.LooksSecret(strings.TrimSpace(val)) {
					isSecret = true
					break
				}
			}
		} else if keys.LooksSecret(str) {
			isSecret = true
		}
		if !isSecret {
			continue
		}
		agents.TakeMCPField(doc, field)
		agents.SetMCPField(secretDoc, field, str)
		found = true
		if parent, _, ok := strings.Cut(field, "."); ok {
			if m, isMap := doc[parent].(map[string]any); isMap && len(m) == 0 {
				delete(doc, parent)
			}
		}
	}
	if !found {
		return f, nil, "", nil
	}
	if f.Data, err = EncodeConfig(f.Path, doc); err != nil {
		return f, nil, "", err
	}
	secData, err := EncodeConfig(f.Path, secretDoc)
	if err != nil {
		return f, nil, "", err
	}
	return f, &guestproto.File{Path: f.Path, Mode: 0o600, Data: secData, Merge: true}, "", nil
}

func LoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") || strings.HasSuffix(strings.ToLower(host), ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
