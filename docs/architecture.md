# How Webshot captures a page

Webshot packages a page and the resources Chromium retrieves into an
archive. The public API on `webshotd` lets people submit links, search for
saved pages and replay them. Operators manage capture policy through
the private admin API on `webshotd`.

## From submission to replay

1. When a client submits a link, `webshotd` returns a recent job for the
   same link or queues a new one in PostgreSQL. The client polls by job ID.
2. For each attempt, `webshotd` requests a Kubernetes Pod. Inside the Pod,
   `captured` runs Chromium, scrolls the page to trigger lazy loading and
   collects responses until the page settles. Resources loaded later may
   be missing from the archive.
3. `captured` sends the responses to `webshotd`, which validates them and
   builds the archive. `webshotd` reuses an existing capture when the link
   and content hash match. For new content, it uploads the archive to S3
   and records its metadata in PostgreSQL.
4. On success, the job returns a capture ID. Several jobs can point to
   the same capture. ReplayWeb.page reads the archive directly from S3.

Queueing, browser work and publication share a deadline. PostgreSQL keeps
the job and attempt state so another `webshotd` replica can resume work
after an interruption. Pod cleanup can continue after the job finishes.

## Isolation

Assume an attacker controls the entire `captured` container.
`verify-isolation` checks each node before Kubernetes can schedule
capture Pods there.

Network policy allows a capture Pod to reach only `webshotd` over the
capture protocol and `egressd` for Chromium requests. Both programs
authenticate requests with the same short-lived attempt token. The Pod
has no database, storage or cluster credentials.

`egressd` resolves destinations, checks HTTP and HTTPS requests against
policy and enforces traffic limits. In a [production deployment](selfhost.md),
the Gateway exposes only the public port of `webshotd`.
