//go:build cold_start_integration

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/rulego/rulego"
	"github.com/rulego/rulego/api/types"
	ruleengine "github.com/rulego/rulego/engine"
	"github.com/rulego/rulego/utils/cache"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Only replace external operations. All selection, shared work, cache,
// publication gates and presentation edges are the actual shipped graph.
type phaseProbe struct {
	hook      func(types.RuleContext, types.RuleMsg, string)
	operation string
}

func (*phaseProbe) Type() string      { return "phaseProbe" }
func (n *phaseProbe) New() types.Node { return &phaseProbe{hook: n.hook} }
func (n *phaseProbe) Init(_ types.Config, c types.Configuration) error {
	n.operation = fmt.Sprint(c["operation"])
	return nil
}
func (n *phaseProbe) OnMsg(ctx types.RuleContext, msg types.RuleMsg) { n.hook(ctx, msg, n.operation) }
func (*phaseProbe) Destroy()                                         {}

func phaseEngine(t *testing.T, audio bool, hook func(types.RuleContext, types.RuleMsg, string), overrides ...types.Cache) types.RuleEngine {
	t.Helper()
	g := phaseGraph(t, audio)
	md := g["metadata"].(map[string]any)
	delete(md, "endpoints")
	for _, raw := range md["nodes"].([]any) {
		n := raw.(map[string]any)
		typ := n["type"].(string)
		if typ == "indexedMedia" || typ == "resourceOrigin" || typ == "restApiCall" {
			n["type"] = "phaseProbe"
			n["configuration"] = map[string]any{"operation": n["id"]}
		}
	}
	cfg := rulego.NewConfig()
	if len(overrides) > 0 {
		cfg.Cache = overrides[0]
	} else {
		memory := cache.NewMemoryCache(time.Minute)
		cfg.Cache = memory
		t.Cleanup(memory.StopGC)
	}
	cfg.ComponentsRegistry = &ruleengine.RuleComponentRegistry{}
	for _, component := range rulego.Registry.GetComponents() {
		if err := cfg.ComponentsRegistry.Register(component); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.ComponentsRegistry.Register(&phaseProbe{hook: hook}); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(g)
	if err != nil {
		t.Fatal(err)
	}
	id := g["ruleChain"].(map[string]any)["id"].(string)
	engine, err := rulego.NewRuleGo().New(id, raw, rulego.WithConfig(cfg))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { engine.Stop(nil) })
	return engine
}

type phaseResult struct {
	msg types.RuleMsg
	err error
}

func phaseSubmit(engine types.RuleEngine, c context.Context, origin string, scopes ...string) <-chan phaseResult {
	ch := make(chan phaseResult, 1)
	msg := types.NewMsgWithJsonData("{}")
	msg.Metadata.PutValue("videoId", "fixture01")
	if len(scopes) > 0 {
		msg.Metadata.PutValue("accessScope", scopes[0])
	}
	if origin != "" {
		msg.Metadata.PutValue("publicOrigin", origin)
	}
	engine.OnMsg(msg, types.WithContext(c), types.WithStartNode("manifest-request"), types.WithOnEnd(func(_ types.RuleContext, m types.RuleMsg, e error, _ string) { ch <- phaseResult{m, e} }))
	return ch
}
func phaseReceive(t *testing.T, ch <-chan phaseResult) phaseResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(3 * time.Second):
		t.Fatal("missing terminal result")
		return phaseResult{}
	}
}

func phaseReply(ctx types.RuleContext, msg types.RuleMsg, body any) {
	raw, _ := json.Marshal(body)
	msg.SetData(string(raw))
	ctx.TellSuccess(msg)
}

func TestColdStartConcurrentSharedWorkAndCallerOrigin(t *testing.T) {
	var resolve, inspect, produce, commit atomic.Int32
	var parentOwned atomic.Bool
	parentReady := make(chan struct{})
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	hook := func(ctx types.RuleContext, msg types.RuleMsg, op string) {
		switch op {
		case "source-resolver":
			resolve.Add(1)
			entered <- struct{}{}
			select {
			case <-release:
			case <-ctx.GetContext().Done():
				ctx.TellFailure(msg, ctx.GetContext().Err())
				return
			}
			media := map[string]any{"id": "fixture01", "url": "https://media.invalid/a", "ext": "m4a", "vcodec": "none", "acodec": "mp4a.40.2"}
			raw, _ := json.Marshal(media)
			phaseReply(ctx, msg, map[string]any{"exit_code": 0, "stdout": string(raw)})
		case "inspect":
			inspect.Add(1)
			phaseReply(ctx, msg, map[string]any{"revision": strings.Repeat("a", 64), "segments": []any{map[string]any{"duration": 3.25}, map[string]any{"duration": 4.5}}})
		case "parent-origin":
			// Model the publication owner's public Acquire contract: only one
			// caller produces; a late work using the inspected lease sees ready.
			if parentOwned.CompareAndSwap(false, true) {
				phaseReplyProduce(ctx, msg, map[string]any{"resourceId": strings.Repeat("b", 64), "generation": "1", "stagingDir": "staging", "maxBytes": 1024, "publishBy": "2030-01-01T00:00:00Z"})
			} else {
				select {
				case <-parentReady:
					phaseReply(ctx, msg, map[string]any{"state": "ready", "resourceId": strings.Repeat("b", 64)})
				case <-ctx.GetContext().Done():
					ctx.TellFailure(msg, ctx.GetContext().Err())
				}
			}
		case "produce":
			produce.Add(1)
			phaseReply(ctx, msg, map[string]any{"member": "0.ts", "bytes": 188})
		case "commit":
			commit.Add(1)
			close(parentReady)
			phaseReply(ctx, msg, map[string]any{"state": "ready", "resourceId": strings.Repeat("b", 64)})
		case "cached-parent-lookup":
			phaseReply(ctx, msg, map[string]any{"state": "ready", "resourceId": strings.Repeat("b", 64)})
		default:
			ctx.TellFailure(msg, fmt.Errorf("unexpected external operation %s", op))
		}
	}
	engine := phaseEngine(t, true, hook)
	firstCancelCtx, cancel := context.WithCancel(context.Background())
	channels := []<-chan phaseResult{phaseSubmit(engine, firstCancelCtx, "http://first.invalid")}
	<-entered
	for i := 1; i < 16; i++ {
		channels = append(channels, phaseSubmit(engine, context.Background(), fmt.Sprintf("http://caller%d.invalid", i)))
	}
	// Let subscribers reach the actual shared node while the resolver is held.
	time.Sleep(150 * time.Millisecond)
	cancel()
	if r := phaseReceive(t, channels[0]); r.err == nil {
		t.Fatal("initial caller cancellation did not terminate caller")
	}
	close(release)
	for i := 1; i < 16; i++ {
		r := phaseReceive(t, channels[i])
		if r.err != nil {
			t.Fatal(r.err)
		}
		if !strings.Contains(r.msg.GetData(), fmt.Sprintf("http://caller%d.invalid/youtube-audio/fixture01/", i)) {
			t.Fatalf("caller origin leaked: %s", r.msg.GetData())
		}
		if !strings.Contains(r.msg.GetData(), "#EXTINF:3.250000,") {
			t.Fatal("audio timeline lost")
		}
		if values := r.msg.Metadata.Values(); len(values) != 1 || values["Content-Type"] != "application/vnd.apple.mpegurl" {
			t.Fatalf("private HTTP metadata leaked: %v", values)
		}
	}
	if resolve.Load() != 1 || inspect.Load() != 1 || produce.Load() != 1 || commit.Load() != 1 {
		t.Fatalf("counts resolver/inspect/produce/commit=%d/%d/%d/%d", resolve.Load(), inspect.Load(), produce.Load(), commit.Load())
	}
	// A fresh request uses real manifest and ready-parent guards, without M9.
	for _, origin := range []string{"http://hot.invalid", "http://other-hot.invalid"} {
		r := phaseReceive(t, phaseSubmit(engine, context.Background(), origin))
		if r.err != nil || !strings.Contains(r.msg.GetData(), origin+"/youtube-audio/") {
			t.Fatalf("hot response: %s %v", r.msg.GetData(), r.err)
		}
		if values := r.msg.Metadata.Values(); len(values) != 1 || values["Content-Type"] != "application/vnd.apple.mpegurl" {
			t.Fatalf("warm HTTP metadata leaked: %v", values)
		}
	}
	if resolve.Load() != 1 || produce.Load() != 1 {
		t.Fatal("hot manifest repeated cold work")
	}
}
func phaseReplyProduce(ctx types.RuleContext, msg types.RuleMsg, body any) {
	raw, _ := json.Marshal(body)
	msg.SetData(string(raw))
	ctx.TellNext(msg, "Produce")
}

func TestColdStartInspectedLeaseSurvivesFailedFirstMember(t *testing.T) {
	var resolve, inspect, produce atomic.Int32
	engine := phaseEngine(t, true, func(ctx types.RuleContext, msg types.RuleMsg, op string) {
		switch op {
		case "source-resolver":
			resolve.Add(1)
			phaseReply(ctx, msg, map[string]any{"exit_code": 0, "stdout": "{\"id\":\"fixture01\",\"url\":\"https://media.invalid/a\",\"ext\":\"m4a\",\"vcodec\":\"none\",\"acodec\":\"mp4a.40.2\"}"})
		case "inspect":
			inspect.Add(1)
			phaseReply(ctx, msg, map[string]any{"revision": strings.Repeat("a", 64), "segments": []any{map[string]any{"duration": 5}}})
		case "parent-origin":
			phaseReplyProduce(ctx, msg, map[string]any{"resourceId": strings.Repeat("b", 64), "generation": "1", "stagingDir": "staging", "maxBytes": 1024, "publishBy": "2030-01-01T00:00:00Z"})
		case "produce":
			if produce.Add(1) == 1 {
				msg.SetData("{\"kind\":\"source_unavailable\"}")
				ctx.TellFailure(msg, errors.New("injected first member failure"))
			} else {
				phaseReply(ctx, msg, map[string]any{"member": "0.ts", "bytes": 188})
			}
		case "production-fail":
			phaseReply(ctx, msg, map[string]any{"state": "failed", "failureKind": "source_unavailable"})
		case "commit":
			phaseReply(ctx, msg, map[string]any{"state": "ready", "resourceId": strings.Repeat("b", 64)})
		default:
			ctx.TellFailure(msg, fmt.Errorf("unexpected %s", op))
		}
	})
	if r := phaseReceive(t, phaseSubmit(engine, context.Background(), "")); r.err == nil {
		t.Fatal("first failed member published manifest")
		// TellFailure adds the host-owned errorMsg after the graph sanitizer.
	} else if values := r.msg.Metadata.Values(); len(values) != 2 || values["Content-Type"] != "application/json" || values["errorMsg"] == "" || strings.Contains(values["errorMsg"], "media.invalid") {
		t.Fatalf("failed HTTP metadata leaked: %v", values)
	}
	r := phaseReceive(t, phaseSubmit(engine, context.Background(), ""))
	if r.err != nil {
		t.Fatal(r.err)
	}
	if resolve.Load() != 1 || inspect.Load() != 1 || produce.Load() != 2 {
		t.Fatalf("valid inspected lease not reused: %d/%d/%d", resolve.Load(), inspect.Load(), produce.Load())
	}
}

func phaseFixtureResponse(ctx types.RuleContext, msg types.RuleMsg, op string) {
	switch op {
	case "source-resolver", "source-resolver-retry", "refresh-resolver", "refresh-resolver-retry":
		phaseReply(ctx, msg, map[string]any{"exit_code": 0, "stdout": "{\"id\":\"fixture01\",\"url\":\"https://media.invalid/a\",\"ext\":\"m4a\",\"vcodec\":\"none\",\"acodec\":\"mp4a.40.2\"}"})
	case "inspect", "refresh-inspect":
		phaseReply(ctx, msg, map[string]any{"revision": strings.Repeat("a", 64), "segments": []any{map[string]any{"duration": 5}}})
	case "parent-origin", "refreshed-parent-origin":
		phaseReplyProduce(ctx, msg, map[string]any{"resourceId": strings.Repeat("b", 64), "generation": "1", "stagingDir": "staging", "maxBytes": 1024, "publishBy": "2030-01-01T00:00:00Z"})
	case "produce", "refresh-produce":
		phaseReply(ctx, msg, map[string]any{"member": "0.ts", "bytes": 188})
	case "commit", "cached-parent-lookup":
		phaseReply(ctx, msg, map[string]any{"state": "ready", "resourceId": strings.Repeat("b", 64)})
	case "production-fail":
		phaseReply(ctx, msg, map[string]any{"state": "failed", "failureKind": "source_stale"})
	default:
		ctx.TellFailure(msg, fmt.Errorf("unexpected %s", op))
	}
}

func TestColdStartAllSubscribersCancelAndNewGeneration(t *testing.T) {
	var resolve atomic.Int32
	entered, stopped := make(chan struct{}, 2), make(chan struct{}, 1)
	engine := phaseEngine(t, true, func(ctx types.RuleContext, msg types.RuleMsg, op string) {
		if op == "source-resolver" && resolve.Add(1) == 1 {
			entered <- struct{}{}
			<-ctx.GetContext().Done()
			stopped <- struct{}{}
			ctx.TellFailure(msg, ctx.GetContext().Err())
			return
		}
		phaseFixtureResponse(ctx, msg, op)
	})
	c1, cancel1 := context.WithCancel(context.Background())
	c2, cancel2 := context.WithCancel(context.Background())
	r1 := phaseSubmit(engine, c1, "")
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("resolver did not enter")
	}
	r2 := phaseSubmit(engine, c2, "")
	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	cancel1()
	cancel2()
	for _, ch := range []<-chan phaseResult{r1, r2} {
		if phaseReceive(t, ch).err == nil {
			t.Fatal("canceled subscriber succeeded")
		}
	}
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("all-cancel did not cancel resolver owner")
	}
	if time.Since(start) > time.Second {
		t.Fatal("logical terminal exceeded one second")
	}
	r := phaseReceive(t, phaseSubmit(engine, context.Background(), ""))
	if r.err != nil {
		t.Fatal(r.err)
	}
	if resolve.Load() != 2 {
		t.Fatalf("new generation resolver count=%d", resolve.Load())
	}
}

func TestColdStartTransientAndStaleShareResolverBudget(t *testing.T) {
	for _, transient := range []bool{false, true} {
		t.Run(fmt.Sprint(transient), func(t *testing.T) {
			var resolver, inspect, produce atomic.Int32
			engine := phaseEngine(t, true, func(ctx types.RuleContext, msg types.RuleMsg, op string) {
				if strings.Contains(op, "resolver") {
					count := resolver.Add(1)
					if transient && count == 1 {
						msg.Metadata.PutValue("statusCode", "503")
						ctx.TellFailure(msg, errors.New("injected transient"))
						return
					}
				}
				if op == "inspect" || op == "refresh-inspect" {
					inspect.Add(1)
				}
				if op == "produce" || op == "refresh-produce" {
					if produce.Add(1) == 1 {
						msg.SetData("{\"kind\":\"source_stale\"}")
						ctx.TellFailure(msg, errors.New("injected stale"))
						return
					}
				}
				phaseFixtureResponse(ctx, msg, op)
			})
			r := phaseReceive(t, phaseSubmit(engine, context.Background(), ""))
			if transient && r.err == nil {
				t.Fatal("exhausted common budget published manifest")
			}
			if !transient && r.err != nil {
				t.Fatal(r.err)
			}
			if resolver.Load() != 2 {
				t.Fatalf("resolver budget multiplied: %d", resolver.Load())
			}
			if transient && (inspect.Load() != 1 || produce.Load() != 1) {
				t.Fatal("exhausted work continued")
			}
			if !transient && (inspect.Load() != 2 || produce.Load() != 2) {
				t.Fatalf("refresh counts=%d/%d", inspect.Load(), produce.Load())
			}
		})
	}
}

func TestColdStartVideoPreservesPairAndResourceIdentity(t *testing.T) {
	var resolver, inspection, production atomic.Int32
	engine := phaseEngine(t, false, func(ctx types.RuleContext, msg types.RuleMsg, op string) {
		switch op {
		case "source-resolver":
			resolver.Add(1)
			var request struct{ Args []string }
			json.Unmarshal(msg.GetBytes(), &request)
			if len(request.Args) < 8 || request.Args[7] != "bv*[height>=1080][vcodec~='^(avc1|h264)']+ba[ext=m4a]" {
				ctx.TellFailure(msg, errors.New("original selection changed"))
				return
			}
			media := map[string]any{"id": "fixture01", "requested_formats": []any{map[string]any{"url": "https://media.invalid/v", "ext": "mp4", "vcodec": "avc1.64002a", "acodec": "none"}, map[string]any{"url": "https://media.invalid/a", "ext": "m4a", "vcodec": "none", "acodec": "mp4a.40.2"}}}
			raw, _ := json.Marshal(media)
			phaseReply(ctx, msg, map[string]any{"exit_code": 0, "stdout": string(raw)})
		case "inspect", "produce":
			var request struct{ Source mediaLease }
			json.Unmarshal(msg.GetBytes(), &request)
			if request.Source.Video == nil || request.Source.Audio == nil {
				ctx.TellFailure(msg, errors.New("paired track omitted"))
				return
			}
			if op == "inspect" {
				inspection.Add(1)
			} else {
				production.Add(1)
			}
			phaseFixtureResponse(ctx, msg, op)
		case "parent-origin":
			var request struct{ Key, Fingerprint string }
			json.Unmarshal(msg.GetBytes(), &request)
			if request.Key != "youtube:fixture01:hls" || request.Fingerprint != "indexed-ts-v2:"+strings.Repeat("a", 64) {
				ctx.TellFailure(msg, errors.New("video publication identity changed"))
				return
			}
			phaseFixtureResponse(ctx, msg, op)
		default:
			phaseFixtureResponse(ctx, msg, op)
		}
	})
	r := phaseReceive(t, phaseSubmit(engine, context.Background(), "http://video.invalid"))
	if r.err != nil {
		t.Fatal(r.err)
	}
	if !strings.Contains(r.msg.GetData(), "http://video.invalid/youtube/fixture01/") || strings.Contains(r.msg.GetData(), "youtube-audio") {
		t.Fatalf("video route changed: %s", r.msg.GetData())
	}
	if resolver.Load() != 1 || inspection.Load() != 1 || production.Load() != 1 {
		t.Fatal("ordinary video work counts changed")
	}
}

func TestColdStartPermissionScopesDoNotShareWorkOrResources(t *testing.T) {
	var resolver atomic.Int32
	keys := make(chan string, 2)
	engine := phaseEngine(t, true, func(ctx types.RuleContext, msg types.RuleMsg, op string) {
		if op == "source-resolver" {
			resolver.Add(1)
			time.Sleep(50 * time.Millisecond)
		}
		if op == "parent-origin" {
			var request struct{ Key string }
			json.Unmarshal(msg.GetBytes(), &request)
			keys <- request.Key
		}
		phaseFixtureResponse(ctx, msg, op)
	})
	r1 := phaseSubmit(engine, context.Background(), "", "scope-A")
	r2 := phaseSubmit(engine, context.Background(), "", "scope-B")
	for _, ch := range []<-chan phaseResult{r1, r2} {
		if r := phaseReceive(t, ch); r.err != nil {
			t.Fatal(r.err)
		}
	}
	if resolver.Load() != 2 {
		t.Fatal("different permissions shared resolver")
	}
	if k1, k2 := <-keys, <-keys; k1 == k2 {
		t.Fatal("different permissions shared parent identity")
	}
}
