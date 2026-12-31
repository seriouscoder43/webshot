# Public Gateway and replay

The operator manages the GatewayClass, Gateway API controller, public
Gateway and certificates. Set `route.gateway` and `route.namespace` to
the Gateway name and namespace. Set `route.hostname` to the public host.
The Webshot HTTPRoute attaches to the listener named `https`.

Label the namespace that sends traffic to Webshot
`webshot.io/public-gateway=true`. Route only to the `public` port of the
`webshotd` Service. Keep the admin API and capture protocol private.

Configure HTTPS, HTTP-to-HTTPS redirects, trusted proxy hops, request
and header size limits, and a per-client-IP rate limit. Review the rate
and burst policy before deploying. In `envoy.yaml` each Gateway replica
enforces its own limit. Use a shared rate limiter to enforce a single
allowance across replicas.

## Archive downloads

ReplayWeb.page fetches archives directly from S3. Set
`daemon.s3.public_base_url` to the public download base. `webshotd` appends
`<capture UUID>.wacz` to it. Signed uploads and deletes go to
`daemon.s3.endpoint`.

Allow anonymous reads and configure CORS for the origin serving
ReplayWeb.page. Support `GET`, `HEAD` and byte ranges. Expose range and
length headers so ReplayWeb.page can read individual records from an
archive. Test replay in the browser after changing the bucket or public
hostname.
