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
A stored reference with an existing object reports `s3`. Missing, unpersisted or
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
Retain objects at least as long as gateway policy; 30 days supports either policy.
Keep manifests until explicit deletion so the owner still receives 410 after object cleanup.

```json
{
  "Rules": [
    {"ID": "task-media", "Status": "Enabled", "Filter": {"Prefix": "tasks/objects/"}, "Expiration": {"Days": 30}}
  ]
}
```

Do not apply an automatic expiry rule to `tasks/refs/`: after reference deletion,
the gateway no longer knows the stored expiry and may try the upstream source again.
References contain task/owner identifiers and expiry metadata; `Delete` removes both
object and reference. Include metadata deletion in your account data-removal process.
Changing bucket/prefix makes old references unavailable. Preserve the old namespace
until existing retained objects expire. Avoid shortening lifecycle below active retention.
Deletion is asynchronous; do not treat lifecycle as an exact-time access control.
See [R2 lifecycle behavior](https://developers.cloudflare.com/r2/buckets/object-lifecycles/).

## CORS template (S3 API)

Gateway-served content needs no R2 browser CORS policy. For an internal integration
that explicitly uses presigned GET/HEAD, replace the exact origin below. Keep the bucket
private; CORS is not access control and does not grant anonymous access.

```json
{
  "CORSRules": [{
    "AllowedOrigins": ["https://console.example.com"],
    "AllowedMethods": ["GET", "HEAD"],
    "AllowedHeaders": ["Range", "If-Range"],
    "ExposeHeaders": ["Content-Length", "Content-Range", "Accept-Ranges", "ETag"],
    "MaxAgeSeconds": 300
  }]
}
```

For the R2 dashboard use the inner `CORSRules` array rather than the S3 envelope.
See [R2 browser CORS](https://developers.cloudflare.com/r2/buckets/cors/).

## Multimodal inventory and contact compatibility

| Area | Code evidence | Storage coverage / unknowns |
| --- | --- | --- |
| Task image/video/audio | `types/task_artifact.go`, `controller/task.go`, `relay/channel/adapter.go` | Plugin-projected direct media descriptors and legacy video are covered; provider availability is not certified |
| Retained immediate tasks | `controller/relay.go` | Queued after successful submission settlement; discarded inline output is excluded |
| Background tasks | `service/task_polling.go` | Queue runs after terminal settlement; existing older tasks populate on content access |
| Legacy Suno | `legacySunoAudioClips` in `controller/task.go` | Preview projection exists; legacy clip URLs are not copied automatically |
| Generic files / JSON media | `TaskContentRequest.ContentPath` in `relay/channel/adapter.go` | Existing controlled proxy remains; no binary extraction added |
| Synchronous relay / realtime | `router/relay-router.go`, `relay/` | Existing routes remain; this store only handles retained task artifacts |
| Enterprise contact | `router/api-router.go`, `dto/user.go`, `controller/contact.go` | POST `/api/contact` accepts name/email/subject/message, validates bounds, escapes HTML, sends to operator mailbox; unavailable configuration returns normal failure |

The enterprise frontend payload is not present in this worktree. Its field names,
mail delivery in the target deployment and Turnstile configuration are unknown.
No speculative contact contract change is made. Existing rate-limit/Turnstile middleware
remains in place. No live R2, production, serverpoint-test or secrets were accessed.
