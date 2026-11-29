{{- define "webshot.config" -}}
{{- $fixed := dict
  "listen" "0.0.0.0:8080"
  "admin_listen" "0.0.0.0:8081"
  "state_dir" "/work"
  "assets_dir" "/share/webshot"
  "capture_config" "/config/capture.yaml"
  "s3" (dict "credentials_file" "/s3-credentials/credentials.json")
  "allowlist_only" .Values.capture.allowlistOnly
  "https_only" .Values.capture.httpsOnly
  "pg" (dict
    "capture_meta_db_dsn_file" "/credentials/capture-dsn"
    "shared_state_db_dsn_file" "/credentials/shared-dsn")
  "crawler" (dict
    "concurrency" .Values.capture.concurrency
    "run_timeout_sec" .Values.capture.timeoutSeconds
    "job_overhead_timeout_sec" .Values.capture.overheadSeconds
    "size_limit_mib" .Values.capture.sizeMiB
    "network_down_bytes_ratio_max" .Values.capture.networkRatio) -}}
{{- $capture := dict
  "namespace" "webshot-capture"
  "image" .Values.images.captured
  "generation" (include "webshot.generation" .)
  "kubernetes_api" "https://kubernetes.default.svc"
  "kubernetes_token_file" "/kube/token"
  "kubernetes_ca_file" "/kube/ca.crt"
  "protocol_url" "https://webshotd.webshot.svc:8443"
  "protocol_listen" "0.0.0.0:8443"
  "tls_cert" "/tls/tls.crt"
  "tls_key" "/tls/tls.key"
  "protocol_ca" "/tls/ca.crt"
  "egress_ca" "/egress-public/ca.crt"
  "proxy_url" "http://egressd.webshot.svc:8080"
  "seccomp_profile" (include "webshot.profile" .)
  "scratch_mib" .Values.capture.scratchMiB -}}
{{- $egress := dict
  "listen" "0.0.0.0:8080"
  "shared_state_dsn_file" "/credentials/shared-dsn"
  "ca_cert" "/tls/tls.crt"
  "ca_key" "/tls/tls.key"
  "allowlist_only" .Values.capture.allowlistOnly
  "https_only" .Values.capture.httpsOnly
  "url_bytes_max" .Values.daemon.url_bytes_max
  "size_limit_mib" .Values.capture.sizeMiB
  "network_ratio" .Values.capture.networkRatio -}}
{{- if .Values.dev }}
{{- $_ := set $egress "upstream_ca" "/fixture-public/ca.crt" }}
{{- $_ := set $egress "fixtures" (dict
  "test-target:80" "fixtures:18080"
  "test-target:443" "fixtures:18443"
  "asset.test-target:80" "fixtures:18080"
  "asset.test-target:443" "fixtures:18443"
  "untrusted.test-target:80" "fixtures:18080"
  "untrusted.test-target:443" "fixtures:18443") }}
{{- end -}}
webshot.yaml: |
{{ mergeOverwrite (deepCopy .Values.daemon) $fixed | toYaml | indent 2 }}
capture.yaml: |
{{ toYaml $capture | indent 2 }}
egress.yaml: |
{{ toYaml $egress | indent 2 }}
{{ $sources := .Values.s3Credentials | default dict -}}
{{ with $sources.writer -}}
{{ with .config -}}
s3-writer.yaml: |
{{ toYaml . | indent 2 }}
{{- end }}
{{- end }}
{{- end -}}
