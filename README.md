# rulego-indexed-media

`indexedMedia` (display label: Indexed Media) consumes normalized indexed
media representations and materializes one bounded, seekable MPEG-TS member
using bounded HTTP Range reads. It uses direct SIDX indexes to produce only
the requested member. The initial 64 KiB probe can encompass a short source;
there is no unbounded whole-source download fallback.

Provider resolution, HLS composition, and publication are deliberately
outside this plugin. The included YouTube example calls an existing yt-dlp
HTTP wrapper, normalizes its selected formats, and passes only the generic
lease to `indexedMedia`.

## Current support

Both `inspect` and `produce` accept the caller's selected representations:

| Supplied fields | Supported input | Timeline | Output streams |
| --- | --- | --- | --- |
| `video` | H.264 in fragmented MP4 | Video SIDX | Video only |
| `audio` | AAC in fragmented M4A or MP4 | Audio SIDX | Audio only |
| `video` and `audio` | Distinct representations of the above types | Video SIDX | Video and audio |

Each production request stream-copies the selected tracks into one requested
MPEG-TS segment. It does not generate all three combinations. MP4/M4A output,
whole-stream audio responses, transcoding, and provider mode selection are
outside this plugin's current scope.

## Install and configure

Download the plugin for your version from the
[GitHub releases](https://github.com/killbus/rulego-indexed-media/releases). Select
`indexed-media-rulego-v<VERSION>-linux-<arch>.so` (`amd64` or `arm64`) with its
matching `.so.sha256` and `.so.abi.json` sidecars. Verify the checksum and ABI
against the plugin-enabled RuleGo runtime before placing the intended producer
in `data/plugins` and restarting RuleGo. CI is configured to build, verify the
embedded Go module identity, and smoke-load with the immutable SDK/runtime pair
recorded in [`plugin-abi-release.json`](plugin-abi-release.json). Releases publish
the verified CI artifacts without rebuilding them. Installation and live-rule
cutover remain deployment steps.

Configure one shared owner in `node_pool.json`:

```json
{
  "id": "indexed-media",
  "type": "indexedMedia",
  "configuration": {
    "root": "./data/resource-origin/staging",
    "ffmpegAddress": "ffmpeg-over-ip:15050",
    "ffmpegSecret": "replace-me",
    "indexTimeoutMs": 30000,
    "ffmpegDialTimeoutMs": 5000,
    "produceTimeoutMs": 300000
  }
}
```

Rule chains borrow the same owner with `{"root":"ref://indexed-media"}`.
The owner ID is a caller-selected graph key, not a component-type alias or a
storage path; keep the `resourceOrigin` staging root unchanged.

## Normalized media lease

Both operations receive the current access lease. `sourceKey`, codecs,
containers, initialization lengths, and raw SIDX indexes of the selected tracks
determine the revision; temporary URLs and headers do not. Track combinations
have distinct revisions. This evidence does not detect arbitrary changes to
initialization or media contents when the recorded evidence remains identical.

```json
{
  "sourceKey": "provider:asset-id",
  "video": {
    "url": "https://media.example/video",
    "headers": {"Authorization": "temporary value"},
    "container": "mp4",
    "codec": "avc1.64002a"
  },
  "audio": {
    "url": "https://media.example/audio",
    "headers": {"Authorization": "temporary value"},
    "container": "m4a",
    "codec": "mp4a.40.2"
  }
}
```

Omit an unwanted track field entirely. Explicit `null`, empty or incomplete
objects, and invalid supplied companions are rejected; at least one track is
required. Unknown fields and repeated `video` or `audio` keys are rejected, even
when repeated values are valid. When both tracks are selected their URLs must
differ. Each URL must support HTTP byte ranges and direct SIDX references;
video references additionally require SAP type 1 boundaries.

## Operations

`inspect` returns the immutable revision and primary index timeline. Video is
primary when present; otherwise audio is primary. Segment durations come from
that index. Total duration is the last reference end divided by its timescale;
with a nonzero earliest timestamp it can differ from the sum of segment durations.

```json
{"operation":"inspect","source":{"sourceKey":"provider:asset-id","video":{"url":"https://media.example/video","headers":{},"container":"mp4","codec":"avc1.64002a"},"audio":{"url":"https://media.example/audio","headers":{},"container":"m4a","codec":"mp4a.40.2"}}}
```

```json
{"revision":"<sha256>","duration":2419.2,"segments":[{"duration":5.005}]}
```

For video-only or audio-only inspection, supply just that representation:

```json
{"operation":"inspect","source":{"sourceKey":"provider:asset-id","video":{"url":"https://media.example/video","headers":{},"container":"mp4","codec":"avc1.64002a"}}}
```

```json
{"operation":"inspect","source":{"sourceKey":"provider:asset-id","audio":{"url":"https://media.example/audio","headers":{},"container":"m4a","codec":"mp4a.40.2"}}}
```

`produce` requires a freshly resolved lease, the expected revision, and the
limits issued by `resourceOrigin`:

```json
{
  "operation": "produce",
  "source": {"sourceKey":"provider:asset-id","video":{"url":"https://media.example/video","headers":{},"container":"mp4","codec":"avc1.64002a"},"audio":{"url":"https://media.example/audio","headers":{},"container":"m4a","codec":"mp4a.40.2"}},
  "expectedRevision": "<sha256>",
  "segment": 372,
  "stagingDir": "/app/data/resource-origin/staging/<generation>",
  "maxBytes": 33554432,
  "publishBy": "2026-08-28T18:00:00Z"
}
```

For single-track production, use the same single-track `source` as inspection
with its returned revision and a segment number from its timeline. All other
production fields remain the same. A changed track selection requires inspection
and its own revision. A revision mismatch stops production before initialization
or segment Range reads and FFmpeg; discovery probes may already contain media bytes.

The result is `{"member":"372.ts","bytes":123456}` in every mode: one requested
member, containing only the selected streams. No manifest is accepted or written.
Source disconnects, HTTP 429, and transient 5xx responses use
bounded retries. A rejected access lease returns `source_stale`; the RuleGo
flow may resolve a fresh lease, inspect it, require the same revision, and
retry production once. FFmpeg transport/server/timeouts retry the same bounded
invocation, while deterministic exits are terminal.

Source HTTP failures from both inspection and production retain safe evidence
in an optional `diagnostics` object on the existing `Failure` message:

```json
{
  "kind": "source_stale",
  "message": "source lease was rejected",
  "diagnostics": {
    "httpStatus": 403,
    "track": "audio",
    "range": {"start": 0, "end": 65535},
    "urlSha256": "<sha256>"
  }
}
```

`httpStatus` is the upstream response status; 401, 403, 404 and 410 all retain
the `source_stale` kind and existing message. `track` identifies the selected
`video` or `audio` representation. `range` records the requested inclusive byte
bounds, even if a redirect or a clipped initial probe changes the response.
`urlSha256` hashes the original Go HTTP request URL string with SHA-256, encoded
as lowercase hexadecimal. A redirect whose final response URL differs also
adds `responseUrlSha256` using the same encoding. These identities correlate
requests; they are not media revisions or cache keys.

Only the response that determines the returned failure is recorded. If retries
are exhausted, diagnostics describe the last attempt; a final transport failure
without an HTTP response does not reuse an earlier attempt's status. Context
cancellation, deadlines, input validation, and media parsing failures omit the
object. Raw URLs, URL credentials and query parameters, request/response headers,
bodies, and unfiltered network error strings are never included in diagnostics.
Error classification, retry limits, lease eviction and rule-chain routing remain
unchanged; the new fields do not themselves refresh a rejected lease.

[`examples/youtube-hls/chain.json`](examples/youtube-hls/chain.json) shows the
complete paired resolver → `indexedMedia` → `resourceOrigin` composition. Its manifest
route returns playlist text directly with `responseToBody`; only `.ts` members
are staged and published. The example uses `ref://:9090`, so RuleGo Server must
set `share_http_server = true`. Set `publicOrigin` in the
`manifest-public-origin` JavaScript node to the externally reachable RuleGo
origin before deployment.

The resolver returns metadata without downloading media. A successful extraction
can therefore precede a selected format's `available_at` time (Unix seconds). Both
`normalize-source` and `refresh-normalize` validate the selected video/audio
timestamps and wait through their native `delay` nodes before the first
`inspect`. Only the selected pair contributes: the graph takes the later time,
converts to milliseconds, rounds the remaining wait up, and overwrites
`metadata.sourceDelayMs` on every successful normalization. Missing or past
timestamps add no declared wait; they do not guarantee source access.

A present timestamp must be a finite, nonnegative number. Invalid values that
reach field validation fail with `source_available_at_invalid`; Goja rejects
raw JSON numbers outside float64 range during parsing, before field validation.
A required wait above 30,000 ms fails with
`source_readiness_wait_exceeded`, instead of being shortened into an early read.
These are transform errors through the existing request/production failure
routes, not new plugin error kinds. Thirty seconds is this example's request
policy, not an upstream limit. Provider readiness stays in the graph; the
generic `indexedMedia` source schema, lease cache and refresh policy are unchanged.
This wait honors declared readiness; it does not classify every HTTP 403.

Before deployment, verify agreement between resolver and RuleGo wall clocks and
allow for the wait in request/production deadlines. Each delay uses the dynamic
`${metadata.sourceDelayMs}` expression (including zero), `overwrite: false`, and
`maxPendingMsgs: 64`. In the tested RuleGo v1.0.0 runtime, cancellation prevents
downstream inspection after the timer fires but does not promptly reclaim the
pending timer; destroy/reload does not cancel and await it. The queue threshold
is per node, checked non-atomically and before the zero-delay path, so it is not
a strict global concurrency bound and can reject an already-ready source. Delay
failures follow the same failure destinations as their normalizers. The native
node subtracts reserved `_delayOffsetMs` recovery metadata: this graph assumes
that field is absent, empty or zero, and does not support nonzero resume offsets
at this readiness boundary.

Playlist publication requires a ready parent descriptor. A successful
`resourceOrigin` operation can also return a failed, expired, pending or missing
descriptor; its `Success` relation alone does not authorize publication. Cached
playlists include the parent resource ID and resolve `0.ts` before each hit.
An unavailable parent follows the normal source resolution/inspection/acquisition
path, so a previous production timeout cannot pin an unusable playlist in cache.

Issued member URLs carry `?parentResourceId=<public resource ID>`. Member requests
resolve that parent without acquiring it, so a cancelled reader cannot leave an
unowned production reservation. The ID survives source-lease cache expiry and
RuleGo restarts. Existing playlists without this parameter must be fetched again;
old cache records without a parent ID are misses. Member requests with no usable
parent return `parent_unavailable` and do not start parent production. These
guards do not fix the underlying cause of a producer timeout or extend retries.

The example uses only `indexed-media:manifest:` and `indexed-media:lease:`
graph-cache namespaces. They start cold after migration and follow the ordinary
resolve/inspect path on a miss; there is no old-namespace lookup. Complete-lease
hashing, paired media revisions, the `indexed-ts-v2` output profile, resource keys
and `resourceOrigin` storage roots are unchanged. Single-track requests
use distinct revisions with the same TS profile. Callers supporting track
selection must include it in any cache key used before inspection. The shipped
YouTube example continues to select a pair. Old short-lived cache
entries may expire naturally; retained media data is not moved or deleted.

### Cold-entry sharing and the audio profile

The video graph retains its original routes, AVC 1080p plus M4A selection,
paired revision domain and default publication keys. The companion
examples/youtube-hls/audio-chain.json pins audio-m4a, selects ba[ext=m4a], and
uses /youtube-audio/:videoId/index.m3u8 and the corresponding member route.
It passes only the audio representation to indexedMedia; the plugin owns the
single-track timeline and revision. Audio manifest, lease and publication keys
are separate from video keys. Both graphs still produce and commit real 0.ts
bytes before returning a ready manifest.

Each graph calls its own work-entry node fragment through shared-cold-work:
type=flow, targetId=<chainId>:work-entry, extend=true, sharedTimeoutMs=60000,
sharedKey derived from metadata.workKey and sharedCallerMetadata=[publicOrigin].
The work fragment has no edge back to the entry or presentation nodes. Keeping
it in the same chain retains the existing ChainCache owner. Its one successful
output contains a ready descriptor and a relative manifest, with no source URLs
or headers. The entry renders each subscriber's origin after shared completion,
then removes presentation metadata before metadataToHeaders; final manifest
response metadata contains only Content-Type.

The opaque SHA256 equivalence key includes the graph revision, media ID, fixed
profile and selector, deployment access and egress scopes, stage and initial
member. Configure accessScope and egressScope as trusted opaque deployment
identifiers whenever permissions, cookies, proxy or provider policy differ;
never put credential values in these scopes. Changing provider selection or
policy requires updating that identity. publicOrigin affects rendering and is
excluded from work/cache/resource identity. Set it per caller or through the
deployment global property; localhost remains an example fallback.

After successful gated inspection, the graph stores the complete current lease
under its revision key and a profile-scoped latest pointer with expiry,
readiness and segment durations. A new root can reuse it before a manifest or
first member exists. It verifies the pointer, revision key, source identity,
profile, readiness and expiry, then performs normal Acquire/Produce/Commit.
This graph hint never replaces the plugin's complete normalized lease index
key. Expired, stale and revision-mismatched hints are evicted; cache loss still
follows ordinary resolution. Member requests retain the ready parent check.
The pointer carries the normalization observation as resolvedAtMs; cached work
retains that timestamp rather than renewing it. A late callback compares its
complete source and timestamp before changing revision/latest/manifest hints.
The graph uses the optional CompareAndMutate cache capability to compare all
related snapshots and update or delete the keys under one owner operation.
Conflicts trigger at most three snapshot attempts; a newer lease is preserved,
and unsupported caches fail explicitly. This capability is required on the
host's MemoryCache and its NamespaceCache bridge. There is no fallback to
separate Set/Delete calls.

Initial resolution, transient retries and stale refresh share at most two
resolver calls per work. Every invocation sends the wrapper's optional
work_timeout_seconds as the whole remaining seconds of the entry's original
60-second workDeadlineMs, capped at 60; less than one second fails before a
new resolver call. Refresh never renews the deadline. The existing
timeout_seconds=180 continues to mean the wrapper's execution-only clock.
Existing Range retry, storage, publication and retention limits are unchanged.

These examples require a host containing the opt-in shared flow contract and
atomic cache capability, plus a wrapper accepting work_timeout_seconds. The original released dependencies
in go.mod do not provide the new host contract. Native composition tests use a
temporary modfile pointing to the candidate RuleGo core; deployment must build
the host and plugins against a matching ABI and separately verify registration,
configuration, HTTP responses and actual audio/video consumers. Shared work is
pending-only, single-process, bounded to 16 works, 32 subscribers per work,
1 MiB output and 60 seconds, with no queue or renewal. Example tests establish
graph contracts, not deployed performance or consumer playback.
Pure profile, readiness, expiry, budget and lease snapshot tests run with the
declared module dependency. Only full patched-core composition tests require
the cold_start_integration build tag in addition to the temporary modfile.

## Breaking migration in v0.3.0

The source module identity is `github.com/killbus/rulego-indexed-media`. This is
a deliberate breaking rename: there is no `indexedVod` alias, forwarding module,
old-artifact selector, or cache fallback. Rules using the old public type must
be migrated; update each shipped owner ID and every matching reference together.

The hosted repository is now
[`killbus/rulego-indexed-media`](https://github.com/killbus/rulego-indexed-media).
Version `v0.3.0` uses the new module, component, artifact and cache names and adds
caller-selected video-only, audio-only and paired TS production. Update repository
remotes and download automation to the new name. The local checkout directory
need not change.

1. Select the versioned plugin and matching sidecars from the new repository.
   Verify its checksum and Plugin ABI against the intended runtime. Do not
   relabel an older plugin or load both old and new producers together.
2. The deployment/rule owner inventories download automation, installed plugins,
   node pools, stored/exported rules, and editor templates. Stage the matched
   artifact and configuration, load only the intended producer, and verify the
   exact new-only registry, owner/ref save-readback, peer components/processors,
   bounded production, and paired-track HLS playback before completing cutover.
3. Roll back with a matched prior artifact/sidecars and prior rule/node-pool set,
   not by loading both producers or adding an alias. Preserve retained media data.
