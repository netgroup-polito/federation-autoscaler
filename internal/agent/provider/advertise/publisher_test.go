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

package advertise

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	agentclient "github.com/netgroup-polito/federation-autoscaler/internal/agent/client"
	brokerapi "github.com/netgroup-polito/federation-autoscaler/internal/broker/api"
	"github.com/netgroup-polito/federation-autoscaler/internal/catalog"
)

// rewriteScheme rewrites a request whose URL the test client built with
// scheme=https to the underlying httptest.Server's actual http URL.
type rewriteScheme struct {
	base   http.RoundTripper
	target *url.URL
}

func (rt rewriteScheme) RoundTrip(req *http.Request) (*http.Response, error) {
	cp := *req.URL
	cp.Scheme = rt.target.Scheme
	cp.Host = rt.target.Host
	r2 := req.Clone(req.Context())
	r2.URL = &cp
	return rt.base.RoundTrip(r2)
}

// fakeBroker captures advertisement POSTs and serves a configurable response.
type fakeBroker struct {
	mu       sync.Mutex
	srv      *httptest.Server
	posted   []brokerapi.AdvertisementRequest
	postCnt  atomic.Int32
	respond  func() (int, brokerapi.AdvertisementResponse)
	failNext atomic.Int32 // when >0, decremented per call and returns 503
}

func newFakeBroker(t *testing.T) *fakeBroker {
	t.Helper()
	fb := &fakeBroker{
		respond: func() (int, brokerapi.AdvertisementResponse) {
			return http.StatusOK, brokerapi.AdvertisementResponse{
				Accepted:   true,
				ChunkCount: 4,
			}
		},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/advertisements", func(w http.ResponseWriter, r *http.Request) {
		fb.postCnt.Add(1)
		if fb.failNext.Load() > 0 {
			fb.failNext.Add(-1)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req brokerapi.AdvertisementRequest
		_ = json.Unmarshal(body, &req)

		fb.mu.Lock()
		fb.posted = append(fb.posted, req)
		fb.mu.Unlock()

		status, resp := fb.respond()
		w.Header().Set("Content-Type", brokerapi.ContentTypeJSON)
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(resp)
	})
	fb.srv = httptest.NewServer(mux)
	t.Cleanup(fb.srv.Close)
	return fb
}

func (fb *fakeBroker) snapshotPosted() []brokerapi.AdvertisementRequest {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	out := make([]brokerapi.AdvertisementRequest, len(fb.posted))
	copy(out, fb.posted)
	return out
}

func (fb *fakeBroker) buildClient(t *testing.T) *agentclient.Client {
	t.Helper()
	u, _ := url.Parse(fb.srv.URL)
	c, err := agentclient.New(agentclient.Options{
		BrokerURL:      "https://" + u.Host,
		Transport:      rewriteScheme{base: fb.srv.Client().Transport, target: u},
		MaxRetries:     1,
		InitialBackoff: time.Microsecond,
		MaxBackoff:     time.Microsecond,
		RequestTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func newFakeKubeClient(nodes ...*corev1.Node) ctrlclient.Client {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	objs := make([]ctrlclient.Object, 0, len(nodes))
	for _, n := range nodes {
		objs = append(objs, n)
	}
	return clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
}

func readyNode(name string, alloc corev1.ResourceList) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{
			Allocatable: alloc,
			Conditions: []corev1.NodeCondition{
				{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
			},
		},
	}
}

// -----------------------------------------------------------------------------
// Validation
// -----------------------------------------------------------------------------

func TestNew_Validation(t *testing.T) {
	cases := []struct {
		name string
		opts Options
		want string
	}{
		{"missing client", Options{LocalClient: newFakeKubeClient(), ClusterID: "c", LiqoClusterID: "l"}, "Client is required"},
		{"missing local client", Options{Client: &agentclient.Client{}, ClusterID: "c", LiqoClusterID: "l"}, "LocalClient is required"},
		{"missing cluster id", Options{Client: &agentclient.Client{}, LocalClient: newFakeKubeClient(), LiqoClusterID: "l"}, "ClusterID is required"},
		{"missing liqo id", Options{Client: &agentclient.Client{}, LocalClient: newFakeKubeClient(), ClusterID: "c"}, "LiqoClusterID is required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := New(tc.opts)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got %v", tc.want, err)
			}
		})
	}
}

// -----------------------------------------------------------------------------
// Run loop
// -----------------------------------------------------------------------------

func TestPublisher_PublishesImmediately_AndPostsCorrectBody(t *testing.T) {
	fb := newFakeBroker(t)
	kube := newFakeKubeClient(readyNode("worker-1", corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("8"),
		corev1.ResourceMemory: resource.MustParse("16Gi"),
	}))

	p, err := New(Options{
		Client:        fb.buildClient(t),
		LocalClient:   kube,
		ClusterID:     "provider-int",
		LiqoClusterID: "liqo-provider-int",
		Interval:      time.Hour, // never fires; we only want the immediate publish
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		p.Run(ctx)
		close(done)
	}()
	// Allow the immediate publish to land.
	time.Sleep(150 * time.Millisecond)
	cancel()
	<-done

	posted := fb.snapshotPosted()
	if len(posted) != 1 {
		t.Fatalf("want 1 advertisement, got %d", len(posted))
	}
	if posted[0].ClusterID != "provider-int" || posted[0].LiqoClusterID != "liqo-provider-int" {
		t.Errorf("clusterID/liqoID mismatch: %+v", posted[0])
	}
	if got := posted[0].Resources[corev1.ResourceCPU]; got.Cmp(resource.MustParse("8")) != 0 {
		t.Errorf("CPU resource: want 8, got %s", got.String())
	}
}

func TestPublisher_TicksOnInterval(t *testing.T) {
	fb := newFakeBroker(t)
	kube := newFakeKubeClient(readyNode("worker-1", corev1.ResourceList{
		corev1.ResourceCPU: resource.MustParse("1"),
	}))

	p, _ := New(Options{
		Client:        fb.buildClient(t),
		LocalClient:   kube,
		ClusterID:     "p",
		LiqoClusterID: "l",
		Interval:      40 * time.Millisecond,
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		p.Run(ctx)
		close(done)
	}()
	// Initial + several ticks at 40ms over 200ms ≈ 4-5 publishes.
	time.Sleep(200 * time.Millisecond)
	cancel()
	<-done

	if got := fb.postCnt.Load(); got < 3 {
		t.Fatalf("want >=3 publishes over 200ms, got %d", got)
	}
}

func TestPublisher_OnResult_FailureThenSuccess(t *testing.T) {
	fb := newFakeBroker(t)
	fb.failNext.Store(2) // 2 raw HTTP failures consumed by client retry on first publish
	kube := newFakeKubeClient(readyNode("w", corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}))

	var seen []bool
	var mu sync.Mutex
	p, _ := New(Options{
		Client:        fb.buildClient(t),
		LocalClient:   kube,
		ClusterID:     "p",
		LiqoClusterID: "l",
		Interval:      40 * time.Millisecond,
		OnPublishResult: func(ok bool) {
			mu.Lock()
			defer mu.Unlock()
			seen = append(seen, ok)
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		p.Run(ctx)
		close(done)
	}()
	time.Sleep(180 * time.Millisecond)
	cancel()
	<-done

	mu.Lock()
	defer mu.Unlock()
	if len(seen) < 2 {
		t.Fatalf("want >=2 callbacks, got %d", len(seen))
	}
	if seen[0] {
		t.Errorf("first callback should be failure (broker forced 503), got %v", seen)
	}
	gotSuccess := false
	for _, ok := range seen[1:] {
		if ok {
			gotSuccess = true
			break
		}
	}
	if !gotSuccess {
		t.Errorf("want a later success callback, got %v", seen)
	}
}

// -----------------------------------------------------------------------------
// Snapshot failure path
// -----------------------------------------------------------------------------

type failingClient struct{ ctrlclient.Client }

func (failingClient) List(_ context.Context, _ ctrlclient.ObjectList, _ ...ctrlclient.ListOption) error {
	return errSnapshotBoom
}

var errSnapshotBoom = &snapshotErr{msg: "list nodes blew up"}

type snapshotErr struct{ msg string }

func (e *snapshotErr) Error() string { return e.msg }

func TestPublisher_SnapshotFailure_ReportsResultFalse(t *testing.T) {
	fb := newFakeBroker(t)

	var seen []bool
	var mu sync.Mutex
	p, _ := New(Options{
		Client:        fb.buildClient(t),
		LocalClient:   failingClient{},
		ClusterID:     "p",
		LiqoClusterID: "l",
		Interval:      time.Hour,
		OnPublishResult: func(ok bool) {
			mu.Lock()
			defer mu.Unlock()
			seen = append(seen, ok)
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		p.Run(ctx)
		close(done)
	}()
	time.Sleep(150 * time.Millisecond)
	cancel()
	<-done

	if got := fb.postCnt.Load(); got != 0 {
		t.Errorf("want 0 advertisements posted (snapshot failed), got %d", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 1 || seen[0] {
		t.Fatalf("want exactly one false callback, got %v", seen)
	}
}

// -----------------------------------------------------------------------------
// Capacity scaling (--capacity-file)
// -----------------------------------------------------------------------------

// capacityPublisher returns a bare Publisher whose capacity file holds body.
// A zero-value logr.Logger is a safe no-op, so we skip New() here and exercise
// applyCapacityScaling directly.
func capacityPublisher(t *testing.T, body string) *Publisher {
	t.Helper()
	path := filepath.Join(t.TempDir(), "capacity.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return &Publisher{capacityFile: path}
}

func TestApplyCapacityScaling(t *testing.T) {
	alloc := corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("8"),
		corev1.ResourceMemory: resource.MustParse("16Gi"),
	}
	cases := []struct {
		name      string
		file      string
		wantCPU   string
		wantMem   string
		wantPct   map[corev1.ResourceName]int32
		wantFixed corev1.ResourceList
	}{
		{
			name:    "memory halved (percent), cpu left at 100",
			file:    "cpu: 100\nmemory: 50\n",
			wantCPU: "8",
			wantMem: "8Gi",
			wantPct: map[corev1.ResourceName]int32{corev1.ResourceMemory: 50},
		},
		{
			name:    "explicit percent suffix",
			file:    "memory: 25%\n",
			wantCPU: "8",
			wantMem: "4Gi",
			wantPct: map[corev1.ResourceName]int32{corev1.ResourceMemory: 25},
		},
		{
			name:    "over 100 clamps to full",
			file:    "cpu: 150\n",
			wantCPU: "8",
			wantMem: "16Gi",
		},
		{
			name:    "explicit zero percent shares none",
			file:    "cpu: 0\n",
			wantCPU: "0",
			wantMem: "16Gi",
			wantPct: map[corev1.ResourceName]int32{corev1.ResourceCPU: 0},
		},
		{
			name:    "negative percent falls back to full",
			file:    "memory: -5%\n",
			wantCPU: "8",
			wantMem: "16Gi",
		},
		{
			name:      "fixed absolute cap below allocatable",
			file:      "memory: 8Gi\n",
			wantCPU:   "8",
			wantMem:   "8Gi",
			wantFixed: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("8Gi")},
		},
		{
			name:      "fixed cpu in milli units",
			file:      "cpu: 4000m\n",
			wantCPU:   "4000m",
			wantMem:   "16Gi",
			wantFixed: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4000m")},
		},
		{
			name:    "fixed cap above allocatable has no effect",
			file:    "memory: 64Gi\n",
			wantCPU: "8",
			wantMem: "16Gi",
		},
		{
			name:      "percent and fixed mixed across resources",
			file:      "cpu: 50%\nmemory: 4Gi\n",
			wantCPU:   "4",
			wantMem:   "4Gi",
			wantPct:   map[corev1.ResourceName]int32{corev1.ResourceCPU: 50},
			wantFixed: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("4Gi")},
		},
		{
			name:    "quoted percent is parsed leniently",
			file:    "memory: \"25\"\n",
			wantCPU: "8",
			wantMem: "4Gi",
			wantPct: map[corev1.ResourceName]int32{corev1.ResourceMemory: 25},
		},
		{
			name:    "cap for an unadvertised resource is ignored",
			file:    "nvidia.com/gpu: 50\n",
			wantCPU: "8",
			wantMem: "16Gi",
		},
		{
			name:    "empty file advertises full allocatable",
			file:    "",
			wantCPU: "8",
			wantMem: "16Gi",
		},
		{
			name:    "unparseable file advertises full allocatable",
			file:    "cpu: [1, 2]\n",
			wantCPU: "8",
			wantMem: "16Gi",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := capacityPublisher(t, tc.file)
			scaled, pct, fixed := p.applyCapacityScaling(alloc.DeepCopy())

			if got := scaled[corev1.ResourceCPU]; got.Cmp(resource.MustParse(tc.wantCPU)) != 0 {
				t.Errorf("cpu: want %s, got %s", tc.wantCPU, got.String())
			}
			if got := scaled[corev1.ResourceMemory]; got.Cmp(resource.MustParse(tc.wantMem)) != 0 {
				t.Errorf("memory: want %s, got %s", tc.wantMem, got.String())
			}
			if !reflect.DeepEqual(pct, tc.wantPct) {
				t.Errorf("percent caps: want %v, got %v", tc.wantPct, pct)
			}
			if !equalResourceList(fixed, tc.wantFixed) {
				t.Errorf("fixed caps: want %v, got %v", tc.wantFixed, fixed)
			}
		})
	}
}

// equalResourceList compares two ResourceLists by quantity value (Cmp), treating
// nil and empty as equal — reflect.DeepEqual is unreliable across equal
// quantities with different internal formats.
func equalResourceList(a, b corev1.ResourceList) bool {
	if len(a) != len(b) {
		return false
	}
	for name, qa := range a {
		qb, ok := b[name]
		if !ok || qa.Cmp(qb) != 0 {
			return false
		}
	}
	return true
}

// -----------------------------------------------------------------------------
// Cancellation
// -----------------------------------------------------------------------------

func TestPublisher_ContextCancellation_StopsPromptly(t *testing.T) {
	fb := newFakeBroker(t)
	kube := newFakeKubeClient()

	p, _ := New(Options{
		Client:        fb.buildClient(t),
		LocalClient:   kube,
		ClusterID:     "p",
		LiqoClusterID: "l",
		Interval:      time.Hour,
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		p.Run(ctx)
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run did not return within 1s of ctx cancel")
	}
}

func TestLoadRenewable(t *testing.T) {
	write := func(body string) *Publisher {
		t.Helper()
		path := filepath.Join(t.TempDir(), "renewable.yaml")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
		return &Publisher{renewableFile: path}
	}
	cases := []struct {
		name string
		p    *Publisher
		want bool
	}{
		{"no file", &Publisher{}, false},
		{"empty file", write(""), false},
		{"renewable true", write("renewable: true\n"), true},
		{"renewable false", write("renewable: false\n"), false},
		{"unparseable", write("renewable: [\n"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.p.loadRenewable(); got != tc.want {
				t.Errorf("loadRenewable = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestPublisher_ProbeEndpointUsesTheNodeIP: --advertised-ip only steers the
// location. The probe endpoint must stay the node's own, reachable IP;
// without a discoverable node IP it falls back to the override.
func TestPublisher_ProbeEndpointUsesTheNodeIP(t *testing.T) {
	node := readyNode("worker-1", corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("8"),
		corev1.ResourceMemory: resource.MustParse("16Gi"),
	})
	node.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "192.168.122.12"}}

	for _, tc := range []struct {
		name, nodeName, advertisedIP, want string
	}{
		{"override steers location only", "worker-1", "172.23.6.70", "192.168.122.12:30100"},
		{"no override", "worker-1", "", "192.168.122.12:30100"},
		{"node IP unknown: fall back to the override", "", "172.23.6.70", "172.23.6.70:30100"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fb := newFakeBroker(t)
			p, err := New(Options{
				Client:        fb.buildClient(t),
				LocalClient:   newFakeKubeClient(node.DeepCopy()),
				ClusterID:     "provider-1",
				LiqoClusterID: "provider-1",
				NodeName:      tc.nodeName,
				AdvertisedIP:  tc.advertisedIP,
				ProbeUDPPort:  30100,
				Interval:      time.Hour,
			})
			if err != nil {
				t.Fatal(err)
			}
			p.publishOnce(context.Background())
			posted := fb.snapshotPosted()
			if len(posted) != 1 {
				t.Fatalf("want 1 advertisement, got %d", len(posted))
			}
			if got := posted[0].ProbeEndpoint; got != tc.want {
				t.Errorf("probe endpoint = %q, want %q", got, tc.want)
			}
		})
	}
}

// -----------------------------------------------------------------------------
// Catalog (the provider writes its own offer)
// -----------------------------------------------------------------------------

// offerWantQty fails the test unless list holds name with the quantity want.
func offerWantQty(t *testing.T, list corev1.ResourceList, name corev1.ResourceName, want string) {
	t.Helper()
	got, ok := list[name]
	if !ok {
		t.Fatalf("%s missing from %v", name, list)
	}
	if got.Cmp(resource.MustParse(want)) != 0 {
		t.Errorf("%s: want %s, got %s", name, want, got.String())
	}
}

// failingWriter is a catalog.Writer that always fails and counts its calls.
type failingWriter struct{ calls atomic.Int32 }

func (w *failingWriter) UpsertOffer(context.Context, catalog.Offer) error {
	w.calls.Add(1)
	return errors.New("redis is down")
}

func (w *failingWriter) DeleteOffer(context.Context, string, string, string) error {
	return errors.New("redis is down")
}

// catalogPublisher builds a Publisher on one 8 cpu / 16Gi node whose fake
// Broker answers resp, writing offers to w.
func catalogPublisher(t *testing.T, resp brokerapi.AdvertisementResponse, w catalog.Writer, onResult func(bool), tweaks ...func(*Options)) (*Publisher, *fakeBroker) {
	t.Helper()
	fb := newFakeBroker(t)
	fb.respond = func() (int, brokerapi.AdvertisementResponse) {
		return http.StatusOK, resp
	}
	node := readyNode("worker-1", corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("8"),
		corev1.ResourceMemory: resource.MustParse("16Gi"),
	})
	opts := Options{
		Client:          fb.buildClient(t),
		LocalClient:     newFakeKubeClient(node),
		ClusterID:       "provider-int",
		LiqoClusterID:   "liqo-provider-int",
		Interval:        time.Hour,
		Catalog:         w,
		OnPublishResult: onResult,
		ProviderName:    "Telco A",
		BookingEndpoint: "https://broker.example:8443",
	}
	for _, tweak := range tweaks {
		tweak(&opts)
	}
	p, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	return p, fb
}

func TestPublisher_WritesItsOwnOffer(t *testing.T) {
	mem := catalog.NewMemoryCatalog()
	p, _ := catalogPublisher(t, brokerapi.AdvertisementResponse{
		Accepted:   true,
		ChunkCount: 4,
		ChunkResources: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("2"),
			corev1.ResourceMemory: resource.MustParse("4Gi"),
		},
		ReservedChunks: 2,
	}, mem, nil)

	p.publishOnce(context.Background())

	got, err := mem.GetOffer(context.Background(), "provider-int", "default", catalog.ServiceTypeLiqoVirtualNode)
	if err != nil {
		t.Fatalf("GetOffer: %v", err)
	}
	if got.LiqoClusterID != "liqo-provider-int" {
		t.Errorf("LiqoClusterID = %q", got.LiqoClusterID)
	}
	// 8 cpu / 16Gi advertised minus 2 reserved chunks of 2 cpu / 4Gi each.
	offerWantQty(t, got.Available, corev1.ResourceCPU, "4")
	offerWantQty(t, got.Available, corev1.ResourceMemory, "8Gi")

	// Fields only the provider agent fills.
	if got.BookingEndpoint != "https://broker.example:8443" {
		t.Errorf("BookingEndpoint = %q", got.BookingEndpoint)
	}
	if got.Provider != "Telco A" {
		t.Errorf("Provider = %q", got.Provider)
	}
	if got.ServiceType != catalog.ServiceTypeLiqoVirtualNode {
		t.Errorf("ServiceType = %q", got.ServiceType)
	}
	// No price file, so no currency and no billing period.
	if got.Currency != "" || got.BillingPeriod != "" {
		t.Errorf("Currency/BillingPeriod = %q/%q, want both empty without prices",
			got.Currency, got.BillingPeriod)
	}
	// Free 4 of 8 cpu and 8Gi of 16Gi: exactly 50 %, which is medium.
	for _, name := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
		if got.CapacityLevels[name] != catalog.CapacityMedium {
			t.Errorf("CapacityLevels[%s] = %q, want %q",
				name, got.CapacityLevels[name], catalog.CapacityMedium)
		}
	}
}
func TestPublisher_OfferCountsExactAmountBookings(t *testing.T) {
	mem := catalog.NewMemoryCatalog()
	p, _ := catalogPublisher(t, brokerapi.AdvertisementResponse{
		Accepted: true,
		ChunkResources: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("2"),
			corev1.ResourceMemory: resource.MustParse("4Gi"),
		},
		ReservedChunks: 1, // 2 cpu / 4Gi
		ReservedResources: corev1.ResourceList{ // a region's booking of 3 cpu / 6Gi
			corev1.ResourceCPU:    resource.MustParse("3"),
			corev1.ResourceMemory: resource.MustParse("6Gi"),
		},
	}, mem, nil)

	p.publishOnce(context.Background())

	got, err := mem.GetOffer(context.Background(), "provider-int", "default", catalog.ServiceTypeLiqoVirtualNode)
	if err != nil {
		t.Fatalf("GetOffer: %v", err)
	}
	// 8 cpu / 16Gi minus one chunk and the 3 cpu / 6Gi booking.
	offerWantQty(t, got.Available, corev1.ResourceCPU, "3")
	offerWantQty(t, got.Available, corev1.ResourceMemory, "6Gi")
	// 3 of 8 cpu free: 37.5 %, medium.
	if got.CapacityLevels[corev1.ResourceCPU] != catalog.CapacityMedium {
		t.Errorf("CapacityLevels[cpu] = %q, want medium", got.CapacityLevels[corev1.ResourceCPU])
	}
}

func TestPublisher_LevelsOnlyLeavesOutTheExactAmounts(t *testing.T) {
	mem := catalog.NewMemoryCatalog()
	p, _ := catalogPublisher(t, brokerapi.AdvertisementResponse{
		Accepted: true,
		ChunkResources: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("2"),
			corev1.ResourceMemory: resource.MustParse("4Gi"),
		},
		ReservedChunks: 3,
	}, mem, nil, func(o *Options) { o.LevelsOnly = true })

	p.publishOnce(context.Background())

	got, err := mem.GetOffer(context.Background(), "provider-int", "default", catalog.ServiceTypeLiqoVirtualNode)
	if err != nil {
		t.Fatalf("GetOffer: %v", err)
	}
	if len(got.Available) != 0 {
		t.Errorf("Available = %v, want none: the offer shows only levels", got.Available)
	}
	// Free 2 of 8 cpu and 4Gi of 16Gi: 25 %, which is medium.
	for _, name := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
		if got.CapacityLevels[name] != catalog.CapacityMedium {
			t.Errorf("CapacityLevels[%s] = %q, want %q", name, got.CapacityLevels[name], catalog.CapacityMedium)
		}
	}
}

func TestPublisher_OfferTermsAndTheAdvertiseSwitch(t *testing.T) {
	dir := t.TempDir()
	priceFile := filepath.Join(dir, "prices.yaml")
	offerFile := filepath.Join(dir, "offer.yaml")
	if err := os.WriteFile(priceFile, []byte(`{"cpu":"0.03"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	write := func(body string) {
		if err := os.WriteFile(offerFile, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mem := catalog.NewMemoryCatalog()
	p, _ := catalogPublisher(t, brokerapi.AdvertisementResponse{Accepted: true}, mem, nil,
		func(o *Options) { o.PriceFile = priceFile; o.OfferFile = offerFile })
	ctx := context.Background()

	// Switched off: nothing is written.
	write("advertise: false\ncurrency: USD\n")
	p.publishOnce(ctx)
	if _, err := mem.GetOffer(ctx, "provider-int", "default", catalog.ServiceTypeLiqoVirtualNode); err == nil {
		t.Fatal("an offer was written with the Advertise switch off")
	}

	// On: written with its terms.
	write("advertise: true\ncurrency: USD\nsla: gold\nexpectedLatencyMs: 4\nvaliditySeconds: 7200\n")
	p.publishOnce(ctx)
	got, err := mem.GetOffer(ctx, "provider-int", "default", catalog.ServiceTypeLiqoVirtualNode)
	if err != nil {
		t.Fatalf("GetOffer: %v", err)
	}
	if got.Currency != "USD" || got.SLA != "gold" || got.ValiditySeconds != 7200 ||
		got.ExpectedLatencyMs == nil || *got.ExpectedLatencyMs != 4 {
		t.Errorf("offer terms = %s %s %d %v; want USD gold 7200 4", got.Currency, got.SLA, got.ValiditySeconds, got.ExpectedLatencyMs)
	}
}

func TestPublisher_RegionIDIsTheOfferSiteID(t *testing.T) {
	mem := catalog.NewMemoryCatalog()
	p, _ := catalogPublisher(t, brokerapi.AdvertisementResponse{Accepted: true}, mem, nil,
		func(o *Options) { o.RegionID = "piemonte" })

	p.publishOnce(context.Background())

	if _, err := mem.GetOffer(context.Background(), "provider-int", "piemonte", catalog.ServiceTypeLiqoVirtualNode); err != nil {
		t.Fatalf("GetOffer under the region ID: %v", err)
	}
	if _, err := mem.GetOffer(context.Background(), "provider-int", "default", catalog.ServiceTypeLiqoVirtualNode); err == nil {
		t.Error("an offer was also written under the default site ID")
	}
}

func TestPublisher_PricesCarryCurrencyAndBillingPeriod(t *testing.T) {
	priceFile := filepath.Join(t.TempDir(), "prices.json")
	if err := os.WriteFile(priceFile, []byte(`{"cpu":"0.03"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	mem := catalog.NewMemoryCatalog()
	p, _ := catalogPublisher(t, brokerapi.AdvertisementResponse{Accepted: true}, mem, nil,
		func(o *Options) { o.PriceFile = priceFile })

	p.publishOnce(context.Background())

	got, err := mem.GetOffer(context.Background(), "provider-int", "default", catalog.ServiceTypeLiqoVirtualNode)
	if err != nil {
		t.Fatalf("GetOffer: %v", err)
	}
	if len(got.UnitPrices) == 0 {
		t.Fatal("UnitPrices empty: the price file was not read")
	}
	if got.Currency != "EUR" || got.BillingPeriod != catalog.BillingPeriodHour {
		t.Errorf("Currency/BillingPeriod = %q/%q, want EUR/hour",
			got.Currency, got.BillingPeriod)
	}
}
func TestPublisher_FailingCatalogDoesNotStopTheLoop(t *testing.T) {
	w := &failingWriter{}
	var seen []bool
	p, fb := catalogPublisher(t,
		brokerapi.AdvertisementResponse{Accepted: true, ChunkCount: 4},
		w, func(ok bool) { seen = append(seen, ok) })

	p.publishOnce(context.Background())
	p.publishOnce(context.Background())

	if got := w.calls.Load(); got != 2 {
		t.Errorf("catalog writes = %d, want 2 (one per advertisement)", got)
	}
	if got := len(fb.snapshotPosted()); got != 2 {
		t.Errorf("advertisements = %d, want 2", got)
	}
	if len(seen) != 2 || !seen[0] || !seen[1] {
		t.Errorf("results = %v, want [true true]: a failed catalog write must not fail the advertisement", seen)
	}
}

func TestPublisher_DoesNotPublishARejectedAdvertisement(t *testing.T) {
	mem := catalog.NewMemoryCatalog()
	p, fb := catalogPublisher(t, brokerapi.AdvertisementResponse{Accepted: false}, mem, nil)

	p.publishOnce(context.Background())

	if got := len(fb.snapshotPosted()); got != 1 {
		t.Fatalf("advertisements = %d, want 1", got)
	}
	all, err := mem.ListOffers(context.Background())
	if err != nil {
		t.Fatalf("ListOffers: %v", err)
	}
	if len(all) != 0 {
		t.Errorf("offers = %d, want 0 (the Broker did not accept the advertisement)", len(all))
	}
}

// flakyWriter wraps a catalog.Writer and fails every upsert while fail is set.
type flakyWriter struct {
	catalog.Writer
	fail atomic.Bool
}

func (w *flakyWriter) UpsertOffer(ctx context.Context, o catalog.Offer) error {
	if w.fail.Load() {
		return errors.New("redis is down")
	}
	return w.Writer.UpsertOffer(ctx, o)
}

// reservedResp is a Broker answer with 2 reserved chunks of 2 cpu / 4Gi each.
func reservedResp() brokerapi.AdvertisementResponse {
	return brokerapi.AdvertisementResponse{
		Accepted:   true,
		ChunkCount: 4,
		ChunkResources: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("2"),
			corev1.ResourceMemory: resource.MustParse("4Gi"),
		},
		ReservedChunks: 2,
	}
}

func TestPublisher_RewritesTheOfferWhenReservedChanges(t *testing.T) {
	mem := catalog.NewMemoryCatalog()
	p, _ := catalogPublisher(t, reservedResp(), mem, nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go p.Run(ctx)

	waitCPU := func(want string) {
		t.Helper()
		var last corev1.ResourceList
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if got, err := mem.GetOffer(ctx, "provider-int", "default", catalog.ServiceTypeLiqoVirtualNode); err == nil {
				last = got.Available
				if q := last[corev1.ResourceCPU]; q.Cmp(resource.MustParse(want)) == 0 {
					return
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("offer never reached %s cpu, last seen %v", want, last)
	}

	// First offer: 8 cpu minus 2 reserved chunks of 2 cpu.
	waitCPU("4")
	// The interval is an hour, so only the reserved-chunks hook can change the offer.
	p.NotifyReserved(3)
	waitCPU("2")
}

func TestPublisher_RewriteIsRetriedAfterAFailedWrite(t *testing.T) {
	mem := catalog.NewMemoryCatalog()
	w := &flakyWriter{Writer: mem}
	p, _ := catalogPublisher(t, reservedResp(), w, nil)
	ctx := context.Background()

	wantCPU := func(want string) {
		t.Helper()
		got, err := mem.GetOffer(ctx, "provider-int", "default", catalog.ServiceTypeLiqoVirtualNode)
		if err != nil {
			t.Fatalf("GetOffer: %v", err)
		}
		offerWantQty(t, got.Available, corev1.ResourceCPU, want)
	}

	p.publishOnce(ctx)
	wantCPU("4")

	w.fail.Store(true)
	p.NotifyReserved(3)
	p.rewriteOffer(ctx)
	wantCPU("4") // the write failed, the old offer stays

	w.fail.Store(false)
	p.rewriteOffer(ctx) // the next poll would do the same
	wantCPU("2")
}

func TestPublisher_NotifyReservedWakesRunOnlyWhenTheOfferIsStale(t *testing.T) {
	mem := catalog.NewMemoryCatalog()
	p, _ := catalogPublisher(t, reservedResp(), mem, nil)
	ctx := context.Background()

	p.NotifyReserved(3)
	if n := len(p.reservedCh); n != 0 {
		t.Fatalf("wake-ups = %d before the first offer, want 0", n)
	}

	p.publishOnce(ctx) // offer written with 2 reserved chunks
	p.NotifyReserved(2)
	if n := len(p.reservedCh); n != 0 {
		t.Fatalf("wake-ups = %d for the value already in the offer, want 0", n)
	}

	p.NotifyReserved(3)
	p.NotifyReserved(1) // coalesces with the pending wake-up, latest value wins
	if n := len(p.reservedCh); n != 1 {
		t.Fatalf("wake-ups = %d, want 1", n)
	}
	p.rewriteOffer(ctx)

	got, err := mem.GetOffer(ctx, "provider-int", "default", catalog.ServiceTypeLiqoVirtualNode)
	if err != nil {
		t.Fatalf("GetOffer: %v", err)
	}
	// 8 cpu minus 1 reserved chunk of 2 cpu.
	offerWantQty(t, got.Available, corev1.ResourceCPU, "6")
}

func TestPublisher_NoCatalogMeansNoRewrite(t *testing.T) {
	p, _ := catalogPublisher(t, reservedResp(), nil, nil)
	ctx := context.Background()

	p.publishOnce(ctx)
	p.NotifyReserved(3)
	p.rewriteOffer(ctx)
	if n := len(p.reservedCh); n != 0 {
		t.Errorf("wake-ups = %d without a catalog, want 0", n)
	}
}
