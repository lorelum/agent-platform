# Agent Run Worker protocol v1

The private resident Worker bridge HTTPS listener on TCP 4601 serves this protocol. TLS 1.3 authenticates CP with the `spiffe://agent-platform/worker-bridge/run-control-plane` URI, explicit `clientAuth`, and the Worker signing CA. CP verifies the Worker CA, the private Service DNS name, explicit `serverAuth`, the `…/worker/<podUid>` URI, and the exact leaf issued for that Pod. The established Central role has its own trust root and route set. Transport credentials are absent from request bodies.

All operations use `/v1/agent-runs/{runId}` and require `X-AP-Pod-UID` to match the instance actually handling the request. Both IDs use lowercase UUID syntax. The Go wire types beside this document define JSON field names and limits.

| Method | Request | Success |
| --- | --- | --- |
| HEAD | Pod UID header | `204` when the OMP Run host is available. `X-AP-Agent-Conversations: 1` advertises interactive Run support. |
| POST | Manifest plus Pod UID header | `202` after the Worker records the claim, or `200` with the previous observation for an identical manifest |
| GET | Pod UID header, optional `after` Worker event cursor | `200` with the observation and an ordered, bounded event batch. `eventCursor` is the last returned sequence, and `moreEvents` signals a remaining batch. |
| POST `/{runId}/control` relative to `/v1/agent-runs` | Pod UID header and scoped `Control` body | `204` once the runner accepts the operation and its receipt is saved. `409` if the target, payload, active queue or pending call cannot be proven. |

An observation echoes Run ID, Pod UID, definition revision and content identity. `starting` means the Worker has reserved the Run ID. `running` means the runner opened its SDK session and reported ready. `succeeded` includes assistant text. `failed` records a definite failure and `unknown` records missing evidence of the outcome. `403` denotes the wrong authenticated role, `404` denotes no endpoint or observation, `409` denotes a different target or manifest, `422` denotes an invalid manifest, and `429` denotes capacity or shutdown before claim.
For a start refused at capacity or shutdown, the Worker adds `X-AP-Run-Unclaimed: 1` to `429` after confirming that the requested Run has no claim directory. CP may exclude that failed attempt when selecting a history predecessor. Preserve its bound revision and receipt. Treat bare `429`, `422`, legacy failure records, and uncertain outcomes conservatively when selecting history.

CP persists the revision, content identity and target Pod before sending the only start request. A lost response, a `404`, and a supervisor restart never authorize resending the prompt. CP checks the original Run and Pod over GET and records `unknown` when it can no longer confirm the result. A Worker that has lost its live supervisor state can return a saved terminal observation for its own Pod. A saved unfinished claim becomes `unknown`. The process deadline belongs to the bridge. The OMP volume holds claims, observations and control receipts at `agent-runs/<runId>` and a work directory, isolated home and SDK history at `agent-runs/conversations/<conversationId>`. Legacy history can be reopened at its original Run directory when its identity and model match.

The fixed Bun entry reads a bootstrap JSON line. Once it emits `ready`, runhost writes one JSON string with the prompt, followed by control objects as needed. The entry emits SDK item upserts, control acknowledgements and one terminal `succeeded`, `failed` or `cancelled` frame. Confirmed interrupted SDK turns are `cancelled`. Only bounded diagnostic codes cross the process or network boundary. Logs include Run ID, readiness and prompt count.

The prompt is literal user text. References to files are not attachments and must not add file contents to model requests or SDK history.
