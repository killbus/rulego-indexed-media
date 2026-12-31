//go:build cold_start_integration

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rulego/rulego/api/types"
	"github.com/rulego/rulego/utils/cache"
)

// Pause the caller before the real comparison. B publishes after A captured
// its snapshots; real MemoryCache must reject A without a partial mutation.
// The native engine, NamespaceCache and Goja bridge are not replaced.
type phaseBlockedCache struct {
	*cache.MemoryCache
	block     atomic.Bool
	conflicts atomic.Int32
	entered   chan struct{}
	release   chan struct{}
	once      sync.Once
}

func (c *phaseBlockedCache) unblock() { c.once.Do(func() { close(c.release) }) }
func (c *phaseBlockedCache) CompareAndMutate(expected map[string]interface{}, missing []string, updates map[string]interface{}, deletes []string, ttl string) (bool, error) {
	if (len(updates) > 0 || len(deletes) > 0) && c.block.CompareAndSwap(true, false) {
		c.entered <- struct{}{}
		select {
		case <-c.release:
		case <-time.After(3 * time.Second):
			return false, errors.New("fixture atomic pause exceeded")
		}
	}
	ok, err := c.MemoryCache.CompareAndMutate(expected, missing, updates, deletes, ttl)
	if err == nil && !ok {
		c.conflicts.Add(1)
	}
	return ok, err
}

func TestColdStartAtomicOldCallbackCannotMutateNewSnapshot(t *testing.T) {
	for _, operation := range []string{"produce-request", "manifest-response", "source-invalidate", "refresh-source-invalidate"} {
		t.Run(operation, func(t *testing.T) {
			memory := &phaseBlockedCache{MemoryCache: cache.NewMemoryCache(time.Minute), entered: make(chan struct{}, 1), release: make(chan struct{})}
			t.Cleanup(memory.StopGC)
			defer memory.unblock()
			engine := phaseEngine(t, true, phaseFixtureResponse, memory)
			const prefix = "indexed-media:lease:fixture01:audio-m4a:indexed-ts-v2:"
			const mapping = "indexed-media:manifest:youtube:fixture01:audio-m4a:indexed-ts-v2"
			revision := strings.Repeat("a", 64)
			lease := func(id string) string {
				raw, _ := json.Marshal(map[string]any{"sourceKey": "youtube:fixture01", "audio": map[string]any{"url": "https://media.invalid/a?lease=" + id, "container": "m4a", "codec": "mp4a"}})
				return string(raw)
			}
			a, b := lease("A"), lease("B")
			input := func(source, version string) types.RuleMsg {
				msg := types.NewMsgWithJsonData("{\"revision\":\"" + revision + "\",\"segments\":[{\"duration\":5}]}")
				for key, value := range map[string]string{"videoId": "fixture01", "revision": revision, "source": source, "sourceResolvedAtMs": version, "profile": "audio-m4a", "routeBase": "/youtube-audio/", "leaseCachePrefix": prefix, "effectiveLeaseCacheKey": prefix + "latest", "manifestCacheKey": mapping, "leaseExpiresAtMs": fmt.Sprint(time.Now().Add(time.Hour).UnixMilli()), "maxBytes": "1024", "stagingDir": "staging", "publishBy": "2030-01-01T00:00:00Z", "segment": "1"} {
					msg.Metadata.PutValue(key, value)
				}
				return msg
			}
			invoke := func(start string, msg types.RuleMsg, after func(types.RuleContext)) <-chan phaseResult {
				ch := make(chan phaseResult, 1)
				engine.OnMsg(msg, types.WithStartNode(start), types.WithSkipTellNext(), types.WithOnEnd(func(ctx types.RuleContext, out types.RuleMsg, err error, _ string) {
					if err == nil && after != nil {
						after(ctx)
					}
					ch <- phaseResult{out, err}
				}))
				return ch
			}
			if r := phaseReceive(t, invoke("parent-acquire-request", input(a, "1000"), func(ctx types.RuleContext) { ctx.ChainCache().Set(mapping, "manifest-A", "1h") })); r.err != nil {
				t.Fatal(r.err)
			}
			memory.block.Store(true)
			old := input(a, "1000")
			if operation == "manifest-response" {
				old.SetData("{\"state\":\"ready\",\"resourceId\":\"" + strings.Repeat("b", 64) + "\"}")
				old.Metadata.PutValue("manifest", "#EXTM3U\n/0.ts\n")
			} else if operation != "produce-request" {
				old.SetData("{\"kind\":\"source_stale\"}")
			}
			oldResult := invoke(operation, old, nil)
			select {
			case <-memory.entered:
			case <-time.After(time.Second):
				t.Fatal("old callback did not reach real atomic bridge")
			}
			if r := phaseReceive(t, invoke("parent-acquire-request", input(b, "2000"), func(ctx types.RuleContext) { ctx.ChainCache().Set(mapping, "manifest-B", "1h") })); r.err != nil {
				t.Fatal(r.err)
			}
			memory.unblock()
			if r := phaseReceive(t, oldResult); r.err != nil {
				t.Fatal(r.err)
			}
			if memory.conflicts.Load() != 1 {
				t.Fatalf("expected one rejected old transaction: %d", memory.conflicts.Load())
			}
			var checkErr error
			check := func(ctx types.RuleContext) {
				value, err := ctx.ChainCache().Get(prefix + revision)
				if err != nil || value != b {
					checkErr = errors.New("new alias overwritten")
					return
				}
				value, err = ctx.ChainCache().Get(prefix + "latest")
				if err != nil {
					checkErr = err
					return
				}
				var pointer struct {
					Source       json.RawMessage
					ResolvedAtMs int64
				}
				json.Unmarshal([]byte(value.(string)), &pointer)
				if string(pointer.Source) != b || pointer.ResolvedAtMs != 2000 {
					checkErr = errors.New("new pointer overwritten")
					return
				}
				value, err = ctx.ChainCache().Get(mapping)
				if err != nil || value != "manifest-B" {
					checkErr = errors.New("new manifest invalidated")
				}
			}
			if r := phaseReceive(t, invoke("parent-acquire-request", input(a, "1000"), check)); r.err != nil {
				t.Fatal(r.err)
			}
			if checkErr != nil {
				t.Fatal(checkErr)
			}
			current := input(b, "2000")
			current.SetData("{\"kind\":\"source_stale\"}")
			if r := phaseReceive(t, invoke("source-invalidate", current, func(ctx types.RuleContext) {
				for _, key := range []string{prefix + revision, prefix + "latest", mapping} {
					if ctx.ChainCache().Has(key) {
						checkErr = fmt.Errorf("current stale lease retained: %s", key)
					}
				}
			})); r.err != nil {
				t.Fatal(r.err)
			}
			if checkErr != nil {
				t.Fatal(checkErr)
			}
		})
	}
}

// Publish through the real atomic cache after Get has captured the old latest
// value, before Goja can read the revision alias. Each individual read is valid;
// the graph must reject a read set spanning two coherent publications.
type phaseReadPublicationCache struct {
	*cache.MemoryCache
	latestKey    string
	publish      func() error
	armed        atomic.Bool
	conflicts    atomic.Int32
	mutations    atomic.Int32
	publications atomic.Int32
}

func (c *phaseReadPublicationCache) Get(key string) (interface{}, error) {
	value, err := c.MemoryCache.Get(key)
	if err == nil && strings.HasSuffix(key, c.latestKey) && c.armed.CompareAndSwap(true, false) {
		err = c.publish()
		c.publications.Add(1)
	}
	return value, err
}

func (c *phaseReadPublicationCache) CompareAndMutate(expected map[string]interface{}, missing []string, updates map[string]interface{}, deletes []string, ttl string) (bool, error) {
	if len(updates) > 0 || len(deletes) > 0 {
		c.mutations.Add(1)
	}
	ok, err := c.MemoryCache.CompareAndMutate(expected, missing, updates, deletes, ttl)
	if err == nil && !ok {
		c.conflicts.Add(1)
	}
	return ok, err
}

func TestColdStartCachedMemberReadCoherence(t *testing.T) {
	for _, audio := range []bool{false, true} {
		for _, state := range []string{"valid", "expired", "unready", "changing"} {
			t.Run(fmt.Sprintf("audio=%v/%s", audio, state), func(t *testing.T) {
				profile := "avc-1080-m4a"
				if audio {
					profile = "audio-m4a"
				}
				prefix := "indexed-media:lease:fixture01:" + profile + ":indexed-ts-v2:"
				latestKey := prefix + "latest"
				revision := strings.Repeat("a", 64)
				aliasKey := prefix + revision
				mapping := "indexed-media:manifest:youtube:fixture01:" + profile + ":indexed-ts-v2"
				memory := &phaseReadPublicationCache{MemoryCache: cache.NewMemoryCache(time.Minute), latestKey: latestKey}
				t.Cleanup(memory.StopGC)
				engine := phaseEngine(t, audio, phaseFixtureResponse, memory)
				lease := func(id string) string {
					source := map[string]any{"sourceKey": "youtube:fixture01", "audio": map[string]any{"url": "https://media.invalid/a?lease=" + id, "container": "m4a", "codec": "mp4a"}}
					if !audio {
						source["video"] = map[string]any{"url": "https://media.invalid/v?lease=" + id, "container": "mp4", "codec": "avc1"}
					}
					raw, _ := json.Marshal(source)
					return string(raw)
				}
				a, b := lease("A"), lease("B")
				expiresA := time.Now().Add(time.Hour).UnixMilli()
				expiresB, readyB := expiresA+1000, int64(0)
				if state == "expired" {
					expiresB = time.Now().Add(-time.Minute).UnixMilli()
				}
				if state == "unready" {
					readyB = time.Now().Add(time.Hour).UnixMilli()
				}
				input := types.NewMsgWithJsonData("{}")
				for key, value := range map[string]string{"videoId": "fixture01", "revision": revision, "profile": profile, "leaseCachePrefix": prefix, "effectiveLeaseCacheKey": latestKey, "manifestCacheKey": mapping, "segment": "1", "maxBytes": "1024", "stagingDir": "staging", "publishBy": "2030-01-01T00:00:00Z"} {
					input.Metadata.PutValue(key, value)
				}
				invoke := func(start string, msg types.RuleMsg, after func(types.RuleContext)) phaseResult {
					ch := make(chan phaseResult, 1)
					engine.OnMsg(msg, types.WithStartNode(start), types.WithSkipTellNext(), types.WithOnEnd(func(ctx types.RuleContext, out types.RuleMsg, err error, _ string) {
						if err == nil && after != nil {
							after(ctx)
						}
						ch <- phaseResult{out, err}
					}))
					return phaseReceive(t, ch)
				}
				var chainCache types.Cache
				seed := input.Copy()
				seed.SetData("{\"revision\":\"" + revision + "\",\"segments\":[{\"duration\":5}]}")
				seed.Metadata.PutValue("source", a)
				seed.Metadata.PutValue("sourceResolvedAtMs", "1000")
				seed.Metadata.PutValue("leaseExpiresAtMs", fmt.Sprint(expiresA))
				if r := invoke("parent-acquire-request", seed, func(ctx types.RuleContext) { chainCache = ctx.ChainCache() }); r.err != nil {
					t.Fatal(r.err)
				}
				atomicCache := chainCache.(types.AtomicCache)
				if ok, err := atomicCache.CompareAndMutate(nil, nil, map[string]interface{}{mapping: "manifest-A"}, nil, "1h"); err != nil || !ok {
					t.Fatalf("seed manifest: %v %v", ok, err)
				}
				memory.publish = func() error {
					resolvedAt := 2000 + memory.publications.Load()
					raw, _ := json.Marshal(map[string]any{"source": json.RawMessage(b), "revision": revision, "segments": []any{map[string]any{"duration": 5}}, "resolvedAtMs": resolvedAt, "leaseExpiresAtMs": expiresB, "readyAtMs": readyB, "profile": profile})
					ok, err := atomicCache.CompareAndMutate(nil, nil, map[string]interface{}{latestKey: string(raw), aliasKey: b, mapping: "manifest-B"}, nil, "1h")
					if err == nil && !ok {
						err = errors.New("fixture publication rejected")
					}
					if state == "changing" {
						memory.armed.Store(true)
					}
					return err
				}
				memory.armed.Store(true)
				produced := invoke("cached-produce-request", input.Copy(), nil)
				if state != "valid" {
					want := "invalid cached lease"
					if state == "changing" {
						want = "lease_cache_conflict"
						if n := memory.publications.Load(); n != 3 {
							t.Errorf("read attempts were not bounded at three: %d", n)
						}
					}
					if produced.err == nil || !strings.Contains(produced.err.Error(), want) {
						t.Fatalf("%s cached B accepted: %v", state, produced.err)
					}
					return
				}
				if produced.err != nil {
					t.Fatal(produced.err)
				}
				var request struct{ Source json.RawMessage }
				if err := json.Unmarshal(produced.msg.GetBytes(), &request); err != nil || string(request.Source) != b {
					t.Fatalf("complete B lease not used: %s %v", request.Source, err)
				}
				if got := produced.msg.Metadata.GetValue("sourceResolvedAtMs"); got != "2000" {
					t.Errorf("B lease carried A timestamp: %s", got)
				}
				if got := produced.msg.Metadata.GetValue("leaseExpiresAtMs"); got != fmt.Sprint(expiresB) {
					t.Errorf("B expiry not propagated: %s", got)
				}
				if memory.publications.Load() != 1 || memory.conflicts.Load() != 1 {
					t.Errorf("publication/read conflict counts=%d/%d", memory.publications.Load(), memory.conflicts.Load())
				}
				before := memory.mutations.Load()
				old := seed.Copy()
				old.SetData("{\"kind\":\"source_stale\"}")
				if r := invoke("source-invalidate", old, nil); r.err != nil {
					t.Fatal(r.err)
				}
				for key, want := range map[string]string{aliasKey: b, mapping: "manifest-B"} {
					if got, err := chainCache.Get(key); err != nil || got != want {
						t.Fatalf("old A removed B key %s: %v %v", key, got, err)
					}
				}
				if !chainCache.Has(latestKey) || memory.mutations.Load() != before {
					t.Fatal("old A mutated current B publication")
				}
				current := produced.msg.Copy()
				current.SetData("{\"kind\":\"source_stale\"}")
				if r := invoke("source-invalidate", current, nil); r.err != nil {
					t.Fatal(r.err)
				}
				for _, key := range []string{aliasKey, latestKey, mapping} {
					if chainCache.Has(key) {
						t.Errorf("current stale B retained key %s", key)
					}
				}
				if got := memory.mutations.Load() - before; got != 1 {
					t.Errorf("current stale B atomic mutation count=%d", got)
				}
			})
		}
	}
}
