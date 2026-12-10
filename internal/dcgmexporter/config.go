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
	"path/filepath"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	"github.com/NVIDIA/gpu-operator/internal/consts"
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
	// ConfigFileEnvName tells the exporter which config file to read.
	ConfigFileEnvName = "DCGM_EXPORTER_CONFIG_FILE"
	// ConfigHashAnnotation rolls the exporter Pods when the generated config changes,
	// because exporter 4.10 reads the config file only at startup.
	ConfigHashAnnotation = "nvidia.com/dcgm-exporter-config-hash"

	// HealthPortName is the container port name the probes use.
	HealthPortName = "health"
	// HealthPort is the port of the exporter's health listener.
	HealthPort = 9401

	defaultMetricsFile = "/etc/dcgm-exporter/default-counters.csv"
	customMetricsFile  = "dcgm-metrics.csv"
	metricsPort        = 9400
)

// RenderOptions are the exporter settings that come from outside the DCGMExporterSpec.
type RenderOptions struct {
	// HostEngine is the standalone DCGM address, or empty for the embedded host engine.
	HostEngine string
	// HostNetwork means the exporter runs on the node network.
	HostNetwork bool
	// DRA turns on device attribution through Kubernetes ResourceSlices.
	DRA bool
}

// RenderConfig builds the version 2 exporter config from the typed CR settings and
// merges the user's exporterConfig over it.
func RenderConfig(spec *gpuv1.DCGMExporterSpec, options RenderOptions) ([]byte, error) {
	metricsFile := defaultMetricsFile
	if spec.MetricsConfig != nil && spec.MetricsConfig.Name != "" {
		metricsFile = filepath.Join(consts.DCGMExporterMetricsConfigDir, customMetricsFile)
	}

	// The exporter treats an omitted enrichment switch as auto, so set all of them.
	enrichment := map[string]any{
		"kubernetes": "auto",
		"container":  false,
		"dra":        false,
		"hpc_jobs":   false,
	}
	sources := map[string]any{}

	if options.HostEngine != "" {
		sources["dcgm"] = map[string]any{"hostengine": options.HostEngine}
	}

	podUID, podLabels := spec.IsPodUIDEnabled(), spec.IsPodLabelsEnabled()
	if podUID || podLabels {
		allow := spec.PodLabelAllowlistRegex
		// Labels without an allowlist have always meant every label.
		if len(allow) == 0 {
			allow = []string{".*"}
		}
		sources["kubernetes"] = map[string]any{
			"pod_uid":    podUID,
			"pod_labels": map[string]any{"enabled": podLabels, "allow": allow},
		}
	}

	if options.DRA {
		sources["dra"] = map[string]any{"mode": "kubernetes"}
		enrichment["dra"] = "auto"
	}

	hpcJobMappingDir := ""
	if spec.IsHPCJobMappingEnabled() {
		hpcJobMappingDir = spec.GetHPCJobMappingDirectory()
		if hpcJobMappingDir == "" {
			hpcJobMappingDir = gpuv1.DefaultDCGMJobMappingDir
		}
		sources["hpc_jobs"] = map[string]any{"mapping_dir": hpcJobMappingDir}
		enrichment["hpc_jobs"] = "auto"
	}

	metricsListen := fmt.Sprintf(":%d", metricsPort)
	healthListen := fmt.Sprintf(":%d", HealthPort)
	// On the node network, keep the health listener off the node's public addresses.
	if options.HostNetwork {
		healthListen = fmt.Sprintf("127.0.0.1:%d", HealthPort)
	}

	exporterConfig, err := parseExporterConfig(spec)
	if err != nil {
		return nil, err
	}

	config := map[string]any{
		"version": 2,
		"metrics": []any{map[string]any{
			"name":       "default",
			"file":       metricsFile,
			"every":      "30s",
			"enrichment": enrichment,
		}},
		"outputs": map[string]any{
			"prometheus": map[string]any{
				"type":   "prometheus",
				"schema": "dcgm/v1",
				"listen": metricsListen,
			},
		},
		"server": map[string]any{"listen_health": healthListen},
	}
	if len(sources) > 0 {
		config["sources"] = sources
	}

	server := map[string]any{"listen_health": healthListen}
	if spec.WebConfig != nil {
		// The web config file is only at this path when the Operator mounts the Secret.
		server["web_config_file"] = WebConfigDirectory + "/" + spec.WebConfig.Key
	}

	mergeConfig(config, exporterConfig)
	// The Pod ports, probes, metrics Service and mounts depend on these values, so the
	// user's YAML can't change them.
	forced := map[string]any{
		"version": 2,
		"server":  server,
		"outputs": map[string]any{"prometheus": map[string]any{"type": "prometheus", "listen": metricsListen}},
	}
	if hpcJobMappingDir != "" {
		forced["sources"] = map[string]any{"hpc_jobs": map[string]any{"mapping_dir": hpcJobMappingDir}}
	}
	mergeConfig(config, forced)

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

// The exporter prefers env vars and args over its config file. These would move the metrics
// listener away from the port that the Service targets, or replace the generated config.
var (
	managedEnvNames = []string{"DCGM_EXPORTER_LISTEN", ConfigFileEnvName}
	// webConfigFileEnvName and webConfigFileArgName would replace server.web_config_file,
	// which points at the mounted webConfig Secret.
	webConfigFileEnvName = "DCGM_EXPORTER_WEB_CONFIG_FILE"
	webConfigFileArgName = "web-config-file"
	// managedArgNames are the exporter flags behind managedEnvNames, with their short forms.
	managedArgNames = []string{"address", "a", "config-file"}
)

// DropManagedEnv returns spec.Env without the variables that would override the generated
// config, and the names it dropped. Dropping them instead of failing lets values written
// for older exporters keep working. spec is not changed.
func DropManagedEnv(spec *gpuv1.DCGMExporterSpec) (kept []gpuv1.EnvVar, dropped []string) {
	managed := managedEnvNames
	if spec.WebConfig != nil {
		managed = append(slices.Clip(managed), webConfigFileEnvName)
	}
	for _, e := range spec.Env {
		if slices.Contains(managed, e.Name) {
			dropped = append(dropped, e.Name)
			continue
		}
		kept = append(kept, e)
	}
	return kept, dropped
}

// CheckArgs returns an error if spec.Args set the metrics listen address, the config file
// or, with webConfig, the web config file, which the generated config manages. The exporter
// parses flags with one or two leading dashes, and with the value either in the same arg
// after = or in the next arg.
func CheckArgs(spec *gpuv1.DCGMExporterSpec) error {
	managed := managedArgNames
	if spec.WebConfig != nil {
		managed = append(slices.Clip(managed), webConfigFileArgName)
	}
	for _, arg := range spec.Args {
		if !strings.HasPrefix(arg, "-") {
			continue
		}
		name, _, _ := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-"), "=")
		if slices.Contains(managed, name) {
			return fmt.Errorf("remove the dcgm-exporter arg %q: the Operator sets this in the generated config "+
				"for DCGM Exporter 4.10 and later", arg)
		}
	}
	return nil
}
