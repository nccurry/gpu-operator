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
	"path"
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

	effectiveArgs []string
	effectiveEnv  []gpuv1.EnvVar
}

// ResolveExporterConfig selects matching probes and resolves one config for the chosen image.
func ResolveExporterConfig(ctx context.Context, reader client.Reader, namespace, image string, spec *gpuv1.DCGMExporterSpec, hostEngine string, dra bool) (ResolvedConfig, error) {
	input, err := splitConfig(spec)
	if err != nil {
		return ResolvedConfig{}, err
	}

	options := ConfigOptionsFromSpec(spec, hostEngine, spec.IsHostNetworkEnabled(), dra)
	if input.csvName != nil {
		options.MetricsConfigName = *input.csvName
	}
	if options.MetricsConfigName != "" {
		options.MetricsFilePath = CustomMetricsFilePath
	}
	readPods := dra || spec.RBAC != nil && spec.RBAC.ReadPods

	if !usesDedicatedHealth(image) {
		if len(input.overlay) != 0 || input.ref != nil || spec.WebConfig != nil {
			return ResolvedConfig{}, fmt.Errorf("dcgmExporter.config v2 options and dcgmExporter.webConfig require an exporter image tagged 4.10.0 or later")
		}
		resolved, err := resolveLegacyConfig(options, spec)
		if err != nil {
			return ResolvedConfig{}, err
		}
		resolved.ReadPods = readPods || resolved.Options.PodUID || resolved.Options.PodLabels
		resolved.ConfigMapData = usesConfigMapData(resolved.configMapDataSelector())
		return resolved, nil
	}

	if options.MetricsConfigName != "" {
		if err := validateMetricsConfigMap(ctx, reader, namespace, options.MetricsConfigName, metricsConfigKey, true); err != nil {
			return ResolvedConfig{}, err
		}
	}

	webConfig, err := ResolveWebConfig(ctx, reader, namespace, spec.WebConfig)
	if err != nil {
		return ResolvedConfig{}, err
	}
	if input.ref != nil {
		input.overlay, err = readConfigOverlay(ctx, reader, namespace, input.ref)
		if err != nil {
			return ResolvedConfig{}, err
		}
	}

	metricsPort, err := DefaultMetricsPort()
	if err != nil {
		return ResolvedConfig{}, err
	}
	resolved := ResolvedConfig{Options: options, WebConfig: webConfig, ReadPods: readPods}
	if err := resolved.protectOptions(spec, metricsPort); err != nil {
		return ResolvedConfig{}, err
	}
	resolved.ReadPods = resolved.ReadPods || resolved.enrichesPods()
	configMapData := resolved.configMapDataSelector()
	if usesConfigMapData(configMapData) {
		if err := validateConfigMapData(ctx, reader, namespace, configMapData); err != nil {
			return ResolvedConfig{}, err
		}
		resolved.ConfigMapData = true
	}

	remote := hostEngine
	if value, explicit := effectiveStringOption(resolved.effectiveArgs, resolved.effectiveEnv, remoteHostEngineEnvName, remoteHostEngineFlags...); explicit {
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
	metric, err := resolved.applyOverlay(config, input.overlay, metricsPort)
	if err != nil {
		return ResolvedConfig{}, err
	}
	if err := resolved.protectSources(config, metric); err != nil {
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
	if !slices.ContainsFunc(resolved.Env, func(variable gpuv1.EnvVar) bool { return variable.Name == ConfigFileEnvName }) {
		resolved.Env = append(resolved.Env, gpuv1.EnvVar{Name: ConfigFileEnvName, Value: ConfigFilePath})
	}
	resolved.Warnings = append(resolved.Warnings, deprecatedSettings(spec, input.csvName != nil)...)
	return resolved, nil
}

// configMapDataSelector returns the API-backed collector selected by the exporter options.
func (r *ResolvedConfig) configMapDataSelector() string {
	value, _ := effectiveStringOption(r.effectiveArgs, r.effectiveEnv, configMapDataEnvName, configMapDataFlags...)
	return value
}

// enrichesPods retains the Pod-read grant for existing metadata settings.
func (r *ResolvedConfig) enrichesPods() bool {
	return effectiveBoolOption(r.Options.PodUID, r.effectiveArgs, r.effectiveEnv, podUIDEnvName, podUIDFlags...) ||
		effectiveBoolOption(r.Options.PodLabels, r.effectiveArgs, r.effectiveEnv, podLabelsEnvName, podLabelsFlags...)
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

// MetricsConfigVolume mounts the selected CSV by directory so edits reach the running Pod.
func (r ResolvedConfig) MetricsConfigVolume() (*corev1.Volume, *corev1.VolumeMount) {
	if r.Options.MetricsConfigName == "" {
		return nil, nil
	}

	const volumeName = "metrics-config"
	volume := &corev1.Volume{
		Name: volumeName,
		VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: r.Options.MetricsConfigName},
			Items:                []corev1.KeyToPath{{Key: metricsConfigKey, Path: metricsConfigKey}},
		}},
	}
	mount := &corev1.VolumeMount{Name: volumeName, MountPath: path.Dir(CustomMetricsFilePath), ReadOnly: true}
	return volume, mount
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
