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
	"encoding/json"
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	brokerv1alpha1 "github.com/netgroup-polito/federation-autoscaler/api/broker/v1alpha1"
	"github.com/netgroup-polito/federation-autoscaler/internal/broker/sites"
)

// Region orchestrator with edge sites: every booking is placed on one site
// whose free room fits it, the site is stored on the Reservation and never
// returned to the consumer.
var _ = Describe("Edge-site placement", Ordered, func() {
	const (
		siteProvider = "provider-site"
		siteConsumer = "consumer-site"
		siteLabel    = "example.org/site"
	)
	nodes := []string{"edge-cuneo", "edge-asti"}

	rl := func(cpu, mem string) corev1.ResourceList {
		return corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse(cpu),
			corev1.ResourceMemory: resource.MustParse(mem),
		}
	}
	reserve := func(id string, req ReservationRequest) recordedResponse {
		authClusterID = siteConsumer
		return doJSONWithReservationID(http.MethodPost, "/api/v1/reservations", id, req)
	}
	siteOf := func(id string) string {
		resv := &brokerv1alpha1.Reservation{}
		Expect(k8sClient.Get(suiteCtx,
			types.NamespacedName{Name: id, Namespace: testNamespace}, resv)).To(Succeed())
		return resv.Spec.Site
	}

	BeforeAll(func() {
		coords := [][2]string{{"44.39", "7.55"}, {"44.90", "8.21"}} // Cuneo, Asti
		for i, site := range []string{"cuneo", "asti"} {
			n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name: nodes[i], Labels: map[string]string{siteLabel: site},
				Annotations: map[string]string{
					sites.LatitudeAnnotation:  coords[i][0],
					sites.LongitudeAnnotation: coords[i][1],
				},
			}}
			Expect(k8sClient.Create(suiteCtx, n)).To(Succeed())
			n.Status.Allocatable = rl("4", "8Gi")
			n.Status.Capacity = rl("4", "8Gi")
			n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
			Expect(k8sClient.Status().Update(suiteCtx, n)).To(Succeed())
		}
		testServer.sites = &sites.Picker{Reader: k8sClient, Label: siteLabel, Namespace: testNamespace}

		authClusterID = siteProvider
		resp := doJSON(http.MethodPost, "/api/v1/advertisements", AdvertisementRequest{
			ClusterID: siteProvider, LiqoClusterID: "liqo-" + siteProvider,
			Resources: rl("8", "16Gi"), // the two sites together
		})
		Expect(resp.Status).To(Equal(http.StatusOK), resp.Describe())
		authClusterID = siteConsumer
		resp = doJSON(http.MethodPost, "/api/v1/heartbeat", HeartbeatRequest{
			ClusterID: siteConsumer, LiqoClusterID: "liqo-" + siteConsumer,
		})
		Expect(resp.Status).To(Equal(http.StatusOK), resp.Describe())
	})

	AfterAll(func() {
		testServer.sites = nil
		authClusterID = ""
		var list brokerv1alpha1.ReservationList
		Expect(k8sClient.List(suiteCtx, &list, client.InNamespace(testNamespace))).To(Succeed())
		for i := range list.Items {
			if list.Items[i].Spec.ConsumerClusterID == siteConsumer {
				Expect(client.IgnoreNotFound(k8sClient.Delete(suiteCtx, &list.Items[i]))).To(Succeed())
			}
		}
		Expect(k8sClient.Delete(suiteCtx, &brokerv1alpha1.ClusterAdvertisement{
			ObjectMeta: metav1.ObjectMeta{Name: siteProvider, Namespace: testNamespace},
		})).To(Succeed())
		for _, name := range nodes {
			Expect(k8sClient.Delete(suiteCtx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}})).To(Succeed())
		}
	})

	It("places a booking on a site and keeps the site out of the answer", func() {
		resp := reserve("site-1", ReservationRequest{ProviderClusterID: siteProvider, Resources: rl("3", "2Gi")})
		Expect(resp.Status).To(Equal(http.StatusCreated), resp.Describe())
		Expect(string(resp.Body)).NotTo(ContainSubstring("asti"))
		Expect(string(resp.Body)).NotTo(ContainSubstring("cuneo"))
		Expect(siteOf("site-1")).To(Equal("asti")) // tie on free CPU: first by name
	})

	It("puts the next booking on the site with the most free room", func() {
		resp := reserve("site-2", ReservationRequest{ProviderClusterID: siteProvider, Resources: rl("3", "2Gi")})
		Expect(resp.Status).To(Equal(http.StatusCreated), resp.Describe())
		Expect(siteOf("site-2")).To(Equal("cuneo"))
	})

	It("refuses a booking no single site can hold, though the region could", func() {
		// 1 cpu left in each site, 2 in the region.
		resp := reserve("site-3", ReservationRequest{ProviderClusterID: siteProvider, Resources: rl("2", "1Gi")})
		Expect(resp.Status).To(Equal(http.StatusConflict), resp.Describe())
		Expect(string(resp.Body)).To(ContainSubstring(string(ErrCodeInsufficientCapacity)))
	})

	It("gives the site's room back on release", func() {
		authClusterID = siteConsumer
		resp := doJSON(http.MethodDelete, "/api/v1/reservations/site-2", nil)
		Expect(resp.Status).To(Equal(http.StatusAccepted), resp.Describe())
		// The release marks it Unpeering; it frees the site once terminal.
		resv := &brokerv1alpha1.Reservation{}
		Expect(k8sClient.Get(suiteCtx, types.NamespacedName{Name: "site-2", Namespace: testNamespace}, resv)).To(Succeed())
		resv.Status.Phase = brokerv1alpha1.ReservationPhaseReleased
		Expect(k8sClient.Status().Update(suiteCtx, resv)).To(Succeed())

		resp = reserve("site-4", ReservationRequest{ProviderClusterID: siteProvider, Resources: rl("2", "1Gi")})
		Expect(resp.Status).To(Equal(http.StatusCreated), resp.Describe())
		Expect(siteOf("site-4")).To(Equal("cuneo"))
	})

	It("needs the consumer's location with a latency limit", func() {
		resp := reserve("site-5", ReservationRequest{
			ProviderClusterID: siteProvider, Resources: rl("1", "1Gi"), MaxLatencyMs: 2,
		})
		Expect(resp.Status).To(Equal(http.StatusBadRequest), resp.Describe())
	})

	It("refuses with LatencyLimitNotMet when sites have room but none is close enough", func() {
		// A consumer in Bari: about 8 ms from both sites.
		resp := reserve("site-6", ReservationRequest{
			ProviderClusterID: siteProvider, Resources: rl("1", "1Gi"),
			MaxLatencyMs: 2, ConsumerLocation: &Coordinates{Latitude: 41.12, Longitude: 16.87},
		})
		Expect(resp.Status).To(Equal(http.StatusConflict), resp.Describe())
		Expect(string(resp.Body)).To(ContainSubstring(string(ErrCodeLatencyLimitNotMet)))
	})

	It("picks only a site within the limit", func() {
		// A consumer in Cuneo with a 0.3 ms limit: Asti (about 0.85 ms) is too far.
		resp := reserve("site-7", ReservationRequest{
			ProviderClusterID: siteProvider, Resources: rl("1", "1Gi"),
			MaxLatencyMs: 0.3, ConsumerLocation: &Coordinates{Latitude: 44.39, Longitude: 7.55},
		})
		Expect(resp.Status).To(Equal(http.StatusCreated), resp.Describe())
		Expect(siteOf("site-7")).To(Equal("cuneo"))
	})

	It("names the site in the answer only when the orchestrator discloses sites", func() {
		testServer.discloseSite = true
		resp := reserve("site-d", ReservationRequest{ProviderClusterID: siteProvider, Resources: rl("1", "1Gi")})
		testServer.discloseSite = false
		Expect(resp.Status).To(Equal(http.StatusCreated), resp.Describe())
		var body ReservationResponse
		Expect(json.Unmarshal(resp.Body, &body)).To(Succeed())
		Expect(body.Site).To(Equal(siteOf("site-d")))
		Expect(string(resp.Body)).NotTo(ContainSubstring("latitude"))

		// Private again: a retry with the same ID returns the booking without it.
		resp = reserve("site-d", ReservationRequest{ProviderClusterID: siteProvider, Resources: rl("1", "1Gi")})
		Expect(resp.Status).To(Equal(http.StatusOK), resp.Describe())
		Expect(string(resp.Body)).NotTo(ContainSubstring(siteOf("site-d")))

		authClusterID = siteConsumer
		Expect(doJSON(http.MethodDelete, "/api/v1/reservations/site-d", nil).Status).To(Equal(http.StatusAccepted))
		resv := &brokerv1alpha1.Reservation{}
		Expect(k8sClient.Get(suiteCtx, types.NamespacedName{Name: "site-d", Namespace: testNamespace}, resv)).To(Succeed())
		resv.Status.Phase = brokerv1alpha1.ReservationPhaseReleased
		Expect(k8sClient.Status().Update(suiteCtx, resv)).To(Succeed())
	})

	It("reads the latency from the table for the consumer's network node and records it", func() {
		// One cpu left on each site. From node f1: 0.1 ms one way to Cuneo,
		// 1 ms to Asti; a 0.5 ms limit (round trip) leaves only Cuneo.
		testServer.sites.Latency = sites.Table{"f1": {"cuneo": 0.1, "asti": 1}} // dropped with the picker in AfterAll
		resp := reserve("site-8", ReservationRequest{
			ProviderClusterID: siteProvider, Resources: rl("1", "1Gi"),
			MaxLatencyMs: 0.5, ConsumerNetworkNode: "f1",
		})
		Expect(resp.Status).To(Equal(http.StatusCreated), resp.Describe())
		Expect(string(resp.Body)).NotTo(ContainSubstring("cuneo"))
		Expect(string(resp.Body)).NotTo(ContainSubstring("siteLatency"))
		resv := &brokerv1alpha1.Reservation{}
		Expect(k8sClient.Get(suiteCtx, types.NamespacedName{Name: "site-8", Namespace: testNamespace}, resv)).To(Succeed())
		Expect(resv.Spec.Site).To(Equal("cuneo"))
		Expect(resv.Spec.SiteLatencyMs).To(BeNumerically("~", 0.2, 1e-9))
		Expect(resv.Spec.SiteLatencySource).To(Equal(sites.LatencyFromTable))

		// Asti is 2 ms away: refused for the latency, not the room.
		resp = reserve("site-9", ReservationRequest{
			ProviderClusterID: siteProvider, Resources: rl("1", "1Gi"),
			MaxLatencyMs: 0.5, ConsumerNetworkNode: "f1",
		})
		Expect(resp.Status).To(Equal(http.StatusConflict), resp.Describe())
		Expect(string(resp.Body)).To(ContainSubstring(string(ErrCodeLatencyLimitNotMet)))
	})
})
