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
keys and mixed single/batch requests are rejected. No request falls back to a
partial or sequential update.

Capability `option_batch_guards` means top-level `expected` may also list keys
outside `options`. These keys are only compared: they are not written, validated,
reloaded, audited or listed in `applied`, so built-in defaults stay built in.
The comparison and the writes share one transaction and the option write lock,
so no other option or model pricing save can change a compared key before the
commit. Sensitive keys cannot be compared this way. A sync token may compare the
keys it can write plus `GroupGroupRatio`, which it still cannot write.

```json
{"atomic":true,"options":[{"key":"GroupRatio","value":"{\"default\":1}"}],"expected":[{"key":"GroupRatio","value":"{}"},{"key":"ModelRatio","value":"{}"},{"key":"example.absent","value":null}]}
```

When several keys differ, `key` in the 409 response is the first in name order.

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

## Cache-lane planning and readback

Capability `lane_cache_pricing_v1` enables the read-only
`GET /api/ims/v1/lane-pricing?model=example-text&group=example-group` contract.
It uses the same SyncAuth and NoPAT restrictions as the IMS capabilities route.
Only one exact model (at most 128 ASCII characters) and target group (at most
64) are accepted. Letters, digits, `_ . : -` are allowed; model names additionally
allow `/ @ +`. Names start with a letter or digit. Empty or traversal path
segments, wildcards, additional/repeated parameters and `auto`/`all` groups
are rejected. Names are neither trimmed nor silently rewritten.

The existing `{success,message,data}` envelope has these exact `data` fields:

```json
{
  "model":"example-text", "billing_model":"example-text",
  "quota_per_unit":500000, "billing_mode":"ratio",
  "model_ratio":2, "model_ratio_configured":true,
  "completion_ratio":3, "completion_ratio_locked":false,
  "cache_ratio":0.1, "cache_ratio_configured":true,
  "create_cache_ratio":1.25, "create_cache_ratio_configured":true,
  "fixed_price":null, "group_ratio":0.25, "group_ratio_configured":true,
  "has_group_override":false, "eligible":true, "reason":null
}
```

One response reads one published runtime option revision. It uses the relay's
billing-name resolver and effective ratio getters, not a second pricing model.
The configured flags mean a runtime map entry exists. For an otherwise priced
model, missing cache entries still report the effective defaults `1` and `1.25`
with configured flags `false`. An explicit zero remains `0` with its flag `true`.
A new unconfigured model/group may have null prices and false flags while being
structurally eligible for planning. Unknown prices are not quoted as configured.

`eligible` never authorizes publishing or enabling a channel. Keep the channel
disabled, compare exact GET option strings, atomically write the existing nine
keys, then read back and compare the model identity, quota unit, mode, all
planned effective prices and all required configured flags before enabling.
A known locked completion ratio may be eligible: IMS must compare the returned
actual locked ratio to its planned output/input basis exactly, rather than
assuming its saved CompletionRatio entry overrides the lock. Missing flags,
null prices, a different basis or any non-null reason prevent final publication.

The check inspects target-group and wildcard routes, including disabled routes
that may be enabled next. Ambiguous/custom routes are rejected conservatively.
User-group override detection covers every user group, including zero overrides
and both existing option aliases; only the boolean is returned, never identities.
No official reference prices are used as sale prices. Public `cache_write`
remains the short-write rate. Anthropic 1h writes use 1.6 times that rate;
OpenAI 12h writes use twice that rate. No new TTL price fields are introduced.

Stable ineligibility reasons:

| Reason | Meaning |
| --- | --- |
| `invalid_pricing` | A quota unit or effective price is invalid, negative or nonfinite |
| `billing_model_alias` | Billing or routing would resolve a different pricing identity |
| `tiered_billing` | Expression billing controls the model |
| `unsupported_billing_mode` | The mode is not the ordinary ratio mode |
| `fixed_price` | A per-call price exists, including zero |
| `group_override` | Some user group has a target-group override |
| `complex_metering` | Audio/image/grid or non-token metering cannot use this lane |
| `unsupported_model_type` | A known model, endpoint or task route is not ordinary text |
| `non_static_route` | Upstream-cost pricing or unreadable channel settings prevent a flat sale quote |
| `ambiguous_route` | Route kind, mapping or endpoint metadata cannot be verified |
