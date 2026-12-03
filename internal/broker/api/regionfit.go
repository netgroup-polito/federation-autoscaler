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

package api

import (
	corev1 "k8s.io/api/core/v1"

	brokerv1alpha1 "github.com/netgroup-polito/federation-autoscaler/api/broker/v1alpha1"
	"github.com/netgroup-polito/federation-autoscaler/internal/broker/chunk"
	"github.com/netgroup-polito/federation-autoscaler/internal/catalog"
)

// RegionDecides reports whether the group's provider shows only capacity
// levels (a region in the regional model): its free room is an estimate from
// the levels, and its orchestrator accepts or refuses the exact amount when
// the consumer books it.
func (g *NodeGroupView) RegionDecides() bool { return len(g.CapacityLevels) > 0 }

// GroupFits reports whether a request for need can be placed on g, and how
// many chunks to reserve there. need must not be empty.
//
// A group with exact numbers fits when it has the right chunk type (GPU or
// not) and enough free chunks. A group whose region decides (RegionDecides)
// takes the whole request as one booking of the exact amount: it fits when it
// has some room left by its levels and, for a GPU request, a GPU level that
// is not low; the count is then 1.
func GroupFits(g *NodeGroupView, need corev1.ResourceList) (int32, bool) {
	free := g.MaxSize - g.CurrentReserved
	if free <= 0 {
		return 0, false
	}
	wantGPU := chunk.WantsGPU(need)
	if g.RegionDecides() {
		if wantGPU {
			level := g.CapacityLevels[chunk.GPUResourceName]
			if level == "" || level == catalog.CapacityLow {
				return 0, false
			}
		}
		return 1, true
	}
	if wantGPU != (g.Type == brokerv1alpha1.ChunkTypeGPU) {
		return 0, false
	}
	n := chunk.CountFor(need, g.ChunkResources)
	return n, n > 0 && n <= free
}
