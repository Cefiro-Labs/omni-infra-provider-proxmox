# externalgrpc protos — provenance

Source: `cluster-autoscaler/cloudprovider/externalgrpc/protos/externalgrpc.proto` in
[kubernetes/autoscaler](https://github.com/kubernetes/autoscaler), Copyright 2022 The Kubernetes Authors,
Apache-2.0 licensed (notice kept at the top of every file here).

Vendored by way of [bearbinary/omni-infra-provider-truenas](https://github.com/bearbinary/omni-infra-provider-truenas)
(MIT), because the upstream protos only ship inside the full cluster-autoscaler module, whose dependency tree
(client-go, scheduler, …) does not belong in the provider binary.
Only `go_package` differs from upstream.

## Refresh

```sh
curl -L https://raw.githubusercontent.com/kubernetes/autoscaler/master/cluster-autoscaler/cloudprovider/externalgrpc/protos/externalgrpc.proto \
  -o internal/pkg/autoscaler/proto/externalgrpc/externalgrpc.proto
# restore the go_package option:
#   option go_package = "github.com/cefiro-labs/omni-infra-provider-proxmox/internal/pkg/autoscaler/proto/externalgrpc";
cd internal/pkg/autoscaler
protoc -I . --go_out=. --go_opt=paths=source_relative --go-grpc_out=. --go-grpc_opt=paths=source_relative \
  proto/externalgrpc/externalgrpc.proto
```

The stubs here were generated with protoc 27.1, protoc-gen-go v1.36.12 and protoc-gen-go-grpc v1.6.2
(the versions in the Makefile). Run `go test ./internal/pkg/autoscaler/...` afterwards; a contract change
surfaces as a compile error in `server.go`.
