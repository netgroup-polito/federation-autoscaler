/*
Copyright 2026 Politecnico di Torino - NetGroup.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package instructions

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	brokerapi "github.com/netgroup-polito/federation-autoscaler/internal/broker/api"
)

// An Amount reservation's node must not join a node group, or the Cluster
// Autoscaler takes its size as the group's template.
func TestVirtualNodeStateNodeGroup(t *testing.T) {
	for _, tc := range []struct {
		name   string
		amount bool
		want   string
	}{
		{name: "chunk", amount: false, want: "ng-provider-1-standard"},
		{name: "amount", amount: true, want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newFakeKubeClient()
			in := &brokerapi.InstructionView{
				ReservationID:     testResID,
				ProviderClusterID: "provider-1",
				Amount:            tc.amount,
				ResourceSliceResources: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("1"),
					corev1.ResourceMemory: resource.MustParse("1Gi"),
				},
			}
			if err := ensureVirtualNodeState(context.Background(), c, testNamespace, "rs-"+testResID, in); err != nil {
				t.Fatalf("ensureVirtualNodeState: %v", err)
			}
			vns, err := getTestVirtualNodeState(context.Background(), c)
			if err != nil {
				t.Fatalf("VirtualNodeState not created: %v", err)
			}
			if vns.Spec.NodeGroupID != tc.want {
				t.Errorf("NodeGroupID: want %q, got %q", tc.want, vns.Spec.NodeGroupID)
			}
		})
	}
}
