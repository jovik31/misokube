{{/* Resolve previous chart keys without allowing ambiguous overrides on upgrade. */}}
{{- define "misokube.network" -}}
{{- $network := .Values.network -}}
{{- $result := dict -}}
{{- range $key, $legacy := dict "clusterPodCIDR" "podCIDR" "kubernetesAPIIPv4" "hostAPIIPv4" "tenantKubeconfigHost" "vclusterExternalHost" -}}
  {{- $current := get $network $key -}}
  {{- $previous := get $network $legacy -}}
  {{- if and $current $previous (ne $current $previous) -}}
    {{- fail (printf "network.%s conflicts with network.%s. Keep only network.%s in site.yaml" $key $legacy $key) -}}
  {{- end -}}
  {{- $message := printf "Set network.%s in site.yaml. See 'Find your cluster settings' in the chart README" $key -}}
  {{- $_ := set $result $key (required $message (coalesce $current $previous)) -}}
{{- end -}}
{{- $result | toYaml -}}
{{- end -}}
