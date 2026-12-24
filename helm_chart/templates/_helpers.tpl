{{/* vim: set filetype=mustache: */}}

{{/*
    Define the namespace in which the operator deployment will be running.
    This can be used to override the installation of the operator in the same namespace as the helm release
*/}}
{{- define "mongodb-kubernetes-operator.namespace" -}}
{{- if .Values.operator.namespace -}}
{{- .Values.operator.namespace -}}
{{- else -}}
{{- .Release.Namespace -}}
{{- end -}}
{{- end -}}

{{/*
    Name shared by a Role/ClusterRole and its binding:
    mck:member:<purpose>:<operator namespace> in member mode (kubectl plugin),
    mck:base:<purpose>:<operator namespace>:<operator name> otherwise.
    Colons can't appear in namespaces or operator names, so the fields can't be confused with each other.
    Expects a dict with the root context ("ctx") and the "purpose".
*/}}
{{- define "mongodb-kubernetes-operator.rbacName" -}}
{{- $memberCluster := .ctx.Values.memberCluster | default dict -}}
{{- $namespace := include "mongodb-kubernetes-operator.namespace" .ctx -}}
{{- if $memberCluster.enabled -}}
{{- printf "mck:member:%s:%s" .purpose $namespace -}}
{{- else -}}
{{- printf "mck:base:%s:%s:%s" .purpose $namespace .ctx.Values.operator.name -}}
{{- end -}}
{{- end -}}
