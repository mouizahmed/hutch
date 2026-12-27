//go:build linux

package worker

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/durable"
)

const sharedTemplate = durable.SharedPrefix + "tmpl"

// fromTemplate is a worker with a default template "tmpl", asleep and not yet
// uploaded, which boxes under keys of their own are told to share.
func fromTemplate(t *testing.T) *copies {
	c := newCopies(t, "env")
	c.st.KeyOf = func(ns string) (durable.Key, bool) { return c.master.EnvironmentKey(ns), true }
	data := make([]byte, 3*durable.ChunkSize)
	rand.Read(data)
	gen := c.w.genDir("tmpl", 1)
	if err := os.MkdirAll(gen, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gen+"/rootfs.ext4", data, 0o600); err != nil {
		t.Fatal(err)
	}
	b, err := c.w.load("a")
	if err != nil {
		t.Fatal(err)
	}
	b.ID, b.Store, b.Uploaded = "tmpl", c.place("tmpl", sharedTemplate), 0
	if err := c.w.save(b); err != nil {
		t.Fatal(err)
	}
	c.disks["tmpl"], c.shared = data, sharedTemplate
	return c
}

// collect runs a collection with every manifest's own key.
func (c *copies) collect() {
	c.t.Helper()
	time.Sleep(5 * time.Millisecond)
	_, err := c.st.GCWith(c.t.Context(), func(_ context.Context, obj bucket.Object) (durable.Key, bool, error) {
		name := obj.Key
		return c.master.EnvironmentKey(strings.Split(name, "/")[1]), !strings.HasPrefix(name, "format"), nil
	}, time.Millisecond, nil, false, nil)
	if err != nil {
		c.t.Fatal(err)
	}
}

// forget removes a box's manifests from the bucket.
func (c *copies) forget(id string) {
	c.t.Helper()
	objs, err := c.bk.List(c.t.Context(), "projects/")
	if err != nil {
		c.t.Fatal(err)
	}
	for _, o := range objs {
		if strings.Contains(o.Key, "/boxes/"+id+"/") {
			if err := c.bk.Delete(c.t.Context(), o.Key); err != nil {
				c.t.Fatal(err)
			}
		}
	}
}

func (c *copies) chunkKeys() map[string]bool {
	c.t.Helper()
	objs, err := c.bk.List(c.t.Context(), "chunks/")
	if err != nil {
		c.t.Fatal(err)
	}
	keys := map[string]bool{}
	for _, o := range objs {
		keys[o.Key] = true
	}
	return keys
}

// A box made from the default template uploads what it changed, under its own
// key, and keeps what it shares once the template is gone.
func TestBoxSharesTheDefaultTemplate(t *testing.T) {
	c := fromTemplate(t)
	// Made before the template is uploaded, stored after it.
	c.fork("tmpl", "b", "")
	c.upload("tmpl")
	before := c.chunkKeys()
	if n := c.upload("b"); n != 1 {
		t.Fatalf("b wrote %d chunks, want the 1 it changed", n)
	}
	own := c.key("b")
	for key := range c.chunkKeys() {
		if before[key] {
			continue
		}
		body, err := c.bk.Get(t.Context(), key)
		if err != nil {
			t.Fatal(err)
		}
		id := strings.TrimPrefix(key, "chunks/")
		if _, err := durable.OpenChunk(c.master.EnvironmentKey(sharedTemplate), id, body); err == nil {
			t.Fatal("the template's key opens what b changed")
		}
		if _, err := durable.OpenChunk(own, id, body); err != nil {
			t.Fatal(err)
		}
	}
	c.restores("b")

	// Copies share too, whatever becomes of their source and the template.
	c.fork("b", "c", "")
	if n := c.upload("c"); n != 1 {
		t.Fatalf("c wrote %d chunks, want the 1 that differs from the template", n)
	}
	c.restores("c")
	c.forget("tmpl")
	c.forget("b")
	c.collect()
	c.restores("c")
	// And it goes on from its own backup.
	c.upload("c")

	c.forget("c")
	c.forget("a")
	c.collect()
	if left := c.chunkKeys(); len(left) != 0 {
		t.Fatalf("%d chunks left with no box and no template", len(left))
	}
}

// Writing the same bytes again isn't a change.
func TestRewrittenTemplateChunkStaysShared(t *testing.T) {
	c := fromTemplate(t)
	c.upload("tmpl")
	c.fork("tmpl", "b", "")
	disk := c.w.genDir("b", 1) + "/rootfs.ext4"
	f, err := os.OpenFile(disk, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(c.disks["tmpl"][:4096], 0); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if n := c.upload("b"); n != 1 {
		t.Fatalf("b wrote %d chunks, want 1", n)
	}
	c.restores("b")
}

// The template is rebuilt around an upload that stored its manifest and wasn't
// recorded: the box's later backups don't depend on chunks no manifest lists.
func TestTemplateGoesBeforeAnUploadIsRecorded(t *testing.T) {
	for _, linked := range []bool{true, false} {
		t.Run(fmt.Sprintf("linked=%v", linked), func(t *testing.T) {
			c := fromTemplate(t)
			c.upload("tmpl")
			c.fork("tmpl", "b", "")
			// A crash after the manifest is stored: the machine's side is as before.
			before, err := c.w.load("b")
			if err != nil {
				t.Fatal(err)
			}
			ref := t.TempDir() + "/ref"
			if err := cloneDir(c.w.refDir("b"), ref); err != nil {
				t.Fatal(err)
			}
			c.upload("b")
			os.RemoveAll(c.w.refDir("b"))
			if err := os.Rename(ref, c.w.refDir("b")); err != nil {
				t.Fatal(err)
			}
			if err := c.w.save(before); err != nil {
				t.Fatal(err)
			}
			c.forget("tmpl")
			c.bk.linked = linked
			c.upload("b")
			c.bk.linked = false // the lead collects
			c.collect()
			c.restores("b")

			// Saved again, unchanged: nothing more to store.
			b, err := c.w.load("b")
			if err != nil {
				t.Fatal(err)
			}
			if err := cloneDir(c.w.genDir("b", 1), c.w.genDir("b", 2)); err != nil {
				t.Fatal(err)
			}
			b.Generation = 2
			if err := c.w.save(b); err != nil {
				t.Fatal(err)
			}
			if n := c.upload("b"); n != 0 {
				t.Errorf("wrote %d chunks for a box that didn't change", n)
			}
			c.restores("b")
		})
	}
}

// Without the template, or its key, a box uploads all of itself.
func TestBoxWithoutTheTemplateUploadsEverything(t *testing.T) {
	for name, lose := range map[string]func(c *copies){
		"removed before it was uploaded": func(c *copies) {
			if err := c.w.Remove("tmpl"); err != nil {
				c.t.Fatal(err)
			}
		},
		"removed": func(c *copies) { c.upload("tmpl"); c.forget("tmpl"); c.collect() },
		"no longer readable": func(c *copies) {
			c.upload("tmpl")
			b, err := c.w.load("b")
			if err != nil {
				c.t.Fatal(err)
			}
			c.bk.refused = b.RefFrom
		},
		"no key": func(c *copies) {
			c.upload("tmpl")
			c.st.KeyOf = func(string) (durable.Key, bool) { return durable.Key{}, false }
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := fromTemplate(t)
			c.fork("tmpl", "b", "")
			lose(c)
			if n := c.upload("b"); n != 3 {
				t.Fatalf("b wrote %d chunks, want all 3", n)
			}
			c.collect()
			c.restores("b")
			b, err := c.w.load("b")
			if err != nil {
				t.Fatal(err)
			}
			m, err := c.st.GetManifest(t.Context(), c.key("b"), ManifestName(b.Store, b.Uploaded))
			if err != nil || m.Shared != "" {
				t.Fatalf("manifest shares %q (%v), want nothing", m.Shared, err)
			}
			if got, err := os.ReadFile(c.w.boxDir("b") + "/rootfs.ext4"); err != nil || !bytes.Equal(got, c.disks["b"]) {
				t.Fatal("b's disk changed", err)
			}
		})
	}
}

// A generation number used twice: after a power cut the machine has generation 1
// again, and saves another 2 than the one in the bucket. What's stored next must
// be what the machine has.
func TestGenerationSavedTwice(t *testing.T) {
	for _, linked := range []bool{true, false} {
		t.Run(fmt.Sprintf("linked=%v", linked), func(t *testing.T) {
			c := newCopies(t, "env")
			save := func(gen int, data []byte) {
				t.Helper()
				b, err := c.w.load("a")
				if err != nil {
					t.Fatal(err)
				}
				dir := c.w.genDir("a", gen)
				os.RemoveAll(dir)
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(dir+"/rootfs.ext4", data, 0o600); err != nil {
					t.Fatal(err)
				}
				b.Generation, c.disks["a"] = gen, data
				if err := c.w.save(b); err != nil {
					t.Fatal(err)
				}
			}
			changed := func() []byte {
				data := bytes.Clone(c.disks["a"])
				rand.Read(data[durable.ChunkSize : 2*durable.ChunkSize])
				return data
			}
			before, err := c.w.load("a")
			if err != nil {
				t.Fatal(err)
			}
			first, ref := c.disks["a"], t.TempDir()+"/ref"
			if err := cloneDir(c.w.refDir("a"), ref); err != nil {
				t.Fatal(err)
			}
			save(2, changed())
			c.upload("a")
			// The power cut.
			os.RemoveAll(c.w.refDir("a"))
			if err := os.Rename(ref, c.w.refDir("a")); err != nil {
				t.Fatal(err)
			}
			if err := c.w.save(before); err != nil {
				t.Fatal(err)
			}
			c.disks["a"] = first
			c.bk.linked = linked
			save(2, changed())
			c.upload("a")
			c.restores("a")
			save(3, c.disks["a"])
			c.upload("a")
			c.restores("a")
			c.bk.linked = false // the lead collects
			c.collect()
			c.restores("a")
		})
	}
}

// The bucket failing once doesn't cost a box what it shares.
func TestSharingOutlastsAFailedRead(t *testing.T) {
	c := fromTemplate(t)
	c.upload("tmpl")
	c.fork("tmpl", "b", "")
	b, err := c.w.load("b")
	if err != nil {
		t.Fatal(err)
	}
	c.bk.fail = map[string]int{b.RefFrom: 1}
	if _, err := c.w.Upload(t.Context(), "b", c.st, c.key("b")); err == nil {
		t.Fatal("uploaded without knowing whether the template is there")
	}
	if n := c.upload("b"); n != 1 {
		t.Fatalf("b wrote %d chunks, want the 1 it changed", n)
	}
	c.restores("b")
}

// A template is stored for its disk: boxes share none of its memory.
func TestTemplateIsStoredWithoutItsMemory(t *testing.T) {
	c := fromTemplate(t)
	mem := make([]byte, durable.ChunkSize)
	rand.Read(mem)
	if err := os.WriteFile(c.w.genDir("tmpl", 1)+"/mem", mem, 0o600); err != nil {
		t.Fatal(err)
	}
	if n := c.upload("tmpl"); n != 3 {
		t.Fatalf("wrote %d chunks, want the disk's 3", n)
	}
	c.fork("tmpl", "b", "")
	if n := c.upload("b"); n != 1 {
		t.Fatalf("b wrote %d chunks, want the 1 it changed", n)
	}
	c.restores("b")
}

// A fork of a box, not of the template, whose copy of its source's manifest was
// lost, uploads everything rather than failing for as long as its source is there.
func TestForkWithoutItsReferenceUploadsEverything(t *testing.T) {
	c := fromTemplate(t)
	c.upload("tmpl")
	c.fork("tmpl", "b", "")
	c.upload("b")
	c.fork("b", "d", "")
	if err := os.Remove(c.w.refDir("d") + "/manifest.json"); err != nil {
		t.Fatal(err)
	}
	c.upload("d")
	c.restores("d")
}
