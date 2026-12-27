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
package localapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/netgroup-polito/federation-autoscaler/internal/agent/ollama"
)

// trainedAI is a trained model that answers choose with choose, and any
// request to read with read.
func trainedAI(t *testing.T, choose, read string, asked *atomic.Int32) *ollama.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			System string `json:"system"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		answer := read
		if req.System == ollama.ChooseSystemPrompt {
			asked.Add(1)
			answer = choose
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"response": answer, "done": true})
	}))
	t.Cleanup(srv.Close)
	return ollama.NewWithOptions(srv.URL, "m", ollama.Options{Trained: true})
}

// In the "trained" job the model chooses among the offers: the providers it
// leaves out do not meet the request and are never added behind its ranking.
func TestTrainedJob_ModelChooses(t *testing.T) {
	var asked atomic.Int32
	s, ts := jobTestServer(t, trainedAI(t, `{"reason":"In Turin: 2.","ranking":[2]}`, "", &asked), ollama.JobTrained)

	eventuallyQ(t, ts, NodeGroupQuery{Prompt: "I need a VM in Turin."}, onlyGrowable("p2"))
	sel := s.LastSelection()
	if sel == nil || sel.Source != SelectionSourceAI || sel.Understood != "In Turin: p2." || len(sel.Ranked) != 1 {
		t.Errorf("report %+v", sel)
	}

	// Another size is another question, the same size is not.
	need := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")}
	before := asked.Load()
	eventuallyQ(t, ts, NodeGroupQuery{Prompt: "I need a VM in Turin.", Need: need}, func(map[string]int32) bool {
		return s.LastSelection().Requested != ""
	})
	if got := asked.Load(); got > before+1 {
		t.Errorf("asked %d times for one more size, want at most 1", got-before)
	}
}

// No offer meets the request: nothing is growable, and nothing is booked
// somewhere else instead.
func TestTrainedJob_NothingFits(t *testing.T) {
	var asked atomic.Int32
	s, ts := jobTestServer(t, trainedAI(t, `{"reason":"Daily backup: none.","ranking":[]}`, "", &asked), ollama.JobTrained)
	eventuallyQ(t, ts, NodeGroupQuery{Prompt: "a VM with daily backup"}, func(hr map[string]int32) bool {
		return s.LastSelection() != nil && hr["p1"]+hr["p2"]+hr["p3"] == 0
	})
	if sel := s.LastSelection(); sel.Source != SelectionSourceAI || sel.Understood != "Daily backup: none." {
		t.Errorf("report %+v", sel)
	}
	// The caller learns that it is not a matter of capacity.
	got := getQueryResp(t, ts, NodeGroupQuery{Prompt: "a VM with daily backup"})
	if want := "no offer meets the request yet (Daily backup: none.)"; got.NoMatch != want || got.Waiting != "" {
		t.Errorf("noMatch %q, waiting %q; want %q", got.NoMatch, got.Waiting, want)
	}
}

// An unusable choice falls back to the rules in code, with the fields the
// model reads from the request.
func TestTrainedJob_FallsBackToTheRules(t *testing.T) {
	var asked atomic.Int32
	s, ts := jobTestServer(t, trainedAI(t, "not json", `{"requests":[{"nodes":1,"places":["Frankfurt"]}]}`, &asked), ollama.JobTrained)
	eventuallyQ(t, ts, NodeGroupQuery{Prompt: "a VM in Frankfurt"}, onlyGrowable("p3"))
	if sel := s.LastSelection(); sel.Source != SelectionSourceFallback || !strings.Contains(sel.Understood, "in Frankfurt") {
		t.Errorf("report %+v", sel)
	}
}
