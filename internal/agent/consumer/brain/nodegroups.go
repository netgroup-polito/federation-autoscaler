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

// Package brain is the consumer-side placement decision (local mode): it reads
// the provider offers from the catalog and builds the node-group view the
// Cluster Autoscaler grows, with the same policies the Broker applies.
package brain

import (
	"sort"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/netgroup-polito/federation-autoscaler/api/autoscaling/v1alpha1"
	brokerv1alpha1 "github.com/netgroup-polito/federation-autoscaler/api/broker/v1alpha1"
	"github.com/netgroup-polito/federation-autoscaler/internal/agent/offerterms"
	brokerapi "github.com/netgroup-polito/federation-autoscaler/internal/broker/api"
	"github.com/netgroup-polito/federation-autoscaler/internal/broker/chunk"
	"github.com/netgroup-polito/federation-autoscaler/internal/catalog"
)

// Input is everything one local placement decision needs.
type Input struct {
	// Offers are the live catalog offers (every provider, every site).
	Offers []catalog.Offer

	// OwnReserved[provider] is how many chunks THIS consumer currently holds on
	// that provider. It becomes the node group's CurrentReserved, so the
	// Cluster Autoscaler sees only its own nodes, never other consumers'.
	OwnReserved map[string]int32

	// InFlight[provider] is true while this consumer has a reservation on that
	// provider still being provisioned (the no-premature-spill gate).
	InFlight map[string]bool

	// Consumer carries this consumer's placement policy and location.
	Consumer brokerapi.ConsumerEntry

	// LatencyBound, when set, drops every site whose round-trip latency to this
	// consumer exceeds the bound, before the policy ranks the rest. Use
	// EffectiveBound to pick between the policy's and a request's bound.
	LatencyBound *autoscalingv1alpha1.LatencyBound

	// MeasuredLatencyMs[endpoint] is the round-trip time this consumer measured
	// to a site's probe endpoint (+Inf when it did not answer). A finite value
	// replaces the distance estimate for every site behind that endpoint.
	MeasuredLatencyMs map[string]float64

	// Full[provider] is true when the Broker recently refused a reservation on
	// it for lack of capacity (see FullProviders), or when one of this
	// consumer's bookings there failed (see notGrowable). Such a provider stays
	// listed but cannot grow, so the policy moves on to the next-best one.
	Full map[string]bool

	// Sizer turns capacity into chunks. Nil means the default sizer, the same
	// one the Broker uses.
	Sizer chunk.Sizer
}

// NodeGroups builds the node-group view from the catalog offers. It applies
// the latency bound (if any), converts the remaining offers into one in-memory
// advertisement per provider (see Advertisements) and runs the shared placement
// core, so every policy behaves exactly as it does on the Broker.
func NodeGroups(in Input) brokerapi.NodeGroupListResponse {
	resp, _ := nodeGroups(in)
	return resp
}

// nodeGroups is NodeGroups that also reports the sites whose bound check used
// the distance estimate instead of a measurement ("provider/site").
func nodeGroups(in Input) (brokerapi.NodeGroupListResponse, []string) {
	sizer := in.Sizer
	if sizer == nil {
		sizer = chunk.NewDefaultSizer()
	}

	offers := in.Offers
	var held map[string]bool
	var estimated []string
	if in.LatencyBound != nil {
		var kept []catalog.Offer
		kept, estimated = withinBound(in.Offers, in.LatencyBound, in.Consumer, in.MeasuredLatencyMs)
		held = heldOutsideBound(in.Offers, kept, in.OwnReserved)
		for _, o := range in.Offers {
			if held[o.ProviderID] {
				kept = append(kept, o)
			}
		}
		offers = kept
	}

	advs, leads := advertisements(offers, in.OwnReserved, sizer)
	for _, a := range advs {
		if held[a.Spec.ClusterID] || in.Full[a.Spec.ClusterID] {
			// Outside the bound but holding our chunks, or recently refused
			// for lack of capacity: listed, not growable.
			a.Status.TotalChunks = a.Status.ReservedChunks
			a.Status.AvailableChunks = 0
		}
	}

	resp := brokerapi.BuildNodeGroups(brokerapi.PlacementInput{
		Advertisements: advs,
		Consumer:       in.Consumer,
		InFlight:       in.InFlight,
		Sizer:          sizer,
	})
	// The guaranteed time, the capacity levels and the offer's texts have no
	// place on a ClusterAdvertisement, so they are copied from each provider's lead site
	// straight onto its view.
	for i := range resp.NodeGroups {
		if lead, ok := leads[resp.NodeGroups[i].ProviderClusterID]; ok {
			resp.NodeGroups[i].GuaranteedSeconds = guaranteedSeconds(lead.ValiditySeconds)
			if levelsOnly(lead) {
				resp.NodeGroups[i].CapacityLevels = lead.CapacityLevels
			}
			resp.NodeGroups[i].Offer = offerInfo(lead)
		}
	}
	return resp, estimated
}

// offerInfo is what only the AI and people read of an offer; nil when it
// states none of it.
func offerInfo(o catalog.Offer) *brokerapi.OfferInfo {
	info := brokerapi.OfferInfo{
		Provider:       o.Provider,
		Currency:       o.Currency,
		SLA:            o.SLA,
		CapacityLevels: o.CapacityLevels,
		Other:          offerterms.OtherFromExtra(o.Extra),
	}
	if info.Provider == "" && info.Currency == "" && info.SLA == "" && len(info.CapacityLevels) == 0 && len(info.Other) == 0 {
		return nil
	}
	return &info
}

// guaranteedSeconds turns an offer's validitySeconds into the view's field.
// The catalog caps validity at catalog.MaxValiditySeconds (30 days), far below
// the int32 limit; anything negative or above it is treated as "not stated".
func guaranteedSeconds(validity int) int32 {
	if validity <= 0 || validity > catalog.MaxValiditySeconds {
		return 0
	}
	return int32(validity)
}

// Advertisements converts catalog offers into one in-memory
// ClusterAdvertisement per provider, the shape the placement core expects.
//
// In this phase booking goes through the Broker per provider cluster, so a
// provider's sites are pooled into a single node group:
//   - free chunks are counted per site and then summed, so leftovers at
//     different sites never add up to a chunk no single site could host;
//   - only sites whose chunk type matches the provider's pooled type count;
//   - location, prices, carbon, the probe endpoint and the guaranteed time
//     come from the provider's "lead" site: the one with the most free chunks
//     (lowest site ID on a tie), which is where a new chunk most likely lands;
//   - a site whose offer carries only capacity levels (a region in the
//     regional model) counts an estimate of free chunks from its levels (see
//     levelChunks); its region's orchestrator checks the exact amount when
//     the consumer books.
//
// Status follows local-mode semantics: ReservedChunks is this consumer's own
// count and TotalChunks is own + free, so MaxSize = own + free and
// CurrentReserved = own in the resulting view. Providers without a live offer
// are absent, like unavailable providers on the Broker.
func Advertisements(
	offers []catalog.Offer, ownReserved map[string]int32, sizer chunk.Sizer,
) []*brokerv1alpha1.ClusterAdvertisement {
	advs, _ := advertisements(offers, ownReserved, sizer)
	return advs
}

// advertisements is Advertisements that also returns each provider's lead
// site offer, for the offer fields a ClusterAdvertisement has no place for.
func advertisements(
	offers []catalog.Offer, ownReserved map[string]int32, sizer chunk.Sizer,
) ([]*brokerv1alpha1.ClusterAdvertisement, map[string]catalog.Offer) {
	if sizer == nil {
		sizer = chunk.NewDefaultSizer()
	}

	byProvider := map[string][]catalog.Offer{}
	for _, o := range offers {
		if o.ProviderID == "" {
			continue
		}
		byProvider[o.ProviderID] = append(byProvider[o.ProviderID], o)
	}

	providers := make([]string, 0, len(byProvider))
	for p := range byProvider {
		providers = append(providers, p)
	}
	sort.Strings(providers)

	out := make([]*brokerv1alpha1.ClusterAdvertisement, 0, len(providers))
	leads := make(map[string]catalog.Offer, len(providers))
	for _, p := range providers {
		adv, lead := providerAdvertisement(p, byProvider[p], ownReserved[p], sizer)
		out = append(out, adv)
		leads[p] = lead
	}
	return out, leads
}

// providerAdvertisement pools one provider's sites into a ClusterAdvertisement
// and returns its lead site offer.
func providerAdvertisement(
	provider string, sites []catalog.Offer, own int32, sizer chunk.Sizer,
) (*brokerv1alpha1.ClusterAdvertisement, catalog.Offer) {
	sort.Slice(sites, func(i, j int) bool { return sites[i].SiteID < sites[j].SiteID })

	pooled := corev1.ResourceList{}
	for _, s := range sites {
		addResources(pooled, s.Available)
		if _, gpu := s.CapacityLevels[chunk.GPUResourceName]; gpu && levelsOnly(s) {
			// No amounts to add: one GPU marks the provider GPU-typed, as
			// its own exact advertisement does.
			addResources(pooled, corev1.ResourceList{chunk.GPUResourceName: resource.MustParse("1")})
		}
	}
	chunkType, _ := sizedChunks(sizer, pooled)

	var free int32
	lead, leadChunks := 0, int32(-1)
	for i, s := range sites {
		var n int32
		if levelsOnly(s) {
			n = levelChunks(s.CapacityLevels)
		} else {
			var t brokerv1alpha1.ChunkType
			t, n = sizedChunks(sizer, s.Available)
			if t != chunkType {
				n = 0
			}
		}
		free += n
		if n > leadChunks {
			lead, leadChunks = i, n
		}
	}
	ref := sites[lead]

	adv := &brokerv1alpha1.ClusterAdvertisement{
		ObjectMeta: metav1.ObjectMeta{Name: provider},
		Spec: brokerv1alpha1.ClusterAdvertisementSpec{
			ClusterID:       provider,
			LiqoClusterID:   ref.LiqoClusterID,
			ClusterType:     chunkType,
			Resources:       brokerv1alpha1.AdvertisedResources{Allocatable: pooled},
			Topology:        topologyFrom(ref.Location),
			UnitPrices:      ref.UnitPrices,
			CarbonIntensity: ref.CarbonIntensity,
			CarbonForecast:  ref.CarbonForecast,
			Renewable:       ref.Renewable,
			ProbeEndpoint:   ref.ProbeEndpoint,
		},
		Status: brokerv1alpha1.ClusterAdvertisementStatus{
			Available:       true,
			TotalChunks:     own + free,
			ReservedChunks:  own,
			AvailableChunks: free,
		},
	}
	return adv, ref
}

// Free chunks estimated from a capacity level (see levelChunks). Only a hint
// for ranking and for how far the autoscaler may grow at once: the region's
// orchestrator accepts or refuses the exact amount.
const (
	levelChunksHigh   int32 = 4
	levelChunksMedium int32 = 2
)

// levelsOnly reports whether an offer carries capacity levels and no exact
// free amounts.
func levelsOnly(o catalog.Offer) bool {
	return len(o.Available) == 0 && len(o.CapacityLevels) > 0
}

// levelChunks estimates a site's free chunks from its CPU and memory levels:
// the lower of the two counts (high 4, medium 2, low or missing 0). The GPU
// level is checked per request instead (brokerapi.GroupFits).
func levelChunks(levels map[corev1.ResourceName]string) int32 {
	n := levelChunksHigh
	for _, r := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
		var v int32
		switch levels[r] {
		case catalog.CapacityHigh:
			v = levelChunksHigh
		case catalog.CapacityMedium:
			v = levelChunksMedium
		}
		n = min(n, v)
	}
	return n
}

// sizedChunks returns the chunk type and count the sizer derives from capacity.
// The default sizer always returns one group, so a site with no free capacity
// still yields its type with a count of 0.
func sizedChunks(sizer chunk.Sizer, capacity corev1.ResourceList) (brokerv1alpha1.ChunkType, int32) {
	results := sizer.Size(capacity)
	if len(results) == 0 {
		return brokerv1alpha1.ChunkTypeStandard, 0
	}
	return results[0].Type, results[0].Count
}

// addResources adds every quantity in add into sum, in place.
func addResources(sum, add corev1.ResourceList) {
	for name, qty := range add {
		cur, ok := sum[name]
		if !ok {
			cur = resource.Quantity{}
		}
		cur.Add(qty)
		sum[name] = cur
	}
}

// topologyFrom maps an offer's location onto the advertisement topology the
// latency policy reads. Missing coordinates stay 0, which the placement core
// already treats as "no location".
func topologyFrom(l catalog.Location) *brokerv1alpha1.Topology {
	t := &brokerv1alpha1.Topology{Region: l.Region, City: l.City}
	if l.Latitude != nil {
		t.Latitude = *l.Latitude
	}
	if l.Longitude != nil {
		t.Longitude = *l.Longitude
	}
	return t
}
