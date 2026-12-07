# Agent Run Worker protocol v1

The private resident Worker bridge HTTPS listener on TCP 4601 serves this protocol. TLS 1.3 authenticates CP with the `spiffe://agent-platform/worker-bridge/run-control-plane` URI, explicit `clientAuth`, and the Worker signing CA. CP verifies the Worker CA, the private Service DNS name, explicit `serverAuth`, the `…/worker/<podUid>` URI, and the exact leaf issued for that Pod. The established Central role has its own trust root and route set. Transport credentials are absent from request bodies.

All operations use `/v1/agent-runs/{runId}` and require `X-AP-Pod-UID` to match the instance actually handling the request. Both IDs use lowercase UUID syntax. The Go wire types beside this document define JSON field names and limits.

| Method | Request | Success |
| --- | --- | --- |
| HEAD | Pod UID header | `204` when the OMP Run host is available |
| POST | Manifest plus Pod UID header | `202` after the Worker records the claim, or `200` with the previous observation for an identical manifest |
| GET | Pod UID header | `200` with the recorded observation |

An observation echoes Run ID, Pod UID, definition revision and content identity. `starting` means the Worker has reserved the Run ID. `running` means the runner opened its SDK session and reported ready. `succeeded` includes assistant text. `failed` records a definite failure and `unknown` records missing evidence of the outcome. `403` denotes the wrong authenticated role, `404` denotes no endpoint or observation, `409` denotes a different target or manifest, `422` denotes an invalid manifest, and `429` denotes capacity or shutdown before claim.

CP persists the revision, content identity and target Pod before sending the only start request. A lost response, a `404`, and a supervisor restart never authorize a new start. CP checks the original Run and Pod over GET and records `unknown` when it can no longer confirm the same Pod's result. A Worker that has lost its live supervisor state can return a saved terminal observation for its own Pod. A saved unfinished claim is `unknown`. The process and its deadline belong to the bridge supervisor. Local state lives on the OMP state volume in `agent-runs/<runId>`, with separate work, home and SDK history directories per Run.

The fixed Bun entry reads a JSON line containing `model`, `systemInstructions`, and `tools`. Once it emits `ready`, runhost writes one JSON string containing the prompt and closes stdin. The entry emits one terminal `succeeded` or `failed` frame. Only bounded diagnostic codes cross the process or network boundary. Logs carry Run ID, readiness and prompt count without the input or model credentials.

The prompt is literal user text. References to files are not attachments and must not add file contents to model requests or SDK history.
