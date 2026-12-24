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
	"strconv"
	"strings"

	"github.com/go-logr/logr"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

// APIAccess follows the container's environment order, then applies
// exporter flags. The Pod informer also serves virtual GPU attribution.
func APIAccess(spec *gpuv1.DCGMExporterSpec) (pods, configMap bool) {
	settings := Resolve(spec, Options{})
	image, _ := gpuv1.ImagePath(spec)
	legacy := IsLegacyImage(image)
	env := settings.ContainerEnv(spec, legacy, logr.Discard())

	// Native YAML overrides the generated defaults. RenderConfig reports parse errors.
	config, _ := parseExporterConfig(spec)
	if enabled, ok := lookup(config, "sources", "kubernetes", "pod_labels", "enabled").(bool); ok {
		settings.EnablePodLabels = enabled
	}
	if enabled, ok := lookup(config, "sources", "kubernetes", "pod_uid").(bool); ok {
		settings.EnablePodUID = enabled
	}

	values := make(map[string]string, len(env))
	for _, variable := range env {
		values[variable.Name] = exporterAccessValue(variable.Value, values)
	}
	labels, labelsSet := values[PodLabelsEnvName]
	uid, uidSet := values[PodUIDEnvName]
	if !labelsSet {
		labels = strconv.FormatBool(settings.EnablePodLabels)
	}
	if !uidSet {
		uid = strconv.FormatBool(settings.EnablePodUID)
	}
	virtual, set := values["KUBERNETES_VIRTUAL_GPUS"]
	if !set {
		enabled, _ := lookup(config, "sources", "kubernetes", "virtual_gpus").(bool)
		virtual = strconv.FormatBool(enabled)
	}
	kubernetes, set := values["DCGM_EXPORTER_KUBERNETES"]
	if !set {
		kubernetes = strconv.FormatBool(kubernetesEnrichmentEnabled(config))
	}
	metrics := values["DCGM_EXPORTER_CONFIGMAP_DATA"]

	file := values["DCGM_EXPORTER_CONFIG_FILE"]
	for i := 0; i < len(spec.Args); i++ {
		arg := spec.Args[i]
		if arg == "--" {
			break
		}
		key, value, assigned := strings.Cut(arg, "=")
		if !assigned {
			value = "true"
		}
		switch key {
		case "--kubernetes-enable-pod-labels", "-kubernetes-enable-pod-labels":
			labels, labelsSet = exporterAccessValue(value, values), true
		case "--kubernetes-enable-pod-uid", "-kubernetes-enable-pod-uid":
			uid, uidSet = exporterAccessValue(value, values), true
		case "--kubernetes-virtual-gpus", "-kubernetes-virtual-gpus":
			virtual = exporterAccessValue(value, values)
		case "--kubernetes", "-kubernetes", "-k", "--k":
			kubernetes = exporterAccessValue(value, values)
		case "--config-file", "-config-file", "--configmap-data", "-configmap-data", "-m", "--m":
			if !assigned {
				if i+1 == len(spec.Args) {
					continue
				}
				i++
				value = spec.Args[i]
			}
			if key == "--config-file" || key == "-config-file" {
				file = exporterAccessValue(value, values)
			} else {
				metrics = exporterAccessValue(value, values)
			}
		}
	}

	useKubernetes, _ := strconv.ParseBool(kubernetes)
	readVirtual, _ := strconv.ParseBool(virtual)
	// Before 4.11, virtual GPU attribution used only the kubelet socket.
	if readVirtual {
		older, _ := exporterBefore(image, 4, 11)
		readVirtual = !older
	}
	readLabels, _ := strconv.ParseBool(labels)
	readUID, _ := strconv.ParseBool(uid)
	// An external file can enable the other feature. Preserve an explicit
	// ClusterPolicy grant until both features are overridden. Selecting a
	// file alone never authorizes Pod reads.
	keepGrant := legacy && file != "" && (!labelsSet || !uidSet) && spec.IsKubernetesPodMetadataEnabled()
	return useKubernetes && (readLabels || readUID || readVirtual || keepGrant), metrics != "" && metrics != "none"
}

// The exporter accepts one metrics entry. Missing switches default to auto.
// Quoted boolean values have the same meaning as YAML booleans.
func kubernetesEnrichmentEnabled(config map[string]any) bool {
	metrics, _ := config["metrics"].([]any)
	if len(metrics) == 0 {
		return true
	}
	entry, _ := metrics[0].(map[string]any)
	switch value := lookup(entry, "enrichment", "kubernetes").(type) {
	case bool:
		return value
	case string:
		return !strings.EqualFold(strings.TrimSpace(value), "false")
	default:
		return true
	}
}

// Resolve a direct kubelet reference only when its value is known. Unknown
// references must not grant access to Pods.
func exporterAccessValue(value string, values map[string]string) string {
	if strings.HasPrefix(value, "$(") && strings.HasSuffix(value, ")") {
		if expanded, ok := values[value[2:len(value)-1]]; ok {
			return expanded
		}
	}
	return value
}
