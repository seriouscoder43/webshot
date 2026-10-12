{{- define "webshot.config" -}}
webshot.toml: |
  listen = "0.0.0.0:8080"
  admin_listen = "0.0.0.0:8081"
  state_dir = "/work"
  assets_dir = "/share/webshot"
  capture_config = "/config/capture.toml"
  secdist_path = "/credentials/secdist.json"
  pg_capture_meta_db_dsn_file = "/credentials/capture-dsn"
  pg_shared_state_db_dsn_file = "/credentials/shared-dsn"
  crawler_concurrency = {{ .Values.capture.concurrency }}
  crawler_cpu_cores = {{ .Values.capture.cpu }}
  crawler_memory_gib = {{ .Values.capture.memoryGiB }}
  crawler_run_timeout_sec = {{ .Values.capture.timeoutSeconds }}
  crawler_job_overhead_timeout_sec = {{ .Values.capture.overheadSeconds }}
  crawler_size_limit_mib = {{ .Values.capture.sizeMiB }}
  crawler_network_down_bytes_ratio_max = {{ .Values.capture.networkRatio }}
  allowlist_only = {{ .Values.capture.allowlistOnly }}
  https_only = {{ .Values.capture.httpsOnly }}
{{- range $key, $value := .Values.daemon }}
  {{ $key }} = {{ if kindIs "string" $value }}{{ $value | quote }}{{ else if kindIs "bool" $value }}{{ $value }}{{ else if eq $key "tracing_sample_ratio" }}{{ $value | float64 }}{{ else }}{{ $value | int64 }}{{ end }}
{{- end }}
capture.toml: |
  namespace = "webshot-capture"
  image = {{ .Values.images.captured | quote }}
  generation = {{ include "webshot.generation" . | quote }}
  kubernetes_api = "https://kubernetes.default.svc"
  kubernetes_token_file = "/kube/token"
  kubernetes_ca_file = "/kube/ca.crt"
  protocol_url = "https://webshotd.webshot.svc:8443"
  protocol_listen = "0.0.0.0:8443"
  tls_cert = "/tls/tls.crt"
  tls_key = "/tls/tls.key"
  protocol_ca = "/tls/ca.crt"
  egress_ca = "/egress-public/ca.crt"
  proxy_url = "http://egressd.webshot.svc:8080"
  seccomp_profile = {{ include "webshot.profile" . | quote }}
  scratch_mib = {{ .Values.capture.scratchMiB }}
egress.toml: |
  listen = "0.0.0.0:8080"
  shared_state_dsn_file = "/credentials/shared-dsn"
  ca_cert = "/tls/tls.crt"
  ca_key = "/tls/tls.key"
  allowlist_only = {{ .Values.capture.allowlistOnly }}
  https_only = {{ .Values.capture.httpsOnly }}
  size_limit_mib = {{ .Values.capture.sizeMiB }}
  network_ratio = {{ .Values.capture.networkRatio }}
{{- if .Values.dev }}
  upstream_ca = "/fixture-public/ca.crt"
  [fixtures]
  "test-target:80" = "fixtures:18080"
  "test-target:443" = "fixtures:18443"
  "asset.test-target:80" = "fixtures:18080"
  "asset.test-target:443" = "fixtures:18443"
  "untrusted.test-target:80" = "fixtures:18080"
  "untrusted.test-target:443" = "fixtures:18443"
{{- end }}
{{- end -}}
