package connector

import (
	namer "github.com/davidmontoyago/commodity-namer"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
)

// Scope is where connector resources are deployed and how they are named.
type Scope struct {
	Project string
	Region  string
	Namer   namer.Namer
	Labels  pulumi.StringMap
	// Parent resource for the connector resources.
	Parent pulumi.Resource
}

// Runtime is where the connector container runs.
type Runtime string

const (
	// RuntimeVM is the default and the cheaper option: Podman runs the container on a Compute
	// Engine VM with an external IPv6 address and no external IPv4. One e2-micro, its 10 GB
	// standard disk and the IPv6 address fit the free tier in us-west1, us-central1 and us-east1.
	//
	// Trade-offs: you own the OS (Debian) and its patching; a shared-core VM (0.25 vCPU sustained,
	// 1 GiB); internet egress is IPv6 only, so the process and its image registry must support
	// IPv6; single zone; no HTTP probes, systemd restarts the container when it exits; changing
	// the startup script (image, args, credential version) replaces the VM, creating the new one
	// before deleting the old one.
	RuntimeVM Runtime = "vm"
	// RuntimeWorkerPool runs the container as a Cloud Run worker pool: managed, no OS, regional,
	// with HTTP probes. CPU is always allocated with at least 1 vCPU per instance, which costs
	// ~$26/mo per replica above the worker pool free tier.
	RuntimeWorkerPool Runtime = "worker-pool"
)

// Args configures a tunnel connector process.
type Args struct {
	// Connector name, unique per scope (e.g. "cloudflared"). Lowercase letters, digits and
	// hyphens, starting with a letter. Required.
	Name string
	// Container image. Required. Pin a version, not latest. Fully qualify it for the VM runtime
	// (e.g. "docker.io/...").
	Image string
	// Container args (the image entrypoint is kept). Inputs, so service URIs can be interpolated.
	Args pulumi.StringArrayInput
	// Plain environment variables.
	EnvVars map[string]string
	// Credential to join the external network. Required. Stored in Secret Manager.
	Credential *Credential
	// Where the container runs. Defaults to RuntimeVM.
	Runtime Runtime
	// VM runtime settings. Defaults apply when nil.
	VM *VMArgs
	// Instance count: VMs or worker pool instances. Defaults to 1. Use 2 for HA. The free tier
	// covers one e2-micro.
	Replicas int
	// Whether to protect the VMs or the worker pool from deletion. Defaults to false.
	DeletionProtection bool
	// TCP egress check that delays the connector's start until the VPC path to Cloud Run works.
	// Disabled if nil.
	EgressProbe *EgressProbe

	// Worker pool runtime only. Container limits. Defaults to 1 vCPU, the gen2 minimum with CPU
	// always allocated, and 512 MiB.
	ResourceLimits pulumi.StringMap
	// Worker pool runtime only. HTTP startup probe. Disabled if nil.
	StartupProbe *Probe
	// Worker pool runtime only. HTTP liveness probe. Disabled if nil.
	LivenessProbe *Probe
}

// VMArgs configures the VM runtime. All fields are optional.
type VMArgs struct {
	// Defaults to "e2-micro", the free tier machine type.
	MachineType string
	// Defaults to the scope region's "b" zone (e.g. "us-central1-b"), which exists in the three
	// free tier regions.
	Zone string
	// Defaults to "debian-cloud/debian-13". Must be Debian based: the startup script uses apt.
	BootImage string
	// Standard persistent disk size in GB. Defaults to 10, within the 30 GB free tier.
	DiskSizeGB int
	// Env vars added to Args.EnvVars on the VM runtime only (e.g. to select IPv6).
	EnvVars map[string]string
	// Internet (IPv6) egress allowed on top of TCP 80 and 443, which apt and the image registry
	// need. Other egress is denied, except to the Private Google Access VIPs.
	InternetEgress []EgressRule
}

// Egress rule protocols.
const (
	ProtocolTCP = "tcp"
	ProtocolUDP = "udp"
)

// EgressRule allows egress on a protocol and ports.
type EgressRule struct {
	// ProtocolTCP or ProtocolUDP.
	Protocol string
	// Ports or ranges (e.g. "7844", "1000-2000"). All ports when empty.
	Ports []string
}

// EgressProbe checks with a TCP connection (not an HTTP request) to Host on port 443 that the
// VPC path works before the connector starts, so it only joins its external network once it can
// reach the services.
//
// On the worker pool runtime, it's a sidecar that listens on Port once the check succeeds, so its
// TCP startup probe passes; the connector container depends on it. On the VM runtime, the startup
// script runs the check, and Image, Port and ResourceLimits are ignored.
//
// A TCP connection proves DNS resolution of the private run.app zone and the route through Private
// Google Access. It ends at Google's front end, so it doesn't check that the service is healthy or
// accepts requests. Every run.app host resolves to the same addresses, so one host is enough.
type EgressProbe struct {
	// Host to connect to on port 443, without scheme (e.g. "backend-abc-uc.a.run.app"). Required.
	Host pulumi.StringInput
	// Container image with busybox nc and httpd. Defaults to busybox pinned by digest.
	Image string
	// Local port the probe listens on once the TCP check succeeds. Defaults to 8081.
	Port int
	// Container limits. Defaults to 0.08 vCPU and 128 MiB.
	ResourceLimits pulumi.StringMap
}

// Credential is a secret delivered as a file (preferred) or as an env var.
// Exactly one of FilePath or EnvVar must be set.
type Credential struct {
	// Secret value (e.g. a tunnel token).
	Value pulumi.StringInput
	// Absolute path of the mounted file (e.g. "/etc/cloudflared/token").
	FilePath string
	// Env var name, for processes that only read credentials from the environment.
	EnvVar string
}

// Probe is an HTTP health check on the connector container.
type Probe struct {
	Path                string
	Port                int
	InitialDelaySeconds int
	PeriodSeconds       int
	TimeoutSeconds      int
	FailureThreshold    int
}

// NetworkArgs configures the network shared by the connectors of a scope.
type NetworkArgs struct {
	// Existing network name. Defaults to a dedicated network.
	// The private run.app zone affects every resource on it.
	NetworkName string
	// Existing subnet name. Required with NetworkName. Must have Private Google Access, and for
	// the VM runtime, be dual-stack (IPv4 and IPv6) with external IPv6.
	SubnetName string
	// CIDR of the dedicated subnet. Defaults to "10.10.0.0/26".
	IPCidrRange string
}
