# Error Handling

## Scope / Trigger

Source HTTP failures cross the source manager, inspect/produce operations and
RuleGo Failure output. The implementation authority is `node.go`, `source.go`,
`sidx.go` and `producer.go`. Preserve existing kinds and messages: consumers use
them for routing and refresh decisions. `source_stale` means a lease request was
rejected; it does not establish that its expiry time passed.

## Signatures

```go
func httpProblem(kind, message string, diagnostics *sourceHTTPDiagnostics) *sourceProblem
func withSourceTrack(err error, track string) error
func sourceResponseDiagnostics(request *http.Request, response *http.Response, requestedRange sourceByteRange) *sourceHTTPDiagnostics
func tellNodeFailure(ctx types.RuleContext, input types.RuleMsg, err error)
```

`doHTTP` and `copySourceRange` capture response facts; their callers attach the
selected track. `tellNodeFailure` serializes the typed error through `nodeError`.

## Contracts

Failure data retains `kind` and `message`, with optional `diagnostics`:

```json
{
  "kind": "source_stale",
  "message": "source lease was rejected",
  "diagnostics": {
    "httpStatus": 403,
    "track": "video",
    "range": {"start": 0, "end": 65535},
    "urlSha256": "<64 lowercase hexadecimal characters>"
  }
}
```

- `httpStatus` is the actual response status of the terminal attempt.
- `track` is `video` or `audio`, attached from the selected representation.
- `range.start` and `range.end` are numeric inclusive byte offsets.
- `urlSha256` hashes the full original Go request URL, including query. Optional
  `responseUrlSha256` hashes a different final response URL after redirects.
- A failure without an HTTP response has no diagnostics. An earlier retry
  response must never stand in for a final transport failure.
- Only allowlisted facts enter the output. No raw URL, query, headers, cookies,
  body, credentials, or transport error text may be added.
- Successful responses have no diagnostics overhead: construct and hash only
  on terminal HTTP failure or the final exhausted attempt.
- Track enrichment copies the error and diagnostics because singleflight
  callers may share errors. Cache identity, invalidation and retry policy are
  independent of diagnostics. No new configuration or environment keys exist.

## Validation & Error Matrix

| Condition | Existing classification | Diagnostics |
| --- | --- | --- |
| HTTP 401, 403, 404 or 410 | `source_stale` | Terminal status, range, URL identity, track |
| Index read: invalid successful range response | `invalid_source` | Actual 2xx status |
| Index read: response exceeds read limit | `source_limit` | Actual response status |
| Streaming media: invalid successful range response | `source_unavailable` / `source range was rejected` | Actual 2xx status |
| Streaming media: extra response bytes, exhausted retries | `source_unavailable` / `source range failed` | Final response only |
| Other terminal HTTP rejection | `source_unavailable` | Actual response status |
| 429/5xx, exhausted retries | `source_unavailable` | Final response only |
| Exhausted short response body | `source_unavailable` | Final response, even if 206 |
| Final attempt has no response | Existing transport classification | Omitted |
| Cancellation, deadline, validation or local filesystem failure | Existing classification | Omitted |

## Good / Base / Bad Cases

- Good: an audio request returns 410; Failure carries `source_stale`, track
  `audio`, the requested byte range and hashed URL.
- Base: valid 206 reads return the same inspect/produce result as before.
- Bad: attempts return 503, then transport errors; reporting 503 for the final
  failure would misattribute the cause. Diagnostics must be absent.

## Tests Required

`source_diagnostics_test.go` asserts:

- inspect/produce, video/audio, and each of 401/403/404/410 serialize correctly;
- paired-track and post-index media-range failures identify the actual track
  and range while preserving cleanup and stale eviction;
- retries describe only the terminal attempt and preserve attempt counts;
- redirected URL identity is hashed and redaction sentinels never serialize;
- concurrent track enrichment never mutates shared errors;
- unrelated failures omit diagnostics.

## Wrong vs Correct

Wrong: mutate `asProblem(err).diagnostics.Track` in a caller, or include
`request.URL.String()` in the public error. The former races on shared errors;
the latter leaks signed access data.

Correct: use `withSourceTrack(err, role)` for immutable enrichment and
`sourceResponseDiagnostics(request, response, requestedRange)` for allowlisted
terminal response facts.
