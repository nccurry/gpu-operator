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
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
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
	dcgmExporterServiceMonitorName    = "nvidia-dcgm-exporter-dra"
	serviceMonitorCRDName             = "servicemonitors.monitoring.coreos.com"
)

var serviceMonitorGVK = schema.GroupVersionKind{
	Group: "monitoring.coreos.com", Version: "v1", Kind: "ServiceMonitor",
}

// dcgmExporterState adds cleanup and ownership checks to configurableState, which only
// creates and updates the objects it renders and so never removes one that stops being
// rendered. The generated config ConfigMap name may also belong to a user.
type dcgmExporterState struct {
	*configurableState
}

var _ State = (*dcgmExporterState)(nil)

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

// Sync refuses to overwrite a generated config ConfigMap that this GPUCluster does not
// control, and deletes an owned one that is no longer needed. It runs these checks before
// it changes any object, and syncs the objects itself instead of calling
// configurableState.Sync so that the update can require the checked ConfigMap UID. After
// the exporter is applied, it removes an owned ServiceMonitor that is no longer enabled.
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
		if err := dcgmexporter.CheckManaged(cr.Spec.DCGMExporter, legacy); err != nil {
			return SyncStateNotReady, err
		}
	}

	var configMapUID types.UID
	if usesConfigFile {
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
	syncState, err := s.syncObjects(ctx, cr, objs)
	if err != nil {
		return syncState, err
	}
	return s.deleteDisabledServiceMonitor(ctx, cr, syncState)
}

// deleteDisabledServiceMonitor removes the exporter ServiceMonitor after the exporter is
// applied, once the GPUCluster no longer enables it.
func (s *dcgmExporterState) deleteDisabledServiceMonitor(ctx context.Context, cr *nvidiav1alpha1.GPUCluster, syncState SyncState) (SyncState, error) {
	if !s.isEnabled(cr) {
		return syncState, nil
	}
	if monitor := cr.Spec.DCGMExporter.ServiceMonitor; monitor != nil && monitor.IsEnabled() {
		return syncState, nil
	}

	if err := s.deleteOwnedServiceMonitor(ctx, cr); err != nil {
		return SyncStateNotReady, fmt.Errorf("failed to remove disabled dcgm-exporter ServiceMonitor: %w", err)
	}
	return syncState, nil
}

// deleteOwnedServiceMonitor deletes the exporter ServiceMonitor when this GPUCluster
// controls it, and leaves one created by anyone else.
func (s *dcgmExporterState) deleteOwnedServiceMonitor(ctx context.Context, owner *nvidiav1alpha1.GPUCluster) error {
	// The cache watches this CRD by name. Asking for an unserved kind instead would repeat
	// API discovery on every reconcile of a cluster without the Prometheus Operator.
	crd := &apiextensionsv1.CustomResourceDefinition{}
	if err := s.client.Get(ctx, client.ObjectKey{Name: serviceMonitorCRDName}, crd); err != nil {
		return client.IgnoreNotFound(err)
	}

	monitor := &unstructured.Unstructured{}
	monitor.SetGroupVersionKind(serviceMonitorGVK)
	monitor.SetNamespace(s.namespace)
	monitor.SetName(dcgmExporterServiceMonitorName)
	if err := s.getObj(ctx, monitor); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(monitor, owner) {
		return nil
	}

	log.FromContext(ctx).V(consts.LogLevelInfo).Info("Deleting disabled ServiceMonitor",
		"Namespace", monitor.GetNamespace(), "Name", monitor.GetName())
	// Delete only the object checked above. If it was replaced in the meantime, the API
	// server rejects the delete with a conflict; the replacement is not ours, so leave it
	// and let the next reconcile check ownership again.
	uid := monitor.GetUID()
	err := s.client.Delete(ctx, monitor, client.Preconditions{UID: &uid})
	if apierrors.IsConflict(err) {
		return nil
	}
	return client.IgnoreNotFound(err)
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
	serviceMonitorEnabled := spec.ServiceMonitor != nil && spec.ServiceMonitor.IsEnabled()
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
	userEnv, dropped := dcgmexporter.DropManagedEnv(spec, legacy)
	if len(dropped) > 0 {
		// Debug level: this repeats on every reconcile while the values stay in the CR.
		log.FromContext(ctx).V(consts.LogLevelDebug).Info(
			"Ignoring dcgm-exporter env vars that the Operator manages", "names", dropped)
	}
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
	}
	env = settings.MergeUserEnv(env, userEnv, log.FromContext(ctx))
	if !legacy {
		// Sync refused any user config file setting, so this one is the only one.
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
		serviceMonitorGVK.GroupKind(), serviceMonitorGVK.Version)
	return err == nil
}
