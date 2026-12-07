package connector_test

import (
	"testing"

	"github.com/pulumi/pulumi-gcp/sdk/v10/go/gcp/compute"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/davidmontoyago/pulumi-gcp-fullstack/pkg/fullstack/gcp/connector"
)

func TestDeploy_CloudflaredVM(t *testing.T) {
	t.Parallel()

	err := pulumi.RunErr(func(ctx *pulumi.Context) error {
		network, err := connector.NewNetwork(ctx, testScope(), nil)
		require.NoError(t, err)

		tunnelConnector, err := connector.Deploy(ctx, testScope(), network, connector.Cloudflared(pulumi.String(testTunnelAuth)))
		require.NoError(t, err)
		assert.Equal(t, connector.RuntimeVM, tunnelConnector.GetRuntime(), "VM should be the default runtime")
		assert.Nil(t, tunnelConnector.GetWorkerPool(), "VM runtime should not create a worker pool")

		require.Len(t, tunnelConnector.GetInstances(), 1, "Should default to one VM")
		instance := tunnelConnector.GetInstances()[0]
		assert.Equal(t, "e2-micro", awaitOutput(t, ctx, instance.MachineType).Value)
		assert.Equal(t, "us-central1-b", awaitOutput(t, ctx, instance.Zone).Value)
		assert.Equal(t, map[string]string{"env": "test"}, awaitOutput(t, ctx, instance.Labels).Value)
		assert.Equal(t, false, *awaitOutput(t, ctx, instance.DeletionProtection).Value.(*bool))

		bootDisk := awaitOutput(t, ctx, instance.BootDisk).Value.(compute.InstanceBootDisk)
		assert.Equal(t, "debian-cloud/debian-13", *bootDisk.InitializeParams.Image)
		assert.Equal(t, 10, *bootDisk.InitializeParams.Size)
		assert.Equal(t, "pd-standard", *bootDisk.InitializeParams.Type, "Boot disk should be in the free tier")

		networkInterfaces := awaitOutput(t, ctx, instance.NetworkInterfaces).Value.([]compute.InstanceNetworkInterface)
		require.Len(t, networkInterfaces, 1)
		networkInterface := networkInterfaces[0]
		assert.Equal(t, "test-connector-subnet", *networkInterface.Subnetwork)
		assert.Equal(t, "IPV4_IPV6", *networkInterface.StackType)
		assert.Empty(t, networkInterface.AccessConfigs, "VM should have no external IPv4")
		require.Len(t, networkInterface.Ipv6AccessConfigs, 1, "VM should have an external IPv6")
		assert.Equal(t, "PREMIUM", networkInterface.Ipv6AccessConfigs[0].NetworkTier)

		serviceAccount := awaitOutput(t, ctx, instance.ServiceAccount).Value.(*compute.InstanceServiceAccount)
		assert.Equal(t, awaitOutput(t, ctx, tunnelConnector.GetServiceAccount().Email).Value, *serviceAccount.Email)

		shielded := awaitOutput(t, ctx, instance.ShieldedInstanceConfig).Value.(compute.InstanceShieldedInstanceConfig)
		assert.True(t, *shielded.EnableSecureBoot)
		assert.Equal(t, map[string]string{"enable-oslogin": "TRUE", "block-project-ssh-keys": "TRUE"}, awaitOutput(t, ctx, instance.Metadata).Value)

		script := *awaitOutput(t, ctx, instance.MetadataStartupScript).Value.(*string)
		assert.NotContains(t, script, testTunnelAuth, "Startup script should not hold the credential")
		assert.Contains(t, script, "gcloud secrets versions access 1 --secret=test-cloudflared-credential --project=test-project --out-file=/run/connector-cloudflared/credential", "Credential version should be pinned")
		assert.Contains(t, script, "chmod 0444 /run/connector-cloudflared/credential")
		assert.NotContains(t, script, "egress_probe_host", "No egress check unless enabled")
		assert.Contains(t, script, "exec podman run --rm --replace --name connector-cloudflared --network host --pull missing "+
			"--env GOMAXPROCS=1 --env GOMEMLIMIT=400MiB --env TUNNEL_EDGE_IP_VERSION=6 "+
			"--volume /run/connector-cloudflared/credential:/etc/cloudflared/token:ro "+
			"docker.io/cloudflare/cloudflared:2026.10.1 tunnel --loglevel warn --protocol http2 --metrics 0.0.0.0:2000 run --token-file /etc/cloudflared/token\n")
		assert.Contains(t, script, "systemctl restart connector-cloudflared.service\nlog \"started\"\n")
		assert.Contains(t, script, `log "credential version 1 fetched"`, "Boot steps should be logged to the serial console")
		assert.Contains(t, script, "StandardOutput=journal+console\nStandardError=journal+console\n", "Connector output should reach the serial console")

		firewalls := map[string]*compute.Firewall{}
		for _, firewall := range tunnelConnector.GetFirewalls() {
			firewalls[awaitOutput(t, ctx, firewall.Name).Value.(string)] = firewall
		}
		require.Len(t, firewalls, 4)
		for _, firewall := range firewalls {
			assert.Equal(t, "EGRESS", awaitOutput(t, ctx, firewall.Direction).Value)
			assert.Equal(t, "test-connector-network", awaitOutput(t, ctx, firewall.Network).Value)
			assert.Equal(t, []string{"test-cloudflared-connector@test-project.iam.gserviceaccount.com"}, awaitOutput(t, ctx, firewall.TargetServiceAccounts).Value, "Rules should only target the connector")
		}

		denyIPv6 := firewalls["test-cloudflared-deny-egress-ipv6"]
		require.NotNil(t, denyIPv6)
		assert.Equal(t, []string{"::/0"}, awaitOutput(t, ctx, denyIPv6.DestinationRanges).Value)
		assert.Equal(t, 65000, *awaitOutput(t, ctx, denyIPv6.Priority).Value.(*int))
		require.NotNil(t, firewalls["test-cloudflared-deny-egress-ipv4"])

		allowGoogle := firewalls["test-cloudflared-allow-google"]
		require.NotNil(t, allowGoogle)
		assert.Equal(t, []string{"199.36.153.8/30"}, awaitOutput(t, ctx, allowGoogle.DestinationRanges).Value)

		allowInternet := firewalls["test-cloudflared-allow-internet"]
		require.NotNil(t, allowInternet)
		assert.Equal(t, []string{"::/0"}, awaitOutput(t, ctx, allowInternet.DestinationRanges).Value)
		assert.Equal(t, []compute.FirewallAllow{
			{Protocol: connector.ProtocolTCP, Ports: []string{"80", "443"}},
			{Protocol: connector.ProtocolTCP, Ports: []string{"7844"}},
		}, awaitOutput(t, ctx, allowInternet.Allows).Value, "cloudflared needs TCP 7844 to the edge")

		return nil
	}, pulumi.WithMocks("project", "stack", &connectorMocks{}))
	require.NoError(t, err)
}

func TestDeploy_VMCustom(t *testing.T) {
	t.Parallel()

	err := pulumi.RunErr(func(ctx *pulumi.Context) error {
		network, err := connector.NewNetwork(ctx, testScope(), nil)
		require.NoError(t, err)

		tunnelConnector, err := connector.Deploy(ctx, testScope(), network, &connector.Args{
			Name:               "tailscale",
			Image:              "registry.example.com/tailscale:v1.90.0",
			Args:               pulumi.ToStringArray([]string{"--hostname", "it's a vm"}),
			Replicas:           2,
			DeletionProtection: true,
			EnvVars:            map[string]string{testTSExtra: "--advertise-tags=tag:connector"},
			Credential:         &connector.Credential{Value: pulumi.String("tskey-auth-test"), EnvVar: testTSAuthKey},
			EgressProbe:        &connector.EgressProbe{Host: pulumi.String(testRunAppHost)},
			VM: &connector.VMArgs{
				MachineType:    "e2-small",
				Zone:           "us-central1-c",
				BootImage:      "ubuntu-os-cloud/ubuntu-2404-lts-amd64",
				DiskSizeGB:     20,
				InternetEgress: []connector.EgressRule{{Protocol: connector.ProtocolUDP, Ports: []string{"41641"}}},
			},
		})
		require.NoError(t, err)

		require.Len(t, tunnelConnector.GetInstances(), 2, "Should create one VM per replica")
		instance := tunnelConnector.GetInstances()[1]
		assert.Equal(t, "e2-small", awaitOutput(t, ctx, instance.MachineType).Value)
		assert.Equal(t, "us-central1-c", awaitOutput(t, ctx, instance.Zone).Value)
		assert.Equal(t, true, *awaitOutput(t, ctx, instance.DeletionProtection).Value.(*bool))
		bootDisk := awaitOutput(t, ctx, instance.BootDisk).Value.(compute.InstanceBootDisk)
		assert.Equal(t, "ubuntu-os-cloud/ubuntu-2404-lts-amd64", *bootDisk.InitializeParams.Image)
		assert.Equal(t, 20, *bootDisk.InitializeParams.Size)

		script := *awaitOutput(t, ctx, instance.MetadataStartupScript).Value.(*string)
		assert.Contains(t, script, `printf '%s=%s\n' TS_AUTHKEY "$(cat /run/connector-tailscale/credential)" >/run/connector-tailscale/credential.env`)
		assert.NotContains(t, script, "chmod 0444", "Env var credentials should stay readable by root only")
		assert.Contains(t, script, "egress_probe_host="+testRunAppHost+"\nfor attempt in $(seq 36); do", "Egress check should wait up to 3 minutes")
		assert.Contains(t, script, `timeout 5 bash -c 'exec 3<>"/dev/tcp/$1/443"' _ "$egress_probe_host" && break`, "Egress check should be a TCP connection")
		assert.Contains(t, script, `log "egress probe: TCP $egress_probe_host:443 reachable"`)
		assert.Contains(t, script, "exec podman run --rm --replace --name connector-tailscale --network host --pull missing "+
			"--env TS_EXTRA=--advertise-tags=tag:connector --env-file /run/connector-tailscale/credential.env "+
			`registry.example.com/tailscale:v1.90.0 --hostname 'it'\''s a vm'`+"\n", "Args should be shell-quoted")

		allows := []compute.FirewallAllow{}
		for _, firewall := range tunnelConnector.GetFirewalls() {
			if awaitOutput(t, ctx, firewall.Name).Value == "test-tailscale-allow-internet" {
				allows = awaitOutput(t, ctx, firewall.Allows).Value.([]compute.FirewallAllow)
			}
		}
		assert.Equal(t, []compute.FirewallAllow{
			{Protocol: connector.ProtocolTCP, Ports: []string{"80", "443"}},
			{Protocol: connector.ProtocolUDP, Ports: []string{"41641"}},
		}, allows)

		return nil
	}, pulumi.WithMocks("project", "stack", &connectorMocks{}))
	require.NoError(t, err)
}
