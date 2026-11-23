---
name: first-deployment
description: Investigate and prepare a service's first GitOps deployment.
---

Start with `deployment_context` and the project source revision. Read the build, startup, storage and migration behavior. Consult the trusted GitOps service-onboarding, configuration-and-secrets, domains-and-ingress documents and comparable manifests. Resolve technical identifiers from these sources. Ask about access or retained data when they change the result and the facts do not settle the choice.

Prefer an existing verified image. Use `find_release` to locate Actions runs, `published_tags` to find actual registry tags, and `resolve_release_image` and `release_evidence` to verify the selected digest. For missing publishing CI, use the organization template and check the resulting source PR and published artifact before preparing GitOps.

Open the authorized task checkout with `open_task`, prepare referenced YAML, render with `render_task`, and review using `review_task`. Include the artifact and rollout target in that review. Run applicable isolated checks when the user has authorized the local deployment preparation. A render does not prove runtime readiness.

For an internal browser service, pair the HTTP and HTTPS routes and bind them to the same Service port. Register the exact Host in the existing environment Certificate when the task permits it. If maintainers own the Certificate, give them its identity and the exact Host to register. Once that change lands, reopen the same task and review the candidate against the new base before requesting approval.

On continuation, recover the existing task before planning more writes. At the task checkout, `review_task` reads its PR. Otherwise reopen the same task with `open_task`. After merge, `deployment_evidence` reads the saved approval and reports merge, Flux, workload and access separately.
