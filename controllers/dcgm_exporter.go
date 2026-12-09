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

package controllers

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	"github.com/NVIDIA/gpu-operator/internal/dcgmexporter"
)

const dcgmExporterReadPodsRole = "nvidia-dcgm-exporter-read-pods"

type clusterPolicyExporterConfig struct {
	image    string
	resolved dcgmexporter.ResolvedConfig
}

// addDCGMExporterState resolves config before any exporter resource is applied.
func addDCGMExporterState(n *ClusterPolicyController, path string, reader client.Reader) {
	resources, controls := addResourcesControls(n, path)
	warnings := &dcgmexporter.WarningLog{}

	n.registerState(path, resources, func(state ClusterPolicyController) (gpuv1.State, error) {
		if !state.isStateEnabled(state.stateNames[state.idx]) {
			return reconcileResources(state, controls, nil)
		}

		deployment, err := prepareClusterPolicyDCGMExporter(state, reader)
		if err != nil {
			return gpuv1.NotReady, err
		}
		warnings.Log(state.logger, state.singleton, deployment.resolved.Warnings)

		// The workload and both grants use the same config even if the source changes during reconcile.
		readPods := deployment.resolved.ReadPods
		return reconcileResources(state, controls, map[string]controlFunc{
			"ClusterRole": func(state ClusterPolicyController) (gpuv1.State, error) {
				return reconcileClusterRole(state, readPods || resources.ClusterRole.Name != dcgmExporterReadPodsRole)
			},
			"ClusterRoleBinding": func(state ClusterPolicyController) (gpuv1.State, error) {
				return reconcileClusterRoleBinding(
					state, readPods || resources.ClusterRoleBinding.Name != dcgmExporterReadPodsRole,
				)
			},
			"DaemonSet": func(state ClusterPolicyController) (gpuv1.State, error) {
				return reconcileDaemonSet(state, deployment.transformDaemonSet)
			},
		})
	})
}

// prepareClusterPolicyDCGMExporter checks the projected config before changing the workload or its grants.
func prepareClusterPolicyDCGMExporter(n ClusterPolicyController, reader client.Reader) (clusterPolicyExporterConfig, error) {
	spec := &n.singleton.Spec
	deployment, err := resolveClusterPolicyExporter(n.ctx, reader, n.operatorNamespace, spec)
	if err != nil || deployment.resolved.ConfigVolume == nil {
		return deployment, err
	}

	template := &n.resources[n.idx].DaemonSet.Spec.Template
	containerName := "nvidia-dcgm-exporter"
	if len(template.Spec.Containers) > 0 {
		containerName = template.Spec.Containers[0].Name
	}
	annotations := exporterPodAnnotations(template.ObjectMeta, spec, containerName)
	return deployment, dcgmexporter.ValidateConfigAnnotation(deployment.resolved.ConfigYAML, annotations)
}

// resolveClusterPolicyExporter selects the image and the Operator's default DCGM Service.
func resolveClusterPolicyExporter(
	ctx context.Context,
	reader client.Reader,
	namespace string,
	spec *gpuv1.ClusterPolicySpec,
) (clusterPolicyExporterConfig, error) {
	image, err := gpuv1.ImagePath(&spec.DCGMExporter)
	if err != nil {
		return clusterPolicyExporterConfig{}, err
	}

	hostEngine := ""
	if spec.DCGM.IsEnabled() {
		hostEngine = fmt.Sprintf("nvidia-dcgm:%d", DCGMDefaultPort)
	}
	resolved, err := dcgmexporter.ResolveExporterConfig(ctx, reader, namespace, image, &spec.DCGMExporter, hostEngine, false)
	return clusterPolicyExporterConfig{image: image, resolved: resolved}, err
}

// exporterPodAnnotations applies annotations in the same order for preflight and rendering.
func exporterPodAnnotations(template metav1.ObjectMeta, config *gpuv1.ClusterPolicySpec, containerName string) map[string]string {
	annotations := make(map[string]string, len(template.Annotations)+len(config.DCGMExporter.Annotations)+len(config.Daemonsets.Annotations)+1)
	maps.Copy(annotations, template.Annotations)
	maps.Copy(annotations, config.DCGMExporter.Annotations)
	template.Annotations = annotations
	setNRIPluginAnnotation(&template, &config.CDI, containerName)
	maps.Copy(template.Annotations, config.Daemonsets.Annotations)
	return template.Annotations
}

// transformDaemonSet applies the config already checked for this reconcile.
func (deployment clusterPolicyExporterConfig) transformDaemonSet(
	obj *appsv1.DaemonSet,
	config *gpuv1.ClusterPolicySpec,
	n ClusterPolicyController,
) error {
	if len(obj.Spec.Template.Spec.Containers) == 0 {
		return fmt.Errorf("DCGM exporter DaemonSet %q has no containers", obj.Name)
	}

	container := &obj.Spec.Template.Spec.Containers[0]
	resolvedConfig := &deployment.resolved

	// update validation container
	if err := transformValidationInitContainer(obj, config); err != nil {
		return err
	}

	container.Image = deployment.image

	// update image pull policy
	container.ImagePullPolicy = gpuv1.ImagePullPolicy(config.DCGMExporter.ImagePullPolicy)
	// set image pull secrets
	if len(config.DCGMExporter.ImagePullSecrets) > 0 {
		addPullSecrets(&obj.Spec.Template.Spec, config.DCGMExporter.ImagePullSecrets)
	}

	// set resource limits
	if config.DCGMExporter.Resources != nil {
		// apply resource limits to all containers
		for i := range obj.Spec.Template.Spec.Containers {
			obj.Spec.Template.Spec.Containers[i].Resources.Requests = config.DCGMExporter.Resources.Requests
			obj.Spec.Template.Spec.Containers[i].Resources.Limits = config.DCGMExporter.Resources.Limits
		}
	}
	// set arguments if specified for exporter container
	if len(config.DCGMExporter.Args) > 0 {
		container.Args = resolvedConfig.Args
	}

	// Keep cluster DNS available when the exporter uses the node network.
	if resolvedConfig.Options.HostNetwork {
		obj.Spec.Template.Spec.HostNetwork = true
		obj.Spec.Template.Spec.DNSPolicy = corev1.DNSClusterFirstWithHostNet
	} else {
		obj.Spec.Template.Spec.HostNetwork = false
		// Restore the Pod-network DNS policy after leaving the node network.
		if obj.Spec.Template.Spec.DNSPolicy == corev1.DNSClusterFirstWithHostNet {
			obj.Spec.Template.Spec.DNSPolicy = corev1.DNSClusterFirst
		}
	}
	resolvedConfig.ApplyContainerDefaults(container)

	obj.Spec.Template.Annotations = exporterPodAnnotations(obj.Spec.Template.ObjectMeta, config, container.Name)
	setRuntimeClassName(&obj.Spec.Template.Spec, config, n.runtime)

	// set hostPID if specified for DCGM Exporter
	if config.DCGMExporter.IsHostPIDEnabled() {
		obj.Spec.Template.Spec.HostPID = true
	}

	// Mount the node directory that the exporter reads to label metrics with HPC job IDs.
	if resolvedConfig.Options.HPCJobMappingDir != "" {
		jobMappingDir := resolvedConfig.Options.HPCJobMappingDir

		jobMappingVolMount := corev1.VolumeMount{Name: "hpc-job-mapping", ReadOnly: true, MountPath: jobMappingDir}
		container.VolumeMounts = append(container.VolumeMounts, jobMappingVolMount)

		jobMappingVolumeSource := corev1.VolumeSource{
			HostPath: &corev1.HostPathVolumeSource{
				Path: jobMappingDir,
				Type: ptr.To(corev1.HostPathDirectoryOrCreate),
			},
		}
		jobMappingVol := corev1.Volume{Name: "hpc-job-mapping", VolumeSource: jobMappingVolumeSource}
		obj.Spec.Template.Spec.Volumes = append(obj.Spec.Template.Spec.Volumes, jobMappingVol)
	}

	// Ordinary attribution uses the mounted kubelet socket without an API token.
	if resolvedConfig.ReadPods || resolvedConfig.ConfigMapData {
		obj.Spec.Template.Spec.AutomountServiceAccountToken = new(true)
	}

	if volume, mount := resolvedConfig.MetricsConfigVolume(); volume != nil {
		upsertPodVolume(&obj.Spec.Template.Spec, *volume)
		upsertContainerVolumeMount(container, *mount)
	}

	// The generated config file is projected from the Pod annotation.
	if resolvedConfig.ConfigVolume != nil {
		upsertPodVolume(&obj.Spec.Template.Spec, *resolvedConfig.ConfigVolume)
		upsertContainerVolumeMount(container, *resolvedConfig.ConfigVolumeMount)
	}

	const podResourcesVolume = "pod-gpu-resources"
	kubeletRootDir := config.HostPaths.KubeletRootDir
	// Change the host path only so the exporter keeps its usual socket path.
	if len(kubeletRootDir) > 0 && kubeletRootDir != DefaultKubeletRootDir {
		for i := range obj.Spec.Template.Spec.Volumes {
			volume := &obj.Spec.Template.Spec.Volumes[i]
			if volume.Name == podResourcesVolume {
				volume.HostPath.Path = filepath.Join(kubeletRootDir, "pod-resources")
				break
			}
		}
	}

	for _, variable := range resolvedConfig.Env {
		setContainerEnv(container, variable.Name, variable.Value)
	}
	if resolvedConfig.ConfigVolume == nil {
		return nil
	}

	return dcgmexporter.SetConfigAnnotation(obj.Spec.Template.Annotations, resolvedConfig.ConfigYAML)
}
