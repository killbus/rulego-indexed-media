package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/dop251/goja"
	"github.com/rulego/rulego/api/types"
	"os"
	"strings"
	"testing"
	"time"
)

func phaseGraph(t *testing.T, audio bool) map[string]any {
	t.Helper()
	path := "examples/youtube-hls/chain.json"
	if audio {
		path = "examples/youtube-hls/audio-chain.json"
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var g map[string]any
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatal(err)
	}
	return g
}

func phaseScript(t *testing.T, audio bool, id string) string {
	t.Helper()
	for _, raw := range phaseGraph(t, audio)["metadata"].(map[string]any)["nodes"].([]any) {
		n := raw.(map[string]any)
		if n["id"] == id {
			return n["configuration"].(map[string]any)["jsScript"].(string)
		}
	}
	t.Fatalf("missing script %s", id)
	return ""
}

func phaseRun(t *testing.T, audio bool, id string, now time.Time, body any, metadata map[string]string) (map[string]any, error) {
	t.Helper()
	vm := goja.New()
	vm.SetTimeSource(func() time.Time { return now })
	// Pure normalization/request tests do not require an engine cache. Cache
	// invalidation has separate native graph coverage below.
	cache := map[string]any{}
	vm.Set("$ctx", map[string]any{"ChainCache": func() any {
		return map[string]any{
			"Delete": func(k string) { delete(cache, k) }, "Has": func(k string) bool { _, ok := cache[k]; return ok },
			"Get": func(k string) any { return cache[k] }, "Set": func(k string, v any, _ string) { cache[k] = v },
		}
	}})
	v, err := vm.RunString("(function(msg,metadata,msgType,dataType){" + exampleAtomicUnitScript(phaseScript(t, audio, id)) + "})")
	if err != nil {
		return nil, err
	}
	fn, _ := goja.AssertFunction(v)
	jsMetadata := make(map[string]any, len(metadata))
	for k, v := range metadata {
		jsMetadata[k] = v
	}
	result, err := fn(goja.Undefined(), vm.ToValue(body), vm.ToValue(jsMetadata), vm.ToValue(""), vm.ToValue("JSON"))
	if err != nil {
		return nil, err
	}
	out := result.Export().(map[string]any)
	if md, ok := out["metadata"].(map[string]any); ok {
		for k, v := range md {
			metadata[k] = fmt.Sprint(v)
		}
	}
	return out, nil
}

func TestColdStartProfilesAndResolverBudget(t *testing.T) {
	now := time.Unix(1700000000, 0)
	keys := map[string]bool{}
	for _, audio := range []bool{false, true} {
		profile := "avc-1080-m4a"
		if audio {
			profile = "audio-m4a"
		}
		for _, scope := range []string{"deployment-default", "permission-A", "permission-B"} {
			md := map[string]string{"videoId": "fixture01", "accessScope": scope}
			result, err := phaseRun(t, audio, "manifest-request", now, map[string]any{}, md)
			if err != nil {
				t.Fatal(err)
			}
			out := result["metadata"].(map[string]any)
			key := out["workKey"].(string)
			if keys[key] {
				t.Fatal("profile/permission scope merged")
			}
			keys[key] = true
			selector := out["selection"].(string)
			preimage, _ := json.Marshal([]string{"youtube-cold-start-r1", "fixture01", profile, selector, scope, "deployment-default", "initial", "0"})
			preimage = []byte(strings.ReplaceAll(strings.ReplaceAll(string(preimage), "\\u003e", ">"), "\\u003c", "<"))
			sum := sha256.Sum256(preimage)
			if key != hex.EncodeToString(sum[:]) {
				t.Fatalf("key does not match canonical SHA256: %s", key)
			}
			for k, v := range out {
				md[k] = fmt.Sprint(v)
			}
			req, err := phaseRun(t, audio, "source-resolve-request", now, map[string]any{}, md)
			if err != nil {
				t.Fatal(err)
			}
			body := req["msg"].(map[string]any)
			if body["work_timeout_seconds"] != int64(60) || body["timeout_seconds"] != int64(180) {
				t.Fatalf("request budget=%v", body)
			}
			args := body["args"].([]any)
			if audio && args[7] != "ba[ext=m4a]" {
				t.Fatalf("audio selector=%v", args)
			}
			if !audio && !strings.Contains(args[7].(string), "height>=1080") {
				t.Fatal("video selection changed")
			}
			refresh, err := phaseRun(t, audio, "refresh-request", now.Add(17*time.Second), map[string]any{}, md)
			if err != nil {
				t.Fatal(err)
			}
			if refresh["msg"].(map[string]any)["work_timeout_seconds"] != int64(43) {
				t.Fatal("refresh renewed deadline")
			}
			md["resolverAttempts"] = "2"
			if _, err := phaseRun(t, audio, "refresh-request", now, map[string]any{}, md); err == nil {
				t.Fatal("third resolver allowed")
			}
			md["resolverAttempts"] = "0"
			if _, err := phaseRun(t, audio, "source-resolve-request", now.Add(time.Minute), map[string]any{}, md); err == nil {
				t.Fatal("expired deadline spawned resolver")
			}
		}
	}
}

func TestColdStartAudioReadinessAndExpiry(t *testing.T) {
	now := time.Unix(1700000000, 0)
	for _, id := range []string{"normalize-source", "refresh-normalize"} {
		for _, single := range []bool{false, true} {
			a := map[string]any{"id": "fixture01", "url": "https://media.invalid/a?expire=1700003600", "ext": "m4a", "vcodec": "none", "acodec": "mp4a.40.2", "available_at": 1700000001.25, "http_headers": map[string]any{"X-Track": "audio"}}
			media := map[string]any{"id": "fixture01", "requested_formats": []any{map[string]any{"url": "https://media.invalid/v", "vcodec": "avc1", "acodec": "none", "available_at": "unselected-invalid"}, a}}
			if single {
				media = a
			}
			raw, _ := json.Marshal(media)
			out, err := phaseRun(t, true, id, now, map[string]any{"exit_code": 0, "stdout": string(raw)}, map[string]string{"videoId": "fixture01", "profile": "audio-m4a"})
			if err != nil {
				t.Fatal(err)
			}
			source := out["msg"].(map[string]any)["source"].(map[string]any)
			if _, ok := source["video"]; ok {
				t.Fatal("audio source contains video")
			}
			md := out["metadata"].(map[string]any)
			if md["sourceDelayMs"] != "1250" || md["leaseExpiresAtMs"] != "1700003300000" {
				t.Fatalf("readiness/expiry=%v", md)
			}
			a["url"] = "https://media.invalid/a?expire=1699999999"
			raw, _ = json.Marshal(a)
			if _, err := phaseRun(t, true, id, now, map[string]any{"exit_code": 0, "stdout": string(raw)}, map[string]string{"videoId": "fixture01", "profile": "audio-m4a"}); err == nil {
				t.Fatal("expired declared lease was granted fallback TTL")
			}
		}
	}
}

func TestColdStartWorkEntryLeaseValidation(t *testing.T) {
	now := time.Now()
	revision := strings.Repeat("a", 64)
	for _, tc := range []struct {
		name           string
		expires, ready int64
		profile, rev   string
		valid          bool
	}{
		{"valid", now.Add(time.Minute).UnixMilli(), 0, "avc-1080-m4a", revision, true},
		{"expired", now.Add(-time.Second).UnixMilli(), 0, "avc-1080-m4a", revision, false},
		{"not ready", now.Add(time.Minute).UnixMilli(), now.Add(time.Second).UnixMilli(), "avc-1080-m4a", revision, false},
		{"wrong profile", now.Add(time.Minute).UnixMilli(), 0, "audio-m4a", revision, false},
		{"invalid revision", now.Add(time.Minute).UnixMilli(), 0, "avc-1080-m4a", "invalid", false},
		{"lease differs from revision mapping", now.Add(time.Minute).UnixMilli(), 0, "avc-1080-m4a", revision, false},
		{"missing selected video", now.Add(time.Minute).UnixMilli(), 0, "avc-1080-m4a", revision, false},
		{"invalid duration", now.Add(time.Minute).UnixMilli(), 0, "avc-1080-m4a", revision, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := exampleLifecycleGraph(t, []string{"work-entry"}, nil)
			lease := map[string]any{"source": map[string]any{"sourceKey": "youtube:fixture01", "video": map[string]any{"url": "https://media.invalid/v"}, "audio": map[string]any{"url": "https://media.invalid/a"}}, "revision": tc.rev, "segments": []any{map[string]any{"duration": 5}}, "leaseExpiresAtMs": tc.expires, "readyAtMs": tc.ready, "profile": tc.profile}
			if tc.name == "missing selected video" {
				delete(lease["source"].(map[string]any), "video")
			}
			if tc.name == "invalid duration" {
				lease["segments"] = []any{map[string]any{"duration": 0}}
			}
			raw, _ := json.Marshal(lease)
			seed := types.NewMsgWithJsonData("{}")
			seed.Metadata.PutValue("videoId", "fixture01")
			engine.OnMsgAndWait(seed, types.WithStartNode("work-entry"), types.WithSkipTellNext(), types.WithOnEnd(func(ctx types.RuleContext, _ types.RuleMsg, err error, _ string) {
				if err != nil {
					t.Fatal(err)
				}
				ctx.ChainCache().Set("indexed-media:lease:fixture01:latest", string(raw), "1h")
				source, _ := json.Marshal(lease["source"])
				if tc.name == "lease differs from revision mapping" {
					source = []byte("different lease")
				}
				ctx.ChainCache().Set("indexed-media:lease:fixture01:"+tc.rev, string(source), "1h")
			}))
			engine.OnMsgAndWait(seed, types.WithStartNode("work-entry"), types.WithOnEnd(func(ctx types.RuleContext, msg types.RuleMsg, err error, _ string) {
				if err != nil {
					t.Fatal(err)
				}
				var out struct{ Cached bool }
				json.Unmarshal(msg.GetBytes(), &out)
				if out.Cached != tc.valid {
					t.Fatalf("cached=%v", out.Cached)
				}
				if !tc.valid && ctx.ChainCache().Has("indexed-media:lease:fixture01:latest") {
					t.Fatal("invalid effective lease not evicted")
				}
			}))
		})
	}
}

func TestColdStartM9NeverPublishesUnreadyParent(t *testing.T) {
	for _, state := range []string{"ready", "pending", "failed", "expired", "not_found"} {
		engine := exampleLifecycleGraph(t, []string{"work-success"}, nil)
		input := types.NewMsgWithJsonData(fmt.Sprintf("{\"state\":%q,\"resourceId\":%q}", state, strings.Repeat("b", 64)))
		engine.OnMsgAndWait(input, types.WithStartNode("work-success"), types.WithOnEnd(func(_ types.RuleContext, _ types.RuleMsg, err error, _ string) {
			if (err == nil) != (state == "ready") {
				t.Fatalf("%s: %v", state, err)
			}
		}))
	}
}

func TestColdStartLateLeaseSnapshotPreservesNewerLease(t *testing.T) {
	const prefix = "indexed-media:lease:fixture01:"
	const mapping = "indexed-media:manifest:youtube:fixture01:avc-1080-m4a:indexed-ts-v2"
	revision := strings.Repeat("a", 64)
	lease := func(suffix string) string {
		raw, _ := json.Marshal(map[string]any{"sourceKey": "youtube:fixture01", "video": map[string]any{"url": "https://media.invalid/v?lease=" + suffix, "container": "mp4", "codec": "avc1"}, "audio": map[string]any{"url": "https://media.invalid/a?lease=" + suffix, "container": "m4a", "codec": "mp4a"}})
		return string(raw)
	}
	a, b := lease("A"), lease("B")
	for _, invalidator := range []string{"source-invalidate", "refresh-source-invalidate"} {
		t.Run(invalidator, func(t *testing.T) {
			engine := exampleLifecycleGraph(t, []string{"parent-acquire-request", "produce-request", "manifest-response", invalidator}, nil)
			input := func(source, version string) types.RuleMsg {
				msg := types.NewMsgWithJsonData("{\"revision\":\"" + revision + "\",\"segments\":[{\"duration\":5}]}")
				msg.Metadata.PutValue("videoId", "fixture01")
				msg.Metadata.PutValue("revision", revision)
				msg.Metadata.PutValue("source", source)
				msg.Metadata.PutValue("sourceResolvedAtMs", version)
				msg.Metadata.PutValue("maxBytes", "1024")
				msg.Metadata.PutValue("stagingDir", "staging")
				msg.Metadata.PutValue("publishBy", "2030-01-01T00:00:00Z")
				msg.Metadata.PutValue("leaseExpiresAtMs", fmt.Sprint(time.Now().Add(time.Hour).UnixMilli()))
				return msg
			}
			engine.OnMsgAndWait(input(b, "2000"), types.WithStartNode("parent-acquire-request"), types.WithOnEnd(func(ctx types.RuleContext, _ types.RuleMsg, err error, _ string) {
				if err != nil {
					t.Fatal(err)
				}
				ctx.ChainCache().Set(mapping, "manifest-B", "1h")
			}))
			check := func(ctx types.RuleContext) {
				t.Helper()
				value, err := ctx.ChainCache().Get(prefix + revision)
				if err != nil || value != b {
					t.Errorf("newer alias lost: %v %v", value, err)
					return
				}
				value, err = ctx.ChainCache().Get(prefix + "latest")
				if err != nil {
					t.Error(err)
					return
				}
				var pointer struct {
					Source       json.RawMessage
					ResolvedAtMs int64
				}
				json.Unmarshal([]byte(value.(string)), &pointer)
				if string(pointer.Source) != b || pointer.ResolvedAtMs != 2000 {
					t.Error("newer pointer overwritten")
					return
				}
				value, err = ctx.ChainCache().Get(mapping)
				if err != nil || value != "manifest-B" {
					t.Error("newer manifest invalidated")
					return
				}
			}
			// A's inspection/production continuation arrives after B is cached.
			for _, writer := range []string{"parent-acquire-request", "produce-request"} {
				engine.OnMsgAndWait(input(a, "1000"), types.WithStartNode(writer), types.WithOnEnd(func(ctx types.RuleContext, _ types.RuleMsg, err error, _ string) {
					if err != nil {
						t.Error(err)
						return
					}
					check(ctx)
				}))
			}
			old := input(a, "1000")
			old.SetData("{\"state\":\"ready\",\"resourceId\":\"" + strings.Repeat("b", 64) + "\"}")
			old.Metadata.PutValue("manifest", "#EXTM3U\n/0.ts\n")
			engine.OnMsgAndWait(old, types.WithStartNode("manifest-response"), types.WithOnEnd(func(ctx types.RuleContext, _ types.RuleMsg, err error, _ string) {
				if err != nil {
					t.Fatal(err)
				}
				check(ctx)
			}))
			old = input(a, "1000")
			old.SetData("{\"kind\":\"source_stale\"}")
			engine.OnMsgAndWait(old, types.WithStartNode(invalidator), types.WithOnEnd(func(ctx types.RuleContext, _ types.RuleMsg, err error, _ string) {
				if err != nil {
					t.Fatal(err)
				}
				check(ctx)
			}))
			current := input(b, "2000")
			current.SetData("{\"kind\":\"source_stale\"}")
			engine.OnMsgAndWait(current, types.WithStartNode(invalidator), types.WithOnEnd(func(ctx types.RuleContext, _ types.RuleMsg, err error, _ string) {
				if err != nil {
					t.Fatal(err)
				}
				for _, key := range []string{prefix + revision, prefix + "latest", mapping} {
					if ctx.ChainCache().Has(key) {
						t.Fatalf("current failed lease retained: %s", key)
					}
				}
			}))
		})
	}
}

// The declared core predates AtomicCache. Ordinary tests exercise shipped
// policy against a sequential fixture for that new capability. Actual cache
// synchronization and the real Goja bridge are tested with the integration tag.
// This prelude is never written to a shipped graph or used by phaseEngine.
func exampleAtomicUnitScript(script string) string {
	if !strings.Contains(script, "CompareAndMutate") || strings.Contains(script, "var fixtureRawCache=") {
		return script
	}
	prelude := "var fixtureRawCache=$ctx.ChainCache(),fixtureCache={Has:function(k){return fixtureRawCache.Has(k);},Get:function(k){return fixtureRawCache.Get(k);},Set:function(k,v,t){return fixtureRawCache.Set(k,v,t);},Delete:function(k){return fixtureRawCache.Delete(k);},CompareAndMutate:function(expected,missing,updates,deletes,ttl){var keys=Object.keys(expected);for(var i=0;i<keys.length;i++){var key=keys[i];if(!fixtureRawCache.Has(key)||JSON.stringify(fixtureRawCache.Get(key))!==JSON.stringify(expected[key]))return false;}for(var j=0;j<missing.length;j++)if(fixtureRawCache.Has(missing[j]))return false;var changes=Object.keys(updates);for(var n=0;n<changes.length;n++)fixtureRawCache.Set(changes[n],updates[changes[n]],ttl);for(var d=0;d<deletes.length;d++)fixtureRawCache.Delete(deletes[d]);return true;}};"
	return prelude + strings.ReplaceAll(script, "$ctx.ChainCache()", "fixtureCache")
}

func exampleAtomicUnitNode(t *testing.T, raw json.RawMessage) json.RawMessage {
	t.Helper()
	var node map[string]any
	if err := json.Unmarshal(raw, &node); err != nil {
		t.Fatal(err)
	}
	if cfg, ok := node["configuration"].(map[string]any); ok {
		if script, ok := cfg["jsScript"].(string); ok {
			cfg["jsScript"] = exampleAtomicUnitScript(script)
		}
	}
	out, err := json.Marshal(node)
	if err != nil {
		t.Fatal(err)
	}
	return out
}
