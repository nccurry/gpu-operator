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

package daemonset

import (
	"fmt"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

// ApplyUpdateStrategy applies shared settings to a workload's default update strategy.
func ApplyUpdateStrategy(strategy *appsv1.DaemonSetUpdateStrategy, settings *gpuv1.DaemonsetsSpec) error {
	if settings.UpdateStrategy == string(appsv1.OnDeleteDaemonSetStrategyType) {
		*strategy = appsv1.DaemonSetUpdateStrategy{Type: appsv1.OnDeleteDaemonSetStrategyType}
		return nil
	}

	if settings.RollingUpdate == nil || settings.RollingUpdate.MaxUnavailable == "" {
		return nil
	}

	limit := settings.RollingUpdate.MaxUnavailable
	number, percentage := strings.CutSuffix(limit, "%")
	count, err := strconv.ParseInt(number, 10, 32)
	if err != nil || count <= 0 || (percentage && (count > 100 || len(validation.IsValidPercent(limit)) != 0)) {
		return fmt.Errorf("daemonsets.rollingUpdate.maxUnavailable must be a positive count or a percentage from 1%% to 100%%")
	}

	maxUnavailable := intstr.FromInt32(int32(count))
	if percentage {
		maxUnavailable = intstr.FromString(limit)
	}

	if strategy.RollingUpdate == nil {
		strategy.RollingUpdate = &appsv1.RollingUpdateDaemonSet{}
	}
	strategy.Type = appsv1.RollingUpdateDaemonSetStrategyType
	strategy.RollingUpdate.MaxUnavailable = &maxUnavailable
	return nil
}
