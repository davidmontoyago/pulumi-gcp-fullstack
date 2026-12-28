# pulumi-gcp-fullstack

[![Develop](https://github.com/davidmontoyago/pulumi-gcp-fullstack/actions/workflows/develop.yaml/badge.svg)](https://github.com/davidmontoyago/pulumi-gcp-fullstack/actions/workflows/develop.yaml) [![Go Coverage](https://raw.githubusercontent.com/wiki/davidmontoyago/pulumi-gcp-fullstack/coverage.svg)](https://raw.githack.com/wiki/davidmontoyago/pulumi-gcp-fullstack/coverage.html) [![Go Reference](https://pkg.go.dev/badge/github.com/davidmontoyago/pulumi-gcp-fullstack.svg)](https://pkg.go.dev/github.com/davidmontoyago/pulumi-gcp-fullstack)


Pulumi [Component](https://www.pulumi.com/docs/concepts/resources/components/#component-resources) to deploy a serverless fullstack app (frontend and backend) in GCP and publish it securely to the internet.

## Features

- **Frontend and backend Cloud Run services**, each with env config from Secret Manager and optional sidecars, secret mounts and cold start SLO alerting.
- **Backend companions (optional):** a Redis cache with auto-configured AuthN and TLS, and a bucket with auto-configured IAM.
- **Publishing**, one of:
  - [Load balancer](#load-balancer): a regional or global HTTPS load balancer with a Google-managed certificate, optional Cloud Armor, IP allowlist and API Gateway.
  - External WAF such as [Cloudflare](https://github.com/davidmontoyago/pulumi-cloudflare-free-edge-protection) (`EnableExternalWAF`), reaching the services through Cloud Run domain mappings (default) or [tunnel connectors](#tunnel-connectors) with internal-only ingress.

## Install

```
go get github.com/davidmontoyago/pulumi-gcp-fullstack
```

## Quickstart

### Basic Setup

```go
mystack, err := gcp.NewFullStack(ctx, "my-fullstack", &gcp.FullStackArgs{
    Project:       "my-gcp-project",
    Region:        "us-central1",
    BackendImage:  pulumi.String("us-docker.pkg.dev/my-gcp-project/my-app/backend"),
    FrontendImage: pulumi.String("us-docker.pkg.dev/my-gcp-project/my-app/frontend"),
    Network: &gcp.NetworkArgs{
        DomainURL:        "myapp.example.org",
        EnableCloudArmor: true,
    },
})
```

### Full Config

```go
mystack, err := gcp.NewFullStack(ctx, "my-fullstack", &gcp.FullStackArgs{
    Project:       cfg.GCPProject,
    Region:        cfg.GCPRegion,
    BackendName:   "backend",
    BackendImage:  pulumi.String(cfg.BackendImage),
    FrontendName:  "frontend",
    FrontendImage: pulumi.String(cfg.FrontendImage),
    Network: &gcp.NetworkArgs{
        DomainURL:                cfg.DomainURL,
        EnableCloudArmor:         cfg.EnableCloudArmor,
        ClientIPAllowlist:        cfg.ClientIPAllowlist,
        EnablePrivateTrafficOnly: cfg.EnablePrivateTrafficOnly,
        EnableGlobalEntrypoint:   false,
        EnableExternalWAF:        false,
        APIGateway: &gcp.APIGatewayArgs{
            // In GCP preview
            Disabled: true,
            Config: &gcp.APIConfigArgs{
                Backend: &gcp.Upstream{
                    APIPaths: []*gcp.APIPathArgs{
                        {
                            Path: "/api/v1",
                        },
                    },
                },
                Frontend: &gcp.Upstream{
                    APIPaths: []*gcp.APIPathArgs{
                        {
                            Path:         "/ui",
                            UpstreamPath: "/api/v1",
                        },
                    },
                },
            },
        },
    },
    Backend: &gcp.BackendArgs{
        InstanceArgs: &gcp.InstanceArgs{
            MaxInstanceCount:    3,
            DeletionProtection:  false,
            ContainerPort:       9001,
            StartupCPUBoost:     true,
            // true with EnableExternalWAF and domain mappings. Ignored with tunnel connectors (internal-only).
            EnablePublicIngress: false,
            LivenessProbe: &gcp.Probe{
                Path:                "api/v1/healthz",
                InitialDelaySeconds: 60,
                PeriodSeconds:       10,
                TimeoutSeconds:      5,
                FailureThreshold:    3,
            },
            StartupProbe: &gcp.Probe{
                InitialDelaySeconds: 30,
                PeriodSeconds:       5,
                TimeoutSeconds:      3,
                FailureThreshold:    10,
            },
            EnvVars: map[string]string{
                "ENV": "prod",
            },
            // Cold start SLO configuration
            ColdStartSLO: &gcp.ColdStartSLOArgs{
                Goal:                   pulumi.Float64(0.99),    // 99% success rate
                MaxBootTimeMs:          pulumi.Float64(1000),    // 1 second max boot time
                RollingPeriodDays:      pulumi.Int(7),           // 7 day rolling window
                AlertChannelID:         "projects/my-project/notificationChannels/123",
                AlertBurnRateThreshold: pulumi.Float64(0.1),     // Alert if burn rate > 10%
                AlertThresholdDuration: pulumi.String("86400s"), // 1 day threshold
            },
            // Secret volume mounts
            Secrets: []*gcp.SecretVolumeArgs{
                {
                    SecretID:   pulumi.String("my-app-secrets"),
                    Name:       "app-secrets",
                    Path:       "/etc/secrets",
                    SecretName: "config.json",
                    Version:    pulumi.String("latest"),
                },
            },
            // Sidecar containers
            Sidecars: []*gcp.SidecarArgs{
                {
                    Name:  "proxy",
                    Image: "gcr.io/my-project/proxy:latest",
                    EnvVars: map[string]string{
                        "PROXY_PORT": "8080",
                        "LOG_LEVEL":  "info",
                    },
                    // Sidecar probes need an explicit port.
                    StartupProbe: &gcp.Probe{
                        Port:                8080,
                        InitialDelaySeconds: 5,
                        PeriodSeconds:       2,
                        TimeoutSeconds:      1,
                        FailureThreshold:    3,
                    },
                    LivenessProbe: &gcp.Probe{
                        Path:                "health",
                        Port:                8080,
                        InitialDelaySeconds: 10,
                        PeriodSeconds:       5,
                        TimeoutSeconds:      3,
                        FailureThreshold:    3,
                    },
                },
            },
        },
        CacheInstance: &gcp.CacheInstanceArgs{
            // Backend creds, certs, host and port will be auto-configured for the backend
            RedisVersion:             "REDIS_7_0",
            Tier:                     "BASIC",
            MemorySizeGb:             2,
            AuthorizedNetwork:        "default",
            ConnectorIPCidrRange:     "10.8.0.0/28",
            ConnectorMinInstances:    2,
            ConnectorMaxInstances:    3,
        },
        BucketInstance: &gcp.BucketInstanceArgs{
            StorageClass:  "STANDARD",
            Location:      "US",
            RetentionDays: 365,
            ForceDestroy:  false,
        },
        ProjectIAMRoles: []string{
            "roles/pubsub.admin",
        },
    },
    Frontend: &gcp.FrontendArgs{
        InstanceArgs: &gcp.InstanceArgs{
            MaxInstanceCount:     3,
            SecretConfigFileName: ".env",
            SecretConfigFilePath: "/app/config/",
            DeletionProtection:   false,
            ContainerPort:        3000,
            StartupCPUBoost:      true,
            EnablePublicIngress:  false, // See the backend's comment
            LivenessProbe: &gcp.Probe{
                Path:                "api/v1/healthz",
                InitialDelaySeconds: 60,
                PeriodSeconds:       10,
                TimeoutSeconds:      5,
                FailureThreshold:    3,
            },
            StartupProbe: &gcp.Probe{
                InitialDelaySeconds: 30,
                PeriodSeconds:       5,
                TimeoutSeconds:      3,
                FailureThreshold:    10,
            },
            // Cold start SLO configuration for frontend
            ColdStartSLO: &gcp.ColdStartSLOArgs{
                Goal:              pulumi.Float64(0.95),    // 95% success rate for frontend
                MaxBootTimeMs:     pulumi.Float64(2000),    // 2 seconds max boot time
                RollingPeriodDays: pulumi.Int(7),           // 7 day rolling window
                AlertChannelID:    "projects/my-project/notificationChannels/123",
            },
        },
    },
    Labels: map[string]string{
        "environment": "production",
        "managed-by":  "pulumi",
    },
})
```

## Load Balancer

The default publishing mode.

```
    [Global or Regional
      Forwarding Rule]
            |
            v
    [Target HTTPS Proxy]
            |
            v
        [URL Map]
            |
            v
     [Load Balancer
    Backend Services]
            |
            v
    [Serverless NEGs]
            |
            v
[API Gateway - Optional]
            |
            v
    [Cloud Run Services]
```

See [API Gateway load balancing](https://cloud.google.com/api-gateway/docs/gateway-load-balancing) and [serverless NEGs](https://cloud.google.com/api-gateway/docs/gateway-serverless-neg).

### API Gateway

With `APIGateway`, the load balancer routes through API Gateway instead of straight to Cloud Run. The component generates the OpenAPI spec:

- **Routing:** `APIPaths` per upstream, with optional path rewrites (`UpstreamPath`).
- **Authentication:** optional JWT validation on the backend (`Backend.JWTAuth`).
- **CORS:** optional (`EnableCORS`).

See [Configuration](docs/configuration.md) for options, resource naming and JWT examples.

## Tunnel Connectors

A tunnel connector (e.g. [cloudflared](https://developers.cloudflare.com/tunnel/)) opens outbound-only connections to an edge network and relays its traffic to the services. The services have internal-only ingress: no public IP, load balancer or domain mapping.

```go
mystack, err := gcp.NewFullStack(ctx, "my-fullstack", &gcp.FullStackArgs{
    // ...
    Network: &gcp.NetworkArgs{
        DomainURL: cfg.DomainURL,
        // Tunnel mode: no load balancer, internal-only ingress, no domain mappings
        ExternalWAFConnector: gcp.ExternalWAFConnectorTunnel,
    },
})

// edge is a pulumi-cloudflare-free-edge-protection EdgeProtection whose tunnel routes to the services' Uri.
_, err = mystack.DeployTunnelConnector(ctx, connector.Cloudflared(edge.GetTunnelToken()))
```

Runtimes (`connector.Args.Runtime`):

| Runtime | Cost | Trade-offs |
|---|---|---|
| `RuntimeVM` (default) | Free tier: e2-micro in us-west1, us-central1 or us-east1 | You patch the OS (Debian). IPv6-only internet egress. Single zone. |
| `RuntimeWorkerPool` | ~$26/mo per replica (1 vCPU minimum) | Managed, with HTTP probes. |

- **Credential:** stored in Secret Manager, readable only by the connector's service account, and passed as a file or env var. VMs fetch it at boot into a tmpfs.
- **Network:** the first `DeployTunnelConnector` call creates one that later connectors share: a dual-stack subnet with Private Google Access and a private `run.app` DNS zone (~$0.20/mo), with no Cloud NAT. Set `NetworkArgs.TunnelConnectorNetwork` to use an existing network or another CIDR.
- **VM egress:** denied except to Private Google Access and to the internet over IPv6 on ports 80, 443 and the connector's own (7844 for `cloudflared`).
- **VM logs:** boot steps and connector logs go to the serial console (`gcloud compute instances get-serial-port-output <instance> --zone <zone>`).
- **VM updates:** a startup script change replaces the VM, creating the new one first.
- **Egress probe (optional):** `args.EgressProbe = &connector.EgressProbe{}` starts the connector only once a TCP connection to the backend's `run.app` host on port 443 succeeds. Useful on worker pools, where Direct VPC egress can take a minute or more after start.
- **Other proxies:** configure image, args, credential, VM settings and probes with `connector.Args`.
- **Staging:** `DeployTunnelConnector` also works with the default `ExternalWAFConnectorDomainMapping`, where services stay public. Switch to `ExternalWAFConnectorTunnel` to close public ingress.

```
[Edge / overlay network]
          ^
          | outbound only
  [Connector VM or worker pool] --(VPC + Private Google Access)--> [Frontend] [Backend]
                                                                   (internal ingress)
```

See [Tunnel Connector Design](docs/design/tunnel-connector.md).
