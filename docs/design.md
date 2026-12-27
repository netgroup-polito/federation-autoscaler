# Dynamic Multi-Provider Cluster Autoscaling for the Computing Continuum

## Architecture Overview (as-built)

**Version:** 4.0

**Status:** alpha. The design has shipped end to end across the broker, the agents, the gRPC server, and the four-cluster e2e suite. Numbered sections carry an "Implemented in:" footer pointing at the Go packages, kustomize overlays, or samples that realise them.

**Based on:** "Dynamic Multi-Provider Cluster Autoscaling For The Computing Continuum" (Mid4CC '25)

**Integrates:** k8s-resource-brokering, Multi-Cluster-Autoscaler, Kubernetes Cluster Autoscaler, Liqo

**How to read this document.** Sections 1 to 3 explain what the system does and how it is shaped, in plain language, no Kubernetes expertise required. Section 4 onward is the technical reference: components, custom resources, configuration, APIs, flows, and security. If you only want to understand the project, stop after section 3. If you are changing code, the code itself is authoritative; this document gives you the map and the invariants.

---

## Table of Contents

1. [What This System Does](#1-what-this-system-does)
2. [Goals and Non-Goals](#2-goals-and-non-goals)
3. [The Big Picture](#3-the-big-picture)
4. [Components](#4-components)
5. [Manual Reservations and Migration](#5-manual-reservations-and-migration)
6. [Custom Resources](#6-custom-resources)
7. [Configuration](#7-configuration)
8. [API Reference](#8-api-reference)
9. [Execution Flows](#9-execution-flows)
10. [Security](#10-security)
11. [Origins and Known Gaps](#11-origins-and-known-gaps)

---

## 1. What This System Does

A Kubernetes cluster is a group of machines that runs applications. When the cluster runs out of room, a standard component called the Cluster Autoscaler normally asks a cloud provider for more machines. That works for exactly one provider at a time, and only where new machines can be bought.

This project lets a cluster grow differently: instead of buying machines, it **borrows spare capacity from other, already-existing clusters**. One cluster (the **consumer**) can borrow from several others (the **providers**), which may belong to different organisations, run in different countries, or sit behind firewalls. A small central service (the **Broker**) keeps a live catalogue of who has spare capacity and matches borrowers to lenders.

Borrowed capacity appears inside the consumer cluster as an ordinary-looking extra machine (a **virtual node**, built by the open-source [Liqo](https://liqo.io) project). The standard Cluster Autoscaler runs completely unmodified: it sees "node groups" it can grow and shrink, asks for a node when applications are waiting, and gives it back when the load drops. All the federation machinery, brokering, choosing a provider, connecting the clusters, sits behind that interface.

The Broker can also choose **which** provider to borrow from according to a policy the consumer picks: the cheapest one, the one whose electricity grid is greenest, the one with the lowest measured network latency, or a default blend of free capacity and renewable energy. Operators can also reserve capacity manually, and the system will later **migrate** a manual reservation to a better provider if prices or conditions change.

---

## 2. Goals and Non-Goals

### Goals

- **G1:** One consumer cluster scales across multiple provider clusters simultaneously.
- **G2:** The Kubernetes Cluster Autoscaler runs with zero source modifications, driven through its standard `externalgrpc` cloud-provider interface.
- **G3:** Placement decisions are centralised in the Broker, which ranks providers by price, carbon intensity, measured latency, or a default blend of free capacity and renewable energy, per consumer.
- **G4:** Standard (CPU/memory) and GPU capacity are both supported, as separate chunk types.
- **G5:** Liqo provides peering and virtual nodes; capacity is shared in fixed-size chunks so multiple consumers can borrow from one provider.
- **G6:** Failures are handled with timeouts, staleness checks, idempotent instructions, and garbage collection.
- **G7:** All cross-cluster traffic is mutually authenticated (mTLS).
- **G8:** **Agent-initiated communication only.** The Broker never opens a connection toward a consumer or provider cluster. Every byte that reaches an agent is the response body of an HTTP call the agent made. Clusters behind NAT or firewalls can participate; only the Broker needs a reachable endpoint.
- **G9:** The gRPC server never talks to the Broker. It delegates every cross-cluster interaction to its co-located Consumer Agent over a cluster-local REST API and holds no Broker credentials.

### Non-Goals

- Provisioning new virtual or physical machines. The system only borrows from clusters that already exist.
- A cluster acting as consumer and provider at the same time. One role per cluster.
- Making the Cluster Autoscaler metric-aware. All price/carbon/latency logic lives in the Broker (and, for measured latency, the Consumer Agent). CA runs a neutral expander and never sees a metric.
- Cross-metric scoring. Each opt-in policy ranks on a single metric (price, carbon, or latency). The default Standard policy blends free capacity with a renewable-energy flag, but no policy combines price with carbon with latency into one score.
- Fast scale-up. A cold scale-up takes on the order of **two minutes**, dominated by Liqo peering (see §9.2). Re-using an existing peering takes seconds.
- Broker-initiated (push) delivery of any kind.

---

## 3. The Big Picture

![Architecture Diagram](diagrams/architecture-diagram.png)

> **Source-of-truth diagram:** [`diagrams/architecture.mmd`](diagrams/architecture.mmd). The PNG is a rendering; regenerate via `mmdc` per [`diagrams/README.md`](diagrams/README.md).

Three kinds of cluster take part, plus an optional fourth for demo mock services:

- The **central cluster** runs the **Broker**: a stateless HTTPS API in front of a set of Kubernetes custom resources (the durable record of advertisements, reservations, and pending work). It also serves a read-only web dashboard.
- Each **consumer cluster** runs the unmodified **Cluster Autoscaler**, the **gRPC server** (which implements CA's cloud-provider contract), the **Consumer Agent** (the only component that talks to the Broker), and Liqo.
- Each **provider cluster** runs the **Provider Agent** (its only contact with the Broker) and Liqo.
- An optional **mock cluster** hosts two small stand-in services, mock-geo (location by IP) and mock-eco (grid carbon intensity by region), which feed the eco and latency policies during demos.

<a id="asymmetric-model"></a>
**The one communication rule.** Everything is **agent-initiated**. Agents poll and post; the Broker only ever answers. There is no Broker-to-agent connection anywhere in the system, which is what lets consumer and provider clusters sit behind NAT with nothing but outbound egress:

| Channel | Initiator | Style |
| --- | --- | --- |
| CA ↔ gRPC server | CA | gRPC (mTLS), in-cluster |
| gRPC server ↔ Consumer Agent | gRPC server | REST, cluster-local, synchronous |
| Consumer Agent → Broker | Consumer Agent only | REST over mTLS: 1 s instruction poll, 15 s heartbeat, synchronous reservation calls |
| Provider Agent → Broker | Provider Agent only | REST over mTLS: 1 s instruction poll, 30 s advertisement (doubles as heartbeat) |
| Agents → mock services | Agents only | plain HTTP GETs (geo by IP, carbon by region); the Broker never calls the mocks |
| Broker → any agent | **never happens** | |

**A scale-up in one paragraph.** Applications pile up unscheduled on the consumer. CA asks its cloud provider (our gRPC server) what node groups exist; the answer comes from the Broker, which has already narrowed the list to the provider the consumer's policy prefers. CA asks to grow that group. The request travels gRPC server → Consumer Agent → Broker, which records a reservation and queues work orders. The Provider Agent picks up its order on its next poll and generates a scoped credential; the Consumer Agent picks up its order, uses that credential to run Liqo peering, and asks Liqo for exactly one chunk-sized virtual node. Once the node joins the consumer cluster, the waiting applications schedule onto it. Scale-down runs the same loop in reverse.

**Deploying it.** Two supported paths, both documented in the repo: an Ansible playbook suite that brings up a full multi-VM k3s demo in one command (`deploy/ansible/`, `scripts/demo-up.sh`), and per-cluster standalone scripts for clusters owned by different people (`deploy/standalone/`). A four-cluster Kind e2e suite (`test/e2e/`, run locally via `make test-e2e`; CI runs only the unit and envtest suites) exercises the whole flow. The timing harness the numbers in §10 come from lives outside this repo, at `~/projects/federation-autoscaler-evaluation/`: `run-benchmark.sh` drives N scale-up/scale-down cycles (cold or warm), `collect-run.sh` merges every cluster's logs into one time-ordered file, and `phases.py` / `fanout.py` split a run into the Cluster-Autoscaler, Liqo and control-plane shares.

> **Implemented in:** repo layout `cmd/{broker,agent,grpc-server,mock-eco,mock-geo}/`, `internal/`, `api/`, `config/`, `deploy/`, `test/e2e/`.

---

## 4. Components

### 4.1 Resource Broker (central cluster)

**Deployment:** a single replica in v1, with Lease-based leader election wired in; only the leader-elected pod serves API traffic. The manifest deliberately stays at one replica: a follower behind the same Service would just refuse connections. The server is stateless: durable state lives in the `ClusterAdvertisement`, `Reservation`, `ProviderInstruction`, and `ReservationInstruction` custom resources, plus an in-memory per-consumer registry rebuilt from heartbeats.

| Responsibility | Description |
|---|---|
| Advertisement ingestion | `POST /api/v1/advertisements` every 30 s from each provider; upserts a `ClusterAdvertisement`, computes chunk counts, updates `lastSeen`. Doubles as the provider heartbeat. |
| Catalog (optional) | The offer catalog (`internal/catalog`, a plain Redis deployed with `config/catalog-redis/`) holds one offer per provider, region and service type, under `catalog:offer:<providerId>:<siteId>:<serviceType>`. The Broker does not write to it: each provider writes its own offer (§4.4) and a consumer with `--brain=local` reads them. Every offer is checked when it is written; a wrong one is rejected (`ErrInvalidOffer`) and nothing is stored. Required: `provider` (the provider's name, not blank), `serviceType` (today only `liqo-virtual-node`), `bookingEndpoint` (`https://host:port`, where a consumer books; today the broker the provider advertises to), and `available`, `capacityLevels` or both. `siteId` is the provider's region (`default` when none is set). `capacityLevels` gives `high`, `medium` or `low` per resource, so a provider may publish levels without exact amounts. An offer with `unitPrices` must also state `currency` (ISO 4217, e.g. `EUR`) and `billingPeriod` (`hour`). An offer expires after 90 s without a refresh, so a provider that stops disappears by itself. Two optional fields: `ttlSeconds` (its own expiry without a refresh, 60 to 3600 s; 0 or absent means the default 90 s; a value outside the range is rejected) and `validitySeconds` (how long a resource booked from it is guaranteed by the provider; 0 or absent means not stated, 0 to 2592000 s (30 days), anything else is rejected; informational, the catalog never enforces it). The provider agent writes neither for now. Four optional fields are estimates or claims the provider declares, never guarantees: `expectedLatencyMs`, `carbonIntensity`, `carbonForecast` and `renewable`. Latency is an estimate at booking time too: a region orchestrator compares an estimated latency (latency table or coordinates) with the consumer's limit; nothing is measured before the node is connected. Latency is an estimate at booking time too: the brain measures it with a probe when one is configured, and derives it from distance otherwise. |
| Consumer registration | Implicit: consumers appear via `POST /api/v1/heartbeat` (every 15 s). Identity always comes from the mTLS client certificate CN. |
| Chunking | Divides each provider's advertised allocatable into fixed-size chunks (standard 2 CPU / 4 GiB, GPU 4 CPU / 8 GiB / 1 GPU), floor division, leftovers unused (§7). |
| Placement | Builds each consumer's node-group view and **masks** it according to the consumer's policy, so the Broker chooses the provider while CA stays metric-blind (see below). |
| Reservation commit | `POST /api/v1/reservations` validates capacity synchronously and returns the record inline. Exactly **one chunk per reservation**; multi-chunk requests are rejected. |
| Phase machine | Drives each `Reservation` through `Pending → GeneratingKubeconfig → KubeconfigReady → Peering → Peered → Unpeering → Released`, with `Expired` and `Failed` as the other terminal phases. |
| Instruction generation | On phase transitions, creates `ProviderInstruction` and `ReservationInstruction` records that agents fetch on their 1 s `GET /api/v1/instructions` polls. The advertisement response also piggybacks pending provider instructions, though the current Provider Agent deliberately ignores the piggyback and relies on the poll as its single dispatch point. |
| Result ingestion | `POST /api/v1/instructions/{id}/result` marks instructions enforced and advances the reservation (kubeconfig received → `KubeconfigReady`; peer result → `Peered`; unpeer result → `Released`; failures → `Failed`). |
| Freshness | A provider not heard from for **90 s** (three missed advertisements) is flagged `available: false`, its free chunks drop to zero in every view, and non-terminal reservations on it are failed with consumer-side cleanup. |
| Garbage collection | Enforced instructions are deleted after 5 min; undelivered instructions past their expiry fail their reservation; terminal reservations are deleted 15 min after termination. |
| Rate limiting | Per-cluster token bucket, 10 burst / 5 sustained requests per second, across the API. Overflow returns 429; agent backoff absorbs it. |
| Dashboard | A separate plain-HTTP listener (`:9444`, NodePort 30444 in the demo) serves a read-only single-page dashboard and `GET /api/v1/overview`: capacity totals, advertisements (cost, weighted carbon, region), reservations, instructions, and registered consumers with their policy, chosen provider and measured RTT (marked "decided locally" for a `--brain=local` consumer). Never shows credentials. |

**Placement policies.** A consumer opts in by creating a `ConsumerPolicy` on its own cluster; the Consumer Agent pushes the policy to the Broker on every heartbeat. All policies share one mechanism, implemented in `internal/broker/api/nodegroups.go`: rank the candidate providers, expose the **single best one with head-room**, and mask the rest by setting `maxSize = currentReserved` (no room to grow). CA's neutral expander then has exactly one choice. When the winner fills up **and its in-flight peerings have settled**, the next call promotes the next-best provider (best-first greedy spill; the in-flight gate prevents a premature spill while a chunk is still peering).

| Policy | Ranks on | Notes |
|---|---|---|
| **Standard** (the default: empty or `type: Standard`) | Composite score `0.8 × free-capacity fraction + 0.2 × renewable flag`, highest wins | Applies to every consumer that sets no policy. The renewable flag is self-declared by the provider. Produces no stable per-provider metric, so Standard placements never migrate (§5). |
| **Price** | Per-chunk cost, cheapest wins | Cost = the provider's advertised per-resource unit prices (per core-hour / GiB-hour / GPU-hour) × the chunk size. Prices come from a file the provider re-reads every advertisement cycle, so repricing is live. Partially priced or unpriced providers rank last. |
| **Eco** | Weighted grid carbon intensity, greenest wins | A 6-hour forward-weighted average of the provider's advertised carbon forecast, weights `0.40, 0.25, 0.15, 0.10, 0.06, 0.04`, falling back to the single current value when no forecast is advertised. Carbon-less providers rank last. |
| **Latency** | Measured round-trip time, lowest wins | Two stages: the Broker keeps the **top-3 nearest** providers by great-circle (Haversine) distance as a shortlist and marks the response `latencyShortlist: true`; the Consumer Agent then sends 5 UDP probes to each candidate's advertised probe endpoint, takes the median RTT, and locally re-masks the list to the single lowest-RTT provider before CA ever sees it. The Broker stays dial-out-free; the consumer does the measuring. Requires coordinates on both sides; without them the policy applies no preference. |
| **Random** | None (pure random) | The Broker picks a random provider with available capacity — no ranking metric, no sticky cache. The simplest policy: useful when the consumer has no preference and wants to minimise broker computation. Also used as the baseline (Phase A) in comparative experiments. Random placements never migrate (no metric to compare). |
| **ConsumerChoice** | Delegated to a local LLM | The Broker returns **all** available providers with no masking; the Consumer Agent passes the full list, the user's natural-language request (`ConsumerPolicySpec.UserPrompt`) and the consumer's own discovered location to a local LLM (e.g. Ollama), which interprets them and selects a single provider. The LLM gets raw data only (coordinates, carbon intensity, cost, capacity, and the **measured** round-trip time to the 3 providers nearest by distance, probed like the Latency policy's shortlist; the farther ones are left unmeasured) in plain JSON mode with the server's default sampling; nothing, distance included, is precomputed on its behalf. The prompt explains each field (unit, which end is better — a farther provider included — and which request words refer to it), and gives a trigonometry-free rule for comparing coordinates when the request is about proximity and has the model copy, for every provider, the values the request is about before it ranks. The request takes priority: the prompt's cost-first defaults apply only when the request states no preference or to break ties. Falls back deterministically (lowest cost, then lowest carbon intensity, then most free chunks, among providers with capacity) if the AI is unreachable, exceeds `--ollama-timeout` (default 120 s), returns an invalid choice, or no `--ollama-url` is configured. Right after a switch to ConsumerChoice, the Broker still masks for the previous policy until the next heartbeat (up to 15 s); the agent waits for the unmasked ConsumerChoice list (offering no head-room meanwhile) instead of choosing from, and caching, that stale list. Rankings are cached for 60 s **per request text** (at most 32 texts), so two requests with different texts never share a decision. When no provider can be grown at all (all full, or all outside a latency limit), the model is not asked and the list carries no note, so the caller reports "no capacity" (a ResourceRequest with a limit says "within N ms"); a finished decision, even an empty one, is reused for the cache period instead of re-asking on every poll. While the model is answering, or while the policy is still taking effect, the masked list carries a `waiting` note (`the AI is choosing a provider` / `waiting for the ConsumerChoice policy to take effect`) so a caller retries instead of concluding there is no capacity. The mask is **size-aware** when the caller states its size: it keeps growable the first-ranked provider that can actually hold the request (right chunk type, enough free chunks), not just the first with any room. A ResourceRequest can also carry its **own** text (§5), ranked whatever the ConsumerPolicy says. Enabled per consumer with `consumer-up.sh --ollama-url` (Ansible: `fa_ollama_url`), which fills `agent-config`. The client speaks either the OpenAI-style API (`/v1/chat/completions` with `response_format: json_object`, served by Ollama, vLLM and KubeAI; the default) or Ollama's own API (`/api/generate`), chosen with `--llm-api=openai|ollama` (`agent-config` `llmApi`, Ansible `fa_llm_api`, `consumer-up.sh --llm-api`); with `openai` the URL may already end in `/v1` (e.g. KubeAI's `/openai/v1`). Both the ranking and the amount reader use the same API. **What the AI does** is chosen with `--ai-job` (`agent-config` `aiJob`, Ansible `fa_ai_job`, `consumer-up.sh --ai-job`): `fields` (the default), `rank` (described above) or `trained` (see "The trained models" below), where in `fields` the model only turns the request into a few fields (places, places to avoid, renewable only, one preference among latency, nearest, price, price per CPU or per GiB, green now, green over the next hours, capacity, and how many hours the resources are needed), sees no provider at all, and the agent filters and ranks in code (`ollama.RankByIntent`): it drops providers in an excluded place, keeps only the named places and, if asked, renewable providers, then orders by the guarantee covering the asked duration, the preference, and the fallback order. A place, an exclusion or "renewable only" is a must: the ranking is not completed with other providers, so a request whose providers are full waits. A place the model names but the text does not contain is dropped; without a usable answer the text is read with fixed patterns against the providers' own cities and regions. The question is one sentence, so a much smaller model is enough, and the ranking is exact and repeatable. In both jobs a "not in X" (city or region) is applied in code: in `rank` the excluded providers are removed before the model sees the list. What was applied in code is reported on the heartbeat as `consumerChoice.understood` and shown on the dashboard. Code also checks the model's reading against the text: a place must be written capitalised in it, an exclusion found in the text wins, a duration needs a time word, a preference keyword decides the preference, and an amount written plainly ("16 GB", "3 ms") wins over the model's, while a unit the text never mentions is dropped. The model is always asked not to "think" first (`think: false`; `reasoning_effort: none`, retried without it on an Ollama too old for it). Default model `phi4-mini:3.8b`, chosen on the lab benchmark (`federation-tests/aibench`): with the `fields` job and these checks it read 60/60 of the benchmark requests right in 1.4 s on the host CPU; Ollama beat vLLM on CPU for single requests and memory. **On the consumer cluster (Ansible `fa_kubeai: true`, or `consumer-up.sh --kubeai`):** both run `deploy/standalone/kubeai-up.sh`, which installs KubeAI (Helm chart, open-webui off) and one `Model`, sized by model, CPUs and memory per copy (its own `fa-cpu` profile, so memory is not tied to the CPU count), engine (Ollama on CPU, vLLM when a node offers `nvidia.com/gpu`, or forced), GPUs per copy and MIN:MAX copies, and warns when the cluster has less free CPU or memory than one copy reserves; the agent uses `http://kubeai.<ns>.svc/openai/v1`. `consumer-down.sh` removes it. An Ollama model pod downloads its model when it starts (ready in about 50 s for phi4-mini) and uses about 4 GiB; on the lab's 4-vCPU, 8 GiB consumer with 2 CPUs for the model, a request takes about 8 s (both AI calls). One copy by default (`fa_kubeai_max_replicas: 1`): a second copy, and KubeAI's rollout of a changed model, need room for another pod. |

Every ranking input (price, carbon, renewable flag, capacity, coordinates) is **self-declared by the provider and verified by nobody**; only cluster identity is authenticated. The chosen ranking value is stamped on each view as `placementMetric`/`hasMetric`, which is what the migration loop (§5) later compares.

**The trained models (`--ai-job=trained`).** Two models fine-tuned for this project from the same base (phi4-mini, 3.8 B parameters), one per side. They only know the exact questions of their training, so the prompts and the layout in `internal/agent/ollama/trained.go` must not change without training again, and the model must run with a context window of 4096 tokens (above it phi4-mini switches to a mode the training never used).

- **Consumer, reading:** one call turns the request (English or Italian) into its amounts, latency limit, duration, places and preference, split by place when it asks for several. Sizes stated per machine are multiplied by the machines. A number the text does not state, or a part naming a place the text does not contain, rejects the reading (fixed patterns read the text instead); a latency limit without milliseconds in the text is dropped; an amount too large to book is refused with a message, never cut.
- **Consumer, choosing:** code first removes the providers without room for the request, outside its latency limit, or in a place it excludes ("not in X"), and computes what a small model gets wrong: the price of the whole request, the distance, the measured latency, the average carbon of the next hours. The model then ranks at most 10 offers per question, reading the fixed fields and the provider's free text; more offers are asked in groups whose best ones meet in a last question. Provider texts are flattened to one line, so a text cannot pose as another offer. Code checks the answer (only offers from the list) and puts the ranking in the order the model itself named (`checkOrder`). Providers the model leaves out do not meet the request: they are not added behind the ranking, and an empty ranking means the request waits, with the reason in its status ("no offer meets the request yet (Daily backup: none.)"). The model's short reason is reported as `consumerChoice.understood`. Decisions are cached per text, size and latency limit.
- **Provider:** one call splits an offer into the fixed fields and `other`, the text that fits none, which must be in the offer word for word.
- **Fallback:** without a usable answer the rules of the `fields` job decide.

Each question asks for temperature 0 explicitly: through the OpenAI-style API, Ollama ignores the model's own setting. In central mode the Broker's list carries no provider texts, so the model sees only the fixed fields. A provider needs its own model name (Ansible `fa_provider_ollama_model`).

**The trained models on Kubernetes.** Each side runs its model on its own cluster with KubeAI, a consumer as before (`fa_kubeai`, `consumer-up.sh --kubeai`) and a provider the same way (`fa_provider_kubeai`, `provider-up.sh --kubeai`). `deploy/ai-model/Dockerfile` puts a model into an Ollama image for CPU, an ordinary image that any registry can hold, a private one included (Ollama itself cannot pull a large model from a plain registry). `--model-image` (`--ai-model-image` in the two up scripts, `fa_kubeai_model_image` and `fa_provider_kubeai_model_image`) uses it, so a model pod downloads nothing when it starts. Reserve 6 GiB per model. What the AI uses on a provider is not taken off the capacity it lends: lower that in `agent-capacity`. The speed depends on the CPU cores the pod can use; on the lab, choosing among up to 10 offers took 1.6 s on average with 48 cores, 2.4 s with 24 and 3 s with 16.

> **Implemented in:** `cmd/broker/`, `internal/broker/api/` (`server.go` routes, `placement.go` (`BuildNodeGroups`, the I/O-free placement decision), `nodegroups.go` handler + per-policy masking, `pricing.go`, `geo.go`, `registry.go`, `advertisement.go`, `advertisement_catalog.go`, `heartbeat.go`, `reservation.go`, `instructions.go`, `middleware.go`, `tls.go`, `dashboard.go` + `dashboard_runnable.go`), `internal/broker/chunk/`, `internal/catalog/` (offer catalog: contract, Memory and Redis backends), `internal/agent/ollama/` (ConsumerChoice: prompt, LLM client, answer validation, deterministic fallback), `internal/controller/broker/` (`reservation_controller.go` phase machine + terminal GC, `clusteradvertisement_controller.go` freshness), `internal/controller/autoscaling/` (`providerinstruction_controller.go`, `reservationinstruction_controller.go`, `instruction.go`). Deployed via `config/broker/` (and, optionally for the demo, `config/catalog-redis/`).

**Region orchestrator (M3).** The same broker binary can also run as one region's provider orchestrator: deployed in that region's (provider) cluster with `config/broker-region/`, it serves only that region. The region's provider agent advertises to it, so it holds one ClusterAdvertisement, and consumers book there directly, with chunks or any amount (§6.2). The overlay is `config/broker` without its own PKI: its server certificate is issued by the federation CA mirrored from the central cluster (`fa_pki_mirror`), so consumers and the provider agent trust it and it trusts their client certificates. Ansible: `fa_region_orchestrator: true` on a provider host deploys it at `https://<host IP>:fa_region_node_port` (default 30443) and points that provider's agent at it; `fa_broker_url` on a consumer host points a consumer at it (default: the central broker). The CRDs must be current on the region cluster (the playbook applies them first): an older schema silently drops `amount` and `reservedResources`. **Edge sites** (`--site-label`, set by the overlay to `federation-autoscaler.io/site`): the whole booking must fit in one edge site, since its pods are pinned to one site. At booking time the region broker reads its own cluster's ready, schedulable nodes, groups them by that label, subtracts the active Reservations already placed on each site, and picks the site with the most free CPU that fits; none fits, it refuses with 409. The site is stored in the Reservation's `spec.site` and never returned to the consumer. A small controller (`SitePinReconciler`) then sets `status.nodeSelector` = {label: site} on the provider's copy of the booking's Liqo ResourceSlice (`rs-<reservation>`); Liqo copies it to the consumer's virtual node and every offloaded pod gets it, so the pods run only on that site's nodes. The consumer's virtual node carries the selector, so site IDs should be neutral (`s1`, `s2`). **Latency limit:** a booking may carry `maxLatencyMs` with the consumer's `consumerNetworkNode` (the network node it is attached to, consumer agent `--network-node`, Ansible `fa_network_node`) or `consumerLocation`; then a site also needs a known round-trip latency to the consumer within the limit. With a **latency table** (`--latency-table`, a JSON file `{"<network node>": {"<site>": one-way ms}}`, mounted by the overlay from the optional ConfigMap `region-latency`, Ansible `fa_region_latency_table`) and a network node found in it, the round trip is twice the table's one-way delay (e.g. the sum of the link delays along the network path). Otherwise it is estimated from coordinates (node annotations `federation-autoscaler.io/latitude` and `/longitude`; straight-line distance over 100 km per ms, the same estimate the consumer brain uses); a site with neither never qualifies. The latency to the chosen site, with its source (`table` or `coordinates`), is stored next to the site in `spec.siteLatencyMs` and `spec.siteLatencySource` (private too) and logged, limit or not. Sites with room but none close enough: 409 `LatencyLimitNotMet`; no room at all: 409 `InsufficientCapacity`. The central broker ignores the limit (its placement handles latency). **Duration:** a booking may carry `durationSeconds` and then expires that long after creation; without one, a region orchestrator keeps it until it is released (the overlay sets `--reservation-timeout=0`), while the central broker keeps its 24 h default. Ansible labels the nodes from `fa_edge_sites` and annotates their coordinates from `fa_edge_site_coordinates`. Without the flag (the central broker) nothing changes. It **only accepts or rejects** a booking, as agreed for M3: 201 when it fits; otherwise a short reason (the error `code`): `InsufficientCapacity` (409, no room), `LatencyLimitNotMet` (409, room but no site close enough), `OfferExpired` (409, the booking was made on an offer past its `offerExpiresAt`; read the catalog again), `ServiceUnavailable` (503, the region is not available); it never changes a request or proposes another one (counter-proposals are business logic, out of scope). **Site disclosure:** `--disclose-site` (Ansible `fa_region_disclose_site`, off by default) adds the edge site's name (never its coordinates) to the booking answers as `site`; off, the site stays private. **Decision time:** the orchestrator decides at once (the site pick and the capacity check are one in-memory step under a lock), well within the partner's target of about 10 s; the node itself is ready later.

> **Implemented in:** `config/broker-region/` (+ `clusterrole-sites.yaml`), `internal/broker/sites/` (site choice, latency limit), `internal/broker/geo/` (distance and latency estimate), `internal/controller/broker/sitepin_controller.go` (slice pinning), `cmd/broker/main.go` (`--site-label`, `--latency-table`, `--disclose-site`), `internal/broker/api/reservation.go` (`bookingAnswer`), `deploy/ansible/roles/fa_region/`, `deploy/ansible/roles/{fa_provider,fa_consumer}/` (`brokerUrl`), `deploy/ansible/group_vars/all.yaml` (`fa_region_orchestrator`, `fa_region_node_port`, `fa_broker_url`, `fa_region_latency_table`, `fa_network_node`, `fa_region_disclose_site`).

---

### 4.2 gRPC Server (consumer cluster)

Implements the Cluster Autoscaler `externalgrpc` cloud-provider contract. It has **no Broker client and no Broker credentials**; every RPC is served from calls to the Consumer Agent's local REST API (`--agent-local-api-url`). It also hosts two reconcilers: `VirtualNodeState` projection (§6) and the manual `ResourceRequest` flow with its migration loop (§5).

A **2-second read cache** in front of the node-groups fetch collapses CA's burst of per-loop calls (`NodeGroups`, `NodeGroupTargetSize`, ...) into a single Broker round-trip, keeping one CA scan safely inside the Broker's per-cluster rate limit.

**RPC behavior (14 of 15 implemented):**

| RPC | Behavior |
|---|---|
| `NodeGroups` | Maps the (already policy-masked) node-group views to proto: one group per provider × chunk type, `minSize 0`, `maxSize` = that provider's chunk count as this consumer sees it. |
| `NodeGroupForNode` | Returns the group for one of our virtual nodes, or an empty group ID for nodes that are not ours (CA then ignores them). |
| `NodeGroupTargetSize` | Returns **`currentReserved`**: the number of chunks **this consumer** holds on that provider, including ones still peering. Counting only materialised nodes would report 0 during the ~100 s peering window and make CA re-request nodes up to `maxSize`. It never includes other consumers' chunks on the same provider: the Broker (and the local brain) report `currentReserved` = own chunks and `maxSize` = own + the provider's free chunks, so head-room is the provider's free capacity while CA's target matches the nodes it actually has. |
| `NodeGroupIncreaseSize` | Fans out **delta separate single-chunk reservations** (`POST /local/reservations`, id `res-<uuid>` each) and returns; it does not wait for peering. One reservation = one chunk = one node. Partial failures are surfaced as an error so CA retries. |
| `NodeGroupDeleteNodes` | Maps each node name to its reservation via `GET /local/virtual-nodes`, then issues one `DELETE /local/reservations/{id}` per distinct reservation. |
| `NodeGroupDecreaseTargetSize` | Rejects non-negative deltas; otherwise a no-op, because target size counts reservations and this model has no phantom instances to cancel. |
| `NodeGroupNodes` | Returns instances with **`Instance.Id = the node's `spec.providerID`** (`liqo://…`), which is what CA's cluster-state tracker matches on. Nodes are reported only once both the virtual-node name and providerID are known; VirtualNodeState phases map to instance states. |
| `NodeGroupTemplateNodeInfo` | Builds a chunk-sized template `v1.Node` (never nil): Liqo label `liqo.io/type=virtual-node`, taint `virtual-node.liqo.io/not-allowed:NoExecute`, topology labels, providerID `liqo://<provider>/<group>`. |
| `PricingNodePrice` | Broker-computed per-chunk cost × the requested time window; 0 for unpriced providers. Informational: CA's expander is neutral and never price-selects (that is the Broker's job via masking). |
| `PricingPodPrice` | Constant 0. |
| `GPULabel` / `GetAvailableGPUTypes` | `nvidia.com/gpu`; GPU node groups keyed by provider. |
| `Refresh` / `Cleanup` | No-ops; the server keeps no long-lived state to refresh. Node-group reads go through the 2 s cache; the other RPCs fetch fresh through the agent. |
| `NodeGroupGetOptions` | **Unimplemented** (the one opted-out RPC; CA falls back to its own flag defaults such as `--max-node-provision-time`). |

The vendored proto under `internal/grpcserver/protos/` is kept wire-compatible with cluster-autoscaler v1.32.0 **and** ≥ v1.35: the peer fields those generations send (`nodeBytes`, `pod_bytes`, `startTimestamp`/`endTimestamp`) are mirrored alongside the older typed fields, and the server fills/accepts both shapes (see §8.3). `NodeGroupAutoscalingOptions` is the exception — it stays on the 1.32 numbering and is wire-incompatible with CA ≥ 1.35, safe only while `NodeGroupGetOptions` stays unimplemented. A mismatch on the filled fields surfaces as a nil-pointer panic inside CA, so bump the proto only in lock-step with the deployed CA image tag.

> **Implemented in:** `cmd/grpc-server/`, `internal/grpcserver/` (`server.go` incl. the 2 s cache, `rpc_readonly.go`, `rpc_mutating.go`, `rpc_lifecycle.go`, `nodetemplate.go`), `internal/grpcserver/agentclient/` (typed local-API client), `internal/grpcserver/protos/`, `internal/controller/autoscaling/{virtualnodestate,resourcerequest}_controller.go`. Deployed via `config/grpc-server/`.

---

### 4.3 Consumer Agent (consumer cluster)

One replica, `strategy: Recreate`, no leader election. The consumer cluster's **single point of contact** with the Broker: an outbound-only mTLS client plus a cluster-local REST API for the gRPC server (bound to `:9090`; loopback by default, exposed as a ClusterIP Service in the deployed overlays). No externally reachable listener, apart from health probes and the optional config console (NodePort 30445, §4.8).

**Local API (consumed by the gRPC server):**

| Method | Endpoint | Description |
|---|---|---|
| GET | `/local/nodegroups` | Synchronous proxy of the Broker's `GET /api/v1/nodegroups` (central mode), or built by the local brain from the catalog (`--brain=local`, see below). Optional query parameters describe one ResourceRequest: `maxLatencyMs` (its `latencyBound`; the local brain applies it over the ConsumerPolicy bound, the central Broker ignores it), `prompt` (its own plain-language text: the local AI ranks the providers for it; in local mode the brain then returns every provider unmasked, in central mode it applies only while the Broker serves the ConsumerChoice list) and `needCpu` / `needMemory` / `needGpu` (its size, for the size-aware ConsumerChoice mask). A malformed value is a 400. The response may carry `waiting` (see ConsumerChoice in §4.1). When the response is a latency shortlist, the agent UDP-probes the candidates (5 probes, 300 ms timeout, median, 15 s result cache) and re-masks to the measured winner before returning. |
| POST | `/local/reservations` | Forwards to the Broker's `POST /api/v1/reservations` synchronously; the Broker's HTTP status, error code, and message pass through (the optional error `details` object is dropped in transit). In local mode a 409 `InsufficientCapacity` also marks that provider full for 30 s, so the next decision moves on. |
| DELETE | `/local/reservations/{id}` | Forwards to the Broker's `DELETE /api/v1/reservations/{id}` synchronously. |
| GET | `/local/reservations/{id}` | One booking's current state, from the broker that holds it (`GET /api/v1/reservations/{id}`). The ResourceRequest controller uses it to see a booking that failed after it was accepted. |
| GET | `/local/virtual-nodes` | Lists the local `VirtualNodeState` resources as views (node name falls back to the CR name while still `Creating`). |
| GET | `/healthz` | Liveness. |

**Who decides (`--brain`).** With `--brain=central` (the default) the Broker makes the placement decision, as described in §3. With `--brain=local` the agent decides itself, in `internal/agent/consumer/brain`: it reads the provider offers from the catalog, keeping only those whose `serviceType` is `liqo-virtual-node`, its own reservations (`GET /api/v1/reservations`), and its `ConsumerPolicy` (policy plus optional `latencyBound`), then runs the same placement core the Broker uses (`BuildNodeGroups`). Each provider's sites are pooled into one node group; free chunks are counted per site; for an offer that carries only **capacity levels** (a region in the regional model, `--offer-capacity=levels`), the free chunks are an estimate from the lower of its CPU and memory levels (`high` 4, `medium` 2, `low` 0), a GPU level makes the group GPU-typed, and the view carries the levels as `capacityLevels`: the region's orchestrator accepts or refuses the exact amount at booking time. Under Standard a `high` region is therefore preferred to a `medium` one; `CurrentReserved` is this consumer's own chunks (never another consumer's). Location, prices, carbon, the probe endpoint and the offer's `validitySeconds` come from the provider's lead site (the one with the most free chunks); the validity reaches the view as `guaranteedSeconds` (0 when the offer states none) and the AI as `guaranteedHours`, so a request that says how long it needs the resources ("for 3 hours") prefers providers whose guarantee covers it. The provider's name, currency, SLA, capacity levels and free text (the offer's `extra`) reach the view as `offer`, read only by the AI and by people. The offer's `ttlSeconds` needs nothing here: the catalog already drops an expired offer, whatever its TTL. Booking still goes through the Broker in both modes. The provider the final view leaves growable (after any latency re-mask or ConsumerChoice masking) is remembered and reported on the heartbeat as `chosenProvider` with `decidedBy: "local"`, so the Broker dashboard shows local decisions too. `--brain=local` needs `--catalog-addr`, the Redis catalog the brain reads offers from (read-only, `catalog:offer:*`, 2 s timeouts so an unreachable Redis fails the read fast instead of stalling the autoscaler). Both come from `agent-config` (`brainMode`, `catalogAddr`); Ansible sets them per consumer with `fa_brain` and `fa_catalog_addr`, so central and local consumers can share one federation.

**Broker-facing loops:** a 1 s `GET /api/v1/instructions` poll dispatching to instruction handlers, and a 15 s `POST /api/v1/heartbeat` carrying the current `ConsumerPolicy` (re-read every beat, so a policy change takes effect within ~15 s), the auto-discovered location (node IP resolved from `NODE_NAME` or `--advertised-ip`, geolocated via mock-geo when configured), and, for the dashboard, the latest measured RTTs plus the chosen provider (in local mode the brain's pick, marked `decidedBy: "local"`). It also carries the latest ConsumerChoice decision as `consumerChoice`: the user's request, the ranking the agent acts on (best first), whether the model made it (`ai`) or the deterministic fallback did (`fallback`), and, for a decision made for a ResourceRequest's own text (`perRequest`), the size it asked for (`requested`). A decision for the ConsumerPolicy's text is sent only while that policy is ConsumerChoice; a per-request one always. The ranking is the one the loopback API logged (`ConsumerChoice selection finished`) and it is sent in both brain modes; the Broker only displays it.

**Instruction handlers** (all idempotent by construction; re-runs tolerate already-existing or already-deleted objects):

| Instruction | What the handler does |
|---|---|
| `Peer` | Store the inlined kubeconfig as Secret `kubeconfig-<reservation>`; run `liqoctl peer --remote-kubeconfig <file> --gw-server-service-type NodePort --create-resource-slice=false` (10 min timeout). `NodePort` because Liqo's default `LoadBalancer` gateway hangs at `<pending>` on clusters without an LB provisioner; `--create-resource-slice=false` because **the agent owns the ResourceSlice**. Then create exactly one `ResourceSlice` named `rs-<reservation>` in the provider's Liqo tenant namespace, carrying the `liqo.io/replication`, `liqo.io/remoteID`, `liqo.io/remote-cluster-id` labels and the `liqo.io/create-virtual-node` annotation (without all four, Liqo never builds the node). Liqo names the virtual node after the slice, which is why one reservation yields exactly one node. Finally create the matching `VirtualNodeState` (`vns-<reservation>`) and post the result. `NamespaceOffloading` is **not** touched: it is a per-namespace singleton literally named `offloading` (Liqo's webhook hardcodes the name), operator-stamped and shared by all reservations in the namespace. |
| `Unpeer` | Delete the `VirtualNodeState`, delete the `ResourceSlice`, and, only when the instruction says this was the **last chunk** borrowed from that provider, run `liqoctl unpeer` (60 s timeout, tolerant of already-unpeered) and delete the leftover `ForeignCluster` shell. Always delete the kubeconfig Secret. |
| `Cleanup` | Same local teardown (VirtualNodeState, ResourceSlice, Secret) **without** running `liqoctl`, for cases where the provider may be unreachable. |
| `Reconcile` | Return a snapshot of local `VirtualNodeState`s. Defined and handled, but the Broker does not emit `Reconcile` instructions yet (§11). |

**Several brokers (M3).** One consumer agent talks to its home broker (`--broker-url`: the central broker in M1 and M2) and to every region orchestrator it books at, through a broker pool. A booking goes to the provider's booking address: the one set by hand (`--booking-endpoints provider=https://host:port,...`, Ansible `fa_booking_endpoints`), which wins, else the `bookingEndpoint` of the provider's catalog offer (local mode: the brain passes every offer's address to the pool on each decision; an address equal to the home broker's means the home broker), else the home broker. Heartbeats go to every broker, and a new broker gets one before its first booking (a broker refuses bookings from a consumer it has not heard from). The poll loop fetches instructions from every broker in turn, so handlers still run one at a time, and each result goes back to the broker that sent the instruction. A release goes to the broker holding the booking; the reservations list merges all brokers'; node groups still come from the home broker. The learned brokers are saved in the `agent-brokers` ConfigMap, so a restarted agent polls them again and finds its bookings there. Agents still only call out. **Refusal and silence:** a refusal (an answer with a reason code) is passed back as it is and nothing is booked elsewhere for that request; no answer at all (no response, a gateway error or timeout) is not a refusal: after the client's retries with the same reservation ID, the agent asks that broker for the booking (`GET /api/v1/reservations/{id}`) and returns it when it exists, so a lost reply never leads to a second booking. A booking with a latency limit gets the consumer's own coordinates added, every booking gets its network node when one is set (`--network-node`), and a ResourceRequest's `duration` and `latencyBound` travel with each of its bookings. A ResourceRequest with a `duration` records the end in `status.expiresAt`; at that time it turns `Expired` (its bookings are released, a no-op for ones the broker already ended) instead of waiting for a node that will not come back.

> **Implemented in:** `cmd/agent/`, `internal/agent/consumer/` (+ `heartbeat/`, `localapi/` (incl. `query.go`, the per-request query, and the per-text ConsumerChoice cache), `brain/` local placement decision (reads offers through `internal/catalog`; capacity levels in `nodegroups.go`, booking addresses passed to `internal/agent/brokers` `LearnBookingEndpoint`), `latency/` UDP prober, `instructions/` Peer/Unpeer/Cleanup/Reconcile + `liqo.go` + `virtualnodestate.go` + `secrets.go`), `internal/agent/{client,poller,health,nodeip,geo}/`, `internal/agent/brokers/` (the broker pool). Deployed via `config/agent/consumer/` (`--role=consumer`).

---

### 4.4 Provider Agent (provider cluster)

One replica, `strategy: Recreate`. **Outbound only**: no local listener at all (apart from health probes and the optional console); nothing inside the provider cluster calls it.

**Advertisement loop (every 30 s, doubles as heartbeat):** snapshots the allocatable of Ready, non-cordoned nodes; applies the optional capacity cap from `--capacity-file` (percentages or fixed quantities, it can only lower what is advertised); re-reads `--price-file` and `--renewable-file` (so repricing and the renewable flag are live, no restart; the deploy tooling creates these ConfigMaps, and the capacity one, only when missing, via the `federation-autoscaler.io/operator-settings` label, so a re-deploy keeps what the operator or the console set); resolves its node IP and geolocates it via mock-geo (`--advertised-ip`, when set, replaces the IP for geolocation only); fetches the carbon forecast for the discovered region via mock-eco (cached 1 h, forecast preferred, single current value as fallback); and advertises everything, including the UDP probe endpoint `<nodeIP>:<--probe-udp-port>` that latency-policy consumers will probe (always the node's own IP, so it stays reachable when `--advertised-ip` steers the location; the override is used only if the node IP cannot be discovered) (a stock `udpecho` responder runs behind a UDP NodePort, 30100 in the overlays). Every optional input is best-effort: a missing file or failed lookup just omits that field, which makes the provider rank last for the corresponding policy.

**Own offer (with `--catalog-addr`, off by default):** after every accepted advertisement the provider writes its own offer to the Redis catalog, one offer per region. The agent fills it in: the provider's name from `--provider-name` (required with `--catalog-addr`: without it the agent stops at start-up), the region as the site ID from `--region-id` (default `default`), the service type `liqo-virtual-node`, its `--broker-url` as the booking endpoint, and `EUR` per `hour` when the offer has prices. The offer's other terms come from `--offer-file` (ConfigMap `agent-offer`, written by the console's offer panel, re-read on every write): the Advertise switch, the prices' currency (default `EUR`), the SLA level, the expected latency, the guaranteed booking time (`validitySeconds`) and `other`, the provider's free text, one piece per entry, written to the offer's `extra` as `other-1`, `other-2` and so on (at most 20 pieces of 256 characters). With `--offer-capacity=levels` (`agent-config` `offerCapacity`; the `fa_provider` role sets it for a region orchestrator's provider) the offer carries only the capacity levels, never the exact free amounts, as the partner asked for regions; the default `exact` writes both. The capacity is the **free** capacity: the advertised resources minus the reserved chunks and the exact-amount bookings (a region's bookings), which the Broker returns in the advertisement response (`reservedChunks`, `reservedResources`). The agent also gives each advertised resource a level from its free share (free ÷ advertised): `high` above 50 %, `medium` from 20 to 50 % (both ends included), `low` below 20 %. The offer expires after 90 s unless refreshed, so an agent that stops disappears by itself. The Broker also returns the provider's current reserved chunk count (`reservedChunks`, absent when unknown) in every instruction poll response (every second by default). When it differs from the count in the offer written last, the provider rewrites the offer at once from its last advertisement, instead of waiting for the next 30 s cycle. A write is best effort and bounded to 2 s: a failure is logged, never stops the loop, and is retried by the next poll or advertisement; an advertisement the Broker rejected is not published. The poller only wakes the publisher and never waits for Redis, but it runs the instruction handlers one after another, so a long `liqoctl` call delays the rewrite. An older Broker does not send the count, so only the 30 s refresh applies there: update the Broker first. Ansible sets this up with `fa_catalog`: it points every provider at `fa_catalog_addr` and writes its `fa_provider_name` and `fa_region_id` (set per host in the inventory) into `agent-config`; the `fa_provider` role stops before deploying anything when the name is empty. The Broker writes no offers.

**Instruction handlers:**

| Instruction | What the handler does |
|---|---|
| `GenerateKubeconfig` | Run `liqoctl generate peering-user --consumer-cluster-id <id>` (60 s timeout) and post the resulting scoped kubeconfig as the instruction result. The peering user is a **per-(consumer, provider) singleton**: a second generate for the same pair fails with "already exists", and the handler deliberately does not self-heal by deleting and re-creating (that would mint a new identity and invalidate the credential sibling reservations already use). The Broker avoids re-issuing the instruction instead (§9.2). |
| `Cleanup` | Run `liqoctl delete peering-user --consumer-cluster-id <id>` (30 s timeout); "not found" counts as success. Emitted only when the last reservation between that consumer and this provider ends. |
| `Reconcile` | Return a capacity snapshot: cluster IDs plus summed allocatable (prices, location, and carbon are not included). Defined and handled; not emitted by the Broker yet (§11). |

> **Implemented in:** `internal/agent/provider/` (+ `advertise/publisher.go` (own offer: `publishOffer`, `NotifyReserved`), `advertise/capacity.go` (capacity levels), `snapshot/`, `instructions/`), shared `internal/agent/{client,poller,health,nodeip,geo,eco}/`. Deployed via `config/agent/provider/` (`--role=provider`, `--catalog-addr`, `--provider-name`, `--region-id`, price/capacity/renewable ConfigMaps, `udpecho.yaml`). `liqoctl` (pinned by `LIQOCTL_VERSION` in the Makefile, currently v1.1.2) is prefetched on the build host and copied into the agent image; `--offer-capacity` in `cmd/agent/main.go` (`offerLevelsOnly`); offer terms and the Advertise switch in `internal/agent/offerterms/` (`config/agent/provider/offer-configmap.yaml`), read by `advertise/publisher.go` (`loadOfferTerms`).

---

### 4.5 Cluster Autoscaler (consumer cluster)

Upstream, unmodified, `--cloud-provider=externalgrpc` pointed at the gRPC server. Demo configuration (Ansible defaults): `--expander=least-waste`, `--scan-interval=10s`, `--scale-down-enabled=true`, `--scale-down-unneeded-time=1m`, image `registry.k8s.io/autoscaling/cluster-autoscaler:v1.32.0`.

The expander is deliberately **not** `price`. Provider selection belongs to the Broker's per-consumer masking; under masking only the chosen provider has head-room anyway, so any neutral expander works and CA stays metric-agnostic for every consumer regardless of policy.

> **Implemented in:** upstream `cluster-autoscaler` (unmodified); deployment templates in `deploy/ansible/roles/cluster_autoscaler/` (demo) and `test/e2e/bootstrap/cluster_autoscaler.go` (e2e).

---

### 4.6 Liqo (consumer and provider clusters)

Upstream, unmodified. Provides peering (network + identity) and virtual nodes. Resources used: `ResourceSlice` (created by the Consumer Agent, one per reservation; the slice name becomes the virtual-node name), `VirtualNode`/`v1.Node` (materialised by Liqo), `ForeignCluster` (the peering record; its leftover shell is deleted on last-chunk unpeer), and `NamespaceOffloading` (the operator-stamped per-namespace singleton that lets pods actually run on virtual nodes; the deploy scripts create one for `default` only when none exists, with no cluster selector on Liqo v1.0/v1.1 and with `liqo.io/remote-cluster-id Exists` on newer Liqo, which rejects an empty one; not `liqo.io/type`, which a just-created virtual node lacks while Liqo evaluates the selector, so the mapping would flip and abort offloaded pods). Target version: Liqo v1.3.0, matching the `liqoctl` bundled in the agent image (`LIQOCTL_VERSION`). Peering is on demand: established the first time a consumer borrows from a given provider, torn down when the last chunk goes back.

> **Implemented in:** upstream Liqo (see `../liqo/`); shelled out to via `liqoctl` from the two agents; the materialised `v1.Node` is observed by `internal/controller/autoscaling/virtualnodestate_controller.go`; the `NamespaceOffloading` stamp in `deploy/ansible/roles/fa_consumer/tasks/main.yaml` and `deploy/standalone/consumer-up.sh` (+ `manifests/namespaceoffloading*.yaml`).

---

### 4.7 Mock Services (mock cluster, optional)

Two tiny in-repo HTTP services stand in for a commercial geo-IP API and a grid-carbon API, so the eco and latency policies are demonstrable without external accounts. Only **agents** call them, during their normal advertisement/heartbeat cycles; the Broker never does.

| Service | Endpoint | Returns |
|---|---|---|
| `mock-geo` (:8080, NodePort 30080) | `GET /json/<ip>` | ip-api.com-style location by longest-prefix CIDR match over a built-in table (the demo's private subnets map to 12 real cities with real coordinates). |
| `mock-eco` (:8081, NodePort 30081) | `GET /carbon?region=` and `GET /carbon/forecast?region=` | Current-hour and 24-hour gCO2eq/kWh series from built-in per-region daily profiles (for example Quebec ~18-43, Mumbai ~640-780). Values vary with the wall-clock hour. |

One discovered location drives both policies: the region code from mock-geo keys the mock-eco carbon lookup, and the coordinates feed the latency shortlist. Omitting `--mock-geo-url`/`--mock-eco-url` disables the lookups and those policies simply apply no preference.

> **Implemented in:** `cmd/mock-geo/`, `cmd/mock-eco/`, `internal/mockgeo/server.go`, `internal/mockeco/server.go`; deployed via `config/mock-{geo,eco}/` and the Ansible `fa_mocks` role (`demo-up.sh --mocks <ip>`).

---

### 4.8 Dashboards and Consoles

Three browser surfaces, all plain HTTP, none on the control-plane critical path:

- **Broker dashboard** (read-only, leader-served, `:9444` / NodePort 30444): live view of advertisements (cost, weighted carbon, region, renewable), reservations, the instruction machine, chunk capacity totals, and registered consumers with policy, chosen provider, and measured RTT ("decided locally" for a `--brain=local` consumer), plus, for a ConsumerChoice consumer, its request in plain language and the ranking made from it (marked AI or fallback, with what was understood and applied in code), and whether it was for a reservation (with the size asked for) or for the autoscaler. Never shows credentials.
- **Liqo dashboard** (third-party, deployed by Ansible on the consumer): peerings, virtual nodes, offloaded pods.
- **Agent config consoles** (read/write, **unauthenticated**, NodePort 30445, demo-grade): the consumer console has a **plain-language request panel** (one text, an optional amount, and a switch: **Reserve now** creates a `ResourceRequest` carrying the text, no autoscaler involved; **On demand** sets the ConsumerPolicy to ConsumerChoice with the text and applies a workload of one pod per node, pinned to borrowed nodes, so the Cluster Autoscaler borrows the same nodes). The local AI reads the amount from the text (CPU, memory, GPU, or a number of nodes; nothing stated means one node; at most four) and any latency **limit** written as a number of milliseconds ("at most 3 ms"; a wish like "lowest latency" is not a limit, and a limit the text does not write as "<number> ms" is dropped even if the model returns one). The limit becomes the reservation's `latencyBound` (Reserve now) or the ConsumerPolicy's (On demand, cleared on release), so in local mode providers measured slower are excluded. the panel's fields override it, and the panel shows what was understood and the live status. A Reserve now request asking for several places ("2 VMs in Turin and 1 VM in Frankfurt") is split by the local AI into one request per place, each complete on its own (shared conditions such as a latency limit are repeated), and placed as linked `ResourceRequest`s (label `federation-autoscaler.io/request-group`); every part is understood and sized before any is created, so one part that cannot be placed rejects the whole request. The model is asked only when the text names two or more places joined by "and" or a comma, a part naming a place the text does not contain is rejected, and without a model or with the amount fields filled the request stays whole; the panel shows each part with the whole request and a Release all parts button. Several Reserve now requests can be active at once, each listed with its own Release button (On demand: one at a time, since it uses the consumer's single policy text; Release all removes everything). What a request understood is kept as annotations on its own object, so the list survives page reloads and agent restarts. The console also sets the placement policy, toggles the demo workload, and manages console-owned manual `ResourceRequest`s; the provider console sets prices, capacity caps, and the renewable flag by writing the same ConfigMaps the samples do, effective on the next heartbeat/advertisement. The provider console also has an **offer panel** (AI on the provider, phase 1): guided by a short list of what to mention and an example, the admin writes the offer in plain words ("0.02 euro per core and 0.003 euro per GB, solar powered, gold SLA, about 5 ms, bookings guaranteed for 2 days") and the local AI (`--ollama-url` on the provider; Ansible `fa_provider_ollama_url`) reads it into the offer's fields: prices per hour per core, per GB and per GPU with their currency (EUR, USD or GBP), renewable energy, the share of CPU and memory to lend (1 to 100 %), the service level (gold, silver or bronze), the expected latency (an estimate) and how long a booking is guaranteed. Code keeps only what the text supports (a number must be written in it, a share must be 1 to 100, renewable needs a word about energy, a currency, level, `ms` or time word must be in the text), and without a model fixed patterns read it. With `--ai-job=trained` the model also keeps what fits no field, word for word ("also in the offer, as written"), and the admin approves both parts; an approved offer replaces the earlier free text, so a promise it no longer makes leaves the catalog. **Understand** shows the offer as the catalog will see it (the reading over the current settings; provider name and region read-only, set at install; capacity is added automatically) and marks the required terms still missing: prices are optional (a provider may have none, and a missing price is never read as free: under a price preference, providers without a price come after every priced one), but when there are prices, their currency is required. **Approve and advertise** (refused while something is missing) writes only what the text states, keeping the rest (prices, shares and renewable in their ConfigMaps, the other terms in `agent-offer` / `offer.yaml`), and turns the **Advertise switch** on. The switch (`advertise` in `offer.yaml`, also a toggle on the panel) decides whether the provider writes its offer to the catalog: off, nothing is written and the offer leaves the catalog within 90 s, while bookings already made stay; unset means on, so M1 and M2 providers keep advertising, while a region orchestrator's provider starts with it off (`fa_provider`) until its admin approves an offer. Discovered location is shown read-only. A separate listener from the consumer's local API, which remains the gRPC server's trust boundary.

> **Implemented in:** `internal/broker/api/dashboard.go` + `dashboard_assets/`, `internal/agent/console/` (role-gated routes, embedded HTML, `request.go` the plain-language request panel, `offer.go` the offer panel with its preview, required terms and Advertise switch), `internal/agent/ollama/amount.go` (reading the amount from the text), `internal/agent/ollama/offer.go` + `internal/agent/console/offer.go` (the provider's offer in plain words), `config/broker/service.yaml`, `config/agent/{consumer,provider}/console-service.yaml`.

---

## 5. Manual Reservations and Migration

Besides the CA-driven path, an operator (or the consumer console) can reserve capacity directly by creating a **`ResourceRequest`** on the consumer cluster: "I want 2 CPU / 4 Gi of borrowed capacity", without any pending pods. The reconciler for it runs inside the gRPC server binary.

**Flow.** The reconciler rounds the requested resources up to whole chunks (nodes), picks the provider exactly as a scale-up would (through the policy-masked node-group view, so the consumer's policy applies, passing the request's size so the choice skips providers that cannot hold it), and makes **one single-node reservation per node** on that provider: `mr-<uid>`, then `mr-<uid>-c1`, `mr-<uid>-c2`, ... (at most 4 per request; more stays `Pending` with an explanatory message). It is all or nothing: if one node cannot be reserved, the ones already made are released and the request fails and is retried. Once peered, each borrowed node is annotated `cluster-autoscaler.kubernetes.io/scale-down-disabled=true` so CA never reclaims a manually held node, and labelled `federation-autoscaler.io/held-by=<request>` so other workloads can avoid capacity held for this request (the console's On demand workload does), and the request reaches phase `Active` when **every** node is up ("k of N virtual nodes ready" meanwhile).

**At a region that decides itself** (its offer shows only capacity levels, `capacityLevels` on the view): the request is not cut into chunks but booked as **one reservation of the exact amount** (`resources`, `mr-<uid>`), and the region's orchestrator accepts it on one edge site or refuses it with a reason; the request fits such a region when its levels leave room and, for a GPU request, its GPU level is not `low` (`brokerapi.GroupFits`, shared with the consumer's size-aware masking). Such a booking is never migrated, nor is a chunk booking migrated to a region. **A refusal is reported, not retried** (decided 25 Nov: "a refused booking: report it and stop"): when the broker refuses with a reason (`InsufficientCapacity`, `LatencyLimitNotMet`, `OfferExpired`, `ServiceUnavailable`), the request turns `Failed` with "refused by <provider>: <reason>" and is not tried again, on that provider or another; the user decides what to do. A booking that got no answer is not a refusal and is retried every 30 s. **A booking that fails after it was accepted** (for example its peering step fails, so the broker's reservation turns `Failed`) is handled the same way: while waiting for the node, the controller reads each booking's state (`GET /local/reservations/{id}`); when one has failed, it releases the request's bookings and turns `Failed` with "booking failed at <provider>: <the broker's message>", not tried again. On the autoscaler's side, the local brain treats a provider holding one of the consumer's failed bookings like a full one (listed, not growable), so the autoscaler stops booking there; the broker drops a failed booking after 15 minutes, and the provider can then be tried again.

**Plain-language requests.** A request may carry its own text (`spec.userPrompt`, e.g. "I want the clusters closest to me"). The local AI then ranks the providers for that text alone (ConsumerChoice), whatever the ConsumerPolicy says, and the request lands on the first-ranked provider that can hold it. Such a request is self-contained: only its own latency limit applies, never the ConsumerPolicy's (which an On demand request may have set). While the AI is answering, the request stays `Pending` with "the AI is choosing a provider" and retries every 3 s. This is how the consumer console's **Reserve now** mode works. Deleting the `ResourceRequest` releases the reservation (a finalizer guarantees it). Phases: `Pending → Reserved → Active`, plus `Migrating` and `Failed`.

**Re-evaluation and migration.** Every `--re-eval-interval` (default 1 h, `0` disables; the interval also serves as the anti-flap floor, since two migrations can never be closer together than one interval), the reconciler re-ranks providers for each `Active` manual reservation:

- Only **stable-metric** policies participate: Price, Eco, Latency, as reported by the response's `appliedPlacement`. Standard produces no comparable per-provider metric and never migrates. Neither does a request with its own text (the AI placed it; asking again would only re-run the model), a multi-node request, nor a booking at a region that decides itself.
- Migration triggers when the current provider has dropped out of the view, or a candidate is **strictly better** on the stamped `placementMetric` (with a small epsilon). A **self-occupancy guard** prevents the classic feedback loop where a reservation is migrated away from a provider that only looks full because of its own chunk.
- Migration is **break-before-make**: release the old reservation, enter phase `Migrating`, mint a fresh id `mr-<uid>-m<N>`, re-rank against the post-release state, and peer the winner. Pods on the old node are evicted and rescheduled by Kubernetes; a short capacity gap is accepted in v1. `migrationCount` on the status counts the moves. `NamespaceOffloading` is untouched throughout.

CA-driven reservations (`res-*`) are placed once and never revisited; re-evaluation is manual-only in v1.

> **Implemented in:** `api/autoscaling/v1alpha1/resourcerequest_types.go`, `internal/controller/autoscaling/resourcerequest_controller.go` (`pickProviderAndSize`, `reserveBlocks`, `reserveAmount`, `holdReservation`, `failedBooking`, `maybeStartMigration`, `completeMigration`), `internal/agent/consumer/brain/reservations.go` (`notGrowable`), `internal/broker/chunk/fit.go` (`CountFor`), `internal/broker/api/regionfit.go` (`GroupFits`, `RegionDecides`), `internal/agent/consumer/localapi/query.go` (the per-request query), wired in `cmd/grpc-server/main.go` (`--re-eval-interval`, also settable via `FA_REEVAL_INTERVAL` / `demo-up.sh --reeval-interval`). Sample: `deploy/ansible/samples/resource-request.yaml`.

---

## 6. Custom Resources

Seven CRDs in two groups, all `v1alpha1`, all namespaced (default namespace `federation-autoscaler-system`):

| Group | Kinds | Live on |
|---|---|---|
| `broker.federation-autoscaler.io` | `ClusterAdvertisement`, `Reservation` | central cluster |
| `autoscaling.federation-autoscaler.io` | `ProviderInstruction`, `ReservationInstruction` (central); `ConsumerPolicy`, `ResourceRequest`, `VirtualNodeState` (consumer) | see per-kind |

The agent binary owns **no** CRDs; it is a pure HTTP client (it does read `ConsumerPolicy` and write `VirtualNodeState` on the consumer).

### 6.1 ClusterAdvertisement (central)

One per provider, upserted from each 30 s advertisement.

```yaml
apiVersion: broker.federation-autoscaler.io/v1alpha1
kind: ClusterAdvertisement
metadata:
  name: provider-1
  namespace: federation-autoscaler-system
spec:
  clusterId: "provider-1"          # = mTLS certificate CN = Liqo cluster ID
  liqoClusterId: "provider-1"
  clusterType: "standard"          # standard | gpu (any GPU present => the whole provider is a gpu pool)
  resources:
    allocatable: { cpu: "8", memory: "16Gi" }
  topology:                        # auto-discovered via mock-geo; region also keys the carbon lookup
    region: "QC"
    city: "Montreal"
    latitude: 45.6085
    longitude: -73.5493
  unitPrices: { cpu: "0.020", memory: "0.003" }   # optional, per core-hour / GiB-hour; omitted => unpriced
  carbonIntensity: 25.0            # optional gCO2eq/kWh, current hour
  carbonForecast: [25.0, 28.5, …]  # optional, next 24 h, current hour first (Eco ranks on the first 6)
  capacityScalePercent: { memory: 50 }  # optional; recorded only for caps below 100 % (full donation is omitted)
  capacityFixed: { memory: "8Gi" } # optional; informational record of fixed caps
  renewable: true                  # optional, self-declared (Standard composite bonus)
  probeEndpoint: "172.23.7.10:30100"  # optional UDP echo endpoint for latency probing
status:
  lastSeen: "2026-07-22T10:30:00Z"
  available: true                  # flipped false after 90 s of silence
  totalChunks: 4                   # chunks in allocatable minus reservedResources
  reservedChunks: 1
  reservedResources: { cpu: "3", memory: "6Gi" }   # sum of active Amount reservations; omitted when none
  availableChunks: 3
```

Fixed-size chunks and Amount reservations (§6.2) share the provider's capacity: `totalChunks` counts the chunks in the advertised capacity minus `reservedResources`, and an amount fits only in what is left after the reserved chunks and the other amounts, so the same CPU is never sold twice.

### 6.2 Reservation (central)

One per borrowed node. `chunkCount` is always 1; the API rejects anything larger.

Two kinds:
- **Chunk** (the default): one fixed-size chunk; `resources` is the chunk's size. Counted in the provider's `reservedChunks`. This is what Cluster Autoscaler books.
- **Amount** (`amount: true`): any CPU and memory amount, one virtual node of exactly `resources` (the consumer agent sizes the Liqo slice from it). Counted in the provider's `reservedResources`, never part of a node group, so Cluster Autoscaler never sees it. Meant for direct bookings in M3; nothing in M1 and M2 sends it yet.

```yaml
apiVersion: broker.federation-autoscaler.io/v1alpha1
kind: Reservation
metadata:
  name: res-7f3a…                  # from the X-Reservation-Id header; manual ones are mr-<uid>[-m<N>]
  namespace: federation-autoscaler-system
spec:                              # immutable once written
  consumerClusterId: "consumer-1"
  providerClusterId: "provider-1"
  consumerLiqoClusterId: "consumer-1"
  providerLiqoClusterId: "provider-1"
  chunkCount: 1
  chunkType: "standard"
  resources: { cpu: "2", memory: "4Gi" }   # one chunk, or the requested amount
  amount: false                    # true for an Amount reservation
  site: ""                         # region orchestrator only: the chosen edge site; never returned to the consumer
  durationSeconds: 0               # the consumer's requested duration; 0 = the broker default
  namespaces: ["default"]
status:
  phase: Peered      # Pending | GeneratingKubeconfig | KubeconfigReady | Peering | Peered
                     # | Unpeering | Released | Expired | Failed
  createdAt: "2026-07-22T10:30:00Z"
  expiresAt: "2026-07-23T10:30:00Z"   # createdAt + durationSeconds, else + --reservation-timeout (default 24h); absent = never
  virtualNodeNames: ["rs-res-7f3a…"]  # the node is named after the ResourceSlice
  terminatedAt: null                  # stamped on terminal phases; drives the 15 min GC
```

Phase transitions: `Pending → GeneratingKubeconfig → KubeconfigReady → Peering → Peered → Unpeering → Released`; any non-terminal phase can go to `Expired` (timeout) or `Failed` (error, provider loss). Terminal reservations are garbage-collected 15 min after `terminatedAt`.

### 6.3 ConsumerPolicy (consumer)

The consumer's placement choice. Read by the Consumer Agent on every heartbeat and pushed to the Broker (the Broker never reads it directly). Editable live; a change takes effect within ~15 s.

```yaml
apiVersion: autoscaling.federation-autoscaler.io/v1alpha1
kind: ConsumerPolicy
metadata:
  name: default
  namespace: federation-autoscaler-system
spec:
  placement:
    type: Price     # Standard | Price | Eco | Latency; empty or absent = Standard
  latencyBound:     # optional; consumer-side brain only (the central Broker ignores it)
    maxLatencyMs: 3 # round trip between this consumer and the chosen provider site
```

`latencyBound` lets the consumer-side brain (local mode) drop every provider site whose round-trip latency to this consumer exceeds `maxLatencyMs`, then rank the rest with `placement`. The latency is always between the site and this consumer; there is no third reference point (a wish like "a VM in Asti" is a location preference, left to a future provider-side orchestrator). It is not pushed on the heartbeat. The rules:

- **Measured first:** whenever a bound applies, under any policy, the agent UDP-probes every candidate site's `probeEndpoint` (same prober as the Latency policy: 5 probes, 300 ms timeout, median, 15 s cache) and checks the bound on the measured round trip.
- **Estimate as fallback:** for a site with no probe endpoint, or one that did not answer, round-trip ms = straight-line km ÷ 100 (fibre, there and back). Real paths are longer, so the estimate is optimistic. Sites decided on the estimate are logged (V(1)).
- **Strict:** a site with neither a measurement nor coordinates (or a consumer with no known location) does not qualify.
- **Per site, before pooling:** only qualifying sites count toward a provider's free chunks.
- **Held providers stay listed:** a provider outside the bound on which the consumer already holds chunks stays listed with no free chunks, so the autoscaler keeps mapping those nodes but cannot grow them.

### 6.4 ResourceRequest (consumer)

The manual reservation described in §5. Spec: `resources` (what to borrow), plus `duration` and `priority` (recorded but not yet enforced), an optional `latencyBound` (same shape as on ConsumerPolicy) that overrides the policy's bound for this request in local mode, and an optional `userPrompt` (its own plain-language request, ranked by the local AI). Status: `phase` (`Pending | Reserved | Active | Migrating | Failed`), `reservationId`, `reservationIds` (every node's reservation when it needs more than one), `providerClusterId`, `chunkCount`, `migrationCount`, `message`.

### 6.5 VirtualNodeState (consumer)

One per reservation, created by the Consumer Agent's Peer handler, projected by a reconciler in the gRPC server. Spec records the reservation, node group, provider, and `resourceSliceName` (which **is** the future node name). The node of an Amount reservation has no node group (`nodeGroupId` empty; the Peer instruction carries `amount`), so the Cluster Autoscaler never counts it or takes its size as a group's template. The reconciler watches the cluster-scoped `v1.Node` of that name (falling back to the provider's Liqo cluster ID) and projects it onto status: node absent → `Creating`, Ready → `Running` (copying `providerID` and allocatable), deleting → `Deleting`, plus `Failed`. This projection is what `NodeGroupNodes` and `GET /local/virtual-nodes` serve.

### 6.6 ProviderInstruction and ReservationInstruction (central)

The Broker's work orders, fetched by agents on their 1 s polls. Both share the same shape: spec holds `reservationId`, `kind`, the target cluster, chunk info, `lastChunk`, and `expiresAt`; status holds `enforced`, `issuedAt`, `attempts`, and `message`. Kinds: `GenerateKubeconfig | Cleanup | Reconcile` (provider) and `Peer | Unpeer | Cleanup | Reconcile` (consumer). Naming encodes scope: per-reservation instructions are `peer-<res>`, `unpeer-<res>`, `cleanup-<res>`; per-(consumer, provider) **shared** instructions are `gk-<consumer>-<provider>` and `pcleanup-<consumer>-<provider>`, matching the fact that the Liqo peering user is a per-pair singleton. A stale already-enforced shared instruction is **re-armed** (enforced reset) when a new reservation needs it again. `Peer` carries a `kubeconfigRef` naming a Broker-cluster Secret; the bytes are inlined into the poll response and never stored in CRD status.

> **Implemented in:** `api/broker/v1alpha1/` and `api/autoscaling/v1alpha1/` (types + `zz_generated.deepcopy.go`), generated CRDs in `config/crd/bases/`. Controllers as per §4.1, §4.2, §5.

---

## 7. Configuration

**Chunk sizes are compile-time constants** in `internal/broker/chunk/chunk.go`: standard = 2 CPU / 4 GiB, GPU = 4 CPU / 8 GiB / 1 GPU. A provider advertising any GPU is classified entirely as a GPU pool. Chunk count = floor division of advertised allocatable; the remainder below a full chunk is not offered. A runtime `chunk-config` ConfigMap was designed but never built; the sample at `config/samples/chunk-config.yaml` is **not read by anything**.

**Broker flags:** `--api-bind-address` (`:8443`), `--api-tls-cert-file`/`--api-tls-key-file`/`--api-client-ca-file` (mandatory mTLS material), `--reservation-timeout` (**24 h** default; v1 has no renewal, so it must outlast any workload holding borrowed capacity; a booking's own `durationSeconds` overrides it; `0` means a booking without a duration never expires, set by the region overlay), `--site-label` (region orchestrator: edge-site placement), `--dashboard-bind-address` (`:9444`, empty disables), `--namespace`.

**gRPC server flags:** `--grpc-bind-address` (`:8443`), cert path/names, `--agent-local-api-url` (default `http://127.0.0.1:9090`), `--re-eval-interval` (1 h).

**Agent flags:** `--role` (consumer|provider), `--cluster-id` (must equal the certificate CN), `--liqo-cluster-id`, `--broker-url`, client cert/key/CA, `--poll-interval` (**1 s**, env `FA_POLL_INTERVAL`), `--heartbeat-interval` (15 s, env `FA_HEARTBEAT_INTERVAL`), `--advertisement-interval` (30 s, env `FA_ADVERTISEMENT_INTERVAL`), `--local-api-bind-address` (consumer, `127.0.0.1:9090`), `--console-bind-address` (empty disables), `--price-file` / `--capacity-file` / `--renewable-file` (provider, re-read every cycle), `--advertised-ip`, `--mock-geo-url` / `--mock-eco-url`, `--probe-udp-port` (provider).

**Per-cluster agent ConfigMaps.** The three provider input maps are mounted as optional volumes, re-read every advertisement cycle (so they are live-editable), and are exactly what the provider console writes. `agent-config` is different: it feeds environment variables at pod start (cluster IDs, broker URL, mock URLs, advertised IP), so changing it requires a restart and no console writes it.

| ConfigMap | Key | Drives |
|---|---|---|
| `agent-prices` | `prices.yaml` (cpu/memory unit prices) | `unitPrices` → Price policy |
| `agent-capacity` | `capacity.yaml` (percent like `50%`/`50`, or fixed like `8Gi`) | how much allocatable is donated |
| `agent-renewable` | `renewable.yaml` (`renewable: true|false`) | the Standard composite bonus |
| `agent-config` | mock URLs, `advertisedIp`, IDs | deploy-time wiring via env vars (restart to apply) |

Location is never configured by hand: it is discovered from the node IP (§4.7).

**Timing constants.** Runtime-settable (flag + env, so a cluster can be retuned with `kubectl set env` and no rebuild): instruction poll **1 s**; consumer heartbeat 15 s; provider advertisement 30 s; fan-out resync `--gk-resync-interval` 5 s; `--reservation-timeout` 24 h; `--re-eval-interval` 1 h. Still compile-time: advertisement staleness 90 s; catalog offer expiry 90 s by default (per-offer `ttlSeconds`, 60 to 3600 s); catalog write timeout 2 s; enforced-instruction GC 5 min; terminal-reservation GC 15 min; node-groups cache 2 s; `liqoctl peer` timeout 10 min; unpeer/generate 60 s; provider cleanup 30 s; agent HTTP timeout 10 s with 3 retries (100 ms → 2 s backoff); LastDeliveredAt refresh 30 s; latency probe 5 × 300 ms, cached 15 s; broker rate limit 10 burst / 5 rps per cluster.

The poll interval is the **measured knee** of the latency-vs-request-rate curve, not a convention: a 100-run sweep over 5s/2s/1s/500ms/250ms (`sweep.sh` in the benchmark harness, which lives outside this repo at `~/projects/federation-autoscaler-evaluation/`) shows marginal value collapsing by an order of magnitude at each step past 1 s — 5s→2s returns 5.04 s of control-plane latency per extra req/s, 2s→1s returns 0.98, 1s→500ms returns 0.10. The rate limiter never engaged anywhere in that range (no 429 in 115 runs, including 250 ms where an agent draws 4 req/s of its 5 req/s budget); it binds at roughly 200 ms.

> **Implemented in:** `cmd/{broker,agent,grpc-server}/main.go` (flags), `internal/broker/chunk/chunk.go`, `config/agent/provider/*-configmap.yaml`, `deploy/ansible/samples/`. Timing values measured with the benchmark harness at `~/projects/federation-autoscaler-evaluation/` (see `sweep.sh` for the poll-interval sweep and `fanout-sweep.sh` for the fan-out cells).

---

## 8. API Reference

Three wire surfaces exist. There is no Broker-to-agent surface; see the [communication rule](#asymmetric-model).

**Conventions (Broker API).** JSON bodies, strict decoding (unknown fields rejected). Caller identity is the mTLS client-certificate CN; any `clusterId` in a payload is cross-checked against it, mismatch → 403. Reservation calls carry an `X-Reservation-Id` header that becomes the `Reservation` name, so retries collapse onto the same record: an identical retry replays the stored response (200), a conflicting one gets 409. Requests may carry `X-Request-Id` for correlation; responses echo it.

**Error responses** are `{"code", "message", "details", "requestId"}` with codes `InvalidRequest` (400), `Forbidden` (403), `NotFound` (404), `Conflict` and `InsufficientCapacity` (both 409), `TooManyRequests` (429), `InternalError` (500), and `ServiceUnavailable` (503). (`UpstreamError` and `Timeout` codes are declared in the code but currently never emitted.) Notable: reserving **before any heartbeat** returns **412** ("send POST /api/v1/heartbeat first"), and partial release (`?chunks=` on DELETE) returns **501**, it is not supported in the one-chunk model.

### 8.1 Broker API (agents → Broker, mTLS)

| Method & path | Caller | Purpose |
|---|---|---|
| `GET /healthz` | any agent | liveness; like every route on this listener it sits behind the mTLS handshake (the unauthenticated health endpoint lives on the dashboard listener) |
| `POST /api/v1/advertisements` | provider, 30 s | upsert advertisement; response carries `reservedChunks` (the chunks reserved on this provider, used in its own offer, §4.4) and piggybacks pending instructions (currently unused by the agent) |
| `GET /api/v1/advertisements/{clusterId}` | provider | read back own advertisement (403 for others) |
| `POST /api/v1/heartbeat` | consumer, 15 s | liveness + policy + location + measured RTTs + chosen provider (`decidedBy: "local"` in local mode) + the latest ConsumerChoice request and ranking (`consumerChoice`) |
| `GET /api/v1/nodegroups` | consumer | the policy-masked node-group view (the placement decision point) |
| `POST /api/v1/reservations` | consumer | synchronous reserve of one chunk, or of any amount with `resources` (`{cpu, memory[, nvidia.com/gpu]}`, then `chunkCount` 0 or 1, `chunkType` optional, no `nodeGroupId`); optional `maxLatencyMs` + `consumerNetworkNode` or `consumerLocation` (checked by a region orchestrator); optional `durationSeconds` (the booking expires that long after creation); optional `offerExpiresAt` (when the chosen catalog offer expires); 201 (or 200 on idempotent replay), 409 `InsufficientCapacity` when it does not fit, 409 `LatencyLimitNotMet` when no edge site is close enough, 409 `OfferExpired` when a new booking's `offerExpiresAt` has passed (a retry of an existing booking still returns it) |
| `GET /api/v1/reservations/{id}` | participant | reservation lookup (consumer or provider of that reservation) |
| `DELETE /api/v1/reservations/{id}` | consumer | release; 202, phase → `Unpeering` |
| `GET /api/v1/reservations` | consumer | the caller's own reservations (as consumer), every phase, sorted by ID; lets a consumer-side brain rebuild its in-flight and reserved counts |
| `GET /api/v1/instructions` | both, 1 s | pending un-enforced instructions for the caller; `Peer` carries the kubeconfig inlined; a provider also gets its current `reservedChunks` (absent when the Broker does not know it) |
| `POST /api/v1/instructions/{id}/result` | both | report outcome; advances the reservation phase machine |

Representative bodies (field names as on the wire):

```jsonc
// POST /api/v1/advertisements (provider → broker)
{ "clusterId": "provider-1", "liqoClusterId": "provider-1",
  "resources": {"cpu": "8", "memory": "16Gi"},
  "topology": {"region": "QC", "city": "Montreal", "latitude": 45.6085, "longitude": -73.5493},
  "unitPrices": {"cpu": "0.020", "memory": "0.003"},
  "carbonIntensity": 25.0, "carbonForecast": [25.0, 28.5, 31.2],
  "capacityScalePercent": {"memory": 50}, "capacityFixed": {"memory": "8Gi"},
  "renewable": true, "probeEndpoint": "172.23.7.10:30100" }
// → 200 { "accepted": true, "chunkCount": 4, "reservedChunks": 2, "chunkResources": {...}, "nextReportIn": "30s", "instructions": [...] }

// POST /api/v1/heartbeat (consumer → broker)
{ "clusterId": "consumer-1", "liqoClusterId": "consumer-1",
  "placement": {"type": "Latency"},
  "region": "ENG", "city": "London", "latitude": 51.5074, "longitude": -0.1278,
  "measuredLatencies": {"provider-1": 12.4, "provider-3": 3.1}, "chosenProvider": "provider-3" }
// → 200 { "ackAt": "…" }

// GET /api/v1/nodegroups response (masked for this consumer)
{ "nodeGroups": [ {
    "id": "ng-provider-1-standard", "providerClusterId": "provider-1", "providerLiqoClusterId": "provider-1",
    "type": "standard", "minSize": 0, "maxSize": 3, "currentReserved": 1,
    "chunkResources": {"cpu": "2", "memory": "4Gi"},
    "cost": "0.052", "topology": {"region": "QC"}, "probeEndpoint": "172.23.7.10:30100",
    "placementMetric": 0.052, "hasMetric": true } ],
  "latencyShortlist": false, "appliedPlacement": "Price",
  "generation": 42, "servedAt": "…", "cacheAgeSeconds": 0 }

// GET /api/v1/instructions response (consumer; kubeconfig inlined for Peer, never in etcd status)
{ "instructions": [ {
    "id": "peer-res-7f3a…", "kind": "Peer", "reservationId": "res-7f3a…",
    "providerClusterId": "provider-1", "providerLiqoClusterId": "provider-1",
    "kubeconfig": "<kubeconfig YAML, inlined verbatim>", "resourceSliceResources": {"cpu": "2", "memory": "4Gi"},
    "namespaces": ["default"], "chunkCount": 1, "lastChunk": false,
    "issuedAt": "…", "expiresAt": "…" } ],
  "reservedChunks": 2 }  // providers only; absent when the Broker does not know it
```

Redelivery: an instruction keeps appearing in polls until a result is posted (`enforced` flips true). Handlers are idempotent, so redelivery is safe; there is no separate response cache. Polls are answered from the informer cache, which can still hold the un-enforced copy for a few milliseconds after a result is recorded; the Broker remembers the resourceVersion it just replaced and skips exactly that stale copy, so a finished instruction is not run a second time (a re-armed one has a new version and is delivered as usual). The consumer's `Peer` reuses an existing ResourceSlice for its reservation (Liqo's webhook rejects a duplicate name before the API server's AlreadyExists).

### 8.2 Consumer Agent local API (gRPC server → agent)

The five routes listed in §4.3. The local API is a thin synchronous proxy of the Broker API (plus the local virtual-node view and the latency re-mask), so request and response bodies match the Broker schemas above; Broker status, error code, and message pass through, while the optional error `details` object is dropped in transit.

### 8.3 gRPC (CA → gRPC server)

The upstream `externalgrpc.proto` contract, 14 of 15 RPCs implemented (§4.2), proto kept compatible with cluster-autoscaler v1.32.0 **and** ≥ v1.35: the peer fields those versions send (`nodeBytes`, `pod_bytes`, `startTimestamp`/`endTimestamp`) are mirrored alongside the older typed fields, and the gRPC server fills/accepts both shapes so one server serves either CA generation. Caveat: `NodeGroupAutoscalingOptions` stays on the 1.32 numbering and is wire-incompatible with CA ≥ 1.35 — safe only while `NodeGroupGetOptions` remains unimplemented; regenerate that message from the 1.35 proto before implementing it (see `internal/grpcserver/protos/README.md`).

> **Implemented in:** `internal/broker/api/` (`server.go` route table, `types.go` wire types + error codes, `middleware.go`), `internal/agent/client/endpoints.go` (agent-side client), `internal/agent/consumer/localapi/server.go`, `internal/grpcserver/protos/`.

---

## 9. Execution Flows

### 9.1 Registration

![Registration](diagrams/registration-flow.png)

> **Source-of-truth diagram:** [`diagrams/registration.mmd`](diagrams/registration.mmd).

A provider exists for the Broker as soon as its first advertisement lands (and disappears from placement 90 s after its last one). A consumer exists as soon as its first heartbeat lands; the heartbeat also delivers its policy and location. Both agents poll `GET /api/v1/instructions` every 1 s from the start; the response is empty until there is work. The Broker dials no one.

### 9.2 Scale-Up

![Scale Up](diagrams/scale-up-execution-flow.png)

> **Source-of-truth diagram:** [`diagrams/scale-up.mmd`](diagrams/scale-up.mmd).

1. CA notices unschedulable pods and refreshes its node groups; the gRPC server serves the Broker's **already policy-masked** view through the Consumer Agent (2 s cache). Under a policy, only the chosen provider has head-room, so provider selection has effectively already happened.
2. CA simulates fit against the chunk-sized template node, decides it needs N nodes, and calls `NodeGroupIncreaseSize(delta=N)`.
3. The gRPC server fans out **N single-chunk reservations** (`POST /local/reservations`, each with a fresh `res-<uuid>` id) and returns. It does not wait for peering; each reservation independently runs the steps below.
4. The Consumer Agent forwards each to `POST /api/v1/reservations`. The Broker checks the consumer has heartbeated (else 412), checks capacity (else 409), creates the `Reservation` (phase `Pending`, `expiresAt` = now + 24 h), bumps `reservedChunks`, and answers 201 synchronously.
5. The reservation controller emits the **shared** `ProviderInstruction{GenerateKubeconfig}` (`gk-<consumer>-<provider>`) and moves the phase to `GeneratingKubeconfig`. If the credential Secret for this (consumer, provider) pair already exists, the phase fast-forwards straight to `KubeconfigReady`: the peering user is a singleton, so siblings reuse it instead of re-generating (which would fail with "already exists").
6. The Provider Agent's next 1 s poll delivers the instruction; it runs `liqoctl generate peering-user` and posts the kubeconfig back. The Broker stores it in a Broker-cluster Secret (`kubeconfig-<consumer>-<provider>`), marks the instruction enforced, and advances the phase.
7. At `KubeconfigReady` the controller emits `ReservationInstruction{Peer}` (`peer-<res>`) and the phase becomes `Peering`. The consumer's next poll delivers it with the kubeconfig inlined.
8. The Consumer Agent's Peer handler: Secret, `liqoctl peer` (the expensive step), `ResourceSlice rs-<res>`, `VirtualNodeState vns-<res>`, then posts success. The Broker marks the reservation `Peered`.
9. Liqo materialises the virtual node (named after the slice). The VirtualNodeState reconciler projects it to `Running` with its providerID; `NodeGroupNodes` starts reporting the instance; the scheduler places the waiting pods. During the whole peering window `NodeGroupTargetSize` already reported the reserved chunk, which is what stops CA from over-requesting.

**Measured timing.** On a 5-VM KVM lab (bare-metal host, one SSD per guest, chrony-synced), 100+ instrumented runs give: **cold scale-up ~61 s**, **warm scale-up ~21 s** (an already-peered provider), scale-down ~77 s. Scale-down is dominated by Cluster Autoscaler's `scale-down-unneeded-time`, not by this system.

The federation control plane — the part this project owns, i.e. poll waits plus broker reconciles — accounts for **0.74 s cold and 0.57 s warm** at the tuned 1 s poll (it was 5.64 s / 2.44 s at a 5 s poll). The broker's own decision time is **80 ms**, flat across every configuration measured.

`liqoctl peer` costs **~11 s cold** and **~1 s warm**. The "40-90 s" figure quoted in earlier revisions was a *cold-image-cache* measurement: the first peer on a fresh cluster took 48 s here because Liqo pulls ~250 MB of gateway images (`gateway/wireguard` alone is 183 MB) on both sides; every subsequent peer took 11-13 s. Quote 48 s for first-federation-formation and ~11 s for steady-state scale-up — they are different regimes.

Note that tuning the poll interval does **not** materially change end-to-end scale-up (59.6 s → 60.9 s cold, within the 44-63 s run-to-run spread). It reduces this project's own contribution by ~87%; CA's scan interval, Liqo's peering and node materialisation dominate the total and none of them are ours.

### 9.3 Scale-Down

![Scale Down](diagrams/scale-down-execution-flow.png)

> **Source-of-truth diagram:** [`diagrams/scale-down.mmd`](diagrams/scale-down.mmd).

1. CA finds a virtual node unneeded for `--scale-down-unneeded-time` (1 m in the demo), drains it, and calls `NodeGroupDeleteNodes`.
2. The gRPC server resolves each node to its reservation via `GET /local/virtual-nodes` and issues one `DELETE /local/reservations/{id}` per reservation; the agent forwards to the Broker, which sets the phase to `Unpeering`, releases the chunk count, and answers 202.
3. The controller emits `ReservationInstruction{Unpeer}` with `lastChunk` = true only if no other active reservation still holds capacity between this (consumer, provider) pair.
4. The Consumer Agent deletes the `VirtualNodeState` and the `ResourceSlice`; on `lastChunk` it also runs `liqoctl unpeer` and deletes the leftover `ForeignCluster` shell; it always deletes the kubeconfig Secret; then it posts the result and the reservation becomes `Released`.
5. On the last chunk the controller also emits the shared provider `Cleanup` (`pcleanup-<consumer>-<provider>`); the Provider Agent runs `liqoctl delete peering-user` (not-found = success). The Broker deletes its staging Secret.
6. 15 min later the terminal reservation is garbage-collected.

Measured on the demo: about **84 s** from workload delete to node gone, dominated by CA's unneeded window; the unpeer itself takes a few seconds.

> **Chunk-release invariant.** `ClusterAdvertisement.status.reservedChunks` (or, for an Amount reservation, `reservedResources`) is decremented by exactly one path per reservation, gated by the `federation-autoscaler.io/chunks-released` annotation on the Reservation (`IsChunksReleased` / `MarkChunksReleased` in `api/broker/v1alpha1/common_types.go`). The DELETE handler is the normal path; the controller's terminal handler is the safety net for reservations that die mid-flight. Without the marker the counter drifts and a provider's free chunks stick at zero. Do not add a third release path.

### 9.4 Failure Handling

| Situation | Behavior |
|---|---|
| Reservation timeout | A non-terminal reservation past `expiresAt` (default **24 h**) flips to `Expired`; chunks are released and cleanup instructions are emitted. There is no renewal in v1, so the timeout must outlast any workload holding borrowed capacity (see §11). |
| Provider goes silent | After 90 s without an advertisement the provider is `available: false`: hidden from placement, free chunks zeroed. Reservations in `Peering`/`Peered` on it are failed with a consumer-side `Cleanup` (no `liqoctl`, the provider may be unreachable). A returning advertisement restores availability. |
| Instruction never picked up | An un-enforced instruction past its `expiresAt` fails its parent reservation and is deleted. Enforced instructions are GC'd after 5 min. |
| Agent crash | `replicas: 1, strategy: Recreate`; the replacement pod's first 1 s poll re-receives anything un-enforced and re-executes idempotently (handlers tolerate already-existing / already-deleted objects). In-memory caches rebuild from the next polls. |
| Broker restart | The API is leader-served and stateless, and v1 runs a single replica, so a crash means a pod replacement plus lease re-acquisition rather than a hot-standby switch. Agents just keep retrying (3-attempt backoff per call, then the next poll); CRDs carry all durable state, so nothing is lost. |
| Health probes | Every binary serves `/healthz`; the agents' `/readyz` stays green while any Broker contact happened within the staleness window (30 s consumer, 90 s provider) **or** an instruction handler is still legitimately running (up to 15 min, above the 10 min peer timeout), so a long peer does not flap readiness. |

> **Implemented in:** `internal/controller/broker/reservation_controller.go` (expiry, `checkProviderAvailable`, terminal GC), `internal/controller/broker/clusteradvertisement_controller.go`, `internal/controller/autoscaling/instruction.go`, `internal/agent/health/probe.go`, `internal/agent/poller/`, `config/agent/base/deployment.yaml`, `internal/manager/manager.go` + `internal/broker/api/runnable.go` (leader election).

---

## 10. Security

| Channel | Protocol | Auth |
|---|---|---|
| CA ↔ gRPC server | gRPC, in-cluster | mTLS (cert-manager issued) |
| gRPC server ↔ Consumer Agent | HTTP, cluster-local | network locality (ClusterIP / loopback), no token |
| Agents → Broker | HTTPS, cross-cluster, agent-initiated only | mTLS, identity = certificate CN |
| Dashboards / consoles / mocks | plain HTTP | **none** (see caveats) |

**PKI.** A cert-manager chain on the central cluster (self-signed root → `federation-autoscaler-ca`, 10 y → CA issuer) signs the Broker's server certificate and every agent's client certificate (`CN = cluster ID = Liqo cluster ID`). The Ansible `fa_pki_mirror` role distributes the issuer to member clusters; the e2e suite stamps the same shape.

**Credential handling.** The peering-user kubeconfig is scoped by `liqoctl generate peering-user` to what Liqo needs. It travels only over mTLS hops (provider → Broker as an instruction result; Broker → consumer inlined in a poll response), is staged in a Broker-cluster Secret keyed by (consumer, provider), lands in a consumer-cluster Secret for `liqoctl peer`, and is deleted on release. It is never written into CRD status or any dashboard.

**Honest caveats (v1, demo-grade):**

- **No per-endpoint role gating.** Any valid mTLS certificate can call any Broker handler; the only enforcement is the CN-vs-payload cross-check. A provider certificate could call consumer endpoints.
- All placement inputs are **self-declared** and unverified (§4.1).
- The Broker dashboard is unauthenticated read-only plain HTTP; the agent **consoles are unauthenticated write-capable** plain HTTP on a NodePort. Both are intended for a trusted management network only.
- The rate limiter is one shared bucket per cluster across all endpoints, not per-endpoint budgets.

> **Implemented in:** `internal/broker/api/{tls,middleware}.go`, `internal/agent/client/tls.go`, `internal/grpcserver/server.go` (gRPC mTLS), `config/broker/certmanager.yaml`, `config/{agent/base,grpc-server}/certificate.yaml`, `internal/broker/api/instructions.go` + `internal/agent/consumer/instructions/secrets.go` (kubeconfig path).

---

## 11. Origins and Known Gaps

**Origins.** The Broker and the agent grew out of **k8s-resource-brokering** https://github.com/netgroup-polito/k8s-resource-brokering, which contributed the advertisement/reservation/instruction pattern, the poll-based dispatch, the mTLS client shape, and the CRD lineage; this project added chunking, the Liqo execution path, the placement policies, and the phase machine. The gRPC server was rebuilt from **Multi-Cluster-Autoscaler** https://github.com/netgroup-polito/Multi-Cluster-Autoscaler, keeping the externalgrpc contract but replacing in-memory state with CRDs and direct Liqo calls with agent-mediated instructions. Both sibling repos sit next to this one and carry their own docs.

**Known gaps (v2 candidates):**

- **No reservation renewal.** Expiry at the 24 h default evicts live workloads with no drain; the timeout is a blunt instrument.
- **Reconcile instructions are defined but never emitted.** Agents implement the handlers; the Broker does not yet send `Reconcile` on startup/leader change, and has no diff-apply pass.
- **Partial release unsupported** (`?chunks=` returns 501); moot while one reservation is one chunk, real again if that changes.
- **Chunk sizes are compile-time**; the designed `chunk-config` ConfigMap is not read (§7).
- **A provider with any GPU is entirely a GPU pool**; its CPU capacity is not offered as standard chunks.
- **CA-driven reservations never re-evaluate**; migration is manual-reservation-only (§5).
- **No per-endpoint authorization** and unauthenticated consoles (§10).
- **`priority` on ResourceRequest is recorded, not enforced.** (`duration` is: the booking ends then, and the request turns `Expired`.)
- **Advertised chunks ignore the provider's resident load.** Chunk counts come from node `allocatable` with nothing subtracted for what the provider is already running, so a provider advertises capacity it cannot schedule. Measured: a 4 CPU node with 260 m resident has 3.74 CPU free — one usable 2 CPU chunk — while advertising two. The failure mode is misleading: every virtual node materialises with a correct 2 CPU / 4 GiB quota and a pod then sits `Pending` with "Insufficient cpu" against the **provider's** scheduler, so nothing in the Broker's accounting looks wrong. Only reachable under fan-out, since a single-chunk scale-up never touches the over-advertised chunk. Fix: subtract requested-on-node from allocatable in `internal/agent/provider/snapshot/` before dividing into chunks.
- **Instruction dispatch is serial, and it bounds fan-out latency.** Handlers run synchronously on the agent's single poll goroutine (`internal/agent/poller/poller.go`), so an agent that receives N `Peer` instructions in one poll response executes them one after another and does not poll again until the batch finishes. Measured on a 3-chunk fan-out: a 13.1 s span that decomposes as one cold peer (~11 s) plus two warm re-peers (~1 s each). No broker-side interval can shorten this — sweeping `--gk-resync-interval` 5× moved it 0.31 s, inside the noise. Concurrent dispatch would collapse the span toward the single cold peer.

---

## Summary

Two principles organise the whole system:

1. **Agents call out; the Broker never calls in.** Every cross-cluster byte is the response to an agent-initiated mTLS request, so consumer and provider clusters can live behind NAT with outbound-only egress, and only the Broker needs a reachable endpoint.
2. **The Broker chooses; CA stays vanilla.** Providers advertise capacity, prices, carbon, and location; consumers declare a policy; the Broker masks each consumer's node-group view down to the policy's winner (by default the Standard blend of free capacity and renewable energy, or cheapest, greenest, lowest measured RTT on opt-in). The unmodified Cluster Autoscaler then "chooses" the only option it was shown, and every borrowed chunk becomes exactly one Liqo virtual node via a reservation, an instruction pair, and a peering.
