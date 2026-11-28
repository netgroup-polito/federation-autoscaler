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

// Command broker is the federation-autoscaler Broker running on the central
// cluster. It reconciles the four CRDs the Broker owns:
//
//   - broker.federation-autoscaler.io/ClusterAdvertisement
//   - broker.federation-autoscaler.io/Reservation
//   - autoscaling.federation-autoscaler.io/ProviderInstruction
//   - autoscaling.federation-autoscaler.io/ReservationInstruction
//
// It does NOT watch VirtualNodeState — that CRD is consumed only by the
// gRPC server running on the consumer cluster. See docs/design.md §4.1.
package main

import (
	"errors"
	"flag"
	"os"
	"time"

	_ "k8s.io/client-go/plugin/pkg/client/auth"

	"github.com/redis/go-redis/v9"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	autoscalingv1alpha1 "github.com/netgroup-polito/federation-autoscaler/api/autoscaling/v1alpha1"
	brokerv1alpha1 "github.com/netgroup-polito/federation-autoscaler/api/broker/v1alpha1"
	brokerapi "github.com/netgroup-polito/federation-autoscaler/internal/broker/api"
	"github.com/netgroup-polito/federation-autoscaler/internal/broker/sites"
	"github.com/netgroup-polito/federation-autoscaler/internal/catalog"
	autoscalingcontroller "github.com/netgroup-polito/federation-autoscaler/internal/controller/autoscaling"
	brokercontroller "github.com/netgroup-polito/federation-autoscaler/internal/controller/broker"
	fedmanager "github.com/netgroup-polito/federation-autoscaler/internal/manager"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(brokerv1alpha1.AddToScheme(scheme))
	utilruntime.Must(autoscalingv1alpha1.AddToScheme(scheme))
}

func main() {
	cfg := fedmanager.BindFlags(flag.CommandLine)
	zapOpts := zap.Options{Development: true}
	zapOpts.BindFlags(flag.CommandLine)

	// Broker REST API flags (docs/design.md §7.3, §10.1).
	var (
		apiBindAddress       string
		apiTLSCertFile       string
		apiTLSKeyFile        string
		apiTLSClientCAFile   string
		apiShutdownTimeout   time.Duration
		apiNamespace         string
		reservationTimeout   time.Duration
		gkResyncInterval     time.Duration
		dashboardBindAddress string
		catalogAddr          string
		catalogWrite         bool
		siteLabel            string
		latencyTable         string
	)
	flag.StringVar(&apiBindAddress, "api-bind-address", ":8443",
		"host:port for the Broker REST API HTTPS listener.")
	flag.StringVar(&apiTLSCertFile, "api-tls-cert-file", "",
		"PEM-encoded server certificate served on TLS handshake (mandatory).")
	flag.StringVar(&apiTLSKeyFile, "api-tls-key-file", "",
		"PEM-encoded private key matching --api-tls-cert-file (mandatory).")
	flag.StringVar(&apiTLSClientCAFile, "api-client-ca-file", "",
		"PEM-encoded CA bundle used to verify agent client certificates (mandatory; mTLS).")
	flag.DurationVar(&apiShutdownTimeout, "api-shutdown-timeout", 15*time.Second,
		"Max time to wait for in-flight HTTP requests to drain on shutdown.")
	flag.StringVar(&apiNamespace, "namespace", "federation-autoscaler-system",
		"Namespace where Broker-owned CRs (ClusterAdvertisement, Reservation, *Instruction) are stored.")
	flag.DurationVar(&reservationTimeout, "reservation-timeout", 24*time.Hour,
		"Deadline stamped on a new Reservation's ExpiresAt. A non-renewed reservation past this "+
			"is moved to Expired. v1 has no renewal, so keep this longer than any workload that "+
			"holds borrowed capacity (the old 15m value force-expired active reservations). "+
			"A booking's own durationSeconds overrides it. 0 means a booking without a duration "+
			"never expires (region orchestrator).")
	flag.DurationVar(&gkResyncInterval, "gk-resync-interval", brokercontroller.DefaultGKResyncInterval,
		"How often a Reservation parked in GeneratingKubeconfig re-checks for the shared "+
			"peering-user Secret. Only affects FAN-OUT: the reservation that issued the "+
			"GenerateKubeconfig is advanced directly by the result handler, while siblings "+
			"that raced past the fast-path poll on this interval instead. Also floors the "+
			"terminal-reservation GC requeue.")
	flag.StringVar(&dashboardBindAddress, "dashboard-bind-address", ":9444",
		"host:port for the read-only, plain-HTTP broker dashboard listener (no mTLS). Empty disables it.")
	flag.StringVar(&catalogAddr, "catalog-addr", "",
		"host:port of the Redis offer catalog. Empty (default) disables the catalog: "+
			"each accepted advertisement is then not written as an offer.")
	flag.StringVar(&siteLabel, "site-label", "",
		"Region orchestrator (M3): the node label naming each node's edge site. When set, every "+
			"booking is placed on one edge site with enough room (refused with 409 otherwise) and the "+
			"consumer's Liqo ResourceSlice is pinned to it. Empty (default): off, as on the central broker.")
	flag.StringVar(&latencyTable, "latency-table", "",
		"Region orchestrator (M3, with --site-label): a JSON file {\"<network node>\": {\"<site>\": "+
			"one-way ms}} giving the delay from each consumer's network node to each site. A booking "+
			"that names its consumerNetworkNode is checked against it (twice the one-way delay against "+
			"maxLatencyMs), else from coordinates. A file that does not exist means no table.")
	flag.BoolVar(&catalogWrite, "catalog-write", true,
		"Whether the broker writes the offer of each accepted advertisement to the catalog "+
			"(needs --catalog-addr). Set false when the providers write their own offers.")

	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zapOpts)))

	mgr, err := fedmanager.New(cfg, fedmanager.Options{
		Scheme:           scheme,
		LeaderElectionID: "broker.federation-autoscaler.io",
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	if err := (&brokercontroller.ClusterAdvertisementReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ClusterAdvertisement")
		os.Exit(1)
	}
	if err := (&brokercontroller.ReservationReconciler{
		Client:             mgr.GetClient(),
		Scheme:             mgr.GetScheme(),
		ReservationTimeout: reservationTimeout,
		NoDefaultExpiry:    reservationTimeout == 0,
		GKResyncInterval:   gkResyncInterval,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Reservation")
		os.Exit(1)
	}
	if err := (&autoscalingcontroller.ProviderInstructionReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ProviderInstruction")
		os.Exit(1)
	}
	if err := (&autoscalingcontroller.ReservationInstructionReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ReservationInstruction")
		os.Exit(1)
	}
	// The offer catalog is optional: without --catalog-addr the broker behaves
	// exactly as before.
	var catalogWriter catalog.Writer
	if catalogAddr != "" {
		rdb := redis.NewClient(&redis.Options{
			Addr:         catalogAddr,
			DialTimeout:  2 * time.Second,
			ReadTimeout:  2 * time.Second,
			WriteTimeout: 2 * time.Second,
		})
		catalogWriter = catalog.NewRedisCatalog(rdb)
		setupLog.Info("offer catalog enabled", "addr", catalogAddr, "write", catalogWrite)
	}

	// Region orchestrator (M3): place each booking on one edge site and pin
	// the consumer's slice to it. Off unless --site-label is set.
	var sitePicker *sites.Picker
	if siteLabel != "" {
		sitePicker = &sites.Picker{Reader: mgr.GetAPIReader(), Label: siteLabel, Namespace: apiNamespace}
		if latencyTable != "" {
			table, err := sites.LoadTable(latencyTable)
			switch {
			case errors.Is(err, os.ErrNotExist):
				setupLog.Info("no latency table: latency from coordinates only", "path", latencyTable)
			case err != nil:
				setupLog.Error(err, "invalid --latency-table")
				os.Exit(1)
			default:
				sitePicker.Latency = table
				setupLog.Info("latency table loaded", "path", latencyTable, "networkNodes", len(table))
			}
		}
		if err := (&brokercontroller.SitePinReconciler{
			Client:    mgr.GetClient(),
			Label:     siteLabel,
			Namespace: apiNamespace,
		}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "SitePin")
			os.Exit(1)
		}
		setupLog.Info("edge-site placement enabled", "siteLabel", siteLabel)
	}

	apiRunnable, err := brokerapi.NewRunnable(brokerapi.RunnableOptions{
		BindAddress: apiBindAddress,
		TLS: brokerapi.TLSConfig{
			CertFile:     apiTLSCertFile,
			KeyFile:      apiTLSKeyFile,
			ClientCAFile: apiTLSClientCAFile,
		},
		ShutdownTimeout:      apiShutdownTimeout,
		Client:               mgr.GetClient(),
		Namespace:            apiNamespace,
		ReservationTimeout:   reservationTimeout,
		Catalog:              catalogWriter,
		CatalogWriteDisabled: !catalogWrite,
		Sites:                sitePicker,
		NoDefaultExpiry:      reservationTimeout == 0,
	})
	if err != nil {
		setupLog.Error(err, "unable to build broker api server")
		os.Exit(1)
	}
	if err := mgr.Add(apiRunnable); err != nil {
		setupLog.Error(err, "unable to register broker api server with manager")
		os.Exit(1)
	}

	// Read-only web dashboard: a SECOND, plain-HTTP listener (no mTLS) serving
	// a live view of broker state — advertisements, reservations, the
	// instruction phase machine, chunk capacity, and registered consumers.
	// It wraps the SAME *Server as the mTLS API so the Consumers panel reflects
	// live heartbeats and both share the manager's cached client. Leader-gated
	// like the API runnable. An empty bind address disables it entirely.
	if dashboardBindAddress != "" {
		dashboardRunnable, err := brokerapi.NewDashboardRunnableFromServer(
			apiRunnable.Server(),
			brokerapi.DashboardRunnableOptions{
				BindAddress:     dashboardBindAddress,
				ShutdownTimeout: apiShutdownTimeout,
			})
		if err != nil {
			setupLog.Error(err, "unable to build broker dashboard server")
			os.Exit(1)
		}
		if err := mgr.Add(dashboardRunnable); err != nil {
			setupLog.Error(err, "unable to register broker dashboard with manager")
			os.Exit(1)
		}
	}

	setupLog.Info("starting broker manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}
