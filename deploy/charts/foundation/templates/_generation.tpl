{{- define "webshot.generation" -}}
{{- printf "%s%s%s%s%s" (.Values | toJson) (.Files.Get "files/security.json") (.Files.Get "files/network.yaml") (.Files.Get "files/rbac.yaml") (.Files.Get "files/quota.yaml") | sha256sum | trunc 40 -}}
{{- end -}}

{{- define "webshot.profileHash" -}}
{{- .Files.Get "files/security.json" | sha256sum -}}
{{- end -}}
{{- define "webshot.profile" -}}
{{- printf "webshot/captured-%s.json" (include "webshot.profileHash" .) -}}
{{- end -}}
