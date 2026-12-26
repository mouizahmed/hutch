package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func TestImageSweepEnvironments(t *testing.T) {
	s := newTestServer(t)
	e, err := s.store.addEnvironment(api.Environment{Slug: "project"}, true)
	if err != nil {
		t.Fatal(err)
	}
	save := func(content string) api.TemplateParams {
		t.Helper()
		recipe := map[string][]byte{"Dockerfile": []byte(content)}
		if _, err := s.store.editRecipe(e.ID, "test", func(files map[string][]byte) error {
			files["Dockerfile"] = recipe["Dockerfile"]
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return api.TemplateParams{Recipe: recipe}
	}
	publish := func(version int, p api.TemplateParams) {
		t.Helper()
		if err := s.store.addTemplate(api.Template{Environment: e.ID, Version: version}); err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.store.setTemplateParams(e.ID, version, string(data)); err != nil {
			t.Fatal(err)
		}
	}
	first := save("FROM first")
	old := templateImageName(e.Slug, first)
	publish(1, first)
	second := save("FROM second")
	current := templateImageName(e.Slug, second)
	connect := func(id string) <-chan []string {
		t.Helper()
		sweeps := make(chan []string, 16)
		(&fakeMachine{id: id}).connect(t, s, nil, rpc.Mux{
			api.ImageSweep: rpc.Typed(func(_ context.Context, keep []string, _ *rpc.Out) (any, error) {
				sweeps <- keep
				return nil, nil
			}),
		})
		return sweeps
	}
	waitForSweep := func(sweeps <-chan []string, want ...string) {
		t.Helper()
		slices.Sort(want)
		select {
		case got := <-sweeps:
			if !slices.Equal(got, want) {
				t.Fatalf("keep %v, want %v", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("worker received no image sweep")
		}
	}
	online := connect("online")
	waitForSweep(online, old, current)
	publish(2, second)
	s.sweepImages()
	waitForSweep(online, current)
	raw, _ := json.Marshal(api.EnvironmentParams{Environment: e.ID})
	if _, err := s.environmentRm(t.Context(), raw, nil); err != nil {
		t.Fatal(err)
	}
	waitForSweep(online)
	waitForSweep(connect("returning"))

	if _, err := s.store.addEnvironment(api.Environment{Slug: "broken"}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.exec("DROP TABLE recipe_revisions"); err != nil {
		t.Fatal(err)
	}
	s.sweepImages()
	select {
	case got := <-online:
		t.Fatalf("worker got partial keep list %v after a recipe query failed", got)
	default:
	}
}

func TestImageSweepInFlight(t *testing.T) {
	for _, phase := range []string{api.ImageBuild, api.BoxBoot} {
		t.Run(phase, func(t *testing.T) {
			s := newTestServer(t)
			const name = "doctor-trial"
			started := make(chan struct{})
			captured := make(chan []string, 16)
			block := func(ctx context.Context, _ json.RawMessage, _ *rpc.Out) (any, error) {
				close(started)
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(5 * time.Second):
					return nil, fmt.Errorf("test did not cancel")
				}
			}
			mux := rpc.Mux{
				api.ImageSweep: rpc.Typed(func(_ context.Context, keep []string, _ *rpc.Out) (any, error) {
					captured <- keep
					return nil, nil
				}),
				api.ImageBuild: rpc.Typed(func(_ context.Context, p api.ImageBuildParams, _ *rpc.Out) (any, error) {
					return api.Image{Name: p.Name}, nil
				}),
			}
			mux[phase] = block
			(&fakeMachine{id: "w"}).connect(t, s, nil, mux)
			select {
			case <-captured:
			case <-time.After(5 * time.Second):
				t.Fatal("worker received no connect sweep")
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan struct{})
			go func() {
				defer close(done)
				if phase == api.ImageBuild {
					_, _, _ = s.bootTemplateBuild(ctx, api.Environment{}, api.TemplateParams{VCPUs: 1, MemMiB: 1024, BuildTimeout: time.Minute}, name, io.Discard, io.Discard, true)
				} else {
					_, _, _ = s.makeBox(ctx, &newBox{row: fromImage, image: name, ForkParams: api.ForkParams{ID: "trial", VCPUs: 1, MemMiB: 1024}}, io.Discard, io.Discard)
				}
			}()
			select {
			case <-started:
			case <-done:
				t.Fatal("box creation ended before reaching worker")
			case <-time.After(5 * time.Second):
				t.Fatal("box creation did not reach worker")
			}
			s.sweepImages()
			if keep := <-captured; !slices.Contains(keep, name) {
				t.Fatalf("keep %v during %s, missing %s", keep, phase, name)
			}
			cancel()
			<-done
			select {
			case keep := <-captured:
				if slices.Contains(keep, name) {
					t.Fatalf("keep %v after %s ended", keep, phase)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("worker received no sweep after create ended")
			}
		})
	}
}

// A build that was called off can still be ending on its machine when what it's for is
// deleted: the machine is swept again.
func TestImageSweepOfABusyMachine(t *testing.T) {
	s := newTestServer(t)
	defer func(d time.Duration) {
		s.imageMu.Lock() // which a sweep holds
		defer s.imageMu.Unlock()
		sweepAgain = d
	}(sweepAgain)
	sweepAgain = 10 * time.Millisecond
	swept := make(chan bool, 9)
	(&fakeMachine{id: "w1"}).connect(t, s, nil, rpc.Mux{api.ImageSweep: rpc.Typed(func(context.Context, []string, *rpc.Out) (any, error) {
		busy := len(swept) < 2
		swept <- busy
		return busy, nil
	})})
	eventually(t, "it wasn't swept until it was no longer busy", func() bool { return len(swept) == 3 })
	time.Sleep(50 * time.Millisecond)
	if len(swept) != 3 {
		t.Fatalf("swept %d times", len(swept))
	}
}
