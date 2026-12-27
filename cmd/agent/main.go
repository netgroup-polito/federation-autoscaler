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

// Command agent is the federation-autoscaler Agent running on every consumer
// and provider cluster. Unlike the Broker and the gRPC server it does not own
// any CRDs on its local cluster: it is a pure HTTP client that polls the
// Broker every --poll-interval (default 5 s) and, when --role=consumer, also
// exposes a loopback-only REST server that the co-located gRPC server calls
// to request scale-ups / scale-downs.
//
// See docs/design.md §4.3 (Consumer Agent) and §4.4 (Provider Agent).
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	_ "k8s.io/client-go/plugin/pkg/client/auth"

	"github.com/redis/go-redis/v9"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	autoscalingv1alpha1 "github.com/netgroup-polito/federation-autoscaler/api/autoscaling/v1alpha1"
	"github.com/netgroup-polito/federation-autoscaler/internal/agent/brokers"
	agentclient "github.com/netgroup-polito/federation-autoscaler/internal/agent/client"
	"github.com/netgroup-polito/federation-autoscaler/internal/agent/consumer"
	"github.com/netgroup-polito/federation-autoscaler/internal/agent/consumer/heartbeat"
	"github.com/netgroup-polito/federation-autoscaler/internal/agent/health"
	"github.com/netgroup-polito/federation-autoscaler/internal/agent/ollama"
	"github.com/netgroup-polito/federation-autoscaler/internal/agent/poller"
	"github.com/netgroup-polito/federation-autoscaler/internal/agent/provider"
	"github.com/netgroup-polito/federation-autoscaler/internal/agent/provider/advertise"
	"github.com/netgroup-polito/federation-autoscaler/internal/catalog"
)

const (
	roleConsumer = "consumer"
	roleProvider = "provider"

	// defaultNamespace is where the consumer agent creates its
	// VirtualNodeState CRs, Liqo ResourceSlices, and kubeconfig Secrets
	// when neither --namespace nor POD_NAMESPACE is set. It matches the
	// namespace the agent itself is deployed into so all
	// federation-autoscaler resources live together; in-cluster the
	// downward-API POD_NAMESPACE env overrides it (see config/agent).
	defaultNamespace = "federation-autoscaler-system"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	// VirtualNodeState is read by the consumer Reconcile handler
	// (step 9e) and produced by the gRPC server's reconciler (step 11).
	// Registering it on the agent's scheme lets the local-cluster
	// client list / get the CRs without resorting to unstructured.
	utilruntime.Must(autoscalingv1alpha1.AddToScheme(scheme))
}

// nolint:gocyclo
func main() {
	var (
		role                  string
		clusterID             string
		liqoClusterID         string
		externalLiqoPeer      string
		brokerURL             string
		clientCertPath        string
		clientKeyPath         string
		brokerCAPath          string
		pollInterval          time.Duration
		heartbeatInterval     time.Duration
		advertisementInterval time.Duration
		localAPIAddr          string
		consoleAddr           string
		healthProbeAddr       string
		namespace             string
		priceFile             string
		capacityFile          string
		renewableFile         string
		advertisedIP          string
		mockEcoURL            string
		ecoCacheTTL           time.Duration
		mockGeoURL            string
		networkNode           string
		probeUDPPort          int
		ollamaURL             string
		ollamaModel           string
		ollamaTimeout         time.Duration
		llmAPI                string
		aiJob                 string
		brainMode             string
		catalogAddr           string
		bookingEndpoints      string
		providerName          string
		regionID              string
		offerCapacity         string
		offerFile             string
	)

	flag.StringVar(&role, "role", "",
		"Agent role; must be one of: consumer, provider.")
	flag.StringVar(&clusterID, "cluster-id", "",
		"Broker-facing identifier of this cluster (must match the CN of --client-cert).")
	flag.StringVar(&liqoClusterID, "liqo-cluster-id", "",
		"Liqo cluster identifier of this cluster (from `liqoctl status`).")
	flag.StringVar(&externalLiqoPeer, "external-liqo-peer", os.Getenv("EXTERNAL_LIQO_PEER"),
		"Provider Liqo ID of an existing operator-managed peering (consumer only).")
	flag.StringVar(&brokerURL, "broker-url", "",
		"HTTPS URL of the Broker (e.g. https://broker.example.com:8443).")
	flag.StringVar(&clientCertPath, "client-cert", "",
		"Path to the agent's mTLS client certificate (PEM).")
	flag.StringVar(&clientKeyPath, "client-key", "",
		"Path to the agent's mTLS client key (PEM).")
	flag.StringVar(&brokerCAPath, "broker-ca", "",
		"Path to the CA bundle that signs the Broker's server certificate (PEM).")
	flag.DurationVar(&pollInterval, "poll-interval", poller.DefaultInterval,
		"Interval between GET /api/v1/instructions polls against the Broker. "+
			"This is the dominant latency knob: a work order waits on average "+
			"half this long before the agent picks it up, and a cold scale-up "+
			"pays that twice (provider hop, then consumer hop).")
	flag.DurationVar(&heartbeatInterval, "heartbeat-interval", heartbeat.DefaultInterval,
		"(consumer role only) Interval between POST /api/v1/heartbeat calls. Also "+
			"the propagation delay for a ConsumerPolicy change, and the agent's "+
			"readiness window is sized at 2x this value.")
	flag.DurationVar(&advertisementInterval, "advertisement-interval", advertise.DefaultInterval,
		"(provider role only) Interval between POST /api/v1/advertisements calls. "+
			"The readiness window is sized at 3x this value. Do NOT raise it above "+
			"30s without also raising the Broker's advertisement-staleness threshold "+
			"(90s, a separate compile-time constant) or providers will flip "+
			"unavailable between publishes.")
	flag.StringVar(&localAPIAddr, "local-api-bind-address", "127.0.0.1:9090",
		"(consumer role only) Address the loopback REST API binds to; consumed by the local gRPC server.")
	flag.StringVar(&consoleAddr, "console-bind-address", "",
		"Address the role-specific config console (a plain-HTTP, UNAUTHENTICATED web UI "+
			"for setting policy/region/workload on a consumer, or prices/region/capacity on a "+
			"provider) binds to, e.g. :9095. Empty ⇒ console disabled. Exposing it on a NodePort "+
			"lets anyone with node network reach mutate cluster state — demo use only.")
	flag.StringVar(&healthProbeAddr, "health-probe-bind-address", ":8081",
		"Address the health/readiness probe endpoint binds to.")
	flag.StringVar(&namespace, "namespace", envOrDefault("POD_NAMESPACE", defaultNamespace),
		"(consumer role only) Namespace where the agent creates VirtualNodeState, "+
			"Liqo ResourceSlice, and kubeconfig Secret resources. Defaults to "+
			"$POD_NAMESPACE (downward API) or "+defaultNamespace+".")
	flag.StringVar(&priceFile, "price-file", "",
		"(provider role only) Path to a YAML/JSON file of per-resource unit prices "+
			"(e.g. {\"cpu\":\"0.03\",\"memory\":\"4Mi\"}). Re-read every advertisement "+
			"cycle so prices can change without a restart. Empty ⇒ advertise no price.")
	flag.StringVar(&capacityFile, "capacity-file", "",
		"(provider role only) Path to a YAML/JSON file of per-resource advertised-"+
			"capacity percentages (e.g. {\"cpu\":100,\"memory\":50}). A value in (0,100) "+
			"advertises that fraction of the resource's allocatable; 100, >100, ≤0, or "+
			"unset advertise the full allocatable. Re-read every advertisement cycle so "+
			"the cap can change without a restart. Empty ⇒ advertise full allocatable.")
	flag.StringVar(&renewableFile, "renewable-file", "",
		"(provider role only) Path to a YAML/JSON file with this cluster's self-"+
			"declared renewable-energy flag (e.g. {\"renewable\":true}). Re-read every "+
			"cycle so it can toggle without a restart. The standard composite default "+
			"policy gives renewable providers a placement bonus. Empty/false ⇒ no bonus.")
	flag.StringVar(&advertisedIP, "advertised-ip", "",
		"Optional IP override for automatic location discovery (the demo/steering "+
			"lever). When set, this IP is geolocated instead of the agent's own node "+
			"IP. Empty ⇒ discover the node IP from v1.Node (ExternalIP, then "+
			"InternalIP) using the NODE_NAME env.")
	flag.StringVar(&mockEcoURL, "mock-eco-url", "",
		"(provider role only) Base URL of the carbon-intensity service, e.g. "+
			"http://mock-eco:8081. Keyed by the discovered region code. Empty ⇒ "+
			"advertise no carbon intensity.")
	flag.DurationVar(&ecoCacheTTL, "eco-cache-ttl", time.Hour,
		"(provider role only) How long a region's carbon intensity/forecast is "+
			"cached before re-fetching from --mock-eco-url. Production carbon data "+
			"changes at most hourly, hence the 1h default; comparative-eco test runs "+
			"lower this to match their carbonRefreshInterval so providers actually "+
			"observe the periodic mock-eco re-randomization within a phase.")
	flag.StringVar(&networkNode, "network-node", "",
		"Consumer only (M3): the network node this consumer is attached to (e.g. its access node), "+
			"sent with every booking. A region orchestrator with a latency table reads the latency "+
			"to each site from it. Empty: not sent.")
	flag.StringVar(&mockGeoURL, "mock-geo-url", "",
		"Base URL of the geo-IP service, e.g. http://mock-geo:8080. Used by both "+
			"roles to resolve this cluster's node IP to a region + coordinates. "+
			"Empty ⇒ advertise no location (the eco/latency strategies then have no "+
			"effect for this cluster).")
	flag.IntVar(&probeUDPPort, "probe-udp-port", 0,
		"(provider role only) The always-on UDP NodePort the udpecho responder is "+
			"exposed on; the provider advertises <nodeIP>:<port> as its measured-"+
			"latency probe endpoint. Must match the agent-probe Service's nodePort. "+
			"0 ⇒ advertise no probe endpoint (latency falls back to distance).")
	flag.StringVar(&ollamaURL, "ollama-url", "",
		"Base URL of the local AI server, e.g. http://localhost:11434. Consumer: with a "+
			"ConsumerChoice policy, provider selection is delegated to the LLM. Provider: the "+
			"console's offer panel reads an offer written in plain words into the settings. "+
			"Empty ⇒ fixed patterns and deterministic strategies only.")
	flag.StringVar(&ollamaModel, "ollama-model", "phi4-mini:3.8b",
		"Model name of the local AI (consumer and provider). "+
			"Ignored when --ollama-url is empty.")
	flag.DurationVar(&ollamaTimeout, "ollama-timeout", 120*time.Second,
		"(consumer role only) Upper bound on one ConsumerChoice LLM call. A call that "+
			"exceeds it falls back to the deterministic strategy; a small model on CPU "+
			"needs tens of seconds. Ignored when --ollama-url is empty.")
	flag.StringVar(&llmAPI, "llm-api", ollama.APIOpenAI,
		"Which API the AI server speaks: \"openai\" (OpenAI-style "+
			"/v1/chat/completions, served by Ollama, vLLM and KubeAI, the default) or \"ollama\" "+
			"(Ollama's own /api/generate). With \"openai\", --ollama-url may be a "+
			"base ending in /v1. Ignored when --ollama-url is empty.")
	flag.StringVar(&aiJob, "ai-job", ollama.JobFields,
		"What the AI does for a plain-language request: \"fields\" "+
			"(the model only turns the text into fields such as place, exclusions and "+
			"preference, and the agent filters and ranks the providers in code; a smaller "+
			"model is enough; the default), \"rank\" (the model ranks the providers itself) or "+
			"\"trained\" (--ollama-model is one fine-tuned for this project: on a consumer it reads "+
			"the request and chooses among the offers, on a provider it also keeps what fits no "+
			"field of an offer). On a provider only \"trained\" makes a difference.")
	flag.StringVar(&brainMode, "brain", consumer.BrainCentral,
		"(consumer role only) Who makes the placement decision: \"central\" asks the "+
			"Broker (default); \"local\" decides on this consumer from the catalog. "+
			"Booking goes through the Broker in both modes. \"local\" needs --catalog-addr.")
	flag.StringVar(&bookingEndpoints, "booking-endpoints", "",
		"Consumer only (M3): where a provider takes bookings when it is not the broker at "+
			"--broker-url, as \"provider=https://host:port,...\" (e.g. a region orchestrator). The "+
			"agent then also heartbeats and polls that broker. Empty: every booking goes to --broker-url.")
	flag.StringVar(&catalogAddr, "catalog-addr", "",
		"host:port of the Redis catalog. Consumer role: the local brain reads "+
			"provider offers from it (read-only); required with --brain=local, "+
			"ignored otherwise. Provider role: the agent writes its own offer to "+
			"it after every accepted advertisement; empty means no offer is written.")
	flag.StringVar(&providerName, "provider-name", "",
		"Provider role only: the provider's name (the company), written in its "+
			"catalog offer. Required with --catalog-addr.")
	flag.StringVar(&offerCapacity, "offer-capacity", offerCapacityExact,
		"Provider role only: what the catalog offer says about capacity. \"exact\" (default): the "+
			"free amounts and the capacity levels; \"levels\": only the levels (high / medium / low per "+
			"resource), as a region in the regional model publishes, its orchestrator checking the "+
			"exact amount at booking time. Any other value means \"exact\".")
	flag.StringVar(&offerFile, "offer-file", "",
		"Provider role only: the offer's terms (YAML, ConfigMap agent-offer): the Advertise switch, "+
			"currency, SLA, expected latency and guaranteed booking time, written by the console. "+
			"Empty or missing: the offer is written, in EUR, with none of those terms.")
	flag.StringVar(&regionID, "region-id", "default",
		"Provider role only: the region this provider offers capacity in, written "+
			"as the site ID of its catalog offer. Keep it the same across restarts.")

	opts := zap.Options{Development: true}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	if err := validateFlags(role, clusterID, liqoClusterID, brokerURL,
		clientCertPath, clientKeyPath, brokerCAPath); err != nil {
		setupLog.Error(err, "invalid configuration")
		os.Exit(1)
	}
	if err := validateProviderFlags(role, catalogAddr, providerName); err != nil {
		setupLog.Error(err, "invalid configuration")
		os.Exit(1)
	}

	// The node this pod runs on, injected via the NODE_NAME downward-API env
	// (spec.nodeName). Its IP is auto-discovered and geolocated for the eco/
	// latency placement strategies; --advertised-ip overrides it.
	nodeName := os.Getenv("NODE_NAME")

	setupLog.Info("starting agent",
		"role", role,
		"clusterID", clusterID,
		"liqoClusterID", liqoClusterID,
		"brokerURL", brokerURL,
		"pollInterval", pollInterval,
		"heartbeatInterval", heartbeatInterval,
		"advertisementInterval", advertisementInterval,
		"nodeName", nodeName,
		"advertisedIP", advertisedIP)

	// Local-cluster client is used by the poll loop and the local REST API to
	// interact with the Kubernetes API of this cluster (create ResourceSlices
	// / NamespaceOffloading on consumers, run liqoctl / read node info on
	// providers). It is deliberately NOT a controller-runtime Manager: the
	// agent reconciles no CRDs locally. Steps 8 and 9 wire role-specific
	// usage on top.
	cfg := ctrl.GetConfigOrDie()
	localClient, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		setupLog.Error(err, "unable to build local-cluster client")
		os.Exit(1)
	}

	// Broker HTTP client (mTLS).
	brokerClient, err := agentclient.New(agentclient.Options{
		BrokerURL: brokerURL,
		TLS: agentclient.TLSConfig{
			CertFile:     clientCertPath,
			KeyFile:      clientKeyPath,
			BrokerCAFile: brokerCAPath,
		},
		Logger: ctrl.Log.WithName("broker-client"),
	})
	if err != nil {
		setupLog.Error(err, "unable to build broker client")
		os.Exit(1)
	}

	// Liveness/readiness probe. /readyz flips green on the first successful
	// broker contact and red once contact goes stale.
	//
	// The gate is refreshed by ANY successful contact, and the SLOWEST one
	// differs by role: a consumer heartbeats every 15 s, a provider
	// advertises every 30 s. The 30 s default therefore leaves a provider
	// zero margin — a single slow advertisement trips it — so size the
	// window off the role's own cadence. The consumer keeps the historical
	// 30 s (2 beats); the provider gets 3 publishes of slack.
	// Derived from the CONFIGURED cadence, not the package defaults: the
	// intervals are now flags, and a window sized off a constant the operator
	// just overrode would either flap (cadence raised) or lose its slack
	// (cadence lowered).
	staleAfter := 2 * heartbeatInterval // consumer: 2 beats
	if role == roleProvider {
		staleAfter = 3 * advertisementInterval // provider: 3 publishes
	}
	probe := health.New(health.Options{PollStaleAfter: staleAfter})

	// Handler registry. Step 8 (provider role) and step 9 (consumer role)
	// populate it with the role-specific ProviderInstruction /
	// ReservationInstruction handlers respectively. For now the registry
	// is empty: the agent runs the full poll loop end-to-end (so the
	// broker sees a live caller and /readyz flips green), and any
	// instruction the broker queues is reported back as Failed with
	// "no handler for kind X" — operators see the misconfiguration
	// immediately.
	registry := poller.NewRegistry()

	// A consumer may talk to several brokers (M3: a region orchestrator per
	// region it books at): the pool holds them, saved across restarts.
	var (
		pool    *brokers.Pool
		sources func() []*agentclient.Client
	)
	if role == roleConsumer {
		pool, err = brokers.New(context.Background(), brokers.Options{
			HomeURL: brokerURL,
			Home:    brokerClient,
			NewClient: func(url string) (*agentclient.Client, error) {
				return agentclient.New(agentclient.Options{
					BrokerURL: url,
					TLS: agentclient.TLSConfig{
						CertFile:     clientCertPath,
						KeyFile:      clientKeyPath,
						BrokerCAFile: brokerCAPath,
					},
					Logger: ctrl.Log.WithName("broker-client"),
				})
			},
			Store:  &brokers.ConfigMapStore{Client: localClient, Namespace: namespace},
			Logger: ctrl.Log.WithName("brokers"),
		})
		if err != nil {
			setupLog.Error(err, "unable to build the broker pool")
			os.Exit(1)
		}
		endpoints, err := parseBookingEndpoints(bookingEndpoints)
		if err != nil {
			setupLog.Error(err, "invalid --booking-endpoints")
			os.Exit(1)
		}
		for providerID, url := range endpoints {
			pool.SetBookingEndpoint(providerID, url)
		}
		sources = pool.Clients
	}

	pollerInstance, err := poller.New(poller.Options{
		Client:   brokerClient,
		Sources:  sources,
		Registry: registry,
		Interval: pollInterval,
		Logger:   ctrl.Log.WithName("poller"),
		// Handlers run synchronously on the poll goroutine, so a slow one
		// (liqoctl peer: 40-90 s, 10 m ceiling) starves OnPollResult.
		// OnHandlerActive tells the probe the loop is working, not stalled.
		OnPollResult:    probe.RecordPoll,
		OnHandlerActive: probe.RecordHandlerActive,
	})
	if err != nil {
		setupLog.Error(err, "unable to build poller")
		os.Exit(1)
	}

	ctx := ctrl.SetupSignalHandler()

	go func() {
		if err := probe.Serve(ctx, healthProbeAddr, ctrl.Log.WithName("health")); err != nil {
			setupLog.Error(err, "health probe server failed")
		}
	}()

	switch role {
	case roleConsumer:
		if err := consumer.Run(ctx, consumer.Options{
			Client:            brokerClient,
			Brokers:           pool,
			Registry:          registry,
			LocalClient:       localClient,
			ClusterID:         clusterID,
			LiqoClusterID:     liqoClusterID,
			ExternalLiqoPeer:  externalLiqoPeer,
			LocalAPIAddr:      localAPIAddr,
			HeartbeatInterval: heartbeatInterval,
			ConsoleAddr:       consoleAddr,
			OllamaURL:         ollamaURL,
			OllamaModel:       ollamaModel,
			OllamaTimeout:     ollamaTimeout,
			LLMAPI:            llmAPI,
			AIJob:             aiJob,
			Namespace:         namespace,
			NodeName:          nodeName,
			AdvertisedIP:      advertisedIP,
			MockGeoURL:        mockGeoURL,
			NetworkNode:       networkNode,
			Logger:            ctrl.Log.WithName("consumer"),
			Probe:             probe,
			BrainMode:         brainMode,
			Catalog:           catalogReader(brainMode, catalogAddr),
		}); err != nil {
			setupLog.Error(err, "failed to bootstrap consumer role")
			os.Exit(1)
		}
	case roleProvider:
		if err := provider.Run(ctx, provider.Options{
			Client:                brokerClient,
			Registry:              registry,
			LocalClient:           localClient,
			ClusterID:             clusterID,
			LiqoClusterID:         liqoClusterID,
			PriceFile:             priceFile,
			CapacityFile:          capacityFile,
			RenewableFile:         renewableFile,
			NodeName:              nodeName,
			AdvertisedIP:          advertisedIP,
			MockEcoURL:            mockEcoURL,
			EcoCacheTTL:           ecoCacheTTL,
			MockGeoURL:            mockGeoURL,
			ProbeUDPPort:          probeUDPPort,
			AdvertisementInterval: advertisementInterval,
			ConsoleAddr:           consoleAddr,
			Logger:                ctrl.Log.WithName("provider"),
			Probe:                 probe,
			Catalog:               catalogWriter(catalogAddr),
			ProviderName:          providerName,
			RegionID:              regionID,
			BookingEndpoint:       brokerURL,
			OfferLevelsOnly:       offerLevelsOnly(offerCapacity),
			OfferFile:             offerFile,
			AI:                    providerAI(ollamaURL, ollamaModel, llmAPI, aiJob, ollamaTimeout),
		}); err != nil {
			setupLog.Error(err, "failed to bootstrap provider role")
			os.Exit(1)
		}
	}

	pollerInstance.Run(ctx)
	setupLog.Info("shutdown signal received, exiting")
}

// envOrDefault returns the value of environment variable key, or def
// when key is unset or empty. Used so --namespace can default to the
// downward-API POD_NAMESPACE in-cluster while still working for a bare
// `go run` outside a pod.
func envOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// validateFlags rejects invalid or incomplete CLI configuration up front so
// the agent fails fast at start-up instead of mid-poll.
func validateFlags(role, clusterID, liqoClusterID, brokerURL,
	clientCertPath, clientKeyPath, brokerCAPath string) error {
	if role != roleConsumer && role != roleProvider {
		return fmt.Errorf("--role must be %q or %q, got %q",
			roleConsumer, roleProvider, role)
	}
	if clusterID == "" {
		return fmt.Errorf("--cluster-id is required")
	}
	if liqoClusterID == "" {
		return fmt.Errorf("--liqo-cluster-id is required")
	}
	if brokerURL == "" {
		return fmt.Errorf("--broker-url is required")
	}
	if clientCertPath == "" || clientKeyPath == "" || brokerCAPath == "" {
		return fmt.Errorf("--client-cert, --client-key and --broker-ca are all required (mTLS is mandatory)")
	}
	return nil
}

// validateProviderFlags checks the provider-only flags. A provider that
// writes its offer to the catalog must name itself: the catalog rejects an
// offer without a provider name, and the agent would only log the failure.
func validateProviderFlags(role, catalogAddr, providerName string) error {
	if role == roleProvider && catalogAddr != "" && strings.TrimSpace(providerName) == "" {
		return fmt.Errorf("--provider-name is required with --catalog-addr")
	}
	return nil
}

// catalogReader returns the Redis catalog the local brain reads offers from,
// or nil in central mode or without an address (consumer.Run then refuses
// --brain=local with a clear error). Short timeouts keep a slow or unreachable
// Redis from stalling the Cluster Autoscaler's node-group reads: the brain
// fails fast and the next read retries.
func catalogReader(brainMode, addr string) catalog.Reader {
	if brainMode != consumer.BrainLocal || addr == "" {
		return nil
	}
	return catalog.NewRedisCatalog(redis.NewClient(&redis.Options{
		Addr:         addr,
		DialTimeout:  2 * time.Second,
		ReadTimeout:  2 * time.Second,
		WriteTimeout: 2 * time.Second,
	}))
}

// catalogWriter returns the Redis catalog this provider writes its own offer
// to, or nil without an address (the provider then writes no offer). Same
// short timeouts as catalogReader: an unreachable Redis must not hold up the
// advertisement loop, which is also the provider's heartbeat.
func catalogWriter(addr string) catalog.Writer {
	if addr == "" {
		return nil
	}
	return catalog.NewRedisCatalog(redis.NewClient(&redis.Options{
		Addr:         addr,
		DialTimeout:  2 * time.Second,
		ReadTimeout:  2 * time.Second,
		WriteTimeout: 2 * time.Second,
	}))
}

// Values of --offer-capacity.
const (
	offerCapacityExact  = "exact"
	offerCapacityLevels = "levels"
)

// offerLevelsOnly reports whether --offer-capacity asks for levels only. Any
// other value, an unset agent-config key included, keeps the exact amounts.
func offerLevelsOnly(v string) bool {
	return strings.TrimSpace(v) == offerCapacityLevels
}

// parseBookingEndpoints reads "provider=https://host:port,..." into a map.
func parseBookingEndpoints(raw string) (map[string]string, error) {
	out := map[string]string{}
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		providerID, url, ok := strings.Cut(item, "=")
		providerID, url = strings.TrimSpace(providerID), strings.TrimSpace(url)
		if !ok || providerID == "" || !strings.HasPrefix(url, "https://") {
			return nil, fmt.Errorf("want provider=https://host:port, got %q", item)
		}
		out[providerID] = url
	}
	return out, nil
}

// providerAI builds the provider console's AI client (the offer written in
// plain words), or nil without --ollama-url.
func providerAI(url, model, api, job string, timeout time.Duration) *ollama.Client {
	if url == "" {
		return nil
	}
	return ollama.NewWithOptions(url, model, ollama.Options{API: api, Timeout: timeout, Trained: job == ollama.JobTrained})
}
