package connector

import (
	// Embeds the VM startup script template.
	_ "embed"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"text/template"

	"github.com/pulumi/pulumi-gcp/sdk/v10/go/gcp/compute"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
)

const (
	defaultMachineType = "e2-micro"
	defaultBootImage   = "debian-cloud/debian-13"
	defaultDiskSizeGB  = 10
	// The "b" zone exists in us-west1, us-central1 and us-east1, the e2-micro free tier regions.
	defaultZoneSuffix = "-b"
	// The free tier covers 30 GB-months of standard persistent disk.
	bootDiskType = "pd-standard"
	// External IPv6 requires the Premium network tier.
	ipv6NetworkTier = "PREMIUM"
	stackTypeDual   = "IPV4_IPV6"

	// Same 3 minute budget as the worker pool egress probe (36 × 5s).
	vmEgressProbeAttempts = 36

	// Lower priority than the allow rules (1000), higher than the implied allow-all (65535).
	denyEgressPriority = 65000
	// The private.googleapis.com VIPs the run.app zone resolves to.
	privateGoogleAccessRange = "199.36.153.8/30"
)

//go:embed vm-startup.sh.tmpl
var vmStartupScript string

var vmStartupTemplate = template.Must(template.New("vm-startup").
	Funcs(template.FuncMap{"q": shellQuote}).
	Parse(vmStartupScript))

// defaultInternetEgress lets apt (HTTP or HTTPS mirrors) and image registries through.
var defaultInternetEgress = []EgressRule{{Protocol: ProtocolTCP, Ports: []string{"80", "443"}}}

var shellSafePattern = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

type vmStartupData struct {
	Name                string
	Unit                string
	RunDir              string
	Project             string
	SecretID            string
	SecretVersion       string
	CredentialEnvVar    string
	EgressProbeHost     string
	EgressProbeAttempts int
	PodmanCommand       string
}

// deployVMs runs the connector container with Podman on one VM per replica. VMs have an external
// IPv6 address for internet egress and an internal IPv4 address for Private Google Access, which
// reaches the run.app services and Secret Manager. Egress is otherwise denied.
func (c *TunnelConnector) deployVMs(ctx *pulumi.Context, scope Scope, network *Network, args *Args) error {
	err := c.createEgressFirewalls(ctx, scope, network, args)
	if err != nil {
		return err
	}

	zone := args.VM.Zone
	if zone == "" {
		zone = scope.Region + defaultZoneSuffix
	}

	startupScript := c.newStartupScript(scope, args)

	// The startup script reads the credential at boot and needs the allow rules.
	dependsOn := []pulumi.Resource{c.credentialAccessor}
	for _, firewall := range c.firewalls {
		dependsOn = append(dependsOn, firewall)
	}

	for replica := range args.Replicas {
		// Auto-named, without Name: a replacement creates the new VM before deleting the old one,
		// so the new connector joins before the old one leaves.
		instanceName := scope.Namer.NewResourceName(args.Name, fmt.Sprintf("connector-%d", replica), 55)
		instance, err := compute.NewInstance(ctx, instanceName, &compute.InstanceArgs{
			Project:     pulumi.String(scope.Project),
			Zone:        pulumi.String(zone),
			MachineType: pulumi.String(args.VM.MachineType),
			Description: pulumi.String(fmt.Sprintf("Tunnel connector (%s)", args.Name)),
			Labels:      scope.Labels,
			BootDisk: &compute.InstanceBootDiskArgs{
				InitializeParams: &compute.InstanceBootDiskInitializeParamsArgs{
					Image: pulumi.String(args.VM.BootImage),
					Size:  pulumi.Int(args.VM.DiskSizeGB),
					Type:  pulumi.String(bootDiskType),
				},
			},
			NetworkInterfaces: compute.InstanceNetworkInterfaceArray{
				// No access config: no external IPv4.
				&compute.InstanceNetworkInterfaceArgs{
					Subnetwork:        network.subnetName,
					SubnetworkProject: pulumi.String(scope.Project),
					StackType:         pulumi.String(stackTypeDual),
					Ipv6AccessConfigs: compute.InstanceNetworkInterfaceIpv6AccessConfigArray{
						&compute.InstanceNetworkInterfaceIpv6AccessConfigArgs{
							NetworkTier: pulumi.String(ipv6NetworkTier),
						},
					},
				},
			},
			ServiceAccount: &compute.InstanceServiceAccountArgs{
				Email: c.serviceAccount.Email,
				// Access is limited by IAM: the account can only read the credential.
				Scopes: pulumi.ToStringArray([]string{"cloud-platform"}),
			},
			ShieldedInstanceConfig: &compute.InstanceShieldedInstanceConfigArgs{
				EnableSecureBoot:          pulumi.Bool(true),
				EnableVtpm:                pulumi.Bool(true),
				EnableIntegrityMonitoring: pulumi.Bool(true),
			},
			Metadata: pulumi.StringMap{
				"enable-oslogin":         pulumi.String("TRUE"),
				"block-project-ssh-keys": pulumi.String("TRUE"),
			},
			// Unlike the startup-script metadata key, a change replaces the VM, so it takes effect.
			MetadataStartupScript:  startupScript,
			DeletionProtection:     pulumi.Bool(args.DeletionProtection),
			AllowStoppingForUpdate: pulumi.Bool(true),
		}, pulumi.Parent(scope.Parent), pulumi.DependsOn(dependsOn))
		if err != nil {
			return fmt.Errorf("failed to create connector instance: %w", err)
		}
		c.instances = append(c.instances, instance)
	}

	return nil
}

// createEgressFirewalls denies the VMs' egress except to the internet over IPv6 on the allowed
// ports, and to the Private Google Access VIPs. Rules target the connector's service account, so
// other resources on the network are unaffected. Ingress is denied by the implied rule.
func (c *TunnelConnector) createEgressFirewalls(ctx *pulumi.Context, scope Scope, network *Network, args *Args) error {
	targets := pulumi.StringArray{c.serviceAccount.Email}

	internetRules := slices.Concat(defaultInternetEgress, args.VM.InternetEgress)
	internetAllows := make(compute.FirewallAllowArray, 0, len(internetRules))
	for _, rule := range internetRules {
		internetAllows = append(internetAllows, &compute.FirewallAllowArgs{
			Protocol: pulumi.String(rule.Protocol),
			Ports:    pulumi.ToStringArray(rule.Ports),
		})
	}

	rules := []struct {
		name string
		args *compute.FirewallArgs
	}{
		{
			name: "deny-egress-ipv4",
			args: &compute.FirewallArgs{
				Priority:          pulumi.Int(denyEgressPriority),
				Denies:            compute.FirewallDenyArray{&compute.FirewallDenyArgs{Protocol: pulumi.String("all")}},
				DestinationRanges: pulumi.ToStringArray([]string{"0.0.0.0/0"}),
			},
		},
		{
			name: "deny-egress-ipv6",
			args: &compute.FirewallArgs{
				Priority:          pulumi.Int(denyEgressPriority),
				Denies:            compute.FirewallDenyArray{&compute.FirewallDenyArgs{Protocol: pulumi.String("all")}},
				DestinationRanges: pulumi.ToStringArray([]string{"::/0"}),
			},
		},
		{
			name: "allow-google",
			args: &compute.FirewallArgs{
				Allows: compute.FirewallAllowArray{&compute.FirewallAllowArgs{
					Protocol: pulumi.String(ProtocolTCP),
					Ports:    pulumi.ToStringArray([]string{"443"}),
				}},
				DestinationRanges: pulumi.ToStringArray([]string{privateGoogleAccessRange}),
			},
		},
		{
			name: "allow-internet",
			args: &compute.FirewallArgs{
				Allows:            internetAllows,
				DestinationRanges: pulumi.ToStringArray([]string{"::/0"}),
			},
		},
	}

	for _, rule := range rules {
		firewallName := scope.Namer.NewResourceName(args.Name, rule.name, 63)
		rule.args.Project = pulumi.String(scope.Project)
		rule.args.Name = pulumi.String(firewallName)
		rule.args.Network = network.networkName
		rule.args.Direction = pulumi.String("EGRESS")
		rule.args.TargetServiceAccounts = targets
		rule.args.Description = pulumi.String(fmt.Sprintf("Tunnel connector (%s) egress", args.Name))

		firewall, err := compute.NewFirewall(ctx, firewallName, rule.args, pulumi.Parent(scope.Parent))
		if err != nil {
			return fmt.Errorf("failed to create connector firewall %s: %w", rule.name, err)
		}
		c.firewalls = append(c.firewalls, firewall)
	}

	return nil
}

// newStartupScript renders the script that installs Podman, fetches the credential, checks egress
// and starts the connector as a systemd unit. It holds no secret: the credential is read from
// Secret Manager at boot. The credential version is pinned, so a rotation replaces the VM.
func (c *TunnelConnector) newStartupScript(scope Scope, args *Args) pulumi.StringOutput {
	containerArgs := pulumi.StringArray{}.ToStringArrayOutput()
	if args.Args != nil {
		containerArgs = args.Args.ToStringArrayOutput()
	}
	egressProbeHost := pulumi.String("").ToStringOutput()
	if args.EgressProbe != nil {
		egressProbeHost = args.EgressProbe.Host.ToStringOutput()
	}

	return pulumi.All(containerArgs, c.credentialSecret.SecretId, c.credentialVersion.Version, egressProbeHost).
		ApplyT(func(values []interface{}) (string, error) {
			unit := "connector-" + args.Name
			runDir := "/run/" + unit
			data := vmStartupData{
				Name:                args.Name,
				Unit:                unit,
				RunDir:              runDir,
				Project:             scope.Project,
				SecretID:            values[1].(string),
				SecretVersion:       values[2].(string),
				CredentialEnvVar:    args.Credential.EnvVar,
				EgressProbeHost:     values[3].(string),
				EgressProbeAttempts: vmEgressProbeAttempts,
				PodmanCommand:       podmanCommand(args, unit, runDir, values[0].([]string)),
			}

			var script strings.Builder
			if err := vmStartupTemplate.Execute(&script, data); err != nil {
				return "", fmt.Errorf("failed to render startup script for connector %s: %w", args.Name, err)
			}

			return script.String(), nil
		}).(pulumi.StringOutput)
}

// podmanCommand returns the shell-quoted command that runs the connector container.
func podmanCommand(args *Args, unit, runDir string, containerArgs []string) string {
	command := []string{
		"podman", "run", "--rm", "--replace", "--name", unit,
		// Docker's and Podman's default bridge networks have no IPv6; the host has the external IPv6.
		"--network", "host",
		// Pulled once: restarts and reboots reuse the image on the boot disk.
		"--pull", "missing",
	}

	envVars := map[string]string{}
	maps.Copy(envVars, args.EnvVars)
	maps.Copy(envVars, args.VM.EnvVars)
	// Sorted so the script, and the VM, is stable across runs.
	for _, name := range slices.Sorted(maps.Keys(envVars)) {
		command = append(command, "--env", name+"="+envVars[name])
	}

	if args.Credential.EnvVar != "" {
		command = append(command, "--env-file", runDir+"/credential.env")
	} else {
		command = append(command, "--volume", runDir+"/credential:"+args.Credential.FilePath+":ro")
	}

	command = append(command, args.Image)
	command = append(command, containerArgs...)

	quoted := make([]string, 0, len(command))
	for _, word := range command {
		quoted = append(quoted, shellQuote(word))
	}

	return strings.Join(quoted, " ")
}

// shellQuote quotes a word for bash, leaving words without special characters as they are.
func shellQuote(word string) string {
	if shellSafePattern.MatchString(word) {
		return word
	}

	return "'" + strings.ReplaceAll(word, "'", `'\''`) + "'"
}

// vmWithDefaults validates the VM settings and returns a copy with defaults applied.
func vmWithDefaults(connectorName string, vm *VMArgs) (*VMArgs, error) {
	defaulted := VMArgs{}
	if vm != nil {
		defaulted = *vm
	}

	if defaulted.DiskSizeGB < 0 {
		return nil, fmt.Errorf("disk size must not be negative for connector %s", connectorName)
	}
	for _, rule := range defaulted.InternetEgress {
		if rule.Protocol != ProtocolTCP && rule.Protocol != ProtocolUDP {
			return nil, fmt.Errorf("egress protocol must be tcp or udp for connector %s: %q", connectorName, rule.Protocol)
		}
	}

	if defaulted.MachineType == "" {
		defaulted.MachineType = defaultMachineType
	}
	if defaulted.BootImage == "" {
		defaulted.BootImage = defaultBootImage
	}
	if defaulted.DiskSizeGB == 0 {
		defaulted.DiskSizeGB = defaultDiskSizeGB
	}

	return &defaulted, nil
}
