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
	"context"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

// ResolvedConfig contains the settings that both controllers use to build the exporter Pod.
type ResolvedConfig struct {
	Options           ConfigOptions
	ContainerDefaults corev1.Container
	Args              []string
	Env               []gpuv1.EnvVar
	ConfigVolume      *corev1.Volume
	ConfigVolumeMount *corev1.VolumeMount
	ConfigYAML        []byte
	WebConfig         *WebConfigReference
	ReadPods          bool
	ConfigMapData     bool
	Warnings          []ConfigWarning
}

// ResolveExporterConfig selects matching probes and resolves one config for the chosen image.
func ResolveExporterConfig(ctx context.Context, reader client.Reader, namespace, image string, spec *gpuv1.DCGMExporterSpec, hostEngine string, dra bool) (ResolvedConfig, error) {
	overlay, selector, csvName, err := splitConfig(spec)
	if err != nil {
		return ResolvedConfig{}, err
	}

	options := ConfigOptionsFromSpec(spec, hostEngine, spec.IsHostNetworkEnabled(), dra)
	options.MetricsConfigName = csvName
	if csvName != "" {
		options.MetricsFilePath = CustomMetricsFilePath
	}
	readPods := dra || PodMetadataEnabled(spec) || spec.RBAC != nil && spec.RBAC.ReadPods

	if !usesDedicatedHealth(image) {
		if len(overlay) != 0 || selector != nil || spec.WebConfig != nil {
			return ResolvedConfig{}, fmt.Errorf("dcgmExporter.config v2 options and dcgmExporter.webConfig require an exporter image tagged 4.10.0 or later")
		}
		resolved := resolveLegacyConfig(options, spec)
		resolved.ReadPods = readPods
		resolved.ConfigMapData = effectiveConfigMapData(resolved.Args, resolved.Env)
		return resolved, nil
	}

	webConfig, err := ResolveWebConfig(ctx, reader, namespace, spec.WebConfig)
	if err != nil {
		return ResolvedConfig{}, err
	}
	if selector != nil {
		overlay, err = readConfigOverlay(ctx, reader, namespace, selector)
		if err != nil {
			return ResolvedConfig{}, err
		}
	}

	metricsPort, err := DefaultMetricsPort()
	if err != nil {
		return ResolvedConfig{}, err
	}
	resolved := ResolvedConfig{Options: options, WebConfig: webConfig, ReadPods: readPods}
	resolved.protectOptions(spec, metricsPort)
	resolved.ConfigMapData = effectiveConfigMapData(resolved.Args, resolved.Env)

	remote := hostEngine
	if value, _, explicit := effectiveStringOption(resolved.Args, resolved.Env, remoteHostEngineEnvName, remoteHostEngineFlags...); explicit {
		remote = value
	}
	resolved.Options.HostNetwork = options.HostNetwork || isLoopbackHostEngine(remote)
	if err := ApplyDeploymentDefaults(&resolved.ContainerDefaults, resolved.Options.HostNetwork); err != nil {
		return ResolvedConfig{}, err
	}

	config, err := baseConfig(resolved.Options)
	if err != nil {
		return ResolvedConfig{}, err
	}
	enrichment, err := resolved.applyOverlay(config, overlay, metricsPort)
	if err != nil {
		return ResolvedConfig{}, err
	}
	if err := resolved.protectSources(config, enrichment); err != nil {
		return ResolvedConfig{}, err
	}
	resolved.ConfigYAML, err = marshalConfig(config)
	if err != nil {
		return ResolvedConfig{}, err
	}

	resolved.ConfigVolume = generatedConfigVolume()
	resolved.ConfigVolumeMount = &corev1.VolumeMount{
		Name: ConfigVolumeName, MountPath: ConfigFileDirectory, ReadOnly: true,
	}
	resolved.Env = append(resolved.Env, gpuv1.EnvVar{Name: ConfigFileEnvName, Value: ConfigFilePath})
	resolved.Warnings = append(resolved.Warnings, deprecatedSettings(spec, options)...)
	return resolved, nil
}

// effectiveConfigMapData reports when the collector needs the namespaced Kubernetes API grant.
func effectiveConfigMapData(args []string, env []gpuv1.EnvVar) bool {
	value, _, _ := effectiveStringOption(args, env, configMapDataEnvName, configMapDataFlags...)
	return usesConfigMapData(value)
}

// ApplyContainerDefaults sets the exporter ports and probes while keeping unrelated ports.
func (r ResolvedConfig) ApplyContainerDefaults(container *corev1.Container) {
	defaults := r.ContainerDefaults
	ports := container.Ports
	isHealthPort := func(port corev1.ContainerPort) bool { return port.Name == HealthPortName }
	if !slices.ContainsFunc(defaults.Ports, isHealthPort) {
		ports = slices.DeleteFunc(ports, isHealthPort)
	}

	container.Ports = mergeContainerPorts(ports, defaults.Ports)
	container.StartupProbe = defaults.StartupProbe
	container.LivenessProbe = defaults.LivenessProbe
	container.ReadinessProbe = defaults.ReadinessProbe
}

// generatedConfigVolume projects the Pod annotation into the exporter's config file.
func generatedConfigVolume() *corev1.Volume {
	return &corev1.Volume{
		Name: ConfigVolumeName,
		VolumeSource: corev1.VolumeSource{DownwardAPI: &corev1.DownwardAPIVolumeSource{
			Items: []corev1.DownwardAPIVolumeFile{{
				Path: ConfigFileName,
				FieldRef: &corev1.ObjectFieldSelector{
					FieldPath: "metadata.annotations['" + ConfigAnnotation + "']",
				},
			}},
		}},
	}
}
