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
	"maps"
	"path/filepath"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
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
	configReader client.Reader,
	namespace string,
	scheme *runtime.Scheme,
	manifestDir string) (State, error) {

	skel, err := newStateSkel(k8sClient, namespace, scheme, manifestDir,
		"state-dcgm-exporter", "NVIDIA DCGM Exporter deployed in the cluster")
	if err != nil {
		return nil, err
	}
	warnings := &dcgmexporter.WarningLog{}
	return &configurableState{
		stateSkel: skel,
		isEnabled: func(cr *nvidiav1alpha1.GPUCluster) bool {
			return cr.Spec.DCGMExporter != nil && cr.Spec.DCGMExporter.IsEnabled()
		},
		imageOverride: func(cr *nvidiav1alpha1.GPUCluster) (string, string, string) {
			spec := cr.Spec.DCGMExporter
			return spec.Repository, spec.Image, spec.Version
		},
		imageEnvName: dcgmExporterImageEnvName,
		buildRenderData: func(
			ctx context.Context, s *configurableState, cr *nvidiav1alpha1.GPUCluster,
			imagePath, apiVersion, openshiftVersion string,
		) (any, error) {
			return buildDCGMExporterRenderData(ctx, s, configReader, cr, imagePath, apiVersion, openshiftVersion, warnings)
		},
	}, nil
}

// buildDCGMExporterRenderData resolves exporter settings and supplies the values its manifests need.
func buildDCGMExporterRenderData(
	ctx context.Context,
	s *configurableState,
	configReader client.Reader,
	cr *nvidiav1alpha1.GPUCluster,
	imagePath, apiVersion, openshiftVersion string,
	warnings *dcgmexporter.WarningLog,
) (any, error) {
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
	renderServiceMonitor := spec.ServiceMonitor != nil && spec.ServiceMonitor.IsEnabled()
	if renderServiceMonitor && !serviceMonitorCRDServed(s.client) {
		log.FromContext(ctx).V(consts.LogLevelInfo).Info(
			"ServiceMonitor CRD not served; skipping dcgm-exporter ServiceMonitor creation")
		renderServiceMonitor = false
	}

	resolvedConfig, err := dcgmexporter.ResolveExporterConfig(ctx, configReader, s.namespace, imagePath, spec, remoteHostEngine, true)
	if err != nil {
		return nil, err
	}

	podAnnotations := make(map[string]string, len(cr.Spec.Daemonsets.Annotations)+len(spec.Annotations)+1)
	maps.Copy(podAnnotations, cr.Spec.Daemonsets.Annotations)
	maps.Copy(podAnnotations, spec.Annotations)
	if resolvedConfig.ConfigVolume != nil {
		if err := dcgmexporter.SetConfigAnnotation(podAnnotations, resolvedConfig.ConfigYAML); err != nil {
			return nil, err
		}
	}

	warnings.Log(log.FromContext(ctx), cr, resolvedConfig.Warnings)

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
	metricsVolume, metricsMount := resolvedConfig.MetricsConfigVolume()
	renderData := &dcgmExporterRenderData{
		DCGMExporter:                 &dcgmExporterSpec{Spec: spec, ImagePath: imagePath},
		Daemonsets:                   &daemonsets,
		Env:                          resolvedConfig.Env,
		Args:                         resolvedConfig.Args,
		Namespace:                    s.namespace,
		OpenshiftVersion:             openshiftVersion,
		ResourceClaimAPIVersion:      apiVersion,
		ConfigVolume:                 resolvedConfig.ConfigVolume,
		ConfigVolumeMount:            resolvedConfig.ConfigVolumeMount,
		PodAnnotations:               podAnnotations,
		HPCJobMappingDir:             resolvedConfig.Options.HPCJobMappingDir,
		HostPID:                      spec.IsHostPIDEnabled(),
		HostNetwork:                  resolvedConfig.Options.HostNetwork,
		MetricsConfigVolume:          metricsVolume,
		MetricsConfigMount:           metricsMount,
		ContainerDefaults:            &resolvedConfig.ContainerDefaults,
		ServiceMonitorEnabled:        renderServiceMonitor,
		PodResourcesDir:              filepath.Join(kubeletRootDir, "pod-resources"),
		ServiceType:                  serviceType,
		ServiceInternalTrafficPolicy: serviceInternalTrafficPolicy,
	}
	return renderData, nil
}

// serviceMonitorCRDServed checks whether the cluster exposes the Prometheus Operator API.
func serviceMonitorCRDServed(k8sClient client.Client) bool {
	_, err := k8sClient.RESTMapper().RESTMapping(
		schema.GroupKind{Group: "monitoring.coreos.com", Kind: "ServiceMonitor"}, "v1")
	return err == nil
}
