# Private task artifact storage

## Setup

Use a dedicated private R2 bucket. Disable public access and custom public domains.
Create bucket-scoped object read/write credentials. Put credentials in the deployment
secret store, never in source control, logs, client configuration or this document.
Use the `TASK_ARTIFACT_STORE_*` variables in `.env.example`; there are no `R2_*` aliases.
Set mode `s3`, endpoint `https://<account-id>.r2.cloudflarestorage.com`, bucket,
region `auto`, access key and secret key. Keep one stable prefix, for example `tasks`.
The endpoint is operator-trusted configuration; it is separate from untrusted media URLs.
Other S3-compatible services may need a different region. The SDK uses static
credentials and `BaseEndpoint`; it does not consult the ambient AWS credential chain.

[Official Go SDK example](https://developers.cloudflare.com/r2/examples/aws/aws-sdk-go/)
confirms the R2 endpoint and region configuration.

Default retention is 7 days from task completion. The configurable maximum is 30 days.
Set `RETENTION_DAYS=30` under the same `TASK_ARTIFACT_STORE_` prefix when 30 days
are required. This is an operator policy, not automatic subscription-tier detection.
The gateway denies expired owner requests with 410; other users receive 404 through
existing task ownership lookup. Bucket cleanup is separate from access expiry.

The default byte limits are image 25 MiB, video 500 MiB, audio 100 MiB.
Transfers use temporary disk files, removed after each attempt. Provision writable
temporary disk space for the configured concurrent limits. Limits cover source fetch
and upload: four global transfers and one per user per process, with ten minutes
for each transfer. Replica-wide coordination is not implemented.

## Operation and fallback

The existing `TaskArtifactStore` interface stores media and private reference manifests
in the same bucket. No database schema or billing data changes are required.
Successful retained immediate tasks and successful polled tasks enter a bounded
best-effort queue after settlement. Content retrieval can populate missing storage.
The queue holds 32 task snapshots and is not durable across gateway restarts.

Artifact listing returns `storage_state`, `retention_guaranteed` and `expires_at`.
A stored reference reports `stored` (including an expired reference, whose content
returns 410); an unexpired reference is checked for object existence. Missing, unpersisted or
unavailable storage reports `upstream` and `retention_guaranteed: false`.
`storage_degraded` flags invalid configuration or an observed storage failure.
The flag stays set until restart so transient failures are visible.

Missing or incomplete credentials, a failed five-second bucket probe, 403, timeout,
full transfer slots or failed upload do not change successful generation or charge
again. The content handler continues through the existing controlled upstream proxy.
Upstream URLs may expire; fallback cannot promise retention. A restart is required
to retry initialization after a failed bucket probe. Logs omit endpoint, URL, key,
credential and SDK error details. Ordinary proxy errors retain their existing behavior.

Only direct GET media descriptors are persisted. POST/body descriptors, JSON/base64
`ContentPath`, inline data URLs, generic files and discarded immediate results retain
the existing proxy or inline behavior. Unknown provider MIME formats can fall back.
Image, audio and video MIME families are checked; text, HTML and SVG are rejected.
Fetches resolve and validate every DNS target at connection time. Private/reserved
addresses are blocked even when general fetch protection is disabled. Every redirect
is validated, limited to five hops and loses all original headers, including credentials.
These fetches bypass ambient HTTP proxies and only use ports 80 and 443.

The default download path checks ownership and expiry, streams S3 bytes, supports
HEAD and one byte Range, and emits 200/206/416 with Content-Length, Content-Range
when applicable, Accept-Ranges, private no-store and nosniff. Storage errors before
response bytes fall back upstream; stream failures after headers cannot change response.
`Delete` removes the object and its manifest. Internal opt-in `Presign` is bounded by
both the configured TTL and the reference expiry. No public presign endpoint is added;
normal content URLs stay on the gateway. Presigned URLs are bearer links and cannot
be revoked individually without removing the object or rotating credentials.

## Lifecycle JSON (S3 API)

Apply with your approved S3 administration tool. Replace the prefix to match the
configured prefix. This is a template, not a command run by the gateway.
Object keys follow `<prefix>/ttl-7d|ttl-30d/output/<opaque_user>/<internal_task_id>/<validated_artifact_key>/<sha256>.<safe_ext>`.
`opaque_user` is the hex SHA-256 of `task-artifact-user:<numeric user ID>`; this
avoids plain user identifiers but is pseudonymous, not a secret. `internal_task_id`
is the positive database task row ID, never the provider task ID. Artifact keys
match `^[A-Za-z0-9][A-Za-z0-9._~-]{0,127}$`. The final SHA-256 hashes the stored bytes.
Extensions come from a fixed MIME allowlist, with `bin` for other accepted media.
An empty configured prefix omits the leading prefix and slash. Retention up to
7 days uses `ttl-7d`; 8–30 days uses `ttl-30d`. Access expiry still follows the
configured days from completion, while bucket lifecycle counts from upload.
Retries of identical content use the same object key. A failed manifest write
can leave an orphan for lifecycle cleanup; it must not delete another writer's object.
Keep manifests until explicit deletion so the owner still receives 410 after object cleanup.

```json
{
  "Rules": [
    {"ID": "task-ttl-7d", "Status": "Enabled", "Filter": {"Prefix": "tasks/ttl-7d/"}, "Expiration": {"Days": 7}},
    {"ID": "task-ttl-30d", "Status": "Enabled", "Filter": {"Prefix": "tasks/ttl-30d/"}, "Expiration": {"Days": 30}},
    {"ID": "task-incomplete-multipart", "Status": "Enabled", "Filter": {"Prefix": "tasks/"}, "AbortIncompleteMultipartUpload": {"DaysAfterInitiation": 1}}
  ]
}
```

Do not apply an automatic expiry rule to `tasks/refs/`: after reference deletion,
the gateway no longer knows the stored expiry and may try the upstream source again.
References contain task/owner identifiers and expiry metadata; `Delete` removes both
object and reference. Include metadata deletion in your account data-removal process.
Changing bucket/prefix makes old references unavailable. Preserve the old namespace
until existing retained objects expire. Avoid shortening lifecycle below active retention.
Previously uploaded objects are not renamed; keep their existing cleanup policy
until their retention expires.
Deletion is asynchronous; do not treat lifecycle as an exact-time access control.
See [R2 lifecycle behavior](https://developers.cloudflare.com/r2/buckets/object-lifecycles/).

## CORS template (S3 API)

Gateway-served content needs no R2 browser CORS policy. For an internal integration
that explicitly uses presigned GET/HEAD, replace the placeholders below with approved
exact origins (scheme, host and optional port; no path or wildcard). Keep the bucket
private; CORS is not access control and does not grant anonymous access.

```json
{
  "CORSRules": [{
    "AllowedOrigins": ["https://<approved-console-origin>", "https://<approved-enterprise-origin>"],
    "AllowedMethods": ["GET", "HEAD"],
    "AllowedHeaders": ["Range", "If-Range"],
    "ExposeHeaders": ["Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "ETag"],
    "MaxAgeSeconds": 300
  }]
}
```

For the R2 dashboard use the inner `CORSRules` array rather than the S3 envelope.
See [R2 browser CORS](https://developers.cloudflare.com/r2/buckets/cors/).

## Multimodal inventory and contact compatibility

This is a source inventory, not a live provider certification. Model families below
are concise examples; each linked `meta.models` / capability map is the full source
list. **Unknown:** enabled channels, aliases, credentials, regional availability and
actual upstream responses in the target deployment.

All task plugins below claim `openai_responses` (stream, sync, background).
All except Suno also claim `openai_video`; Alibaba and Doubao additionally claim
`openai_image` for their image subsets. These are gateway compatibility protocols,
not a claim that every model generates video. Native vendor routes, where declared
in `meta.routes`, coexist with generic `POST /v1/tasks/:key` and task/artifact GETs
(`router/task-router.go`, `router/task-plugin-protocol-router.go`,
`pkg/jsplugin/routing.go`: `HostProtocols`).

| Plugin / model examples | Task / output | Code evidence (relative to repository root) |
| --- | --- | --- |
| Alibaba: Wan 2.x/3.0, Qwen-Image, Z-Image | Text/image/reference media to video; image generation/editing | `plugins/tasks/alibaba/plugin.js`: `WAN_MODELS`, `IMAGE_MODELS`, `meta.protocols` |
| Doubao: Seedance 1.x/2.x, Seedream 4.x/5.x | Video generation with references; image generation/editing | `plugins/tasks/doubao/plugin.js`: `VIDEO_MODELS`, `IMAGE_MODELS`, `meta.protocols` |
| Google: Veo 3.0/3.1 | Text/image to video | `plugins/tasks/google/plugin.js`: `meta.models`, `meta.protocols` |
| Vertex AI: Veo 3.0/3.1, Gemini Omni Flash | Video generation | `plugins/tasks/vertex-ai/plugin.js`: `meta.models`, `meta.routes`, `meta.protocols` |
| Hailuo: MiniMax-H3, Hailuo-02/2.3, T2V/I2V/S2V-01 | Text/image/subject to video | `plugins/tasks/hailuo/plugin.js`: `H3_MODEL`, `V1_MODELS`, `meta.protocols` |
| Kling: v2-5-turbo, v2-6, v3, 4.0 | Video generation | `plugins/tasks/kling/plugin.js`: `meta.models`, `meta.routes`, `meta.protocols` |
| Vidu: q1/q2/q3/q4-preview, 1.5/2.0 | Video generation with model-specific inputs | `plugins/tasks/vidu/plugin.js`: `meta.models`, `ENDPOINT_MODELS`, `meta.protocols` |
| Jimeng: jimeng_vgfm_t2v_l20 | Video generation | `plugins/tasks/jimeng/plugin.js`: `meta.models`, `meta.protocols` |
| Sora: sora-2, sora-2-pro | Video generation | `plugins/tasks/sora/plugin.js`: `meta.models`, `meta.protocols` |
| xAI: grok-imagine-video/1.5/lite; grok-video-3 aliases | Video generation; supported model video edits/extensions | `plugins/tasks/xai/plugin.js`: `VIDEO_MODELS`, `RELAY_MODELS`, `meta.protocols` |
| AI Horde: deliberate:free, juggernaut-xl:free and other image models | Image generation through task compatibility protocols | `plugins/tasks/aihorde/plugin.js`: `meta.models`, `meta.protocols` |
| Suno: suno_music, suno_lyrics | Music/audio or text lyrics; lyrics are not binary artifacts | `plugins/tasks/sunoapi/plugin.js`: `meta.models`, `meta.protocols` |

Synchronous chat/vision, Gemini native multimodal, speech/transcription/translation
and realtime remain separate relay paths (`router/relay-router.go`). Their models
depend on channel configuration; **unknown:** deployment model roster. They do not
automatically enter this artifact store. Request-processing plugins such as image
compression are not generation model providers and are excluded from this table.

| Area | Code evidence | Storage coverage / unknowns |
| --- | --- | --- |
| Task image/video/audio | `types/task_artifact.go`, `controller/task.go`, `relay/channel/adapter.go` | Plugin-projected direct media descriptors and legacy video are covered; provider availability is not certified |
| Retained immediate tasks | `controller/relay.go` | Queued after successful submission settlement; discarded inline output is excluded |
| Background tasks | `service/task_polling.go` | Queue runs after terminal settlement; existing older tasks populate on content access |
| Legacy Suno | `legacySunoAudioClips` in `controller/task.go` | Preview projection exists; legacy clip URLs are not copied automatically |
| Generic files / JSON media | `TaskContentRequest.ContentPath` in `relay/channel/adapter.go` | Existing controlled proxy remains; no binary extraction added |
| Synchronous relay / realtime | `router/relay-router.go`, `relay/` | Existing routes remain; this store only handles retained task artifacts |
| Enterprise contact | `router/api-router.go`, `dto/user.go`, `controller/contact.go` | POST `/api/contact` accepts name/email/subject/message, validates bounds, escapes HTML, sends to operator mailbox; unavailable configuration returns normal failure |

`POST /api/contact` compatibility result: the public endpoint takes JSON
`{name?, email, subject?, message}`. Name is at most 100 characters, email is required
and valid (at most 254), subject at most 200, message 10–5000 after trimming. It uses
an HTTP 200 `{success, message}` envelope for application success/failure; clients
must inspect `success`. `ContactEmail` and working operator mail delivery are required.
When Turnstile is enabled, supply `?turnstile=<response>` in the URL, not the JSON
body (`middleware/turnstile-check.go`). Existing critical rate limiting applies.

`controller/contact_test.go` exercises a representative enterprise payload through
POST routing and the handler, invalid email, short/oversize message, and unavailable
configuration. The valid payload passes validation and reaches deliberately disabled
mail delivery. Extra `company` data is ignored, not forwarded: put company, plan,
budget or other enterprise details in `message` or `subject`. No new contract is needed
for that form. **Unknown:** the actual enterprise frontend payload is absent here,
so end-to-end compatibility, deployed Turnstile and mail delivery are unverified.
No real mail, live R2, production, staging environment, or secrets were accessed.

## Contract verification

During a local test run with Go 1.26.11:

- `gofmt` applied to modified Go files; `git diff --check` passed.
- `go test -p 1 ./service ./controller ./setting/system_setting ./router -run 'Artifact|GenericTask|TaskRouter|EnterpriseContact' -count=1` passed.
  Covers exact content-hashed paths, both retention namespaces, empty/trailing
  prefixes, unsafe artifact keys, extension fallback, retry preservation, SDK
  upload/resolve/delete, expiry, ownership, HEAD/Range and upstream fallback.
- Lifecycle/CORS fenced JSON parsed and asserted locally; cited code paths checked.
- `go test -p 1 ./...` retains two baseline failures:
  `middleware/TestAccessAndPanicLogsFollowLogRotation` (a file remained open during
  temporary-directory cleanup) and
  `router/TestAccessTokenRouteRulesCoverEveryDashboardRoute` (missing declaration
  for `GET /api/admin/attribution/summary`). Both reproduced from an isolated
  archive of parent commit `52edea3297d007ea3a80f480c6e8204eddc1b738`, before this
  storage feature. They are outside this branch's storage change and left alone.
  The initial parallel full run also reached a local build-resource limit; serial
  execution avoids that build failure.

No database behavior, relaykit/tokenkit APIs or frontend files changed in these
contract fixes. Live bucket lifecycle/CORS application, browser presigned access
and live mail delivery remain unverified; templates are not deployed here.
