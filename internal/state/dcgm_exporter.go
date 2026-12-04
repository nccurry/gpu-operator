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

package state

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	nvidiav1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	nvidiav1alpha1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1alpha1"
	"github.com/NVIDIA/gpu-operator/internal/consts"
	"github.com/NVIDIA/gpu-operator/internal/dcgmexporter"
)

const (
	// dcgmExporterImageEnvName is the fallback env var for the dcgm-exporter image when the
	// CR does not specify repository/image/version.
	dcgmExporterImageEnvName = "DCGM_EXPORTER_IMAGE"

	// dcgmRemoteHostEngine points dcgm-exporter at the standalone nvidia-dcgm-dra
	// hostengine Service (manifests/state-dcgm/0600_service.yaml).
	dcgmRemoteHostEngine = "nvidia-dcgm-dra:5555"

	dcgmExporterDefaultKubeletRootDir = "/var/lib/kubelet"
)

func NewStateDCGMExporter(
	k8sClient client.Client,
	namespace string,
	scheme *runtime.Scheme,
	manifestDir string) (State, error) {

	skel, err := newStateSkel(k8sClient, namespace, scheme, manifestDir,
		"state-dcgm-exporter", "NVIDIA DCGM Exporter deployed in the cluster")
	if err != nil {
		return nil, err
	}
	return &configurableState{
		stateSkel: skel,
		isEnabled: func(cr *nvidiav1alpha1.GPUCluster) bool {
			return cr.Spec.DCGMExporter != nil && cr.Spec.DCGMExporter.IsEnabled()
		},
		imageOverride: func(cr *nvidiav1alpha1.GPUCluster) (string, string, string) {
			spec := cr.Spec.DCGMExporter
			return spec.Repository, spec.Image, spec.Version
		},
		imageEnvName:    dcgmExporterImageEnvName,
		buildRenderData: buildDCGMExporterRenderData,
	}, nil
}

func buildDCGMExporterRenderData(ctx context.Context, s *configurableState, cr *nvidiav1alpha1.GPUCluster, imagePath, apiVersion, openshiftVersion string) (any, error) {
	spec := cr.Spec.DCGMExporter
	dedicatedHealth := dcgmexporter.UsesDedicatedHealth(imagePath)
	if dedicatedHealth {
		if err := dcgmexporter.ValidateUserOverrides(spec.Args, spec.Env); err != nil {
			return nil, err
		}
	} else if err := dcgmexporter.ValidateLegacyConfig(spec); err != nil {
		return nil, err
	}

	// When standalone DCGM is enabled the exporter targets it; otherwise it runs embedded.
	remoteHostEngine := ""
	if dcgmEnabled(cr) {
		remoteHostEngine = dcgmRemoteHostEngine
	}

	// Mount a collector CSV only when the user selects a ConfigMap.
	metricsConfigName := ""
	if spec.MetricsConfig != nil && spec.MetricsConfig.Name != "" {
		metricsConfigName = spec.MetricsConfig.Name
	}

	kubeletRootDir := cr.Spec.HostPaths.KubeletRootDir
	if kubeletRootDir == "" {
		kubeletRootDir = dcgmExporterDefaultKubeletRootDir
	}

	// Skip the ServiceMonitor when its CRD is absent so a default install without the
	// Prometheus Operator does not fail (matches the ClusterPolicy path).
	serviceMonitorEnabled := spec.ServiceMonitor != nil &&
		spec.ServiceMonitor.Enabled != nil && *spec.ServiceMonitor.Enabled
	if serviceMonitorEnabled && !serviceMonitorCRDServed(s.client) {
		log.FromContext(ctx).V(consts.LogLevelInfo).Info(
			"ServiceMonitor CRD not served; skipping dcgm-exporter ServiceMonitor creation")
		serviceMonitorEnabled = false
	}

	configOptions := dcgmexporter.ConfigOptionsFromSpec(spec, remoteHostEngine, spec.IsHostNetworkEnabled(), true)
	if err := dcgmexporter.ValidateWebConfigOverride(spec.Args, spec.Env, configOptions.WebConfigFilePath); err != nil {
		return nil, err
	}
	webConfig, err := dcgmexporter.ResolveWebConfig(ctx, s.client, s.namespace, spec.WebConfig)
	if err != nil {
		return nil, err
	}
	var nativeConfig *dcgmexporter.NativeConfigReference
	if spec.NativeConfig != nil {
		nativeOptions := dcgmexporter.NativeConfigOptions{
			HostNetwork:          configOptions.HostNetwork,
			RequireHostEngine:    configOptions.HostEngine != "",
			DRA:                  true,
			CustomMetricsEnabled: metricsConfigName != "",
			HPCJobMappingDir:     configOptions.HPCJobMappingDir,
			WebConfigFilePath:    configOptions.WebConfigFilePath,
		}
		nativeConfig, err = dcgmexporter.ResolveNativeConfig(ctx, s.client, s.namespace, spec.NativeConfig, nativeOptions)
		if err != nil {
			return nil, err
		}
	}
	containerDefaults := &corev1.Container{}
	if dedicatedHealth {
		if err := dcgmexporter.ApplyDeploymentDefaults(containerDefaults, configOptions.HostNetwork); err != nil {
			return nil, err
		}
	} else {
		dcgmexporter.ApplyLegacyDeploymentDefaults(containerDefaults)
	}
	podAnnotations := make(map[string]string, len(cr.Spec.Daemonsets.Annotations)+len(spec.Annotations)+1)
	maps.Copy(podAnnotations, cr.Spec.Daemonsets.Annotations)
	maps.Copy(podAnnotations, spec.Annotations)
	env := spec.Env
	switch {
	case !dedicatedHealth:
		env = dcgmexporter.LegacyEnv(configOptions, env)
	case nativeConfig != nil:
		if err := dcgmexporter.SetConfigAnnotation(podAnnotations, nil, true); err != nil {
			return nil, err
		}
	default:
		generatedConfig, err := dcgmexporter.RenderConfig(configOptions)
		if err != nil {
			return nil, err
		}
		if err := dcgmexporter.SetConfigAnnotation(podAnnotations, generatedConfig, false); err != nil {
			return nil, err
		}
	}

	serviceType := "ClusterIP"
	serviceInternalTrafficPolicy := ""
	if spec.ServiceSpec != nil {
		if spec.ServiceSpec.Type != "" {
			serviceType = string(spec.ServiceSpec.Type)
		}
		if spec.ServiceSpec.InternalTrafficPolicy != nil {
			serviceInternalTrafficPolicy = string(*spec.ServiceSpec.InternalTrafficPolicy)
		}
	}

	daemonsets := cr.Spec.Daemonsets
	updateStrategy, err := dcgmExporterUpdateStrategy(&daemonsets)
	if err != nil {
		return nil, err
	}
	renderData := &dcgmExporterRenderData{
		DCGMExporter:                 &dcgmExporterSpec{Spec: spec, ImagePath: imagePath},
		Daemonsets:                   &daemonsets,
		UpdateStrategy:               updateStrategy,
		DedicatedHealth:              dedicatedHealth,
		Env:                          env,
		Namespace:                    s.namespace,
		OpenshiftVersion:             openshiftVersion,
		ResourceClaimAPIVersion:      apiVersion,
		ConfigFileEnvName:            dcgmexporter.ConfigFileEnvName,
		ConfigFileDirectory:          dcgmexporter.ConfigFileDirectory,
		ConfigFileName:               dcgmexporter.ConfigFileName,
		ConfigFilePath:               dcgmexporter.ConfigFilePath,
		ConfigVolumeName:             dcgmexporter.ConfigVolumeName,
		ConfigAnnotation:             dcgmexporter.ConfigAnnotation,
		PodAnnotations:               podAnnotations,
		HPCJobMappingDir:             configOptions.HPCJobMappingDir,
		HostPID:                      spec.IsHostPIDEnabled(),
		HostNetwork:                  configOptions.HostNetwork,
		MetricsConfigName:            metricsConfigName,
		MetricsConfigMountDirectory:  filepath.Dir(dcgmexporter.CustomMetricsFilePath),
		ContainerDefaults:            containerDefaults,
		ServiceMonitorEnabled:        serviceMonitorEnabled,
		PodResourcesDir:              filepath.Join(kubeletRootDir, "pod-resources"),
		ServiceType:                  serviceType,
		ServiceInternalTrafficPolicy: serviceInternalTrafficPolicy,
	}
	if nativeConfig != nil {
		renderData.NativeConfigName = nativeConfig.Name
		renderData.NativeConfigKey = nativeConfig.Key
	}
	if webConfig != nil {
		volume, mount := webConfig.Volume(), dcgmexporter.WebConfigVolumeMount()
		renderData.WebConfigVolume, renderData.WebConfigMount = &volume, &mount
	}
	return renderData, nil
}

// dcgmExporterUpdateStrategy turns the GPUCluster rollout settings into the update strategy for
// the exporter DaemonSet.
func dcgmExporterUpdateStrategy(daemonsets *nvidiav1.DaemonsetsSpec) (appsv1.DaemonSetUpdateStrategy, error) {
	if daemonsets.UpdateStrategy == "OnDelete" {
		return appsv1.DaemonSetUpdateStrategy{Type: appsv1.OnDeleteDaemonSetStrategyType}, nil
	}

	strategy := appsv1.DaemonSetUpdateStrategy{Type: appsv1.RollingUpdateDaemonSetStrategyType}
	if daemonsets.RollingUpdate == nil || daemonsets.RollingUpdate.MaxUnavailable == "" {
		return strategy, nil
	}

	maxUnavailable := daemonsets.RollingUpdate.MaxUnavailable
	number, percent := strings.CutSuffix(maxUnavailable, "%")
	count, err := strconv.ParseInt(number, 10, 32)
	if err != nil || count <= 0 || (percent && count > 100) {
		return appsv1.DaemonSetUpdateStrategy{}, fmt.Errorf("maxUnavailable must be a positive count or a percentage from 1%% to 100%%, got %q", maxUnavailable)
	}

	value := intstr.FromInt32(int32(count))
	if percent {
		value = intstr.FromString(strconv.FormatInt(count, 10) + "%")
	}
	strategy.RollingUpdate = &appsv1.RollingUpdateDaemonSet{MaxUnavailable: &value}

	return strategy, nil
}

// serviceMonitorCRDServed reports whether the cluster serves the monitoring.coreos.com
// ServiceMonitor kind (i.e. the Prometheus Operator CRDs are installed).
func serviceMonitorCRDServed(k8sClient client.Client) bool {
	_, err := k8sClient.RESTMapper().RESTMapping(
		schema.GroupKind{Group: "monitoring.coreos.com", Kind: "ServiceMonitor"}, "v1")
	return err == nil
}
