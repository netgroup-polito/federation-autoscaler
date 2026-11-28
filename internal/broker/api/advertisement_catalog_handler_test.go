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
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	autoscalingv1alpha1 "github.com/netgroup-polito/federation-autoscaler/api/autoscaling/v1alpha1"
	brokerv1alpha1 "github.com/netgroup-polito/federation-autoscaler/api/broker/v1alpha1"
)

const catTestNS = "federation-autoscaler-system"

// catServer builds a Server on a fake client (no envtest). The status
// subresource is registered so Status().Update behaves like a real cluster.
func catServer(t *testing.T, objs ...client.Object) *Server {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := brokerv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add broker scheme: %v", err)
	}
	if err := autoscalingv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add autoscaling scheme: %v", err)
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithStatusSubresource(&brokerv1alpha1.ClusterAdvertisement{}).
		Build()
	return NewServer(ServerOptions{Client: c, Namespace: catTestNS})
}

// catPost sends one advertisement to the handler as catProvider.
func catPost(t *testing.T, s *Server, req *AdvertisementRequest) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	r := httptest.NewRequest(http.MethodPost, "/api/v1/advertisements", bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r = r.WithContext(NewContextWithClusterID(r.Context(), catProvider))
	w := httptest.NewRecorder()
	s.handleAdvertisementUpsert(w, r)
	return w
}

func TestAdvertisementHandler_NilCatalogDoesNothing(t *testing.T) {
	s := catServer(t)

	w := catPost(t, s, catReq())
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body = %s", w.Code, w.Body.String())
	}
}

func TestAdvertisementHandler_ResponseCarriesReservedChunks(t *testing.T) {
	existing := &brokerv1alpha1.ClusterAdvertisement{
		ObjectMeta: metav1.ObjectMeta{Name: catProvider, Namespace: catTestNS},
		Status:     brokerv1alpha1.ClusterAdvertisementStatus{ReservedChunks: 2},
	}
	s := catServer(t, existing)

	w := catPost(t, s, catReq())
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	var body AdvertisementResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if body.ReservedChunks != 2 {
		t.Errorf("ReservedChunks = %d, want 2", body.ReservedChunks)
	}
}

// catGetInstructions calls the poll handler as callerID.
func catGetInstructions(t *testing.T, s *Server, callerID string) InstructionsResponse {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/instructions", nil)
	r = r.WithContext(NewContextWithClusterID(r.Context(), callerID))
	w := httptest.NewRecorder()
	s.handleInstructionsList(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	var body InstructionsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return body
}

func TestInstructionsList_CarriesReservedChunks(t *testing.T) {
	existing := &brokerv1alpha1.ClusterAdvertisement{
		ObjectMeta: metav1.ObjectMeta{Name: catProvider, Namespace: catTestNS},
		Status:     brokerv1alpha1.ClusterAdvertisementStatus{ReservedChunks: 2},
	}
	s := catServer(t, existing)

	body := catGetInstructions(t, s, catProvider)
	if body.ReservedChunks == nil || *body.ReservedChunks != 2 {
		t.Fatalf("ReservedChunks = %v, want 2", body.ReservedChunks)
	}
}

func TestInstructionsList_ReservedChunksUnknownWithoutAdvertisement(t *testing.T) {
	s := catServer(t)

	body := catGetInstructions(t, s, "a-consumer")
	if body.ReservedChunks != nil {
		t.Fatalf("ReservedChunks = %d, want absent (not known) for a cluster without advertisement", *body.ReservedChunks)
	}
}
