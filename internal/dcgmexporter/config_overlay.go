/**
# Copyright (c) NVIDIA CORPORATION.  All rights reserved.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
**/

package dcgmexporter

import (
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"path"
	"strings"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

// ConfigWarning reports a protected or deprecated exporter setting.
type ConfigWarning struct {
	Field        string
	ManagedValue any
	Replacement  string
}

// mergeConfig merges maps by key and replaces other values, including lists.
func mergeConfig(base, overlay map[string]any) {
	for key, value := range overlay {
		baseMap := nestedMap(base, key)
		overlayMap, isMap := value.(map[string]any)
		if baseMap != nil && isMap {
			mergeConfig(baseMap, overlayMap)
		} else {
			base[key] = value
		}
	}
}

// nestedMap gets a YAML mapping without casting scalar or list values.
func nestedMap(parent map[string]any, key string) map[string]any {
	value, _ := parent[key].(map[string]any)
	return value
}

// configSection checks a mapping that controls resources belonging to the Operator.
func configSection(parent map[string]any, key, field string) (map[string]any, error) {
	if value := nestedMap(parent, key); value != nil {
		return value, nil
	}
	if _, exists := parent[key]; exists {
		return nil, fmt.Errorf("%s.%s must be a mapping", configField, field)
	}

	value := make(map[string]any)
	parent[key] = value
	return value, nil
}

// keepConfigValue restores an incompatible value while preserving valid alternatives.
func (r *ResolvedConfig) keepConfigValue(section map[string]any, key, field string, managed any, accepts func(any) bool) {
	if value, exists := section[key]; exists {
		if accepts(value) {
			return
		}
		r.Warnings = append(r.Warnings, ConfigWarning{Field: configField + "." + field, ManagedValue: managed})
	}

	if managed == nil {
		delete(section, key)
	} else {
		section[key] = managed
	}
}

// exactConfigValue compares a scalar to an Operator-owned value.
func exactConfigValue(want any) func(any) bool {
	return func(value any) bool { return value == want }
}

// protectServer keeps the probe and metrics Service reachable and the web Secret selected.
func (r *ResolvedConfig) protectServer(config, base map[string]any, metricsPort int32) error {
	health := base["listen_health"].(string)
	server, err := configSection(config, "server", "server")
	if err != nil {
		return err
	}

	r.keepConfigValue(server, "listen_health", "server.listen_health", health, func(value any) bool {
		address, ok := value.(string)
		if !ok || r.Options.HostNetwork {
			return ok && address == health
		}

		host, port, err := net.SplitHostPort(address)
		_, healthPort, _ := net.SplitHostPort(health)
		return err == nil && port == healthPort && wildcardHost(address, host)
	})
	r.keepConfigValue(server, "web_config_file", "server.web_config_file", base["web_config_file"], exactConfigValue(r.Options.WebConfigFilePath))
	if _, exists := server["systemd_socket"]; exists {
		r.keepConfigValue(server, "systemd_socket", "server.systemd_socket", false, exactConfigValue(false))
	}

	outputs, err := configSection(config, "outputs", "outputs")
	if err != nil {
		return err
	}
	if len(outputs) != 1 {
		r.Warnings = append(r.Warnings, ConfigWarning{Field: configField + ".outputs", ManagedValue: "one Prometheus output"})
		prometheus := nestedMap(outputs, "prometheus")
		outputs = make(map[string]any)
		if prometheus != nil {
			outputs["prometheus"] = prometheus
		} else {
			outputs["prometheus"] = map[string]any{}
		}
		config["outputs"] = outputs
	}
	for name := range outputs {
		output, err := configSection(outputs, name, "outputs.*")
		if err != nil {
			return err
		}

		listen := fmt.Sprintf(":%d", metricsPort)
		outputPath := "outputs.*."
		r.keepConfigValue(output, "type", outputPath+"type", metricsType, exactConfigValue(metricsType))
		r.keepConfigValue(output, "schema", outputPath+"schema", metricsSchema, exactConfigValue(metricsSchema))
		r.keepConfigValue(output, "listen", outputPath+"listen", listen, func(value any) bool {
			address, ok := value.(string)
			return ok && serviceAddress(strings.TrimSpace(address), metricsPort)
		})
	}

	return nil
}

// applyOverlay merges one user source and protects the Kubernetes deployment settings.
func (r *ResolvedConfig) applyOverlay(base, overlay map[string]any, metricsPort int32) (map[string]any, error) {
	serverDefaults := maps.Clone(nestedMap(base, "server"))
	defaultMetrics := base["metrics"].([]any)[0].(map[string]any)

	// A single named Prometheus output may carry a different name.
	if outputs := nestedMap(overlay, "outputs"); len(outputs) == 1 {
		for name := range outputs {
			if strings.TrimSpace(name) != "" && name != "prometheus" {
				base["outputs"] = map[string]any{name: nestedMap(base, "outputs")["prometheus"]}
			}
		}
	}
	mergeConfig(base, overlay)

	r.keepConfigValue(base, "version", "version", 2, func(value any) bool { return value == 2 || value == json.Number("2") })
	if err := r.protectServer(base, serverDefaults, metricsPort); err != nil {
		return nil, err
	}

	metricList, ok := base["metrics"].([]any)
	if !ok || len(metricList) != 1 {
		return nil, fmt.Errorf("%s.metrics must have one complete entry", configField)
	}
	metrics, ok := metricList[0].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s.metrics[0] must be a mapping", configField)
	}
	name, _ := metrics["name"].(string)
	file, isFile := metrics["file"].(string)
	file = strings.TrimSpace(file)
	fields, areFields := metrics["fields"].([]any)
	if (metrics["file"] != nil && !isFile) || (metrics["fields"] != nil && !areFields) ||
		strings.TrimSpace(name) == "" || (file != "") == (len(fields) > 0) {
		return nil, fmt.Errorf("%s.metrics[0] requires a name and either a CSV file or inline fields", configField)
	}

	if r.Options.MetricsConfigName != "" {
		r.keepConfigValue(metrics, "file", "metrics[0].file", CustomMetricsFilePath, exactConfigValue(CustomMetricsFilePath))
		if len(fields) > 0 {
			r.Warnings = append(r.Warnings, ConfigWarning{Field: configField + ".metrics[0].fields", ManagedValue: CustomMetricsFilePath})
			delete(metrics, "fields")
		}
	} else if file == oldMetricsFilePath {
		r.keepConfigValue(metrics, "file", "metrics[0].file", DefaultMetricsFilePath, exactConfigValue(DefaultMetricsFilePath))
	}
	if _, exists := metrics["every"]; !exists {
		metrics["every"] = defaultMetrics["every"]
	}

	enrichment, err := configSection(metrics, "enrichment", "metrics[0].enrichment")
	if err != nil {
		return nil, err
	}
	for key, value := range nestedMap(defaultMetrics, "enrichment") {
		// The exporter treats null as unset. Use the same default for preflight.
		if enrichment[key] == nil {
			enrichment[key] = value
		}
	}
	return metrics, nil
}

// usesManagedMetricsPath detects attempts to read one of the Operator's collector mounts.
func usesManagedMetricsPath(file string) bool {
	directory := path.Dir(CustomMetricsFilePath)
	clean := path.Clean(file)
	return clean == directory || strings.HasPrefix(clean, directory+"/")
}

// protectSources keeps runtime paths aligned with mounts and checks the effective permissions.
func (r *ResolvedConfig) protectSources(config, metric map[string]any) error {
	enrichment := nestedMap(metric, "enrichment")
	sources, err := configSection(config, "sources", "sources")
	if err != nil {
		return err
	}
	kubernetes, err := configSection(sources, "kubernetes", "sources.kubernetes")
	if err != nil {
		return err
	}
	r.keepConfigValue(kubernetes, "pod_resources_socket", "sources.kubernetes.pod_resources_socket", PodResourcesSocket, exactConfigValue(PodResourcesSocket))

	if err := r.checkPodAccess(kubernetes, enrichment); err != nil {
		return err
	}
	if err := r.checkDRA(sources, enrichment); err != nil {
		return err
	}
	if err := r.checkHPC(sources, enrichment); err != nil {
		return err
	}

	if effectiveBoolOption(settingEnabled(enrichment["container"]), r.effectiveArgs, r.effectiveEnv, containerLabelsEnvName, containerLabelsFlags...) {
		return fmt.Errorf("%s.metrics[0].enrichment.container requires a container runtime socket, which the Operator exporter does not mount", configField)
	}

	file, _ := metric["file"].(string)
	file = strings.TrimSpace(file)
	if file != "" && !path.IsAbs(file) {
		file = path.Join(ConfigFileDirectory, file)
	}
	if value, explicit := effectiveStringOption(r.effectiveArgs, r.effectiveEnv, metricsCollectorsEnvName, collectorsFlags...); explicit {
		file = value
	}
	if r.ConfigMapData {
		// The compatible API-backed collector replaces any CSV selected by YAML.
		file = ""
	}
	if r.Options.MetricsConfigName == "" && usesManagedMetricsPath(file) {
		return fmt.Errorf("%s.metrics[0].file selects the Operator's custom CSV path without the mount from %s.name", configField, configField)
	}

	if _, hasDCGM := sources["dcgm"]; hasDCGM || r.Options.HostEngine != "" {
		dcgm, err := configSection(sources, "dcgm", "sources.dcgm")
		if err != nil {
			return err
		}
		if address, ok := dcgm["hostengine"].(string); ok {
			dcgm["hostengine"] = strings.TrimSpace(address)
		}
		r.keepConfigValue(dcgm, "hostengine", "sources.dcgm.hostengine", r.Options.HostEngine, func(value any) bool {
			address, ok := value.(string)
			return ok && (r.Options.HostEngine == "" || strings.TrimSpace(address) != "") && (r.Options.HostNetwork || !isLoopbackHostEngine(address))
		})
	}
	return nil
}

// checkPodAccess makes legacy grants compatible with YAML and explicit flag precedence.
func (r *ResolvedConfig) checkPodAccess(kubernetes, enrichment map[string]any) error {
	podLabels, err := configSection(kubernetes, "pod_labels", "sources.kubernetes.pod_labels")
	if err != nil {
		return err
	}

	uid := effectiveBoolOption(settingEnabled(kubernetes["pod_uid"]), r.effectiveArgs, r.effectiveEnv, podUIDEnvName, podUIDFlags...)
	labels := effectiveBoolOption(settingEnabled(podLabels["enabled"]), r.effectiveArgs, r.effectiveEnv, podLabelsEnvName, podLabelsFlags...)
	// Older settings treated a missing allowlist as "all labels".
	legacyLabels := effectiveBoolOption(r.Options.PodLabels, r.effectiveArgs, r.effectiveEnv, podLabelsEnvName, podLabelsFlags...)
	if labels && legacyLabels {
		if _, present := podLabels["allow"]; !present {
			podLabels["allow"] = []string{".*"}
		}
	}
	if len(podLabels) == 0 {
		delete(kubernetes, "pod_labels")
	}

	useKubernetes := effectiveBoolOption(settingEnabled(enrichment["kubernetes"]), r.effectiveArgs, r.effectiveEnv, kubernetesEnvName, kubernetesFlags...)
	if useKubernetes && (uid || labels) && !r.ReadPods {
		return fmt.Errorf("%s.sources.kubernetes requests Pod metadata; set dcgmExporter.rbac.readPods=true to grant Pod read access", configField)
	}
	return nil
}

// checkDRA keeps DRA on the Kubernetes source and checks its availability.
func (r *ResolvedConfig) checkDRA(sources, enrichment map[string]any) error {
	dra := effectiveBoolOption(settingEnabled(enrichment["dra"]), r.effectiveArgs, r.effectiveEnv, enableDRAEnvName, enableDRAFlags...)
	_, hasSource := sources["dra"]
	if !r.Options.DRA && (dra || hasSource) {
		return fmt.Errorf("%s DRA settings require the GPUCluster DRA exporter", configField)
	}
	if hasSource {
		draSource, err := configSection(sources, "dra", "sources.dra")
		if err != nil {
			return err
		}
		r.keepConfigValue(draSource, "mode", "sources.dra.mode", "kubernetes", exactConfigValue("kubernetes"))
	}
	if dra && !isAutoEnrichment(enrichment["dra"], r.effectiveArgs, r.effectiveEnv) &&
		!effectiveBoolOption(settingEnabled(enrichment["kubernetes"]), r.effectiveArgs, r.effectiveEnv, kubernetesEnvName, kubernetesFlags...) {
		return fmt.Errorf("%s DRA enrichment requires Kubernetes enrichment", configField)
	}
	return nil
}

// checkHPC makes the effective mapping directory match the configured host mount.
func (r *ResolvedConfig) checkHPC(sources, enrichment map[string]any) error {
	mount := r.Options.HPCJobMappingDir
	hpc, err := configSection(sources, "hpc_jobs", "sources.hpc_jobs")
	if err != nil {
		return err
	}

	_, hasPath := hpc["mapping_dir"]
	if mount != "" {
		r.keepConfigValue(hpc, "mapping_dir", "sources.hpc_jobs.mapping_dir", mount, exactConfigValue(mount))
	} else {
		requested := hasPath || settingEnabled(enrichment["hpc_jobs"])
		if value, explicit := effectiveStringOption(r.effectiveArgs, r.effectiveEnv, hpcMappingEnvName, hpcMappingFlags...); explicit {
			requested = value != ""
		}
		if requested {
			return fmt.Errorf("%s HPC job mapping requires a directory mounted by dcgmExporter.hpcJobMapping", configField)
		}
	}
	if len(hpc) == 0 {
		delete(sources, "hpc_jobs")
	}
	return nil
}

// settingEnabled treats the exporter's auto mode as an attempt to use a source.
func settingEnabled(value any) bool {
	if raw, ok := value.(string); ok {
		switch strings.TrimSpace(raw) {
		case "auto", "true", "True", "TRUE":
			return true
		}
	}
	return value == true
}

// isAutoEnrichment reports when DRA may turn off if Kubernetes attribution is disabled.
func isAutoEnrichment(value any, args []string, env []gpuv1.EnvVar) bool {
	_, explicit := effectiveStringOption(args, env, enableDRAEnvName, enableDRAFlags...)
	raw, _ := value.(string)
	return !explicit && strings.TrimSpace(raw) == "auto"
}
