# IMS atomic option batches

`GET /api/ims/v1/capabilities` advertises `atomic_option_batch`.
`PUT /api/option/` still accepts the original `{key,value}` request.
Batch requests must explicitly use `atomic:true`:

```json
{"atomic":true,"options":[{"key":"ModelRatio","value":"{\"example-model\":1}"}],"expected":[{"key":"ModelRatio","value":"{}"}]}
```

Copy expected strings exactly from `GET /api/option/`, including whitespace.
The comparison uses the GET-visible value when a database row is absent.
An expected `null` means absent from both storage and the effective settings.
Alternatively, each option may carry an optional inline `expected`; objects and
arrays are compared structurally, with exact number precision. Non-null, non-string new
values are stored as JSON text. Omitted expectations skip that key's comparison.
Do not mix top-level and inline expectations. Duplicate option or expectation
keys, expectations for keys outside `options`, and mixed single/batch requests
are rejected. No request falls back to a partial or sequential update.

Example using a synthetic model and a sync token (requires `curl` and `jq`):
Run from an already trusted network; existing authentication restrictions apply.

```sh
export API_URL=https://gateway.example
export SYNC_TOKEN=replace-with-your-sync-token
curl -fsS "$API_URL/api/option/" -H "Authorization: Bearer $SYNC_TOKEN" > options.json
jq '{atomic:true, options:[{key:"ModelRatio",value:"{\"example-model\":1}"}], expected:[.data[] | select(.key=="ModelRatio") | {key,value}]}' options.json > batch.json
curl -i -X PUT "$API_URL/api/option/" \
  -H "Authorization: Bearer $SYNC_TOKEN" -H 'Content-Type: application/json' \
  --data-binary @batch.json
```

Success (keys retain request order):

```json
{"success":true,"atomic":true,"applied":["ModelRatio"]}
```

A stale expectation returns HTTP **409**, with no writes or runtime/cache changes:

```json
{"code":"OPTION_CONFLICT","key":"ModelRatio","current":"{\"example-model\":2}"}
```

`current` is `null` for an absent or sensitive option. Other batch errors never
include option values. All keys are authorized before current values are read.
Sync tokens retain the existing allowlist, plus `OfficialModelPricing` reference
price metadata. Root retains ordinary settings validation and safety checks,
including the dedicated confirmation requirement for protected domain removals.
`OfficialModelPricing` accepts `input`, `output`, `cache_read`, `cache_write`,
`fixed`, `source_url`, and `source_checked_at`.

Single and batch option writers share a database write lock, including first
inserts. Values are published locally only after the complete transaction
commits. Other gateway processes continue to refresh through existing option
synchronization; this API does not make distributed runtime caches synchronous.

Security review references: [OWASP ASVS 5.0.0](https://asvs.owasp.org/),
[Authentication](https://cheatsheetseries.owasp.org/cheatsheets/Authentication_Cheat_Sheet.html),
and [Session Management](https://cheatsheetseries.owasp.org/cheatsheets/Session_Management_Cheat_Sheet.html).
This change reuses existing authentication and domain-removal controls; it does
not change login/session protocols or claim whole-application ASVS compliance.
