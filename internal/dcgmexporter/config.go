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

// Package dcgmexporter holds the DCGM Exporter settings shared by the ClusterPolicy and
// GPUCluster controllers.
package dcgmexporter

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"sigs.k8s.io/yaml"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

const (
	// ConfigMapName is the ConfigMap that holds the generated exporter config.
	ConfigMapName = "nvidia-dcgm-exporter-generated-config"
	// ConfigFileName is the ConfigMap key and the file name in the container.
	ConfigFileName = "dcgm-exporter.yaml"
	// ConfigDirectory is where the generated config ConfigMap is mounted.
	ConfigDirectory = "/etc/dcgm-exporter/operator/config"
	// ConfigFilePath is the generated config file in the container.
	ConfigFilePath = ConfigDirectory + "/" + ConfigFileName
	// WebConfigDirectory is where the web config Secret is mounted.
	WebConfigDirectory = "/etc/dcgm-exporter/operator/web-config"
	// ConfigHashAnnotation rolls the exporter Pods when the generated config changes,
	// because exporter 4.10 reads the config file only at startup.
	ConfigHashAnnotation = "nvidia.com/dcgm-exporter-config-hash"

	// HealthPortName is the container port name the probes use.
	HealthPortName = "health"
	// HealthPort is the port of the exporter's health listener.
	HealthPort = 9401
	// LivenessPath and ReadinessPath are the health listener's probe endpoints.
	LivenessPath  = "/healthz"
	ReadinessPath = "/readyz"

	metricsPort = 9400
)

// RenderConfig builds the version 2 exporter config from the typed CR settings and
// merges the user's exporterConfig over it.
func RenderConfig(spec *gpuv1.DCGMExporterSpec, options Options) ([]byte, error) {
	settings := Resolve(spec, options)

	// The exporter treats an omitted enrichment switch as auto, so set all of them.
	enrichment := map[string]any{
		"kubernetes": "auto",
		"container":  false,
		"dra":        false,
		"hpc_jobs":   false,
	}
	sources := map[string]any{}

	dcgm := map[string]any{}
	if settings.RemoteHostEngine != "" {
		dcgm["hostengine"] = settings.RemoteHostEngine
	}
	if settings.EnableDRA {
		dcgm["detect_bind_unbind"] = map[string]any{"enabled": true}
	}
	if len(dcgm) > 0 {
		sources["dcgm"] = dcgm
	}

	// A user env var can turn pod labels on, which Resolve reports as an allowlist. The exporter
	// refuses enabled pod labels without an allowlist, so write it whenever there is one.
	if settings.EnablePodUID || settings.EnablePodLabels || len(settings.PodLabelAllowlist) > 0 {
		allow := settings.PodLabelAllowlist
		// With only the pod UID on, .* is the allowlist that pod labels would get by default.
		if len(allow) == 0 {
			allow = []string{".*"}
		}
		sources["kubernetes"] = map[string]any{
			"pod_uid":    settings.EnablePodUID,
			"pod_labels": map[string]any{"enabled": settings.EnablePodLabels, "allow": allow},
		}
	}

	if settings.EnableDRA {
		sources["dra"] = map[string]any{"mode": "kubernetes"}
		enrichment["dra"] = "auto"
	}

	if settings.HPCJobMappingDir != "" {
		sources["hpc_jobs"] = map[string]any{"mapping_dir": settings.HPCJobMappingDir}
		enrichment["hpc_jobs"] = "auto"
	}

	healthListen := fmt.Sprintf(":%d", HealthPort)
	// On the node network, keep the health listener off the node's public addresses.
	if settings.HostNetwork {
		healthListen = fmt.Sprintf("127.0.0.1:%d", HealthPort)
	}
	server := map[string]any{"listen_health": healthListen}
	if spec.WebConfig != nil {
		// The web config file is only at this path when the Operator mounts the Secret.
		server["web_config_file"] = WebConfigDirectory + "/" + spec.WebConfig.Key
	}

	// The 4.10 spelling also works on 4.11, so keep it when the tag is unknown.
	before411, known := exporterBefore(options.Image, 4, 11)
	const schema411 = "dcgm/1.0.0"
	schema := "dcgm/v1"
	if known && !before411 {
		schema = schema411
	}

	config := map[string]any{
		"version": 2,
		"metrics": []any{map[string]any{
			"name":       "default",
			"file":       settings.Collectors,
			"every":      "30s",
			"enrichment": enrichment,
		}},
		"outputs": map[string]any{
			"prometheus": map[string]any{
				"type":   "prometheus",
				"schema": schema,
				"listen": fmt.Sprintf(":%d", metricsPort),
			},
		},
		"server": server,
	}
	if len(sources) > 0 {
		config["sources"] = sources
	}

	exporterConfig, err := parseExporterConfig(spec)
	if err != nil {
		return nil, err
	}
	// A retained override would prevent 4.10 from starting after a downgrade.
	if known && before411 && lookup(exporterConfig, "outputs", "prometheus", "schema") == schema411 {
		return nil, fmt.Errorf("%s.outputs.prometheus.schema: %s requires DCGM Exporter 4.11 or later. "+
			"Remove the override to use the generated schema", exporterConfigField, schema411)
	}

	// The user's YAML can't change the managed keys, so set them back after the merge.
	managed := managedValues(config, spec)
	mergeConfig(config, exporterConfig)
	for _, key := range managed {
		setPath(config, key.path, key.value)
	}
	defaultPodLabelAllowlist(config)

	data, err := yaml.Marshal(config)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal the dcgm-exporter config: %w", err)
	}
	return data, nil
}

// ConfigHash returns the value for ConfigHashAnnotation.
func ConfigHash(config []byte) string {
	sum := sha256.Sum256(config)
	return hex.EncodeToString(sum[:])
}
