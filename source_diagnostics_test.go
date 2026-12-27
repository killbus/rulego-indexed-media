package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rulego/rulego"
	"github.com/rulego/rulego/api/types"
)

type diagnosticResultContext struct {
	nodeResultContext
	err error
}

func (ctx *diagnosticResultContext) TellFailure(msg types.RuleMsg, err error) {
	ctx.nodeResultContext.TellFailure(msg, err)
	ctx.err = err
}

func testURLHash(raw string) string {
	hash := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(hash[:])
}

func TestNodeSourceHTTPDiagnostics(t *testing.T) {
	for _, operation := range []string{"inspect", "produce"} {
		for _, role := range []string{"video", "audio"} {
			for _, status := range []int{401, 403, 404, 410} {
				t.Run(fmt.Sprintf("%s/%s/%d", operation, role, status), func(t *testing.T) {
					root := t.TempDir()
					staging := filepath.Join(root, "generation")
					if err := os.Mkdir(staging, 0o700); err != nil {
						t.Fatal(err)
					}
					node := &indexedMediaNode{}
					if err := node.Init(rulego.NewConfig(), types.Configuration{
						"root": root, "ffmpegAddress": "127.0.0.1:1", "ffmpegSecret": "test",
					}); err != nil {
						t.Fatal(err)
					}
					defer node.Destroy()
					manager, err := node.GetSafely()
					if err != nil {
						t.Fatal(err)
					}
					// No role name in either URL: diagnostics must use the selected track.
					source := testLease(
						"https://user-SENTINEL:password-SENTINEL@media.invalid/object-one?signature=query-SENTINEL",
						"https://user-SENTINEL:password-SENTINEL@media.invalid/object-two?signature=query-SENTINEL")
					for _, track := range source.selectedTracks() {
						track.representation.Headers["Authorization"] = "Bearer auth-SENTINEL"
						track.representation.Headers["Cookie"] = "cookie-SENTINEL"
						track.representation.Headers["Range"] = "range-header-SENTINEL"
					}
					target := source.Video
					if role == "audio" {
						target = source.Audio
					}
					wantRange := sourceByteRange{Start: 0, End: 65535}
					revision := strings.Repeat("b", 64)
					if operation == "produce" {
						// Exercise streaming media reads after cached inspection and init read.
						wantRange = sourceByteRange{Start: 8, End: 10}
						manager.bundles[leaseKey(source)] = testBundle(source, revision)
					}
					var rejected atomic.Int32
					manager.client = &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
						if request.Header.Get("Range") == "range-header-SENTINEL" {
							t.Error("caller overrode the bounded range")
						}
						if request.URL.String() == target.URL && request.Header.Get("Range") == fmt.Sprintf("bytes=%d-%d", wantRange.Start, wantRange.End) {
							rejected.Add(1)
							response := response(status, "body-SENTINEL")
							response.Status = "status-text-SENTINEL"
							response.Header.Set("Set-Cookie", "response-cookie-SENTINEL")
							response.Header.Set("Location", "https://redirect-SENTINEL.invalid/private")
							return response, nil
						}
						if operation == "inspect" {
							return fixtureResponse(request, indexedFixture(true)), nil
						}
						return fixtureResponse(request, []byte("initdataVID")), nil
					})}
					request := map[string]any{"operation": operation, "source": source}
					if operation == "produce" {
						request["expectedRevision"], request["segment"] = revision, 0
						request["stagingDir"], request["maxBytes"] = staging, 1024
						request["publishBy"] = time.Now().Add(time.Minute)
					}
					body, err := json.Marshal(request)
					if err != nil {
						t.Fatal(err)
					}
					ctx := &diagnosticResultContext{}
					node.OnMsg(ctx, types.NewMsgWithJsonData(string(body)))
					if ctx.relation != types.Failure || ctx.err == nil || ctx.err.Error() != "source lease was rejected" || rejected.Load() != 1 {
						t.Fatalf("relation=%s err=%v rejections=%d", ctx.relation, ctx.err, rejected.Load())
					}
					var failure nodeError
					if err := json.Unmarshal(ctx.output.GetBytes(), &failure); err != nil {
						t.Fatal(err)
					}
					want := sourceHTTPDiagnostics{HTTPStatus: status, Track: role, Range: wantRange, URLSHA256: testURLHash(target.URL)}
					if failure.Kind != "source_stale" || failure.Message != "source lease was rejected" || failure.Diagnostics == nil || *failure.Diagnostics != want {
						t.Fatalf("failure=%+v diagnostics=%+v want=%+v", failure, failure.Diagnostics, want)
					}
					for _, secret := range []string{"SENTINEL", "media.invalid", "object-one", "object-two", "https://", "Authorization", "Cookie"} {
						if strings.Contains(ctx.output.GetData(), secret) || strings.Contains(ctx.err.Error(), secret) {
							t.Fatalf("failure exposed %q", secret)
						}
					}
					if operation == "produce" {
						if manager.bundles[leaseKey(source)] != nil {
							t.Fatal("stale lease remained cached")
						}
						entries, err := os.ReadDir(staging)
						if err != nil || len(entries) != 0 {
							t.Fatalf("temporary inputs remain: entries=%v err=%v", entries, err)
						}
					}
				})
			}
		}
	}
}

func TestSourceDiagnosticsDescribeFinalAttempt(t *testing.T) {
	for _, path := range []string{"index", "production"} {
		for _, test := range []struct {
			name     string
			statuses []int
			kind     string
			status   int
		}{
			{"transient exhausted", []int{503, 502, 429}, "source_unavailable", 429},
			{"stale after transient", []int{503, 410}, "source_stale", 410},
			{"transport after response", []int{503, 0, 0}, "source_unavailable", 0},
			{"short body", []int{206, 206, 206}, "source_unavailable", 206},
		} {
			t.Run(path+"/"+test.name, func(t *testing.T) {
				manager := bareManager()
				defer manager.Close()
				var calls int
				manager.client = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					if calls >= len(test.statuses) {
						t.Fatal("unexpected retry")
					}
					status := test.statuses[calls]
					calls++
					if status == 0 {
						return nil, errors.New("https://transport-SENTINEL.invalid/?token=private")
					}
					response := response(status, "x")
					response.Header.Set("Content-Range", "bytes 7-10/11")
					return response, nil
				})}
				err := runDiagnosticRange(t, manager, path, "https://media.invalid/source?token=query-SENTINEL", 7, 4)
				failure := asProblem(err)
				if failure.kind != test.kind || calls != len(test.statuses) {
					t.Fatalf("kind=%s calls=%d", failure.kind, calls)
				}
				if test.status == 0 {
					if failure.diagnostics != nil {
						t.Fatalf("earlier response used as final evidence: %+v", failure.diagnostics)
					}
				} else if failure.diagnostics == nil || failure.diagnostics.HTTPStatus != test.status || failure.diagnostics.Range != (sourceByteRange{Start: 7, End: 10}) {
					t.Fatalf("diagnostics=%+v", failure.diagnostics)
				}
				ctx := &diagnosticResultContext{}
				tellNodeFailure(ctx, types.NewMsgWithJsonData(`{}`), err)
				if strings.Contains(ctx.output.GetData(), "SENTINEL") || strings.Contains(ctx.err.Error(), "SENTINEL") {
					t.Fatal("network error or URL leaked")
				}
			})
		}
	}
}

func runDiagnosticRange(t *testing.T, manager *sourceManager, path, url string, start, length uint64) error {
	t.Helper()
	format := mediaRepresentation{URL: url}
	if path == "index" {
		_, err := manager.fetchRange(context.Background(), format, start, length)
		return err
	}
	file, err := os.CreateTemp(t.TempDir(), "input")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	_, err = manager.copySourceRange(context.Background(), file, format, start, length)
	return err
}

func TestSourceDiagnosticsRedirectURLIdentity(t *testing.T) {
	for _, path := range []string{"index", "production"} {
		t.Run(path, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if request.URL.Path == "/first" {
					http.Redirect(writer, request, "/final?token=redirect-SENTINEL", http.StatusFound)
					return
				}
				if request.Header.Get("Range") != "bytes=17-20" {
					t.Error("redirect lost range")
				}
				writer.WriteHeader(http.StatusForbidden)
			}))
			defer server.Close()
			manager := bareManager()
			defer manager.Close()
			url := server.URL + "/first?token=original-SENTINEL"
			err := runDiagnosticRange(t, manager, path, url, 17, 4)
			diagnostics := asProblem(err).diagnostics
			if diagnostics == nil || diagnostics.URLSHA256 != testURLHash(url) || diagnostics.ResponseURLSHA256 != testURLHash(server.URL+"/final?token=redirect-SENTINEL") || diagnostics.HTTPStatus != 403 {
				t.Fatalf("diagnostics=%+v", diagnostics)
			}
			encoded, err := json.Marshal(diagnostics)
			if err != nil || strings.Contains(string(encoded), "SENTINEL") || strings.Contains(string(encoded), server.URL) {
				t.Fatal("redirect diagnostics were not redacted")
			}
		})
	}
}

func TestSourceDiagnosticsTrackCopiesSharedError(t *testing.T) {
	shared := httpProblem("source_stale", "source lease was rejected", &sourceHTTPDiagnostics{HTTPStatus: 403, URLSHA256: strings.Repeat("a", 64)})
	var wait sync.WaitGroup
	for i := range 32 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			role := []string{"video", "audio"}[i%2]
			copy := asProblem(withSourceTrack(shared, role))
			if copy == shared || copy.diagnostics == shared.diagnostics || copy.diagnostics.Track != role {
				t.Errorf("shared error was not independently enriched: %+v", copy.diagnostics)
			}
			copy.diagnostics.HTTPStatus = 410
		}()
	}
	wait.Wait()
	if shared.diagnostics.Track != "" || shared.diagnostics.HTTPStatus != 403 {
		t.Fatalf("shared diagnostics mutated: %+v", shared.diagnostics)
	}
}

func TestUnrelatedNodeFailuresOmitDiagnostics(t *testing.T) {
	for _, err := range []error{
		problem("invalid_input", "invalid request"),
		problem("invalid_source", "source SIDX is malformed"),
		contextProblem(context.Canceled),
		contextProblem(context.DeadlineExceeded),
		errors.New("unfiltered-network-SENTINEL"),
	} {
		ctx := &diagnosticResultContext{}
		tellNodeFailure(ctx, types.NewMsgWithJsonData(`{}`), withSourceTrack(err, "video"))
		var fields map[string]json.RawMessage
		if decodeErr := json.Unmarshal(ctx.output.GetBytes(), &fields); decodeErr != nil {
			t.Fatal(decodeErr)
		}
		if len(fields) != 2 || fields["kind"] == nil || fields["message"] == nil || strings.Contains(ctx.output.GetData(), "SENTINEL") || strings.Contains(ctx.err.Error(), "SENTINEL") {
			t.Fatalf("unrelated failure shape or redaction changed: %s", ctx.output.GetData())
		}
	}
}
