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

// Package provider implements the provider-role behaviour of the agent
// (docs/design.md §4.4): a 30 s advertisement publisher that snapshots
// local-cluster Allocatable and posts it to the Broker, plus the three
// instruction handlers — GenerateKubeconfig, Cleanup, Reconcile — the
// Broker queues against this provider via GET /api/v1/instructions.
//
// Run is the package's only entry point: it registers the handlers on
// the shared poller.Registry and spawns the advertisement loop, then
// returns. cmd/agent/main.go blocks on the shared poller's Run; the
// publisher goroutine and the handlers it registers live alongside
// that loop until ctx is cancelled.
package provider

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	autoscalingv1alpha1 "github.com/netgroup-polito/federation-autoscaler/api/autoscaling/v1alpha1"
	agentclient "github.com/netgroup-polito/federation-autoscaler/internal/agent/client"
	"github.com/netgroup-polito/federation-autoscaler/internal/agent/console"
	"github.com/netgroup-polito/federation-autoscaler/internal/agent/health"
	"github.com/netgroup-polito/federation-autoscaler/internal/agent/ollama"
	"github.com/netgroup-polito/federation-autoscaler/internal/agent/poller"
	"github.com/netgroup-polito/federation-autoscaler/internal/agent/provider/advertise"
	"github.com/netgroup-polito/federation-autoscaler/internal/agent/provider/instructions"
	"github.com/netgroup-polito/federation-autoscaler/internal/catalog"
)

// Options bundles the construction-time settings of the provider role.
// Every field is required — Run validates the lot and returns a wrapped
// error rather than spawning a half-initialised goroutine.
type Options struct {
	// Client is the Broker HTTP client built in cmd/agent/main.go from
	// the agent's mTLS keypair (step 7a/7b).
	Client *agentclient.Client

	// Registry is the shared poller registry created in main.go. The
	// provider populates it with the GenerateKubeconfig / Cleanup /
	// Reconcile handlers (substeps 8d / 8e).
	Registry *poller.Registry

	// LocalClient is the controller-runtime client for the local
	// cluster's API server. Used by the advertisement snapshot
	// (substep 8b) to read Node Allocatable, and by the Cleanup
	// handler (substep 8e) to delete the peering-user
	// ServiceAccount/RoleBinding the GenerateKubeconfig handler created.
	LocalClient client.Client

	// ClusterID is the agent's broker-facing identifier and MUST equal
	// the CN of the mTLS client certificate (docs/design.md §10.3).
	ClusterID string

	// LiqoClusterID is the Liqo-side identifier the broker propagates
	// to consumers when it issues `liqoctl peer` instructions.
	LiqoClusterID string

	// LiqoctlPath overrides the path to the liqoctl binary the
	// instruction handlers shell out to. Empty falls back to "liqoctl"
	// (resolved via $PATH).
	LiqoctlPath string

	// PriceFile is an optional path to this provider's per-resource unit-price
	// file, re-read on every advertisement cycle (see advertise.Options).
	// Empty ⇒ the provider advertises no price.
	PriceFile string

	// RenewableFile is an optional path to this provider's self-declared
	// renewable-energy flag file, re-read on every advertisement cycle (see
	// advertise.Options). Empty/false ⇒ no renewable bonus.
	RenewableFile string

	// CapacityFile is an optional path to this provider's per-resource
	// advertised-capacity percentage file, re-read on every advertisement cycle
	// (see advertise.Options). Empty ⇒ the provider advertises full allocatable.
	CapacityFile string

	// Catalog, if non-nil, is the catalog this provider writes its own offer to
	// after every accepted advertisement (see advertise.Options). Optional: nil
	// means the provider writes no offer.
	Catalog catalog.Writer

	// ProviderName, RegionID and BookingEndpoint become the offer's provider,
	// siteId and bookingEndpoint (see advertise.Options). The catalog
	// requires ProviderName and BookingEndpoint, so they must be set
	// whenever Catalog is.
	ProviderName    string
	RegionID        string
	BookingEndpoint string

	// OfferLevelsOnly makes the offer carry only capacity levels, no exact
	// free amounts (--offer-capacity=levels; see advertise.Options.LevelsOnly).
	OfferLevelsOnly bool

	// OfferFile is the offer terms file (see advertise.Options.OfferFile).
	OfferFile string

	// NodeName is the node this agent pod runs on (NODE_NAME downward API); its IP
	// is auto-discovered and geolocated (see advertise.Options). AdvertisedIP
	// optionally overrides it (--advertised-ip). Empty NodeName + empty
	// AdvertisedIP ⇒ no location (neither eco nor latency).
	NodeName     string
	AdvertisedIP string

	// MockEcoURL / MockGeoURL are the base URLs of the carbon-intensity and
	// geo-IP services (see advertise.Options). Empty disables the respective
	// lookup.
	MockEcoURL string
	MockGeoURL string

	// EcoCacheTTL overrides how long a region's carbon intensity is cached
	// before re-fetching from MockEcoURL (see advertise.Options). <= 0 ⇒ the
	// 1h production default.
	EcoCacheTTL time.Duration

	// ProbeUDPPort is the always-on UDP NodePort the udpecho responder is exposed
	// on; the provider advertises <nodeIP>:ProbeUDPPort as its measured-latency
	// probe endpoint. 0 ⇒ advertise no probe endpoint (see advertise.Options).
	ProbeUDPPort int

	// AdvertisementInterval overrides advertise.DefaultInterval (30 s). Exposed
	// so the cadence can be swept without a rebuild. Two couplings to respect:
	// the agent's readiness window is sized off it in cmd/agent, and the
	// BROKER's staleness threshold (DefaultAdvertisementStaleAfter, 90 s) is a
	// separate literal that does NOT follow it — raise this past 30 s and
	// providers start flipping unavailable between publishes.
	// Zero uses the package default.
	AdvertisementInterval time.Duration

	// ConsoleAddr is the address the (plain-HTTP, unauthenticated) config
	// console binds to, e.g. ":9095". Empty disables the console. This is the
	// provider role's only HTTP server; it lets an operator set this provider's
	// prices / advertised-capacity from a browser (NodePort) and view the
	// auto-discovered location.
	ConsoleAddr string

	// Logger is the structured logger every provider goroutine logs
	// through. Defaults to controller-runtime's logger named "provider".
	Logger logr.Logger

	// Probe is the shared liveness/readiness gate. The advertisement
	// publisher (substep 8c) calls Probe.RecordPoll after every
	// advertisement so a stalled heartbeat reddens /readyz alongside a
	// stalled instruction poll.
	Probe *health.Probe

	// AI is the local AI client for the console's offer panel (an offer
	// written in plain words becomes the settings). Nil: fixed patterns only.
	AI *ollama.Client
}

// Run wires the provider-role instruction handlers onto opts.Registry
// and starts the 30 s advertisement publisher in a background
// goroutine. It returns as soon as both are bootstrapped; the
// goroutines outlive the call and exit when ctx is cancelled.
//
// 8a installed the skeleton; 8c added the publisher; 8d/8e add the
// handlers.
func Run(ctx context.Context, opts Options) error {
	if err := validate(opts); err != nil {
		return err
	}
	logger := opts.Logger
	if logger.GetSink() == nil {
		logger = log.Log.WithName("provider")
	}

	opts.Registry.RegisterProvider(
		autoscalingv1alpha1.ProviderInstructionGenerateKubeconfig,
		instructions.NewGenerateKubeconfigHandler(instructions.GenerateKubeconfigConfig{
			LiqoctlPath: opts.LiqoctlPath,
			Logger:      logger.WithName("gk"),
		}),
	)
	opts.Registry.RegisterProvider(
		autoscalingv1alpha1.ProviderInstructionCleanup,
		instructions.NewCleanupHandler(instructions.CleanupConfig{
			LiqoctlPath: opts.LiqoctlPath,
			Logger:      logger.WithName("cleanup"),
		}),
	)
	opts.Registry.RegisterProvider(
		autoscalingv1alpha1.ProviderInstructionReconcile,
		instructions.NewReconcileHandler(instructions.ReconcileConfig{
			LocalClient:   opts.LocalClient,
			ClusterID:     opts.ClusterID,
			LiqoClusterID: opts.LiqoClusterID,
			Logger:        logger.WithName("reconcile"),
		}),
	)

	publisher, err := advertise.New(advertise.Options{
		Client:          opts.Client,
		LocalClient:     opts.LocalClient,
		ClusterID:       opts.ClusterID,
		LiqoClusterID:   opts.LiqoClusterID,
		PriceFile:       opts.PriceFile,
		CapacityFile:    opts.CapacityFile,
		RenewableFile:   opts.RenewableFile,
		NodeName:        opts.NodeName,
		AdvertisedIP:    opts.AdvertisedIP,
		MockEcoURL:      opts.MockEcoURL,
		MockGeoURL:      opts.MockGeoURL,
		EcoCacheTTL:     opts.EcoCacheTTL,
		ProbeUDPPort:    opts.ProbeUDPPort,
		Interval:        opts.AdvertisementInterval,
		Logger:          logger.WithName("advertise"),
		Catalog:         opts.Catalog,
		ProviderName:    opts.ProviderName,
		RegionID:        opts.RegionID,
		BookingEndpoint: opts.BookingEndpoint,
		LevelsOnly:      opts.OfferLevelsOnly,
		OfferFile:       opts.OfferFile,
		// The probe's poll-staleness gate is a "broker reachability"
		// signal in practice, so a successful advertisement also
		// refreshes it — same semantics as the poller's hook.
		OnPublishResult: opts.Probe.RecordPoll,
	})
	if err != nil {
		return fmt.Errorf("provider: build advertisement publisher: %w", err)
	}
	// Rewrite the offer at once when the Broker reports that the reserved
	// chunk count changed, instead of waiting for the next advertisement.
	opts.Registry.OnReservedChunks(publisher.NotifyReserved)

	go publisher.Run(ctx)

	// Optional config console (plain HTTP, no auth) — the provider role's only
	// HTTP server. Empty addr ⇒ disabled. The provider has no --namespace flag
	// (it is consumer-only), so the console defaults to the agent namespace
	// where the agent-prices / agent-capacity ConfigMaps live.
	if opts.ConsoleAddr != "" {
		consoleSrv, err := console.New(console.Options{
			Role:          console.RoleProvider,
			BindAddress:   opts.ConsoleAddr,
			LocalClient:   opts.LocalClient,
			ClusterID:     opts.ClusterID,
			LiqoClusterID: opts.LiqoClusterID,
			NodeName:      opts.NodeName,
			AdvertisedIP:  opts.AdvertisedIP,
			MockGeoURL:    opts.MockGeoURL,
			Ollama:        opts.AI,
			Logger:        logger.WithName("console"),
		})
		if err != nil {
			return fmt.Errorf("provider: build config console: %w", err)
		}
		go func() {
			if err := consoleSrv.Run(ctx); err != nil {
				logger.Error(err, "config console stopped with error")
			}
		}()
	}

	logger.Info("provider role bootstrapped",
		"clusterID", opts.ClusterID,
		"liqoClusterID", opts.LiqoClusterID,
		"handlers", opts.Registry.Len())
	return nil
}

// validate enforces the required-options contract. Returning an error
// early is the right failure mode: a misconfigured agent should refuse
// to start rather than spawn goroutines that crash on first use.
func validate(o Options) error {
	switch {
	case o.Client == nil:
		return errors.New("provider: Client is required")
	case o.Registry == nil:
		return errors.New("provider: Registry is required")
	case o.LocalClient == nil:
		return errors.New("provider: LocalClient is required")
	case o.ClusterID == "":
		return errors.New("provider: ClusterID is required")
	case o.LiqoClusterID == "":
		return errors.New("provider: LiqoClusterID is required")
	case o.Probe == nil:
		return errors.New("provider: Probe is required")
	}
	return nil
}
