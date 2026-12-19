# Public Gateway

The operator manages the GatewayClass, public Gateway, certificates and
Gateway API controller. Label the controller's namespace
`webshot.io/public-gateway=true`. Expose only the `public` port of the
[`webshotd` Service](../charts/foundation/templates/services.yaml). Keep the
admin API and capture protocol private. Replay clients download WACZ files
directly from S3.

Configure HTTPS, HTTP-to-HTTPS redirects, trusted proxy hops, request and
header size limits, and a per-client-IP rate limit with a burst allowance.

The [Envoy example](envoy.yaml) limits requests per client on each replica
and allows no bursts. With multiple Gateway replicas, use a shared rate
limiter to enforce the same total allowance.
