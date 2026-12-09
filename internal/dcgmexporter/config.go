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

// Package dcgmexporter renders the configuration shared by both GPU Operator
// deployment paths.
package dcgmexporter

import (
	"fmt"
	"net"
	"strings"

	"sigs.k8s.io/yaml"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	"github.com/NVIDIA/gpu-operator/internal/consts"
)

const (
	// DefaultMetricsFilePath is the default metrics list included in the exporter image.
	DefaultMetricsFilePath = "/etc/dcgm-exporter/default-counters.csv"
	// CustomMetricsFilePath is the mounted location of a user-supplied metrics list.
	CustomMetricsFilePath = consts.DCGMExporterMetricsConfigDir + "/" + metricsConfigKey

	// PodResourcesSocket is the kubelet socket inside either exporter container.
	PodResourcesSocket = "/var/lib/kubelet/pod-resources/kubelet.sock"
)

const (
	metricsType             = "prometheus"
	metricsSchema           = "dcgm/v1"
	remoteHostEngineEnvName = "DCGM_REMOTE_HOSTENGINE_INFO"
	podLabelsEnvName        = "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_LABELS"
	podUIDEnvName           = "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_UID"
)

// configOptions contains settings that the Operator owns in exporter config.
type configOptions struct {
	MetricsFilePath   string
	MetricsConfigName string
	HostEngine        string
	HostNetwork       bool
	PodUID            bool
	PodLabels         bool
	PodLabelAllow     []string
	DRA               bool
	HPCJobMappingDir  string
}

// newDefaultConfig returns a fresh set of static defaults for workload settings to modify.
func newDefaultConfig() map[string]any {
	return map[string]any{
		"version": 2,
		"metrics": []any{
			map[string]any{
				"name":  "default",
				"every": "30s",
				"enrichment": map[string]any{
					"kubernetes": "auto",
					"container":  false,
					"dra":        false,
					"hpc_jobs":   false,
				},
			},
		},
		"outputs": map[string]any{
			"prometheus": map[string]any{
				"type":   metricsType,
				"schema": metricsSchema,
			},
		},
	}
}

// baseConfig adds settings selected for this workload before the user overlay is applied.
func baseConfig(options configOptions) map[string]any {
	config := newDefaultConfig()
	metric := config["metrics"].([]any)[0].(map[string]any)
	// The legacy environment path uses the same resolved collector file.
	metric["file"] = options.MetricsFilePath
	enrichment := nestedMap(metric, "enrichment")

	kubernetes := map[string]any{"pod_resources_socket": PodResourcesSocket}
	sources := map[string]any{"kubernetes": kubernetes}
	if options.HostEngine != "" {
		sources["dcgm"] = map[string]any{"hostengine": options.HostEngine}
	}
	if options.PodUID || options.PodLabels || len(options.PodLabelAllow) > 0 {
		kubernetes["pod_uid"] = options.PodUID
		labels := map[string]any{"enabled": options.PodLabels}
		if len(options.PodLabelAllow) > 0 {
			labels["allow"] = append([]string(nil), options.PodLabelAllow...)
		} else if options.PodLabels {
			labels["allow"] = []string{".*"}
		}
		kubernetes["pod_labels"] = labels
	}
	if options.DRA {
		sources["dra"] = map[string]any{"mode": "kubernetes"}
		enrichment["dra"] = "auto"
	}

	if options.HPCJobMappingDir != "" {
		sources["hpc_jobs"] = map[string]any{"mapping_dir": options.HPCJobMappingDir}
		enrichment["hpc_jobs"] = "auto"
	}
	config["sources"] = sources

	prometheus := nestedMap(nestedMap(config, "outputs"), "prometheus")
	prometheus["listen"] = fmt.Sprintf(":%d", metricsPort)

	healthListen := fmt.Sprintf(":%d", HealthPort)
	// On the node network, bind health to loopback so kubelet can probe it locally.
	if options.HostNetwork {
		healthListen = fmt.Sprintf("127.0.0.1:%d", HealthPort)
	}
	server := map[string]any{"listen_health": healthListen}
	config["server"] = server

	return config
}

// marshalConfig formats the config projected from the Pod annotation.
func marshalConfig(config map[string]any) ([]byte, error) {
	data, err := yaml.Marshal(config)
	if err != nil {
		return nil, fmt.Errorf("marshal dcgm-exporter configuration: %w", err)
	}
	return data, nil
}

// configOptionsFromSpec reads Operator settings shared by both exporter modes.
// Legacy args and environment variables remain on the container and keep their
// exporter-defined precedence.
func configOptionsFromSpec(spec *gpuv1.DCGMExporterSpec, hostEngine string, hostNetwork, dra bool) configOptions {
	options := configOptions{
		MetricsFilePath: DefaultMetricsFilePath,
		HostEngine:      hostEngine,
		HostNetwork:     hostNetwork,
		DRA:             dra,
	}
	if spec == nil {
		return options
	}
	options.PodUID = spec.IsPodUIDEnabled()
	options.PodLabels = spec.IsPodLabelsEnabled()
	options.PodLabelAllow = append([]string(nil), spec.PodLabelAllowlistRegex...)

	if spec.IsHPCJobMappingEnabled() {
		options.HPCJobMappingDir = spec.GetHPCJobMappingDirectory()
		if options.HPCJobMappingDir == "" {
			options.HPCJobMappingDir = gpuv1.DefaultDCGMJobMappingDir
		}
	}

	return options
}

// isLoopbackHostEngine checks whether reaching a host engine requires access to the node's
// loopback network.
func isLoopbackHostEngine(address string) bool {
	address = strings.TrimSpace(address)
	if scheme, rest, ok := strings.Cut(address, "://"); ok {
		if scheme != "tcp" {
			return false
		}
		address = rest
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
