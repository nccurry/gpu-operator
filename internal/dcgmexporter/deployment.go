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
	"maps"
	"path"
	"slices"

	corev1 "k8s.io/api/core/v1"
	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

const (
	// ConfigFileEnvName selects the generated configuration file in DCGM Exporter.
	ConfigFileEnvName = "DCGM_EXPORTER_CONFIG_FILE"
	// ConfigFileDirectory is the mount directory for the generated configuration.
	ConfigFileDirectory = "/etc/dcgm-exporter/operator/config"
	// ConfigFileName is the generated configuration file projected into the container.
	ConfigFileName = "dcgm-exporter.yaml"
	// ConfigFilePath is the full path of the generated configuration file.
	ConfigFilePath = ConfigFileDirectory + "/" + ConfigFileName
	// ConfigVolumeName is the name of the generated configuration volume.
	ConfigVolumeName = "dcgm-exporter-config"
	// ConfigAnnotation carries the generated exporter configuration for DownwardAPI projection.
	ConfigAnnotation = "nvidia.com/dcgm-exporter-config"
)

const (
	// HealthPortName is the named port used by the exporter HTTP probes.
	HealthPortName = "health"
	// HealthPort is the dedicated health listener port.
	HealthPort int32 = 9401

	metricsPort = 9400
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
	ReadPods          bool
	ConfigMapData     bool
	Warnings          []ConfigWarning

	effectiveArgs []string
	effectiveEnv  []gpuv1.EnvVar
}

// ResolveExporterConfig selects matching probes and resolves one config for the chosen image.
func ResolveExporterConfig(
	ctx context.Context,
	reader client.Reader,
	namespace, image string,
	spec *gpuv1.DCGMExporterSpec,
	hostEngine string,
	dra bool,
) (ResolvedConfig, error) {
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
		if len(input.overlay) != 0 || input.ref != nil {
			return ResolvedConfig{}, fmt.Errorf(
				"GPU Operator requires DCGM Exporter 4.10.0 or later for YAML overrides in dcgmExporter.config",
			)
		}
		resolvedConfig, err := resolveLegacyConfig(options, spec)
		if err != nil {
			return ResolvedConfig{}, err
		}
		resolvedConfig.ReadPods = readPods || resolvedConfig.Options.PodUID || resolvedConfig.Options.PodLabels
		resolvedConfig.ConfigMapData = usesConfigMapData(resolvedConfig.configMapDataSelector())
		return resolvedConfig, nil
	}

	if options.MetricsConfigName != "" {
		if err := validateMetricsConfigMap(ctx, reader, namespace, options.MetricsConfigName, metricsConfigKey, true); err != nil {
			return ResolvedConfig{}, err
		}
	}

	if input.ref != nil {
		input.overlay, err = readConfigOverlay(ctx, reader, namespace, input.ref)
		if err != nil {
			return ResolvedConfig{}, err
		}
	}

	resolvedConfig := ResolvedConfig{Options: options, ReadPods: readPods}
	if err := resolvedConfig.protectOptions(spec); err != nil {
		return ResolvedConfig{}, err
	}
	resolvedConfig.ReadPods = resolvedConfig.ReadPods || resolvedConfig.enrichesPods()
	configMapData := resolvedConfig.configMapDataSelector()
	if usesConfigMapData(configMapData) {
		if err := validateConfigMapData(ctx, reader, namespace, configMapData); err != nil {
			return ResolvedConfig{}, err
		}
		resolvedConfig.ConfigMapData = true
	}

	remote := hostEngine
	remoteOverride, hasRemoteOverride := effectiveStringOption(
		resolvedConfig.effectiveArgs, resolvedConfig.effectiveEnv,
		remoteHostEngineEnvName, remoteHostEngineFlags...,
	)
	if hasRemoteOverride {
		remote = remoteOverride
	}
	resolvedConfig.Options.HostNetwork = options.HostNetwork || isLoopbackHostEngine(remote)
	host := ""
	if resolvedConfig.Options.HostNetwork {
		host = "127.0.0.1"
	}

	resolvedConfig.ContainerDefaults = exporterProbes(intstr.FromString(HealthPortName), "/healthz", "/readyz", host)
	resolvedConfig.ContainerDefaults.Ports = []corev1.ContainerPort{
		{Name: "metrics", ContainerPort: metricsPort},
		{Name: HealthPortName, ContainerPort: HealthPort},
	}

	config := baseConfig(resolvedConfig.Options)
	metric, err := resolvedConfig.applyOverlay(config, input.overlay)
	if err != nil {
		return ResolvedConfig{}, err
	}
	if err := resolvedConfig.protectSources(config, metric); err != nil {
		return ResolvedConfig{}, err
	}
	resolvedConfig.ConfigYAML, err = marshalConfig(config)
	if err != nil {
		return ResolvedConfig{}, err
	}

	resolvedConfig.ConfigVolume = generatedConfigVolume()
	resolvedConfig.ConfigVolumeMount = &corev1.VolumeMount{
		Name: ConfigVolumeName, MountPath: ConfigFileDirectory, ReadOnly: true,
	}
	if !slices.ContainsFunc(resolvedConfig.Env, func(variable gpuv1.EnvVar) bool { return variable.Name == ConfigFileEnvName }) {
		resolvedConfig.Env = append(resolvedConfig.Env, gpuv1.EnvVar{Name: ConfigFileEnvName, Value: ConfigFilePath})
	}
	resolvedConfig.Warnings = append(resolvedConfig.Warnings, deprecatedSettings(spec, input.csvName != nil)...)
	return resolvedConfig, nil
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

// exporterProbes gives the exporter time to initialize before liveness checks begin.
func exporterProbes(port intstr.IntOrString, livePath, readyPath, host string) corev1.Container {
	probe := func(path string) *corev1.Probe {
		return &corev1.Probe{ProbeHandler: corev1.ProbeHandler{
			HTTPGet: &corev1.HTTPGetAction{Path: path, Port: port, Host: host},
		}}
	}

	container := corev1.Container{
		StartupProbe:   probe(livePath),
		LivenessProbe:  probe(livePath),
		ReadinessProbe: probe(readyPath),
	}
	container.StartupProbe.PeriodSeconds = 5
	container.StartupProbe.FailureThreshold = 60
	container.LivenessProbe.PeriodSeconds = 5
	return container
}

// ApplyContainerDefaults sets the exporter ports and probes while keeping unrelated ports.
func (r ResolvedConfig) ApplyContainerDefaults(container *corev1.Container) {
	defaults := r.ContainerDefaults
	ports := slices.Clone(container.Ports)
	// Remove the dedicated health port when rolling back to an older exporter.
	isHealthPort := func(port corev1.ContainerPort) bool { return port.Name == HealthPortName }
	if !slices.ContainsFunc(defaults.Ports, isHealthPort) {
		ports = slices.DeleteFunc(ports, isHealthPort)
	}
	for _, port := range defaults.Ports {
		index := slices.IndexFunc(ports, func(existing corev1.ContainerPort) bool {
			return existing.Name == port.Name
		})
		if index == -1 {
			ports = append(ports, port)
			continue
		}
		ports[index].ContainerPort = port.ContainerPort
	}

	container.Ports = ports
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

// ValidateConfigAnnotation checks the keys and size of the final Pod annotations before
// projecting the generated config.
func ValidateConfigAnnotation(config []byte, annotations map[string]string) error {
	if value, exists := annotations[ConfigAnnotation]; exists && value != string(config) {
		return fmt.Errorf("pod template annotation %q is reserved for the generated dcgm-exporter configuration", ConfigAnnotation)
	}

	combined := make(map[string]string, len(annotations)+1)
	maps.Copy(combined, annotations)
	combined[ConfigAnnotation] = string(config)
	errs := apivalidation.ValidateAnnotations(combined, field.NewPath("spec", "template", "metadata", "annotations"))
	for _, err := range errs {
		if err.Type == field.ErrorTypeTooLong {
			return fmt.Errorf(
				"generated dcgm-exporter configuration and other Pod annotations exceed Kubernetes' %d-byte "+
					"annotation limit; reduce exporter settings or other Pod annotations: %w",
				apivalidation.TotalAnnotationSizeLimitB, err,
			)
		}
	}
	return errs.ToAggregate()
}

// SetConfigAnnotation validates and records the configuration projected into the Pod.
func SetConfigAnnotation(annotations map[string]string, config []byte) error {
	if err := ValidateConfigAnnotation(config, annotations); err != nil {
		return err
	}
	annotations[ConfigAnnotation] = string(config)
	return nil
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
