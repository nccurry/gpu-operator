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

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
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
	dcgmExporterServiceMonitorName    = "nvidia-dcgm-exporter-dra"
)

var serviceMonitorGVK = schema.GroupVersionKind{
	Group: "monitoring.coreos.com", Version: "v1", Kind: "ServiceMonitor",
}

type dcgmExporterState struct {
	*configurableState
}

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
	warnings := &dcgmexporter.WarningLog{}
	return &dcgmExporterState{configurableState: &configurableState{
		stateSkel: skel,
		isEnabled: func(cr *nvidiav1alpha1.GPUCluster) bool {
			return cr.Spec.DCGMExporter != nil && cr.Spec.DCGMExporter.IsEnabled()
		},
		imageOverride: func(cr *nvidiav1alpha1.GPUCluster) (string, string, string) {
			spec := cr.Spec.DCGMExporter
			return spec.Repository, spec.Image, spec.Version
		},
		imageEnvName: dcgmExporterImageEnvName,
		buildRenderData: func(ctx context.Context, s *configurableState, cr *nvidiav1alpha1.GPUCluster, imagePath, apiVersion, openshiftVersion string) (any, error) {
			return buildDCGMExporterRenderData(ctx, s, cr, imagePath, apiVersion, openshiftVersion, warnings)
		},
	}}, nil
}

func (s *dcgmExporterState) Sync(ctx context.Context, customResource any, infoCatalog InfoCatalog) (SyncState, error) {
	cr, ok := customResource.(*nvidiav1alpha1.GPUCluster)
	if !ok || !s.isEnabled(cr) {
		return s.configurableState.Sync(ctx, customResource, infoCatalog)
	}

	objs, err := s.getManifestObjects(ctx, cr, infoCatalog)
	if err != nil {
		return SyncStateNotReady, fmt.Errorf("failed to create k8s objects from manifests: %w", err)
	}
	if len(objs) == 0 {
		return s.handleStateObjectsDeletion(ctx)
	}

	// Apply a valid exporter configuration before removing its previous monitor.
	syncState, err := s.syncObjects(ctx, cr, objs)
	if err != nil || serviceMonitorEnabled(cr.Spec.DCGMExporter) {
		return syncState, err
	}
	if err := s.deleteOwnedServiceMonitor(ctx, cr); err != nil {
		return SyncStateNotReady, fmt.Errorf("failed to remove disabled dcgm-exporter ServiceMonitor: %w", err)
	}
	return syncState, nil
}

func (s *dcgmExporterState) deleteOwnedServiceMonitor(ctx context.Context, owner *nvidiav1alpha1.GPUCluster) error {
	monitor := &unstructured.Unstructured{}
	monitor.SetGroupVersionKind(serviceMonitorGVK)
	monitor.SetNamespace(s.namespace)
	monitor.SetName(dcgmExporterServiceMonitorName)
	err := s.getObj(ctx, monitor)
	if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !metav1.IsControlledBy(monitor, owner) || monitor.GetDeletionTimestamp() != nil {
		return nil
	}

	// Ownership can change between the lookup and delete.
	err = s.client.Delete(ctx, monitor, client.Preconditions{ResourceVersion: ptr.To(monitor.GetResourceVersion())})
	if meta.IsNoMatchError(err) {
		return nil
	}
	return client.IgnoreNotFound(err)
}

func buildDCGMExporterRenderData(ctx context.Context, s *configurableState, cr *nvidiav1alpha1.GPUCluster, imagePath, apiVersion, openshiftVersion string, warnings *dcgmexporter.WarningLog) (any, error) {
	spec := cr.Spec.DCGMExporter

	// When standalone DCGM is enabled the exporter targets it; otherwise it runs embedded.
	remoteHostEngine := ""
	if dcgmEnabled(cr) {
		remoteHostEngine = dcgmRemoteHostEngine
	}

	kubeletRootDir := cr.Spec.HostPaths.KubeletRootDir
	if kubeletRootDir == "" {
		kubeletRootDir = dcgmExporterDefaultKubeletRootDir
	}

	// Skip the ServiceMonitor when its CRD is absent so a default install without the
	// Prometheus Operator does not fail (matches the ClusterPolicy path).
	renderServiceMonitor := serviceMonitorEnabled(spec)
	if renderServiceMonitor && !serviceMonitorCRDServed(s.client) {
		log.FromContext(ctx).V(consts.LogLevelInfo).Info(
			"ServiceMonitor CRD not served; skipping dcgm-exporter ServiceMonitor creation")
		renderServiceMonitor = false
	}

	resolved, err := dcgmexporter.ResolveExporterConfig(ctx, s.client, s.namespace, imagePath, spec, remoteHostEngine, true)
	if err != nil {
		return nil, err
	}

	podAnnotations := make(map[string]string, len(cr.Spec.Daemonsets.Annotations)+len(spec.Annotations)+1)
	maps.Copy(podAnnotations, cr.Spec.Daemonsets.Annotations)
	maps.Copy(podAnnotations, spec.Annotations)
	if resolved.ConfigVolume != nil {
		if err := dcgmexporter.SetConfigAnnotation(podAnnotations, resolved.ConfigYAML); err != nil {
			return nil, err
		}
	}

	warnings.Log(log.FromContext(ctx), cr, spec, resolved)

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
	renderData := &dcgmExporterRenderData{
		DCGMExporter:                 &dcgmExporterSpec{Spec: spec, ImagePath: imagePath},
		Daemonsets:                   &daemonsets,
		Env:                          resolved.Env,
		Args:                         resolved.Args,
		Namespace:                    s.namespace,
		OpenshiftVersion:             openshiftVersion,
		ResourceClaimAPIVersion:      apiVersion,
		ConfigVolume:                 resolved.ConfigVolume,
		ConfigVolumeMount:            resolved.ConfigVolumeMount,
		PodAnnotations:               podAnnotations,
		HPCJobMappingDir:             resolved.Options.HPCJobMappingDir,
		HostPID:                      spec.IsHostPIDEnabled(),
		HostNetwork:                  resolved.Options.HostNetwork,
		MetricsConfigName:            resolved.Options.MetricsConfigName,
		MetricsConfigMountDirectory:  filepath.Dir(dcgmexporter.CustomMetricsFilePath),
		ContainerDefaults:            &resolved.ContainerDefaults,
		ServiceMonitorEnabled:        renderServiceMonitor,
		PodResourcesDir:              filepath.Join(kubeletRootDir, "pod-resources"),
		ServiceType:                  serviceType,
		ServiceInternalTrafficPolicy: serviceInternalTrafficPolicy,
	}
	if webConfig := resolved.WebConfig; webConfig != nil {
		volume, mount := webConfig.Volume(), dcgmexporter.WebConfigVolumeMount()
		renderData.WebConfigVolume, renderData.WebConfigMount = &volume, &mount
	}
	return renderData, nil
}

func serviceMonitorEnabled(spec *nvidiav1.DCGMExporterSpec) bool {
	return spec.ServiceMonitor != nil && ptr.Deref(spec.ServiceMonitor.Enabled, false)
}

func serviceMonitorCRDServed(k8sClient client.Client) bool {
	_, err := k8sClient.RESTMapper().RESTMapping(
		serviceMonitorGVK.GroupKind(), serviceMonitorGVK.Version)
	return err == nil
}
