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

// Package consumer implements the consumer-role behaviour of the agent
// (docs/design.md §4.3): a 15 s heartbeat poster, a loopback REST
// server consumed by the co-located gRPC server, and the four
// instruction handlers — Peer, Unpeer, Cleanup, Reconcile — the
// Broker queues against this consumer via GET /api/v1/instructions.
//
// Run is the package's only entry point: it registers the handlers on
// the shared poller.Registry, spawns the heartbeat loop and the
// loopback REST server, then returns. cmd/agent/main.go blocks on the
// shared poller's Run; the goroutines this package owns live alongside
// that loop until ctx is cancelled.
package consumer

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	autoscalingv1alpha1 "github.com/netgroup-polito/federation-autoscaler/api/autoscaling/v1alpha1"
	"github.com/netgroup-polito/federation-autoscaler/internal/agent/brokers"
	agentclient "github.com/netgroup-polito/federation-autoscaler/internal/agent/client"
	"github.com/netgroup-polito/federation-autoscaler/internal/agent/console"
	"github.com/netgroup-polito/federation-autoscaler/internal/agent/consumer/brain"
	"github.com/netgroup-polito/federation-autoscaler/internal/agent/consumer/heartbeat"
	"github.com/netgroup-polito/federation-autoscaler/internal/agent/consumer/instructions"
	"github.com/netgroup-polito/federation-autoscaler/internal/agent/consumer/latency"
	"github.com/netgroup-polito/federation-autoscaler/internal/agent/consumer/localapi"
	"github.com/netgroup-polito/federation-autoscaler/internal/agent/health"
	"github.com/netgroup-polito/federation-autoscaler/internal/agent/ollama"
	"github.com/netgroup-polito/federation-autoscaler/internal/agent/poller"
	"github.com/netgroup-polito/federation-autoscaler/internal/catalog"
)

// Options bundles the construction-time settings of the consumer role.
// Every field is required — Run validates the lot and returns a wrapped
// error rather than spawning a half-initialised goroutine.
type Options struct {
	// Client is the Broker HTTP client built in cmd/agent/main.go from
	// the agent's mTLS keypair (step 7a/7b).
	Client *agentclient.Client

	// Brokers is every broker this consumer talks to (home + region
	// orchestrators, M3). Nil: a pool of Client alone.
	Brokers *brokers.Pool

	// Registry is the shared poller registry created in main.go. The
	// consumer populates it with the Peer / Unpeer / Cleanup /
	// Reconcile handlers (substeps 9d / 9e).
	Registry *poller.Registry

	// LocalClient is the controller-runtime client for the local
	// cluster's API server. Used by the Peer / Unpeer handlers
	// (substep 9d) to write the Liqo ResourceSlice + VirtualNodeState CRs
	// (the NamespaceOffloading singleton is operator-stamped, never managed
	// here), and by the local-API server (substep 9c) to read
	// VirtualNodeState CRs.
	LocalClient client.Client

	// ClusterID is the agent's broker-facing identifier and MUST equal
	// the CN of the mTLS client certificate (docs/design.md §10.3).
	ClusterID string

	// LiqoClusterID is the Liqo-side identifier passed to liqoctl peer
	// when the consumer joins a provider.
	LiqoClusterID string

	// LiqoctlPath overrides the path to the liqoctl binary the
	// Peer / Unpeer handlers shell out to. Empty falls back to
	// "liqoctl" (resolved via $PATH).
	LiqoctlPath string

	// ExternalLiqoPeer names an operator-managed provider peering by Liqo ID.
	ExternalLiqoPeer string

	// HeartbeatInterval overrides heartbeat.DefaultInterval (15 s). Exposed so
	// the cadence can be swept without a rebuild; note that the agent's
	// readiness window is sized off it in cmd/agent, so the two move together.
	// Zero uses the package default.
	HeartbeatInterval time.Duration

	// NodeName is the node this agent pod runs on (NODE_NAME downward API); its IP
	// is auto-discovered and geolocated (see heartbeat.Options). AdvertisedIP
	// optionally overrides it (--advertised-ip). Empty NodeName + empty
	// AdvertisedIP ⇒ the consumer pushes no location.
	NodeName     string
	AdvertisedIP string

	// MockGeoURL is the base URL of the geo-IP service (see heartbeat.Options).
	// Empty ⇒ the consumer pushes no location.
	MockGeoURL string

	// NetworkNode is the network node this consumer is attached to (e.g. its
	// access node), sent with every booking (--network-node). A region
	// orchestrator with a latency table reads the latency from it. Empty: not
	// sent.
	NetworkNode string

	// LocalAPIAddr is the address the loopback REST server (substep
	// 9c) binds to. The gRPC server in step 10 dials this directly;
	// production wiring keeps it on 127.0.0.1 so the listener is
	// exposed to the co-located pod only.
	LocalAPIAddr string

	// ConsoleAddr is the address the (plain-HTTP, unauthenticated) config
	// console binds to, e.g. ":9095". Empty disables the console. Unlike the
	// loopback API this is meant to be node-reachable (NodePort) so an operator
	// can drive the consumer's policy / region / workload from a browser.
	ConsoleAddr string

	// OllamaURL is the base URL of a local Ollama instance (e.g.
	// "http://localhost:11434"). When set alongside a ConsumerPolicy with
	// placement type ConsumerChoice, the Consumer Agent delegates provider
	// selection to the LLM, sending it the Broker's unmasked provider list, the
	// user's request and the consumer's own location. Empty disables AI-driven
	// selection; ConsumerChoice then falls back deterministically.
	OllamaURL string

	// OllamaModel is the Ollama model name (e.g. "llama3.2"). Required when
	// OllamaURL is set; ignored otherwise.
	OllamaModel string

	// OllamaTimeout bounds one LLM call; zero means the selector's default
	// (120 s). Ignored when OllamaURL is empty.
	OllamaTimeout time.Duration

	// LLMAPI is the API the AI server speaks: ollama.APIOllama (the default
	// when empty) or ollama.APIOpenAI. Ignored when OllamaURL is empty.
	LLMAPI string

	// AIJob is what the AI does for a plain-language request: ollama.JobRank
	// (the default when empty), ollama.JobFields or ollama.JobTrained. See
	// localapi.Options.AIJob.
	AIJob string

	// Namespace is where the consumer agent creates the kubeconfig
	// Secret, the Liqo ResourceSlice, and the VirtualNodeState CR, and
	// where the loopback API lists VirtualNodeState from. It is the
	// agent's own deployment namespace (federation-autoscaler-system),
	// injected via --namespace / POD_NAMESPACE. Defaults to
	// "federation-autoscaler-system" when unset.
	//
	// NOTE: this is deliberately NOT "liqo". The ResourceSlice works in
	// any namespace (Liqo's controller watches cluster-wide and our spec
	// sets providerClusterID, so the tenant-namespace derivation is
	// skipped); keeping the federation-autoscaler-owned VirtualNodeState
	// out of the liqo namespace avoids confusing it with Liqo's own CRs
	// during triage.
	Namespace string

	// Logger is the structured logger every consumer goroutine logs
	// through. Defaults to controller-runtime's logger named "consumer".
	Logger logr.Logger

	// Probe is the shared liveness/readiness gate. The heartbeat poster
	// (substep 9b) calls Probe.RecordPoll after every heartbeat so a
	// stalled heartbeat reddens /readyz alongside a stalled instruction
	// poll.
	Probe *health.Probe

	// BrainMode selects who makes the placement decision: BrainCentral (or
	// empty) asks the Broker, as today; BrainLocal decides on this consumer
	// from the catalog (internal/agent/consumer/brain). Booking goes through
	// the Broker in both modes.
	BrainMode string

	// Catalog is where the local brain reads provider offers from. Required
	// when BrainMode is BrainLocal; ignored otherwise.
	Catalog catalog.Reader
}

// Brain modes for Options.BrainMode (the agent's --brain flag).
const (
	BrainCentral = "central"
	BrainLocal   = "local"
)

// Run wires the consumer-role instruction handlers onto opts.Registry
// and starts the heartbeat poster (and, in subsequent substeps, the
// loopback REST server) in background goroutines. It returns as soon
// as everything is bootstrapped; the goroutines outlive the call and
// exit when ctx is cancelled.
//
// 9a installed the skeleton; 9b added the heartbeat poster; 9c will
// add the loopback REST server; 9d/9e the handlers.
func Run(ctx context.Context, opts Options) error {
	if err := validate(opts); err != nil {
		return err
	}
	logger := opts.Logger
	if logger.GetSink() == nil {
		logger = log.Log.WithName("consumer")
	}
	namespace := opts.Namespace
	if namespace == "" {
		namespace = "federation-autoscaler-system"
	}

	opts.Registry.RegisterReservation(
		autoscalingv1alpha1.ReservationInstructionPeer,
		instructions.NewPeerHandler(instructions.PeerConfig{
			ExternalLiqoPeer: opts.ExternalLiqoPeer,
			LocalClient:      opts.LocalClient,
			Namespace:        namespace,
			LiqoctlPath:      opts.LiqoctlPath,
			Logger:           logger.WithName("peer"),
		}),
	)
	opts.Registry.RegisterReservation(
		autoscalingv1alpha1.ReservationInstructionUnpeer,
		instructions.NewUnpeerHandler(instructions.UnpeerConfig{
			ExternalLiqoPeer: opts.ExternalLiqoPeer,
			LocalClient:      opts.LocalClient,
			Namespace:        namespace,
			LiqoctlPath:      opts.LiqoctlPath,
			Logger:           logger.WithName("unpeer"),
		}),
	)
	opts.Registry.RegisterReservation(
		autoscalingv1alpha1.ReservationInstructionCleanup,
		instructions.NewCleanupHandler(instructions.CleanupConfig{
			LocalClient: opts.LocalClient,
			Namespace:   namespace,
			Logger:      logger.WithName("cleanup"),
		}),
	)
	opts.Registry.RegisterReservation(
		autoscalingv1alpha1.ReservationInstructionReconcile,
		instructions.NewReconcileHandler(instructions.ReconcileConfig{
			LocalClient: opts.LocalClient,
			Namespace:   namespace,
			Logger:      logger.WithName("reconcile"),
		}),
	)

	// One measured-latency prober shared by the loopback API (which probes +
	// re-masks the latency shortlist) and the heartbeat (which reports the last
	// measurement for the dashboard).
	pool := opts.Brokers
	if pool == nil {
		var err error
		pool, err = brokers.New(ctx, brokers.Options{HomeURL: "home", Home: opts.Client, Logger: logger.WithName("brokers")})
		if err != nil {
			return fmt.Errorf("consumer: build the broker pool: %w", err)
		}
	}

	prober := latency.New(latency.Options{Logger: logger.WithName("latency-prober")})

	// Local mode: the placement decision is made here, from the catalog.
	// The brain is built before the heartbeat, which reports its choice; its
	// Location closure reads beater only from the loopback API's handlers,
	// which start after beater is set below.
	var (
		err         error
		beater      *heartbeat.Heartbeater
		localBrain  *brain.Brain
		localChoice func() string
	)
	if opts.BrainMode == BrainLocal {
		localBrain, err = brain.New(brain.Options{
			Catalog:      opts.Catalog,
			Reservations: pool,
			LocalClient:  opts.LocalClient,
			Namespace:    namespace,
			Location: func() (float64, float64, bool) {
				lat, lon, _, ok := beater.LastLocation()
				return lat, lon, ok
			},
			Prober:          prober,
			Logger:          logger.WithName("brain"),
			BookingEndpoint: pool.LearnBookingEndpoint,
		})
		if err != nil {
			return fmt.Errorf("consumer: build local brain: %w", err)
		}
		localChoice = localBrain.LastChoice
		logger.Info("placement decided locally (brain=local); booking goes to the provider's booking address when known, else to the home broker")
	}

	// Build the optional Ollama client for the ConsumerChoice strategy.
	var ollamaClient *ollama.Client
	if opts.OllamaURL != "" {
		ollamaClient = ollama.NewWithOptions(opts.OllamaURL, opts.OllamaModel,
			ollama.Options{API: opts.LLMAPI, Timeout: opts.OllamaTimeout, Trained: opts.AIJob == ollama.JobTrained})
		logger.Info("ConsumerChoice AI client configured",
			"ollamaURL", opts.OllamaURL, "model", opts.OllamaModel, "api", opts.LLMAPI, "job", opts.AIJob, "timeout", opts.OllamaTimeout)
	}

	// The loopback API is built before the heartbeat, which reports its latest
	// ConsumerChoice decision; its ConsumerLocation closure reads beater only
	// from request handlers, which start (Run below) after beater is set.
	localServer, err := localapi.New(localapi.Options{
		Brain:        localBrain,
		Prober:       prober,
		BindAddress:  opts.LocalAPIAddr,
		Client:       pool,
		LocalClient:  opts.LocalClient,
		Namespace:    namespace,
		OllamaClient: ollamaClient,
		AIJob:        opts.AIJob,
		// The LLM is told where this consumer is -- the same location the
		// heartbeat reports to the Broker -- so a request like "close to me"
		// has a referent. It judges proximity from the coordinates itself.
		ConsumerLocation: func() *ollama.Location {
			lat, lon, region, ok := beater.LastLocation()
			if !ok {
				return nil
			}
			return &ollama.Location{Latitude: lat, Longitude: lon, Region: region}
		},
		NetworkNode: opts.NetworkNode,
		Logger:      logger.WithName("localapi"),
	})
	if err != nil {
		return fmt.Errorf("consumer: build loopback REST server: %w", err)
	}

	beater, err = heartbeat.New(heartbeat.Options{
		Client:        pool,
		ClusterID:     opts.ClusterID,
		LiqoClusterID: opts.LiqoClusterID,
		LocalClient:   opts.LocalClient,
		Namespace:     namespace,
		NodeName:      opts.NodeName,
		AdvertisedIP:  opts.AdvertisedIP,
		MockGeoURL:    opts.MockGeoURL,
		Prober:        prober,
		LocalChoice:   localChoice,
		// The latest ConsumerChoice request and ranking, for the dashboard.
		ConsumerChoice: localServer.LastSelection,
		Interval:       opts.HeartbeatInterval,
		Logger:         logger.WithName("heartbeat"),
		// Same semantics as the provider's advertisement publisher:
		// any successful broker contact refreshes the readiness gate.
		OnHeartbeatResult: opts.Probe.RecordPoll,
	})
	if err != nil {
		return fmt.Errorf("consumer: build heartbeat poster: %w", err)
	}
	go beater.Run(ctx)
	go func() {
		if err := localServer.Run(ctx); err != nil {
			logger.Error(err, "loopback REST server stopped with error")
		}
	}()

	// Optional config console (plain HTTP, no auth). Empty addr ⇒ disabled.
	if opts.ConsoleAddr != "" {
		consoleSrv, err := console.New(console.Options{
			Role:          console.RoleConsumer,
			BindAddress:   opts.ConsoleAddr,
			LocalClient:   opts.LocalClient,
			Namespace:     namespace,
			ClusterID:     opts.ClusterID,
			LiqoClusterID: opts.LiqoClusterID,
			NodeName:      opts.NodeName,
			AdvertisedIP:  opts.AdvertisedIP,
			MockGeoURL:    opts.MockGeoURL,
			Prober:        prober,
			Ollama:        ollamaClient,
			Logger:        logger.WithName("console"),
		})
		if err != nil {
			return fmt.Errorf("consumer: build config console: %w", err)
		}
		go func() {
			if err := consoleSrv.Run(ctx); err != nil {
				logger.Error(err, "config console stopped with error")
			}
		}()
	}

	logger.Info("consumer role bootstrapped",
		"clusterID", opts.ClusterID,
		"liqoClusterID", opts.LiqoClusterID,
		"localAPIAddr", opts.LocalAPIAddr,
		"handlers", opts.Registry.Len())
	return nil
}

// validate enforces the required-options contract. Returning an error
// early is the right failure mode: a misconfigured agent should refuse
// to start rather than spawn goroutines that crash on first use.
func validate(o Options) error {
	switch {
	case o.Client == nil:
		return errors.New("consumer: Client is required")
	case o.Registry == nil:
		return errors.New("consumer: Registry is required")
	case o.LocalClient == nil:
		return errors.New("consumer: LocalClient is required")
	case o.ClusterID == "":
		return errors.New("consumer: ClusterID is required")
	case o.LiqoClusterID == "":
		return errors.New("consumer: LiqoClusterID is required")
	case o.LocalAPIAddr == "":
		return errors.New("consumer: LocalAPIAddr is required")
	case o.Probe == nil:
		return errors.New("consumer: Probe is required")
	case !ollama.ValidJob(o.AIJob):
		return fmt.Errorf("consumer: AIJob must be %q, %q or %q, got %q",
			ollama.JobRank, ollama.JobFields, ollama.JobTrained, o.AIJob)
	case !ollama.ValidAPI(o.LLMAPI):
		return fmt.Errorf("consumer: LLMAPI must be %q or %q, got %q", ollama.APIOllama, ollama.APIOpenAI, o.LLMAPI)
	case o.BrainMode != "" && o.BrainMode != BrainCentral && o.BrainMode != BrainLocal:
		return fmt.Errorf("consumer: BrainMode must be %q or %q, got %q", BrainCentral, BrainLocal, o.BrainMode)
	case o.BrainMode == BrainLocal && o.Catalog == nil:
		return errors.New("consumer: brain=local needs a catalog to read offers from (set --catalog-addr)")
	}
	return nil
}
