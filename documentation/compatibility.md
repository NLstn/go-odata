# Stability and compatibility

## Public API for 1.x

The compatibility policy starts with the first 1.x release. The public contract
covers the documented Go packages and extension points used by applications:

- Service construction and configuration, HTTP mounting, and shutdown.
- Entity registration and mapping, documented `odata` struct tags, entity keys,
  singletons, virtual entities, and dynamic entities.
- Authorization policies and filters, lifecycle and read hooks, and handler
  overrides. Review changes to when hooks run and which context or data they
  receive, not just changes to the Go signatures.
- Documented action and function registration, metadata and annotation APIs, and
  SQLite helpers exposed to applications.

Prefer additive changes within 1.x. Deprecate public APIs before removing them
in a new major version. Internal packages, reference servers, test fixtures,
and undocumented implementation details are not public extension points.

Supported protocol behavior is also part of the compatibility review: check the
default protocol version, documented entity addressing and response formats,
and error status codes. Fixing behavior that contradicts the spec is not a
reason to preserve the bug, but document changes that can affect consumers.

## Protocol scope

| Protocol version | What to expect |
| --- | --- |
| OData 4.0 | Negotiated when requested. See the external suite for the behavior exercised at 4.0. |
| OData 4.01 | Default response version when the client does not send `OData-MaxVersion`. |
| OData 4.02 | Opt-in with `OData-MaxVersion: 4.02`. Support is incremental; see the README for implemented features and known gaps. |

The advertised version is not a claim of full specification conformance. The
request payload version (`OData-Version`) and maximum response version are
negotiated separately. Some features vary by backend; use the
[database support matrix](../README.md#supported-databases).

Snapshot isolation across requests or pages is not supported. Requests with
`Isolation: snapshot` or the OData 4.0 spelling `OData-Isolation: snapshot`
receive `412 Precondition Failed` before the operation runs.

## Upgrading from v0.12.0

- **Go toolchain:** build with Go 1.26.12 or later. On the Go 1.27 branch, use at least 1.27.5.
- **Read hooks:** migrate legacy `ReadHook` methods to the documented
  `ReadHookGeneric` methods. They have different names and the before-read
  methods no longer return GORM scopes. For row-level access restrictions,
  use an [authorization policy](authorization.md): implement `QueryFilterProvider`
  for collection reads and `Authorize` for access by entity key. Verify both
  paths and that the policy is registered. Legacy
  methods can still compile on an entity even when the upgraded service no
  longer calls them. Before deploying, explicitly retest tenant isolation
  and response redaction if either depended on read hooks.
- **Authentication** errors from pre-request hooks now return a generic 403.
  Clients should use HTTP status codes instead of parsing error details.
- **SQLite:** call `github.com/nlstn/go-odata/sqlite.Configure(db)` explicitly
  to retain library-provided SQLite function and pragma setup. See the
  [README quickstart](../README.md#quick-start).
- **Schema versioning:** `Service.SetSchemaVersion` now returns an error.
  Handle it at initialization; any interface or method value with the old
  signature must be updated.
- **Async and observability:** the `AsyncManager()` and `Observability()`
  getters and their runtime type aliases are no longer public. For maintenance,
  stop admitting new requests before calling `WaitForAsyncJobs()`. Use the
  HTTP monitor URL for job status and `Service.Close()` for shutdown. Retain the
  `ObservabilityConfig` and providers passed to `SetObservability` in your app.
- **Resource limits** now default to 1,000 rows per collection page, a 30-second
  processing deadline and 16 concurrent async jobs. Follow continuation links
  and tune [resource limits](server-configuration.md#resource-limits) for long-running work.
- **Removed helpers:** `TransactionFromContext` and the unused
  `ObservabilityConfig.EnableQueryOptionTracing` field are no longer public.
  Code relying on transaction access should be reviewed before upgrading
  rather than silently moved outside its transaction. The reflection and
  binding helpers in `actions` were made internal; define actions through the
  documented [operation registration API](actions-and-functions.md).

## Upgrading from v1.1.0

This release retains the Go 1.26.12 minimum and the default OData response
version (4.01). It corrects several wire contracts; applications that worked
around the former responses should remove those workarounds.

- Use the named stream property URL (for example `/Products(1)/Photo`) without
  a trailing `/$value`. Media entities still use `/$value`. Null raw properties
  return 204. Clients should not assume that writing a stream changes other
  entity fields.
- Use `$expand` to inline navigation values. Nested query options in
  `$select` are for supported structural properties, not implicit expansion.
  Honor the server's next link rather than assuming a link exists after
  the client-requested `$top` has been satisfied. Counts describe the
  filtered collection before paging.
- For conditional writes, use an actual current ETag or `If-Match: *` to
  require an existing entity. A specific ETag does not match an existing
  resource without a validator. `If-None-Match: *` rejects an existing
  resource even if it has no validator.
- Completed async monitors return HTTP 200; read the original operation
  status from `AsyncResult` or the embedded `application/http` response.
  See [asynchronous processing](advanced-features.md#asynchronous-processing).
- Refresh cached metadata. JSON CSDL annotation records and collections are
  now plain objects and arrays; model paths are strings, operation definitions
  are overload arrays, collection types use `$Collection`, and navigation
  referential constraints use dependent-to-principal property maps. Existing
  Go annotation registration inputs are still accepted.

## Scope of the compliance audit

The [specification-to-test matrix](https://github.com/NLstn/odata-compliance-suite/blob/main/SPEC_COVERAGE.md)
maps the Core Protocol, URL Conventions, JSON Format and CSDL sections for
4.0, 4.01 and 4.02 to concrete tests and identifies gaps. A reviewed section
or passing test is not a claim that every requirement in that section is
implemented. The aggregation extension and vocabulary catalogs have their
own tests and are not part of this complete Core section inventory.

Notable remaining limitations include open types and dynamic properties,
derived types and containment, some direct property mutations, operation
and navigation expressions, and optional delta, aggregation and CSDL
expression features. In particular, declaring `Core.OptimisticConcurrency`
manually does not itself enforce the mandatory missing-`If-Match` check on
all applicable requests. Enforce that header in your application HTTP layer
if advertising that contract; built-in entity mutations validate supplied
preconditions. See [ETags](advanced-features.md#etags-optimistic-concurrency-control).
The legacy parameter-only unbound action overload extension is not portable
OData; prefer distinct action names.

## Release candidate checks

- Review the exported API and documented behavior against the last stable
  published release. Record intentional changes and migration steps in
  the release notes, including any toolchain minimum or default that changed.
- From a fresh downstream Go module, install the exact candidate and run the
  README quickstart; also upgrade a representative previous-version consumer
  without a local `replace`. Exercise metadata, CRUD, and a query on SQLite and PostgreSQL.
  Run the [downstream upgrade scenario](../test/v1_upgrade_contract_test.go)
  for collection scoping, keyed authorization, redaction, and batch rollback.
- Run the library checks and the pinned external compliance suite from that
  candidate, using all databases in the support matrix. Review skipped
  assertions; a skipped check is not a pass.
- Block a release on unresolved authorization, data integrity, or regressions
  in documented behavior. Optional OData features can be delivered later as
  long as the limitation is explicit.
