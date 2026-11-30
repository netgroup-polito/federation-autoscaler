# externalgrpc protos

`externalgrpc.proto`, `externalgrpc.pb.go`, and `externalgrpc_grpc.pb.go` are
vendored verbatim from
[`k8s.io/autoscaler/cluster-autoscaler/cloudprovider/externalgrpc/protos`](https://github.com/kubernetes/autoscaler/tree/master/cluster-autoscaler/cloudprovider/externalgrpc/protos).

We vendor the generated `*.pb.go` instead of `go get`-ing the upstream
module because that pulls in the full `k8s.io/autoscaler/cluster-autoscaler`
go.mod, which would force a v0.36 bump on `k8s.io/api`, `apimachinery`,
`apiserver`, `client-go`, and `controller-runtime` — incompatible with the
v0.34.x versions our existing reconcilers use.

The generated files have no `k8s.io/*` imports: they encode the externalgrpc
wire types directly as protobuf messages and depend only on
`google.golang.org/protobuf` + `google.golang.org/grpc`, both already in
our `go.mod` transitively.

## Regenerating

**Caveat — `NodeGroupAutoscalingOptions`:** the vendored 1.32 lineage of
that message is wire-INCOMPATIBLE with CA ≥ 1.35 (which renumbered and
retyped it: `zeroOrMaxNodeScaling=6`, `ignoreDaemonSetsUtilization=7`,
`scaleDownUnneededDuration=8` / `scaleDownUnreadyDuration=9` /
`MaxNodeProvisionDuration=10` as `google.protobuf.Duration`). This is
harmless today only because `NodeGroupGetOptions` stays `Unimplemented`
and CA tolerates that. Regenerate this message from the 1.35 proto before
implementing that RPC, or the request will silently decode to garbage.

When the upstream proto changes, re-copy the three files from the sibling
`../cluster-autoscaler/cloudprovider/externalgrpc/protos/` checkout. Don't
edit the generated `.pb.go` files by hand — they carry `DO NOT EDIT`
headers and will be overwritten on the next regen.

The CA ≥ 1.35 peer fields (`nodeBytes`, `pod_bytes`, `startTimestamp`,
`endTimestamp`) are mirrored from the upstream v1.35 proto rather than
fetched as a new vendored generation: upstream renamed the generated
`protos` package path in 1.35, so the 1.32 lineage here keeps the old
package and gains the peer fields with matching field numbers
(`PricingNodePriceRequest.startTimestamp=4/endTimestamp=5`,
`PricingPodPriceRequest.pod_bytes=4/startTimestamp=5/endTimestamp=6`,
`NodeGroupTemplateNodeInfoResponse.nodeBytes=2`).

Last regeneration used `buf` + local protoc-gen-go plugins (no system
`protoc`, hence the `protoc (unknown)` version header):

```sh
# from a scratch dir holding buf.yaml (v2) + buf.gen.yaml with plugins
#   local: protoc-gen-go    opt: paths=source_relative
#   local: protoc-gen-go-grpc opt: paths=source_relative
# and a copy of externalgrpc.proto at cloudprovider/externalgrpc/protos/,
# plus the k8s.io api/apimachinery generated.proto imports it references
buf generate
# then copy gen/cloudprovider/externalgrpc/protos/*.go over the two .pb.go files
```

`protoc-gen-go` v1.31.0 / `protoc-gen-go-grpc` from `go install` were used.
Keep field numbers byte-compatible with the upstream
`cluster-autoscaler/cloudprovider/externalgrpc/protos/externalgrpc.proto`
of the target CA generation — this is a wire-compat layer; verify with
`diff` against the upstream file before committing a regen.
