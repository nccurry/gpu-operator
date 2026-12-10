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

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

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
	return &dcgmExporterState{configurableState: &configurableState{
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
	}}, nil
}

// dcgmExporterState adds the ownership checks for the generated config ConfigMap.
// configurableState updates objects by name and never deletes one that stops being
// rendered, and the ConfigMap name may belong to a user.
type dcgmExporterState struct {
	*configurableState
}

// Sync refuses to overwrite a generated config ConfigMap that this GPUCluster does not
// control, and deletes an owned one that is no longer needed. It runs these checks before
// it changes any object, and syncs the objects itself instead of calling
// configurableState.Sync so that the update can require the checked ConfigMap UID.
func (s *dcgmExporterState) Sync(ctx context.Context, customResource any, infoCatalog InfoCatalog) (SyncState, error) {
	cr, ok := customResource.(*nvidiav1alpha1.GPUCluster)
	if !ok {
		return SyncStateError, fmt.Errorf("GPUCluster CR not provided as input to Sync()")
	}

	usesConfigFile := false
	if s.isEnabled(cr) {
		imagePath, err := s.imagePath(cr)
		if err != nil {
			return SyncStateNotReady, err
		}
		legacy, versionKnown := dcgmexporter.ImageMode(imagePath)
		usesConfigFile = !legacy
		if legacy {
			// Fail before any change, so a running exporter keeps its config.
			if err := dcgmexporter.CheckLegacyImageConfig(cr.Spec.DCGMExporter); err != nil {
				return SyncStateNotReady, err
			}
		} else if !versionKnown {
			log.FromContext(ctx).V(consts.LogLevelWarning).Info(dcgmexporter.UnknownVersionMessage, "image", imagePath)
		}
	}

	var configMapUID types.UID
	if usesConfigFile {
		if err := dcgmexporter.CheckArgs(cr.Spec.DCGMExporter); err != nil {
			return SyncStateNotReady, err
		}
		uid, err := dcgmexporter.CheckConfigMapOwner(ctx, s.client, s.namespace, cr)
		if err != nil {
			return SyncStateNotReady, err
		}
		configMapUID = uid
	} else if err := dcgmexporter.DeleteOwnedConfigMap(ctx, s.client, s.namespace, cr); err != nil {
		return SyncStateNotReady, fmt.Errorf("failed to delete the generated dcgm-exporter config: %w", err)
	}

	objs, err := s.getManifestObjects(ctx, cr, infoCatalog)
	if err != nil {
		return SyncStateNotReady, fmt.Errorf("failed to create k8s objects from manifests: %w", err)
	}
	if len(objs) == 0 {
		return s.handleStateObjectsDeletion(ctx)
	}
	for _, obj := range objs {
		if obj.GetKind() == "ConfigMap" && obj.GetName() == dcgmexporter.ConfigMapName {
			// The API server rejects the update if the ConfigMap was replaced after the check.
			// The object hash includes the UID, so the sync after creation updates it once.
			obj.SetUID(configMapUID)
		}
	}
	return s.syncObjects(ctx, cr, objs)
}

func buildDCGMExporterRenderData(ctx context.Context, s *configurableState, cr *nvidiav1alpha1.GPUCluster, imagePath, apiVersion, openshiftVersion string) (any, error) {
	spec := cr.Spec.DCGMExporter

	// When standalone DCGM is enabled the exporter targets it; otherwise it runs embedded.
	opts := dcgmexporter.RenderOptions{HostNetwork: spec.IsHostNetworkEnabled(), DRA: true}
	if dcgmEnabled(cr) {
		opts.HostEngine = dcgmRemoteHostEngine
	}
	settings := dcgmexporter.Resolve(spec, opts)
	legacy := dcgmexporter.IsLegacyImage(imagePath)

	metricsConfigName := ""
	if spec.MetricsConfig != nil {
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

	serviceType := "ClusterIP"
	serviceInternalTrafficPolicy := ""
	serviceAnnotations := map[string]string{"prometheus.io/scrape": "true"}
	if spec.ServiceSpec != nil {
		maps.Copy(serviceAnnotations, spec.ServiceSpec.Annotations)
		if spec.ServiceSpec.Type != "" {
			serviceType = string(spec.ServiceSpec.Type)
		}
		if spec.ServiceSpec.InternalTrafficPolicy != nil {
			serviceInternalTrafficPolicy = string(*spec.ServiceSpec.InternalTrafficPolicy)
		}
	}

	// Exporters from 4.10 read the settings from the generated config instead of env vars.
	generatedConfig, generatedConfigHash, webConfigSecretName := "", "", ""
	env := settings.Env()
	userEnv := spec.Env
	if !legacy {
		data, err := dcgmexporter.RenderConfig(spec, opts)
		if err != nil {
			return nil, err
		}
		generatedConfig, generatedConfigHash = string(data), dcgmexporter.ConfigHash(data)
		if spec.WebConfig != nil {
			webConfigSecretName = spec.WebConfig.Name
		}

		// Env vars override the generated config file, so set only the node name.
		env = []corev1.EnvVar{dcgmexporter.NodeNameEnv()}
		var dropped []string
		if userEnv, dropped = dcgmexporter.DropManagedEnv(spec); len(dropped) > 0 {
			// Debug level: this repeats on every reconcile while the values stay in the CR.
			log.FromContext(ctx).V(consts.LogLevelDebug).Info(
				"Ignoring dcgm-exporter env vars that the generated config sets", "names", dropped)
		}
	}
	env = settings.MergeUserEnv(env, userEnv, log.FromContext(ctx))
	if !legacy {
		// DropManagedEnv removed any user config file setting, so this one is the only one.
		env = append(env, corev1.EnvVar{Name: dcgmexporter.ConfigFileEnvName, Value: dcgmexporter.ConfigFilePath})
	}

	daemonsets := cr.Spec.Daemonsets
	return &dcgmExporterRenderData{
		DCGMExporter:                 &dcgmExporterSpec{Spec: spec, ImagePath: imagePath},
		Daemonsets:                   &daemonsets,
		Namespace:                    s.namespace,
		OpenshiftVersion:             openshiftVersion,
		ResourceClaimAPIVersion:      apiVersion,
		Env:                          env,
		HPCJobMappingDir:             settings.HPCJobMappingDir,
		HostPID:                      spec.IsHostPIDEnabled(),
		HostNetwork:                  spec.IsHostNetworkEnabled(),
		MetricsConfigName:            metricsConfigName,
		MetricsConfigMountDirectory:  consts.DCGMExporterMetricsConfigDir,
		GeneratedConfig:              generatedConfig,
		GeneratedConfigHash:          generatedConfigHash,
		WebConfigSecretName:          webConfigSecretName,
		ServiceMonitorEnabled:        serviceMonitorEnabled,
		PodResourcesDir:              filepath.Join(kubeletRootDir, "pod-resources"),
		ServiceAnnotations:           serviceAnnotations,
		ServiceType:                  serviceType,
		ServiceInternalTrafficPolicy: serviceInternalTrafficPolicy,
	}, nil
}

// serviceMonitorCRDServed reports whether the cluster serves the monitoring.coreos.com
// ServiceMonitor kind (i.e. the Prometheus Operator CRDs are installed).
func serviceMonitorCRDServed(k8sClient client.Client) bool {
	_, err := k8sClient.RESTMapper().RESTMapping(
		schema.GroupKind{Group: "monitoring.coreos.com", Kind: "ServiceMonitor"}, "v1")
	return err == nil
}
