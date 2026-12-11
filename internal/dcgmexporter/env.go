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

// Package dcgmexporter builds the DCGM Exporter container env for both ClusterPolicy and
// GPUCluster, so the two CRDs give the exporter the same settings from the same spec.
package dcgmexporter

import (
	"path/filepath"
	"strings"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	"github.com/NVIDIA/gpu-operator/internal/consts"
)

const (
	// DefaultCollectors is the metrics CSV shipped in the exporter image.
	DefaultCollectors = "/etc/dcgm-exporter/default-counters.csv"
	// CustomCollectorsKey is the ConfigMap key, and file name, of a custom metrics CSV.
	CustomCollectorsKey = "dcgm-metrics.csv"

	collectorsEnvName = "DCGM_EXPORTER_COLLECTORS"
)

// Options holds the inputs that differ between the CRDs rather than coming from the
// exporter spec.
type Options struct {
	// HostEngine is the standalone DCGM hostengine address, or empty to run DCGM embedded.
	HostEngine string
	// DRA makes the exporter resolve DRA-allocated devices through ResourceSlices.
	DRA bool
}

// Settings holds the values the exporter gets, with every default worked out.
type Settings struct {
	Collectors        string
	HostEngine        string
	HPCJobMappingDir  string
	DRA               bool
	PodLabels         bool
	PodUID            bool
	PodLabelAllowlist []string
	customCollectors  bool
}

// Resolve works out the exporter settings from the spec and the CRD's options.
func Resolve(spec *gpuv1.DCGMExporterSpec, opts Options) Settings {
	s := Settings{
		Collectors:        DefaultCollectors,
		HostEngine:        opts.HostEngine,
		DRA:               opts.DRA,
		PodLabels:         spec.IsPodLabelsEnabled(),
		PodUID:            spec.IsPodUIDEnabled(),
		PodLabelAllowlist: spec.EffectivePodLabelAllowlist(),
	}
	if spec.MetricsConfig != nil && spec.MetricsConfig.Name != "" {
		s.Collectors = filepath.Join(consts.DCGMExporterMetricsConfigDir, CustomCollectorsKey)
		s.customCollectors = true
	}
	if spec.IsHPCJobMappingEnabled() {
		s.HPCJobMappingDir = spec.GetHPCJobMappingDirectory()
		if s.HPCJobMappingDir == "" {
			s.HPCJobMappingDir = gpuv1.DefaultDCGMJobMappingDir
		}
	}
	return s
}

// Env returns the operator's exporter env vars, before user env is applied.
func (s Settings) Env() []corev1.EnvVar {
	env := []corev1.EnvVar{
		{Name: "DCGM_EXPORTER_LISTEN", Value: ":9400"},
		{Name: "DCGM_EXPORTER_KUBERNETES", Value: "true"},
		{Name: collectorsEnvName, Value: s.Collectors},
		{Name: "NODE_NAME", ValueFrom: &corev1.EnvVarSource{
			FieldRef: &corev1.ObjectFieldSelector{FieldPath: "spec.nodeName"},
		}},
	}
	if s.HostEngine != "" {
		env = append(env, corev1.EnvVar{Name: "DCGM_REMOTE_HOSTENGINE_INFO", Value: s.HostEngine})
	}
	if s.HPCJobMappingDir != "" {
		env = append(env, corev1.EnvVar{Name: "DCGM_HPC_JOB_MAPPING_DIR", Value: s.HPCJobMappingDir})
	}
	if s.DRA {
		// The kubelet reports DRA-allocated devices as (pool, device) names rather
		// than GPU UUIDs, so the exporter needs the ResourceSlice informer to resolve
		// them. Without this the metrics carry no pod, namespace or container label.
		env = append(env, corev1.EnvVar{Name: "KUBERNETES_ENABLE_DRA", Value: "true"})
	}
	if s.PodLabels {
		env = append(env, corev1.EnvVar{Name: "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_LABELS", Value: "true"})
	}
	if s.PodUID {
		env = append(env, corev1.EnvVar{Name: "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_UID", Value: "true"})
	}
	if len(s.PodLabelAllowlist) > 0 {
		env = append(env, corev1.EnvVar{
			Name:  "DCGM_EXPORTER_KUBERNETES_POD_LABEL_ALLOWLIST_REGEX",
			Value: strings.Join(s.PodLabelAllowlist, ","),
		})
	}
	return env
}

// MergeUserEnv applies the user's env to env. Each variable the user also sets is
// dropped, so the container has one entry per name, and the user's variables follow in
// the order given: the kubelet expands $(VAR) only from variables defined earlier in the
// list.
func (s Settings) MergeUserEnv(env []corev1.EnvVar, userEnv []gpuv1.EnvVar, logger logr.Logger) []corev1.EnvVar {
	if len(userEnv) == 0 {
		return env
	}
	userNames := make(map[string]bool, len(userEnv))
	for _, u := range userEnv {
		userNames[u.Name] = true
	}
	merged := make([]corev1.EnvVar, 0, len(env)+len(userEnv))
	for _, e := range env {
		if !userNames[e.Name] {
			merged = append(merged, e)
		}
	}
	for _, u := range userEnv {
		value := u.Value
		// Keep existing values working after the custom CSV moved to its own directory.
		if s.customCollectors && u.Name == collectorsEnvName && value == consts.DCGMExporterOldMetricsConfigPath {
			value = s.Collectors
			logger.V(consts.LogLevelDebug).Info("Rewriting DCGM_EXPORTER_COLLECTORS to the new custom metrics path", "from", u.Value, "to", value)
		}
		merged = append(merged, corev1.EnvVar{Name: u.Name, Value: value})
	}
	return merged
}
