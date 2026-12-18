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
	"slices"
	"strconv"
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
	key = agents.MCPServerKey(doc, key)
	collection, _ := agents.MCPField(doc, key)
	servers, _ := collection.(map[string]any)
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
	sealed := map[string]any{}
	agents.SetMCPField(sealed, key, envs)
	data, err := EncodeConfig(f.Path, sealed)
	if err != nil {
		return f, nil, err
	}
	return f, &guestproto.File{Path: f.Path, Mode: 0o600, Data: data, Merge: true}, nil
}

func DecodeConfig(f guestproto.File) (map[string]any, error) {
	return agents.DecodeConfig(f.Path, f.Data)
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
		if !GatewaySecret(field, str) {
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

// Secret reports whether a setting holds a credential, by its name: a word of
// its last segment, split at _ - and ., names one (TOKEN, KEY, SECRET,
// PASSWORD, PASSWD, APIKEY, PAT, CREDENTIAL(S), COOKIE, AUTH, AUTHORIZATION),
// so AWS_BEARER_TOKEN_BEDROCK, GITHUB_PAT and X-Api-Key do and
// MAX_OUTPUT_TOKENS doesn't. A number or boolean never is a credential:
// CLAUDE_CODE_API_KEY_HELPER_TTL_MS=3600000 is a setting.
func Secret(name, value string) bool {
	value = strings.TrimSpace(value)
	if value == "" || plainSetting(value) {
		return false
	}
	if i := strings.LastIndex(name, "."); i >= 0 {
		name = name[i+1:]
	}
	for _, word := range strings.FieldsFunc(strings.ToUpper(name), func(r rune) bool { return r == '_' || r == '-' }) {
		switch word {
		case "TOKEN", "KEY", "SECRET", "PASSWORD", "PASSWD", "APIKEY", "PAT", "CREDENTIAL", "CREDENTIALS", "COOKIE", "AUTH", "AUTHORIZATION":
			return true
		}
	}
	return false
}

// GatewaySecret reports whether a gateway field's value is sealed behind a
// placeholder. Gateway fields hold only endpoints, keys and switches, so a
// value shaped like a key is sealed whatever its name; a custom-headers field
// is checked header by header.
func GatewaySecret(field, value string) bool {
	if strings.HasSuffix(strings.ToUpper(field), "CUSTOM_HEADERS") {
		for name, v := range CustomHeaders(value) {
			if GatewaySecret(name, v) {
				return true
			}
		}
		return false
	}
	return Secret(field, value) || keys.LooksSecret(strings.TrimSpace(value))
}

func plainSetting(v string) bool {
	if _, err := strconv.ParseFloat(v, 64); err == nil {
		return true
	}
	_, err := strconv.ParseBool(v)
	return err == nil
}

// CustomHeaders parses a "Name: value" per line header list, as in
// ANTHROPIC_CUSTOM_HEADERS.
func CustomHeaders(raw string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(raw, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok {
			continue
		}
		if k, v = strings.TrimSpace(k), strings.TrimSpace(v); k != "" && v != "" {
			out[k] = v
		}
	}
	return out
}

// DropEnvSecrets leaves out of a config file's env the entries whose names say
// they hold a secret, other than its gateway fields, which are sealed behind
// placeholders instead: a box can't be given a placeholder for a key with no
// host for the proxy to swap it at, and must not get the real one.
func DropEnvSecrets(f guestproto.File, gateway []string) (guestproto.File, string, error) {
	doc, err := DecodeConfig(f)
	if err != nil {
		return f, "", err
	}
	env, _ := doc["env"].(map[string]any)
	var left []string
	for name, v := range env {
		s, _ := v.(string)
		if !Secret(name, s) || slices.Contains(gateway, "env."+name) {
			continue
		}
		delete(env, name)
		left = append(left, "env."+name)
	}
	if len(left) == 0 {
		return f, "", nil
	}
	if len(env) == 0 {
		delete(doc, "env")
	}
	if f.Data, err = EncodeConfig(f.Path, doc); err != nil {
		return f, "", err
	}
	slices.Sort(left)
	return f, fmt.Sprintf("%s: boxes leave out %s, which hold secrets; give a box a key with hutch auth set instead", f.Path, strings.Join(left, ", ")), nil
}

func LoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") || strings.HasSuffix(strings.ToLower(host), ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
