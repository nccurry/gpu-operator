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
	"strconv"
	"strings"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	"github.com/NVIDIA/gpu-operator/internal/consts"
)

// DefaultCollectors is the metrics CSV shipped in the exporter image.
const DefaultCollectors = "/etc/dcgm-exporter/default-counters.csv"

// Names of the exporter env vars that the Operator sets or reads.
const (
	CollectorsEnvName        = "DCGM_EXPORTER_COLLECTORS"
	RemoteHostEngineEnvName  = "DCGM_REMOTE_HOSTENGINE_INFO"
	HPCJobMappingDirEnvName  = "DCGM_HPC_JOB_MAPPING_DIR"
	EnableDRAEnvName         = "KUBERNETES_ENABLE_DRA"
	PodLabelsEnvName         = "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_LABELS"
	PodUIDEnvName            = "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_UID"
	PodLabelAllowlistEnvName = "DCGM_EXPORTER_KUBERNETES_POD_LABEL_ALLOWLIST_REGEX"
)

// Options holds the inputs that differ between the CRDs rather than coming from the
// exporter spec.
type Options struct {
	// RemoteHostEngine is the standalone DCGM hostengine address, or empty to run DCGM embedded.
	RemoteHostEngine string
	// EnableDRA makes the exporter resolve DRA-allocated devices through ResourceSlices.
	EnableDRA bool
}

// Settings holds the values the exporter gets, with defaults applied.
type Settings struct {
	Collectors        string
	RemoteHostEngine  string
	HPCJobMappingDir  string
	EnableDRA         bool
	EnablePodLabels   bool
	EnablePodUID      bool
	PodLabelAllowlist []string
}

// Resolve computes the exporter settings from the spec and the CRD's options.
func Resolve(spec *gpuv1.DCGMExporterSpec, opts Options) Settings {
	s := Settings{
		Collectors:        DefaultCollectors,
		RemoteHostEngine:  opts.RemoteHostEngine,
		EnableDRA:         opts.EnableDRA,
		EnablePodLabels:   spec.IsPodLabelsEnabled(),
		EnablePodUID:      spec.IsPodUIDEnabled(),
		PodLabelAllowlist: podLabelAllowlist(spec),
	}
	if spec.MetricsConfig != nil && spec.MetricsConfig.Name != "" {
		s.Collectors = filepath.Join(consts.DCGMExporterMetricsConfigDir, consts.DCGMExporterMetricsConfigKey)
	}
	if spec.IsHPCJobMappingEnabled() {
		s.HPCJobMappingDir = spec.GetHPCJobMappingDirectory()
		if s.HPCJobMappingDir == "" {
			s.HPCJobMappingDir = gpuv1.DefaultDCGMJobMappingDir
		}
	}
	return s
}

// EnvEnabled reports whether an exporter bool env value is true. The exporter parses
// its bool flags with strconv.ParseBool, so "1" and "TRUE" count and "yes" does not.
func EnvEnabled(value string) bool {
	enabled, err := strconv.ParseBool(value)
	return err == nil && enabled
}

// podLabelAllowlist returns the pod label allowlist the Operator passes to the exporter,
// or nil if the Operator should not set one. With pod labels on and no allowlist in the
// spec or env, it returns ".*": exporter 4.9 refuses to start without an allowlist, and an
// empty allowlist has always meant every label. A pod labels or allowlist entry in the
// user's env overrides the spec, as it does in the exporter.
func podLabelAllowlist(spec *gpuv1.DCGMExporterSpec) []string {
	if len(spec.PodLabelAllowlistRegex) > 0 {
		return spec.PodLabelAllowlistRegex
	}
	podLabelsEnabled := spec.IsPodLabelsEnabled()
	for _, env := range spec.Env {
		switch env.Name {
		case PodLabelAllowlistEnvName:
			return nil
		case PodLabelsEnvName:
			if _, err := strconv.ParseBool(env.Value); err == nil {
				podLabelsEnabled = EnvEnabled(env.Value)
			}
		}
	}
	if podLabelsEnabled {
		return []string{".*"}
	}
	return nil
}

// Env returns the operator's exporter env vars, before user env is applied.
func (s Settings) Env() []corev1.EnvVar {
	env := []corev1.EnvVar{
		{Name: "DCGM_EXPORTER_LISTEN", Value: ":9400"},
		{Name: "DCGM_EXPORTER_KUBERNETES", Value: "true"},
		{Name: CollectorsEnvName, Value: s.Collectors},
		{Name: "NODE_NAME", ValueFrom: &corev1.EnvVarSource{
			FieldRef: &corev1.ObjectFieldSelector{FieldPath: "spec.nodeName"},
		}},
	}
	if s.RemoteHostEngine != "" {
		env = append(env, corev1.EnvVar{Name: RemoteHostEngineEnvName, Value: s.RemoteHostEngine})
	}
	if s.HPCJobMappingDir != "" {
		env = append(env, corev1.EnvVar{Name: HPCJobMappingDirEnvName, Value: s.HPCJobMappingDir})
	}
	if s.EnableDRA {
		// The kubelet reports DRA-allocated devices as (pool, device) names rather
		// than GPU UUIDs, so the exporter needs the ResourceSlice informer to resolve
		// them. Without this the metrics carry no pod, namespace or container label.
		env = append(env, corev1.EnvVar{Name: EnableDRAEnvName, Value: "true"})
	}
	if s.EnablePodLabels {
		env = append(env, corev1.EnvVar{Name: PodLabelsEnvName, Value: "true"})
	}
	if s.EnablePodUID {
		env = append(env, corev1.EnvVar{Name: PodUIDEnvName, Value: "true"})
	}
	if len(s.PodLabelAllowlist) > 0 {
		env = append(env, corev1.EnvVar{
			Name:  PodLabelAllowlistEnvName,
			Value: strings.Join(s.PodLabelAllowlist, ","),
		})
	}
	return env
}

// MergeUserEnv returns env with the user's variables applied. A user variable replaces
// the operator's variable of the same name, and when the user sets a name more than once
// the last entry wins, so the container gets one entry per name. User variables come
// after the operator's, in the order the user gave them, because the kubelet expands
// $(VAR) only from variables defined earlier in the list.
func (s Settings) MergeUserEnv(env []corev1.EnvVar, userEnv []gpuv1.EnvVar, logger logr.Logger) []corev1.EnvVar {
	if len(userEnv) == 0 {
		return env
	}

	lastUserIndex := make(map[string]int, len(userEnv))
	for i, u := range userEnv {
		lastUserIndex[u.Name] = i
	}

	merged := make([]corev1.EnvVar, 0, len(env)+len(userEnv))
	for _, e := range env {
		if _, overridden := lastUserIndex[e.Name]; !overridden {
			merged = append(merged, e)
		}
	}

	customCollectors := s.Collectors != DefaultCollectors
	for i, u := range userEnv {
		if lastUserIndex[u.Name] != i {
			continue
		}
		value := u.Value
		// Point a DCGM_EXPORTER_COLLECTORS that still names the old CSV path at the reloading mount.
		if customCollectors && u.Name == CollectorsEnvName && value == consts.DCGMExporterOldMetricsConfigPath {
			value = s.Collectors
			logger.V(consts.LogLevelDebug).Info("Rewriting DCGM_EXPORTER_COLLECTORS to the reloading custom metrics path", "from", u.Value, "to", value)
		}
		merged = append(merged, corev1.EnvVar{Name: u.Name, Value: value})
	}
	return merged
}
