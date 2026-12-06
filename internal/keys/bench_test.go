package keys

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"testing"
)

func benchLogins() []Login {
	return []Login{
		{
			Name:    "claude",
			Adapter: "claude",
			Hosts:   []string{"api.anthropic.com", "console.anthropic.com"},
			Secrets: []Secret{
				{Key: "accesstoken", Real: "sk-ant-oat01-REAL-ACCESS-TOKEN-0123456789abcdef0123456789", Placeholders: []string{"sk-ant-oat01-hutch0123456789abcdef0123456789"}},
				{Key: "refreshtoken", Real: "sk-ant-ort01-REAL-REFRESH-TOKEN-0123456789abcdef0123456789", Placeholders: []string{"sk-ant-ort01-hutch0123456789abcdef0123456789"}},
			},
		},
		{
			Name:    "codex",
			Adapter: "codex",
			Hosts:   []string{"api.openai.com", "chatgpt.com"},
			Secrets: []Secret{
				{Key: "accesstoken", Real: "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ1c2VyIn0.REALSIGNATURE0123456789abcdef", Placeholders: []string{"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ1c2VyIn0.hutch0123456789abcdef"}},
				{Key: "refreshtoken", Real: "rt_REAL_OPENAI_REFRESH_TOKEN_0123456789abcdef", Placeholders: []string{"rt_hutch_0123456789abcdef"}},
			},
		},
		{
			Name:    "gh",
			Adapter: "gh",
			Hosts:   []string{"api.github.com", "github.com"},
			Secrets: []Secret{
				{Key: "oauthtoken", Real: "gho_REALGITHUBTOKEN0123456789abcdef0123456789", Placeholders: []string{"gho_hutch0123456789abcdef0123456789"}},
			},
		},
	}
}

func BenchmarkScrubStream1MiB(b *testing.B) {
	s := scrubberOf(benchLogins())
	payload := bytes.Repeat([]byte(`{"type":"content_block_delta","delta":{"text":"hello world from streaming sse response"}}`+"\n"), 12000)
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		r := s.reader(bytes.NewReader(payload))
		if _, err := io.Copy(io.Discard, r); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkBlockedPublicIP(b *testing.B) {
	ip := net.ParseIP("104.18.32.47")
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if Blocked(ip) {
			b.Fatal("unexpectedly blocked")
		}
	}
}

func BenchmarkSwapHeaders(b *testing.B) {
	logins := benchLogins()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		h := http.Header{
			"Authorization": {"Bearer sk-ant-oat01-hutch0123456789abcdef0123456789"},
			"Content-Type":  {"application/json"},
			"User-Agent":    {"claude-code/1.0"},
		}
		swapHeaders(h, logins)
	}
}
