{{- define "webshot.captureRuntime" -}}webshot-capture-ipv4{{- end -}}

{{- define "webshot.generation" -}}
{{- $inputs := dict
  "images" (pick .Values.images "captured" "prepare-node" "verify-isolation")
  "runtimeClass" (include "webshot.captureRuntime" .)
  "resources" (pick .Values.capture "cpu" "memoryGiB" "scratchMiB")
  "verification" .Values.verification
  "seccomp" (.Files.Get "files/security.json")
  "network" (.Files.Get "files/network.yaml")
  "rbac" (.Files.Get "files/rbac.yaml")
  "quota" (.Files.Get "files/quota.yaml") -}}
{{- $inputs | mustToJson | sha256sum | trunc 40 -}}
{{- end -}}

{{- define "webshot.profileHash" -}}
{{- .Files.Get "files/security.json" | sha256sum -}}
{{- end -}}
{{- define "webshot.profile" -}}
{{- printf "webshot/captured-%s.json" (include "webshot.profileHash" .) -}}
{{- end -}}
