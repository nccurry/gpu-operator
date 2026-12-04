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
	"slices"

	corev1 "k8s.io/api/core/v1"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

// ResolvedConfig contains the settings that both controllers use to build the exporter Pod.
type ResolvedConfig struct {
	Options           ConfigOptions
	ContainerDefaults corev1.Container
	Env               []gpuv1.EnvVar
	ConfigVolume      *corev1.Volume
	ConfigVolumeMount *corev1.VolumeMount
	ConfigYAML        []byte
}

// ResolveExporterConfig selects matching probes and configuration for the resolved image.
func ResolveExporterConfig(image string, spec *gpuv1.DCGMExporterSpec, hostEngine string, dra bool) (ResolvedConfig, error) {
	options := ConfigOptionsFromSpec(spec, hostEngine, spec.IsHostNetworkEnabled(), dra)
	if !usesDedicatedHealth(image) {
		if err := validateLegacyConfig(spec); err != nil {
			return ResolvedConfig{}, err
		}
		return resolveLegacyConfig(options, spec.Env), nil
	}

	if err := ValidateUserOverrides(spec.Args, spec.Env); err != nil {
		return ResolvedConfig{}, err
	}
	if err := ValidateWebConfigOverride(spec.Args, spec.Env, options.WebConfigFilePath); err != nil {
		return ResolvedConfig{}, err
	}

	resolved := ResolvedConfig{Options: options}
	if err := ApplyDeploymentDefaults(&resolved.ContainerDefaults, options.HostNetwork); err != nil {
		return ResolvedConfig{}, err
	}

	if spec.NativeConfig == nil {
		data, err := RenderConfig(options)
		if err != nil {
			return ResolvedConfig{}, err
		}
		resolved.ConfigYAML = data
		resolved.ConfigVolume = generatedConfigVolume()
	} else {
		resolved.ConfigVolume = &corev1.Volume{
			Name: ConfigVolumeName,
			VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: spec.NativeConfig.Name},
				Items:                []corev1.KeyToPath{{Key: spec.NativeConfig.Key, Path: ConfigFileName}},
			}},
		}
	}
	resolved.ConfigVolumeMount = &corev1.VolumeMount{
		Name: ConfigVolumeName, MountPath: ConfigFileDirectory, ReadOnly: true,
	}
	resolved.Env = append(slices.Clone(spec.Env), gpuv1.EnvVar{Name: ConfigFileEnvName, Value: ConfigFilePath})
	return resolved, nil
}

// ApplyContainerDefaults sets the exporter ports and probes while keeping unrelated ports.
func (r ResolvedConfig) ApplyContainerDefaults(container *corev1.Container) {
	defaults := r.ContainerDefaults
	ports := container.Ports
	if r.ConfigVolume == nil {
		ports = slices.DeleteFunc(ports, func(port corev1.ContainerPort) bool {
			return port.Name == HealthPortName
		})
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
