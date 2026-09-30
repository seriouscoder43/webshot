The operator owns GatewayClass, Gateway, certificates and the gateway controller.
Label its namespace `webshot.io/public-gateway=true`. Only webshotd port 8080 is public.
Configure HTTPS, HTTP-to-HTTPS redirection, per-client-IP rate limiting (1 request/s,
burst 15), trusted proxy hops and request/header size limits. The admin and capture
listeners must never be routed publicly. S3 downloads go directly to storage.
See envoy.yaml for the single-replica local-limit example, which uses a stricter
one-request-per-second limit without a burst allowance. With multiple gateway
replicas, configure a shared/global limiter to retain the same total allowance.
