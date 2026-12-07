{{- define "gpu-router.labels" -}}
app.kubernetes.io/name: gpu-router
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}
