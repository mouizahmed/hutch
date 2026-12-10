//go:build linux

package agent

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/link"
)

// A worker restarted while cut off from its lead still writes its heartbeat,
// with what the lead last sent: the URLs, or an older lead's bucket settings.
func TestHeartbeatBucket(t *testing.T) {
	dir := link.Dir(t.TempDir())
	if cfg, b, _ := heartbeatBucket(nil, dir); cfg != nil || b != nil {
		t.Fatal("a heartbeat with no bucket known")
	}
	saved := bucket.Config{Name: "saved", Region: "r", AccessKey: "a", SecretKey: "s"}
	if err := dir.SaveBucket(saved); err != nil {
		t.Fatal(err)
	}
	if _, b, _ := heartbeatBucket(nil, dir); b == nil {
		t.Fatal("without the lead's settings, the saved bucket isn't used")
	}
	urls := &bucket.URLs{Puts: map[string]string{"alive/w": "https://example.com/alive"}}
	if err := dir.SaveBucketURLs(urls); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(string(dir), "bucket.json")); !os.IsNotExist(err) {
		t.Fatalf("the bucket's key is still on disk once the lead sent URLs: %v", err)
	}
	if _, b, _ := heartbeatBucket(nil, dir); b == nil {
		t.Fatal("without the lead's settings, the saved URLs aren't used")
	} else if u, ok := b.(*bucket.URLs); !ok || u.Puts["alive/w"] != urls.Puts["alive/w"] {
		t.Fatalf("saved URLs: %#v", b)
	}
	sent := bucket.Config{Name: "sent", Region: "r"}
	if cfg, _, every := heartbeatBucket(&api.WorkerSettingsParams{Bucket: &sent, LeadCheck: time.Minute}, dir); cfg == nil || *cfg != sent || every != time.Minute {
		t.Fatalf("with the lead's settings: %+v %s", cfg, every)
	}
	if cfg, b, _ := heartbeatBucket(&api.WorkerSettingsParams{BucketURLs: urls}, dir); cfg != nil || b != urls {
		t.Fatalf("with the lead's URLs: %+v %v", cfg, b)
	}
}
