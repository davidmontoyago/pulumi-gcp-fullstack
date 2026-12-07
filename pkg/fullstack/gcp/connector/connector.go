package connector

import (
	"errors"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"

	cloudrunv2 "github.com/pulumi/pulumi-gcp/sdk/v10/go/gcp/cloudrunv2"
	"github.com/pulumi/pulumi-gcp/sdk/v10/go/gcp/compute"
	"github.com/pulumi/pulumi-gcp/sdk/v10/go/gcp/projects"
	"github.com/pulumi/pulumi-gcp/sdk/v10/go/gcp/secretmanager"
	"github.com/pulumi/pulumi-gcp/sdk/v10/go/gcp/serviceaccount"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
)

const (
	// Only private ranges and Private Google Access VIPs go through the VPC.
	// Everything else uses Cloud Run's built-in internet egress (no Cloud NAT).
	egressPrivateRangesOnly = "PRIVATE_RANGES_ONLY"
	credentialVolumeName    = "credential"
	// Readable by non-root images (e.g. cloudflared runs as uid 65532).
	credentialFileMode = 0444
)

// defaultResourceLimits are the worker pool minimums: gen2 with CPU always allocated rejects less
// than 1 vCPU in total across containers.
// See: https://docs.cloud.google.com/run/docs/configuring/workerpools/cpu
var defaultResourceLimits = pulumi.StringMap{
	"cpu":    pulumi.String("1"),
	"memory": pulumi.String("512Mi"),
}

// connectorNamePattern keeps names valid in resource names, systemd units and file paths.
var connectorNamePattern = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

// TunnelConnector holds the resources of a deployed connector.
type TunnelConnector struct {
	name    string
	runtime Runtime

	serviceAccount     *serviceaccount.Account
	credentialSecret   *secretmanager.Secret
	credentialVersion  *secretmanager.SecretVersion
	credentialAccessor *secretmanager.SecretIamMember
	workerPool         *cloudrunv2.WorkerPool
	instances          []*compute.Instance
	firewalls          []*compute.Firewall
}

// Deploy runs a connector process on the connectors network, on a VM (default) or a Cloud Run
// worker pool. See Runtime for the trade-offs.
// The credential is readable only by the connector's own service account, which has no project roles.
func Deploy(ctx *pulumi.Context, scope Scope, network *Network, args *Args) (*TunnelConnector, error) {
	if network == nil {
		return nil, errors.New("connector network is required")
	}
	args, err := withDefaults(args)
	if err != nil {
		return nil, err
	}

	connector := &TunnelConnector{name: args.Name, runtime: args.Runtime}

	accountName := scope.Namer.NewResourceName(args.Name, "connector", 28)
	connector.serviceAccount, err = serviceaccount.NewAccount(ctx, accountName, &serviceaccount.AccountArgs{
		Project:     pulumi.String(scope.Project),
		AccountId:   pulumi.String(accountName),
		DisplayName: pulumi.String(fmt.Sprintf("Tunnel connector (%s)", args.Name)),
	}, pulumi.Parent(scope.Parent))
	if err != nil {
		return nil, fmt.Errorf("failed to create connector service account: %w", err)
	}

	err = connector.storeCredential(ctx, scope, args)
	if err != nil {
		return nil, err
	}

	if args.Runtime == RuntimeWorkerPool {
		err = connector.deployWorkerPool(ctx, scope, network, args)
	} else {
		err = connector.deployVMs(ctx, scope, network, args)
	}
	if err != nil {
		return nil, err
	}

	return connector, nil
}

// deployWorkerPool runs the connector as a Cloud Run worker pool with Direct VPC egress.
func (c *TunnelConnector) deployWorkerPool(ctx *pulumi.Context, scope Scope, network *Network, args *Args) error {
	container := &cloudrunv2.WorkerPoolTemplateContainerArgs{
		Name:      pulumi.String(args.Name),
		Image:     pulumi.String(args.Image),
		Args:      args.Args,
		Envs:      newEnvVars(args, c.credentialVersion),
		Resources: &cloudrunv2.WorkerPoolTemplateContainerResourcesArgs{Limits: args.ResourceLimits},
	}
	if args.StartupProbe != nil {
		container.StartupProbe = newStartupProbe(args.StartupProbe)
	}
	if args.LivenessProbe != nil {
		container.LivenessProbe = newLivenessProbe(args.LivenessProbe)
	}

	containers := cloudrunv2.WorkerPoolTemplateContainerArray{container}
	if args.EgressProbe != nil {
		// The connector starts only after the probe's startup probe passes.
		container.DependsOns = pulumi.ToStringArray([]string{egressProbeName})
		containers = append(containers, newEgressProbeContainer(args.EgressProbe))
	}

	template := &cloudrunv2.WorkerPoolTemplateArgs{
		ServiceAccount: c.serviceAccount.Email,
		Containers:     containers,
		VpcAccess: &cloudrunv2.WorkerPoolTemplateVpcAccessArgs{
			Egress: pulumi.String(egressPrivateRangesOnly),
			NetworkInterfaces: cloudrunv2.WorkerPoolTemplateVpcAccessNetworkInterfaceArray{
				&cloudrunv2.WorkerPoolTemplateVpcAccessNetworkInterfaceArgs{
					Network:    network.networkName,
					Subnetwork: network.subnetName,
				},
			},
		},
	}

	if args.Credential.FilePath != "" {
		template.Volumes = cloudrunv2.WorkerPoolTemplateVolumeArray{
			&cloudrunv2.WorkerPoolTemplateVolumeArgs{
				Name: pulumi.String(credentialVolumeName),
				Secret: &cloudrunv2.WorkerPoolTemplateVolumeSecretArgs{
					Secret: c.credentialSecret.SecretId,
					Items: cloudrunv2.WorkerPoolTemplateVolumeSecretItemArray{
						&cloudrunv2.WorkerPoolTemplateVolumeSecretItemArgs{
							Path: pulumi.String(path.Base(args.Credential.FilePath)),
							// Pinned so a rotation rolls out a new revision.
							Version: c.credentialVersion.Version,
							Mode:    pulumi.Int(credentialFileMode),
						},
					},
				},
			},
		}
		container.VolumeMounts = cloudrunv2.WorkerPoolTemplateContainerVolumeMountArray{
			&cloudrunv2.WorkerPoolTemplateContainerVolumeMountArgs{
				Name:      pulumi.String(credentialVolumeName),
				MountPath: pulumi.String(path.Dir(args.Credential.FilePath)),
			},
		}
	}

	workerPoolName := scope.Namer.NewResourceName(args.Name, "connector", 49)
	workerPool, err := cloudrunv2.NewWorkerPool(ctx, workerPoolName, &cloudrunv2.WorkerPoolArgs{
		Project:            pulumi.String(scope.Project),
		Location:           pulumi.String(scope.Region),
		Name:               pulumi.String(workerPoolName),
		Description:        pulumi.String(fmt.Sprintf("Tunnel connector (%s)", args.Name)),
		Labels:             scope.Labels,
		DeletionProtection: pulumi.Bool(args.DeletionProtection),
		Scaling: &cloudrunv2.WorkerPoolScalingArgs{
			ScalingMode:         pulumi.String("MANUAL"),
			ManualInstanceCount: pulumi.Int(args.Replicas),
		},
		Template: template,
	}, pulumi.Parent(scope.Parent))
	if err != nil {
		return fmt.Errorf("failed to create connector worker pool: %w", err)
	}
	c.workerPool = workerPool

	return nil
}

// storeCredential stores the credential in Secret Manager and grants access to the connector only.
func (c *TunnelConnector) storeCredential(ctx *pulumi.Context, scope Scope, args *Args) error {
	secretManagerAPI, err := projects.NewService(ctx, scope.Namer.NewResourceName(args.Name, "secretmanager-api", 63), &projects.ServiceArgs{
		Project:          pulumi.String(scope.Project),
		Service:          pulumi.String("secretmanager.googleapis.com"),
		DisableOnDestroy: pulumi.Bool(false),
	}, pulumi.Parent(scope.Parent), pulumi.RetainOnDelete(true))
	if err != nil {
		return fmt.Errorf("failed to enable Secret Manager API: %w", err)
	}

	secretID := scope.Namer.NewResourceName(args.Name, "credential", 63)
	c.credentialSecret, err = secretmanager.NewSecret(ctx, secretID, &secretmanager.SecretArgs{
		Project:  pulumi.String(scope.Project),
		SecretId: pulumi.String(secretID),
		Labels:   scope.Labels,
		Replication: &secretmanager.SecretReplicationArgs{
			// With google-managed default encryption
			Auto: &secretmanager.SecretReplicationAutoArgs{},
		},
	}, pulumi.Parent(scope.Parent), pulumi.DependsOn([]pulumi.Resource{secretManagerAPI}))
	if err != nil {
		return fmt.Errorf("failed to create connector credential secret: %w", err)
	}

	c.credentialVersion, err = secretmanager.NewSecretVersion(ctx, scope.Namer.NewResourceName(args.Name, "credential-version", 63), &secretmanager.SecretVersionArgs{
		Secret:     c.credentialSecret.ID(),
		SecretData: pulumi.ToSecret(args.Credential.Value.ToStringOutput()).(pulumi.StringOutput),
	}, pulumi.Parent(scope.Parent))
	if err != nil {
		return fmt.Errorf("failed to create connector credential version: %w", err)
	}

	c.credentialAccessor, err = secretmanager.NewSecretIamMember(ctx, scope.Namer.NewResourceName(args.Name, "credential-accessor", 63), &secretmanager.SecretIamMemberArgs{
		Project:  pulumi.String(scope.Project),
		SecretId: c.credentialSecret.SecretId,
		Role:     pulumi.String("roles/secretmanager.secretAccessor"),
		Member:   pulumi.Sprintf("serviceAccount:%s", c.serviceAccount.Email),
	}, pulumi.Parent(scope.Parent))
	if err != nil {
		return fmt.Errorf("failed to grant connector credential accessor: %w", err)
	}

	return nil
}

// withDefaults validates the args and returns a copy with defaults applied.
func withDefaults(args *Args) (*Args, error) {
	if args == nil {
		return nil, errors.New("connector args are required")
	}
	if args.Name == "" {
		return nil, errors.New("connector name is required")
	}
	if !connectorNamePattern.MatchString(args.Name) {
		return nil, fmt.Errorf("connector name must be lowercase letters, digits and hyphens, starting with a letter: %q", args.Name)
	}
	if args.Image == "" {
		return nil, fmt.Errorf("image is required for connector %s", args.Name)
	}
	credential := args.Credential
	if credential == nil || credential.Value == nil {
		return nil, fmt.Errorf("credential is required for connector %s", args.Name)
	}
	if (credential.FilePath == "") == (credential.EnvVar == "") {
		return nil, fmt.Errorf("exactly one of credential file path or env var is required for connector %s", args.Name)
	}
	if credential.FilePath != "" && (!path.IsAbs(credential.FilePath) || path.Dir(credential.FilePath) == "/") {
		return nil, fmt.Errorf("credential file path for connector %s must be absolute and inside a directory: %q", args.Name, credential.FilePath)
	}
	if args.Replicas < 0 {
		return nil, fmt.Errorf("replicas must not be negative for connector %s", args.Name)
	}

	defaulted := *args
	if defaulted.Replicas == 0 {
		defaulted.Replicas = 1
	}
	switch defaulted.Runtime {
	case "", RuntimeVM:
		defaulted.Runtime = RuntimeVM
		vm, err := vmWithDefaults(args.Name, defaulted.VM)
		if err != nil {
			return nil, err
		}
		defaulted.VM = vm
	case RuntimeWorkerPool:
		if defaulted.ResourceLimits == nil {
			defaulted.ResourceLimits = defaultResourceLimits
		}
	default:
		return nil, fmt.Errorf("invalid runtime %q for connector %s", args.Runtime, args.Name)
	}
	if defaulted.EgressProbe != nil {
		egressProbe, err := egressProbeWithDefaults(args.Name, defaulted.EgressProbe)
		if err != nil {
			return nil, err
		}
		defaulted.EgressProbe = egressProbe
	}

	return &defaulted, nil
}

func newEnvVars(args *Args, credentialVersion *secretmanager.SecretVersion) cloudrunv2.WorkerPoolTemplateContainerEnvArray {
	envVars := make(cloudrunv2.WorkerPoolTemplateContainerEnvArray, 0, len(args.EnvVars)+1)
	// Sorted so the env var order, and the container template, is stable across runs.
	for _, name := range slices.Sorted(maps.Keys(args.EnvVars)) {
		envVars = append(envVars, &cloudrunv2.WorkerPoolTemplateContainerEnvArgs{
			Name:  pulumi.String(name),
			Value: pulumi.String(args.EnvVars[name]),
		})
	}

	if args.Credential.EnvVar != "" {
		envVars = append(envVars, &cloudrunv2.WorkerPoolTemplateContainerEnvArgs{
			Name: pulumi.String(args.Credential.EnvVar),
			ValueSource: &cloudrunv2.WorkerPoolTemplateContainerEnvValueSourceArgs{
				SecretKeyRef: &cloudrunv2.WorkerPoolTemplateContainerEnvValueSourceSecretKeyRefArgs{
					Secret:  credentialVersion.Secret,
					Version: credentialVersion.Version,
				},
			},
		})
	}

	return envVars
}

func newStartupProbe(probe *Probe) *cloudrunv2.WorkerPoolTemplateContainerStartupProbeArgs {
	return &cloudrunv2.WorkerPoolTemplateContainerStartupProbeArgs{
		HttpGet: &cloudrunv2.WorkerPoolTemplateContainerStartupProbeHttpGetArgs{
			Path: pulumi.String(probe.Path),
			Port: pulumi.Int(probe.Port),
		},
		InitialDelaySeconds: pulumi.Int(probe.InitialDelaySeconds),
		PeriodSeconds:       pulumi.Int(probe.PeriodSeconds),
		TimeoutSeconds:      pulumi.Int(probe.TimeoutSeconds),
		FailureThreshold:    pulumi.Int(probe.FailureThreshold),
	}
}

func newLivenessProbe(probe *Probe) *cloudrunv2.WorkerPoolTemplateContainerLivenessProbeArgs {
	return &cloudrunv2.WorkerPoolTemplateContainerLivenessProbeArgs{
		HttpGet: &cloudrunv2.WorkerPoolTemplateContainerLivenessProbeHttpGetArgs{
			Path: pulumi.String(probe.Path),
			Port: pulumi.Int(probe.Port),
		},
		InitialDelaySeconds: pulumi.Int(probe.InitialDelaySeconds),
		PeriodSeconds:       pulumi.Int(probe.PeriodSeconds),
		TimeoutSeconds:      pulumi.Int(probe.TimeoutSeconds),
		FailureThreshold:    pulumi.Int(probe.FailureThreshold),
	}
}

// GetName returns the connector name.
func (c *TunnelConnector) GetName() string {
	return c.name
}

// GetServiceAccount returns the connector's service account.
func (c *TunnelConnector) GetServiceAccount() *serviceaccount.Account {
	return c.serviceAccount
}

// GetCredentialSecret returns the Secret Manager secret holding the credential.
func (c *TunnelConnector) GetCredentialSecret() *secretmanager.Secret {
	return c.credentialSecret
}

// GetCredentialSecretVersion returns the secret version mounted by the connector.
func (c *TunnelConnector) GetCredentialSecretVersion() *secretmanager.SecretVersion {
	return c.credentialVersion
}

// GetRuntime returns where the connector runs.
func (c *TunnelConnector) GetRuntime() Runtime {
	return c.runtime
}

// GetWorkerPool returns the worker pool running the connector, or nil on the VM runtime.
func (c *TunnelConnector) GetWorkerPool() *cloudrunv2.WorkerPool {
	return c.workerPool
}

// GetInstances returns the VMs running the connector, one per replica, or nil on the worker pool runtime.
func (c *TunnelConnector) GetInstances() []*compute.Instance {
	return c.instances
}

// GetFirewalls returns the VMs' egress firewall rules, or nil on the worker pool runtime.
func (c *TunnelConnector) GetFirewalls() []*compute.Firewall {
	return c.firewalls
}
