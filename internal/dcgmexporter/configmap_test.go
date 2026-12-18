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

package dcgmexporter

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// TestDeleteOwnedConfigMap checks that the delete names the checked UID, so that the API
// server keeps a ConfigMap that replaced it, and that the conflict for such a ConfigMap
// is not an error.
func TestDeleteOwnedConfigMap(t *testing.T) {
	const namespace = "gpu-operator"
	owner := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "owner", UID: "owner-uid"}}

	tests := map[string]struct {
		// replaced makes the delete fail as the API server does when the UID differs.
		replaced bool
	}{
		"deletes the checked one":    {},
		"leaves a replacement alone": {replaced: true},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			existing := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
				Name: ConfigMapName, Namespace: namespace, UID: "configmap-uid",
				OwnerReferences: []metav1.OwnerReference{{Name: owner.Name, UID: owner.UID, Controller: new(true)}},
			}}
			var preconditionUID *types.UID
			c := fake.NewClientBuilder().WithObjects(existing).WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					deleteOptions := &client.DeleteOptions{}
					deleteOptions.ApplyOptions(opts)
					if deleteOptions.Preconditions != nil {
						preconditionUID = deleteOptions.Preconditions.UID
						require.Equal(t, new(obj.GetResourceVersion()), deleteOptions.Preconditions.ResourceVersion)
					}
					if test.replaced {
						return apierrors.NewConflict(schema.GroupResource{Resource: "configmaps"}, obj.GetName(), nil)
					}
					return c.Delete(ctx, obj, opts...)
				},
			}).Build()

			require.NoError(t, DeleteOwnedConfigMap(context.Background(), c, namespace, owner))
			require.NotNil(t, preconditionUID)
			require.Equal(t, types.UID("configmap-uid"), *preconditionUID)
		})
	}
}

// TestCheckConfigMapOwner checks the UID the caller sets on its write for each ConfigMap
// the check can find, and that a failed read stops the write.
func TestCheckConfigMapOwner(t *testing.T) {
	const namespace = "gpu-operator"
	owner := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "owner", UID: "owner-uid"}}
	controlled := []metav1.OwnerReference{{Name: owner.Name, UID: owner.UID, Controller: new(true)}}

	tests := map[string]struct {
		existing *corev1.ConfigMap
		getErr   error
		wantUID  types.UID
		wantErr  string
	}{
		"absent": {wantUID: absentConfigMapUID},
		"owned":  {existing: &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{UID: "configmap-uid", OwnerReferences: controlled}}, wantUID: "configmap-uid"},
		"a user's": {
			existing: &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{UID: "configmap-uid"}},
			wantErr:  "already exists and is not controlled by owner",
		},
		"failed read": {getErr: apierrors.NewServiceUnavailable("down"), wantErr: "down"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			builder := fake.NewClientBuilder()
			if test.existing != nil {
				test.existing.Name, test.existing.Namespace = ConfigMapName, namespace
				builder = builder.WithObjects(test.existing)
			}
			c := builder.WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if test.getErr != nil {
						return test.getErr
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}).Build()

			uid, err := CheckConfigMapOwner(context.Background(), c, namespace, owner)
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, test.wantUID, uid)
		})
	}
}

// TestDeleteOwnedConfigMapErrors checks that a failed read or delete is returned, so the
// reconcile retries instead of treating the ConfigMap as gone.
func TestDeleteOwnedConfigMapErrors(t *testing.T) {
	const namespace = "gpu-operator"
	owner := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "owner", UID: "owner-uid"}}
	existing := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: ConfigMapName, Namespace: namespace, UID: "configmap-uid",
		OwnerReferences: []metav1.OwnerReference{{Name: owner.Name, UID: owner.UID, Controller: new(true)}},
	}}
	unavailable := apierrors.NewServiceUnavailable("down")

	tests := map[string]interceptor.Funcs{
		"failed read": {Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return unavailable
		}},
		"failed delete": {Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
			return unavailable
		}},
	}

	for name, funcs := range tests {
		t.Run(name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithObjects(existing.DeepCopy()).WithInterceptorFuncs(funcs).Build()
			require.ErrorIs(t, DeleteOwnedConfigMap(context.Background(), c, namespace, owner), unavailable)
		})
	}
}
