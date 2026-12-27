package main

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dop251/goja"
	"github.com/rulego/rulego/api/types"
)

var exampleReadinessBranches = []struct {
	normalize, delay, inspect, failure string
}{
	{"normalize-source", "source-availability-delay", "inspect", "resolution-failure-switch"},
	{"refresh-normalize", "refresh-availability-delay", "refresh-inspect", "production-fail-request"},
}

// Timestamp arguments are JSON literals; an empty argument omits the field.
// Keeping the resolver's stdout as JSON also exercises Goja's rejection of
// numbers outside float64 range, before the normalizer can validate the field.
func exampleReadinessInput(videoAt, audioAt, extraFormats string) types.RuleMsg {
	availability := func(value string) string {
		if value == "" {
			return ""
		}
		return ",\"available_at\":" + value
	}
	media := fmt.Sprintf(`{"id":"fixture01","requested_formats":[{"url":"https://media.invalid/video","ext":"mp4","vcodec":"avc1.64002a","acodec":"none","http_headers":{"X-Track":"video"}%s},{"url":"https://media.invalid/audio","ext":"m4a","vcodec":"none","acodec":"mp4a.40.2","http_headers":{"X-Track":"audio"}%s}%s]}`,
		availability(videoAt), availability(audioAt), extraFormats)
	body, _ := json.Marshal(map[string]any{"exit_code": 0, "stdout": media})
	input := types.NewMsgWithJsonData(string(body))
	input.Metadata.PutValue("videoId", "fixture01")
	input.Metadata.PutValue("sourceDelayMs", "500") // A previous traversal must never supply the wait.
	return input
}

func TestExampleSourceReadinessPolicy(t *testing.T) {
	const nowSeconds = 1700000000
	epoch := func(offset float64) string {
		return strconv.FormatFloat(nowSeconds+offset, 'f', -1, 64)
	}
	tests := []struct {
		name, video, audio, extra, delay, failure string
	}{
		{name: "missing overwrites prior wait", delay: "0"},
		{name: "zero", video: "0", audio: "0", delay: "0"},
		{name: "past", video: epoch(-2), audio: epoch(-1), delay: "0"},
		{name: "present now", video: epoch(0), delay: "0"},
		{name: "video only timestamp", video: epoch(1), delay: "1000"},
		{name: "audio only timestamp", audio: epoch(2), delay: "2000"},
		{name: "later video", video: epoch(2), audio: epoch(1), delay: "2000"},
		{name: "later audio", video: epoch(1), audio: epoch(2), delay: "2000"},
		{name: "fraction rounds up", video: epoch(0.00025), delay: "1"},
		{name: "fractional maximum", video: epoch(1.25), audio: epoch(2.50025), delay: "2501"},
		{name: "budget inclusive", video: epoch(30), delay: "30000"},
		{name: "budget exceeded", audio: epoch(30.00025), failure: "source_readiness_wait_exceeded"},
		{name: "conversion overflow", video: "1e308", failure: "source_readiness_wait_exceeded"},
		{name: "unselected timestamps ignored", video: epoch(1), audio: epoch(2), delay: "2000",
			extra: `,{"vcodec":"avc1","acodec":"none","available_at":9999999999},{"vcodec":"none","acodec":"mp4a","available_at":"private-invalid-sentinel"}`},
	}
	for _, invalid := range []string{"null", `"private-invalid-sentinel"`, "true", "[]", "{}", "-1", "1e309", "-1e309"} {
		for _, track := range []string{"video", "audio"} {
			tc := struct{ name, video, audio, extra, delay, failure string }{
				name: track + " invalid " + invalid, failure: "source_available_at_invalid",
			}
			if invalid == "1e309" || invalid == "-1e309" {
				tc.failure = "cannot unmarshal number"
			}
			if track == "video" {
				tc.video = invalid
			} else {
				tc.audio = invalid
			}
			tests = append(tests, tc)
		}
	}
	for _, branch := range exampleReadinessBranches {
		var node struct {
			Configuration struct{ JsScript string }
		}
		if err := json.Unmarshal(exampleScriptNodes(t, branch.normalize)[branch.normalize], &node); err != nil {
			t.Fatal(err)
		}
		for _, tc := range tests {
			t.Run(branch.normalize+"/"+tc.name, func(t *testing.T) {
				vm := goja.New()
				vm.SetTimeSource(func() time.Time { return time.Unix(nowSeconds, 0) })
				value, err := vm.RunString("(function(msg,metadata,msgType,dataType){" + node.Configuration.JsScript + "})")
				if err != nil {
					t.Fatal(err)
				}
				run, ok := goja.AssertFunction(value)
				if !ok {
					t.Fatal("normalizer did not compile as a function")
				}
				input := exampleReadinessInput(tc.video, tc.audio, tc.extra)
				var resolver map[string]any
				if err := json.Unmarshal(input.GetBytes(), &resolver); err != nil {
					t.Fatal(err)
				}
				value, err = run(goja.Undefined(), vm.ToValue(resolver), vm.ToValue(map[string]any{
					"videoId": "fixture01", "sourceDelayMs": "500",
				}), vm.ToValue(""), vm.ToValue("JSON"))
				if tc.failure != "" {
					if err == nil || !strings.Contains(err.Error(), tc.failure) || strings.Contains(err.Error(), "private-invalid-sentinel") {
						t.Fatalf("error = %v, want safe %s", err, tc.failure)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				raw, err := json.Marshal(value.Export())
				if err != nil {
					t.Fatal(err)
				}
				var result struct {
					Msg      inspectRequest
					Metadata map[string]string
				}
				if err := json.Unmarshal(raw, &result); err != nil {
					t.Fatal(err)
				}
				if got := result.Metadata["sourceDelayMs"]; got != tc.delay {
					t.Fatalf("delay = %q, want %q", got, tc.delay)
				}
				if result.Msg.Operation != "inspect" || result.Msg.Source.SourceKey != "youtube:fixture01" ||
					result.Msg.Source.Video.URL != "https://media.invalid/video" || result.Msg.Source.Audio.URL != "https://media.invalid/audio" ||
					result.Msg.Source.Video.Headers["X-Track"] != "video" || result.Msg.Source.Audio.Headers["X-Track"] != "audio" {
					t.Fatalf("selection changed: %#v", result.Msg)
				}
				// Availability belongs to the composition, not the generic lease schema.
				source, err := json.Marshal(result.Msg.Source)
				if err != nil {
					t.Fatal(err)
				}
				var stored, normalized any
				if err := json.Unmarshal([]byte(result.Metadata["source"]), &stored); err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(source, &normalized); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(stored, normalized) || strings.Contains(string(raw), "available_at") {
					t.Fatalf("normalizer changed the lease schema: %s", raw)
				}
			})
		}
	}
}

func TestExampleSourceReadinessEdges(t *testing.T) {
	raw, err := os.ReadFile("examples/youtube-hls/chain.json")
	if err != nil {
		t.Fatal(err)
	}
	var example struct {
		Metadata struct {
			Nodes []struct {
				ID, Type      string
				Configuration map[string]any
			}
			Connections []map[string]string
		}
	}
	if err := json.Unmarshal(raw, &example); err != nil {
		t.Fatal(err)
	}
	for _, branch := range exampleReadinessBranches {
		t.Run(branch.normalize, func(t *testing.T) {
			found := 0
			for _, node := range example.Metadata.Nodes {
				if node.ID == branch.delay {
					found++
					want := map[string]any{"delayMs": "$" + "{metadata.sourceDelayMs}", "overwrite": false, "maxPendingMsgs": float64(64)}
					if node.Type != "delay" || !reflect.DeepEqual(node.Configuration, want) {
						t.Fatalf("readiness node = %#v", node)
					}
				}
			}
			if found != 1 {
				t.Fatalf("delay node count = %d", found)
			}
			// Compare every outgoing edge, not just the existence of a good edge.
			// A parallel Success edge would let an inspect bypass the wait.
			for _, id := range []string{branch.normalize, branch.delay} {
				wantTarget := branch.delay
				if id == branch.delay {
					wantTarget = branch.inspect
				}
				got := make(map[string][]string)
				for _, edge := range example.Metadata.Connections {
					if edge["fromId"] == id {
						got[edge["type"]] = append(got[edge["type"]], edge["toId"])
					}
				}
				want := map[string][]string{types.Success: {wantTarget}, types.Failure: {branch.failure}}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("outgoing %s = %#v, want %#v", id, got, want)
				}
			}
			for _, target := range []string{branch.delay, branch.inspect} {
				var incoming []map[string]string
				for _, edge := range example.Metadata.Connections {
					if edge["toId"] == target {
						incoming = append(incoming, edge)
					}
				}
				from := branch.normalize
				if target == branch.inspect {
					from = branch.delay
				}
				want := []map[string]string{{"fromId": from, "toId": target, "type": types.Success}}
				if !reflect.DeepEqual(incoming, want) {
					t.Fatalf("incoming %s = %#v, want %#v", target, incoming, want)
				}
			}
		})
	}
}

func TestExampleSourceReadinessNativeGraph(t *testing.T) {
	for _, branch := range exampleReadinessBranches {
		t.Run(branch.normalize, func(t *testing.T) {
			engine := exampleLifecycleGraph(t, []string{
				branch.normalize, branch.delay, branch.inspect,
				"resolution-failure-switch", "production-fail-request", "request-error",
			}, map[string]string{
				branch.inspect: "return {msg:{operation:'observed',readAt:Date.now()},metadata:metadata,msgType:msgType,dataType:'JSON'};",
			})
			cases := []string{"later video", "later audio", "missing overwrites prior wait", "invalid timestamp", "excessive wait", "delay failure"}
			if branch.normalize == "normalize-source" {
				cases = append(cases, "request delay failure")
			}
			for _, name := range cases {
				t.Run(name, func(t *testing.T) {
					start := branch.normalize
					input := exampleReadinessInput("", "", "")
					var readyAt int64
					switch name {
					case "later video", "later audio":
						readyAt = time.Now().Add(150 * time.Millisecond).UnixMilli()
						early := strconv.FormatFloat(float64(readyAt-75)/1000, 'f', 3, 64)
						late := strconv.FormatFloat(float64(readyAt)/1000, 'f', 3, 64)
						if name == "later video" {
							input = exampleReadinessInput(late, early, "")
						} else {
							input = exampleReadinessInput(early, late, "")
						}
					case "invalid timestamp":
						input = exampleReadinessInput("null", "", "")
					case "excessive wait":
						input = exampleReadinessInput(strconv.FormatInt(time.Now().Add(time.Minute).Unix(), 10), "", "")
					case "delay failure", "request delay failure":
						start = branch.delay
						input.Metadata.PutValue("sourceDelayMs", "invalid")
					}
					failure := name == "invalid timestamp" || name == "excessive wait" || name == "delay failure"
					if failure {
						input.Metadata.PutValue("resourceId", "resource")
						input.Metadata.PutValue("generation", "generation")
					}
					type outcome struct {
						msg types.RuleMsg
						err error
					}
					done := make(chan outcome, 1)
					engine.OnMsg(input, types.WithStartNode(start), types.WithOnEnd(func(_ types.RuleContext, msg types.RuleMsg, err error, _ string) {
						done <- outcome{msg, err}
					}))
					select {
					case result := <-done:
						if name == "request delay failure" {
							if result.err == nil || !strings.Contains(result.err.Error(), "node=request-error") || !strings.Contains(result.err.Error(), "source resolution failed") {
								t.Fatalf("delay failure did not reach request-error: %v", result.err)
							}
							return
						}
						if result.err != nil {
							t.Fatal(result.err)
						}
						var body struct {
							Operation, ResourceID, Generation string
							ReadAt                            int64
						}
						if err := json.Unmarshal(result.msg.GetBytes(), &body); err != nil {
							t.Fatal(err)
						}
						if failure {
							if body.Operation != "fail" || body.ResourceID != "resource" || body.Generation != "generation" {
								t.Fatalf("failure bypassed production cleanup: %s", result.msg.GetData())
							}
						} else if body.Operation != "observed" || body.ReadAt < readyAt {
							t.Fatalf("inspect at %d before %d: %s", body.ReadAt, readyAt, result.msg.GetData())
						} else if name == "missing overwrites prior wait" && result.msg.Metadata.GetValue("sourceDelayMs") != "0" {
							t.Fatalf("stale wait survived normalization: %v", result.msg.Metadata)
						}
						if readyAt != 0 {
							delay, err := strconv.Atoi(result.msg.Metadata.GetValue("sourceDelayMs"))
							if err != nil || delay <= 0 {
								t.Fatalf("timing test did not exercise a positive native wait: %d, %v", delay, err)
							}
						}
					case <-time.After(2 * time.Second):
						t.Fatal("readiness traversal did not complete")
					}
				})
			}
		})
	}
}
