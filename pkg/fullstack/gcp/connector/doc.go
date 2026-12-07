// Package connector deploys tunnel connectors for private Cloud Run services.
//
// A tunnel connector is a long-running proxy process (e.g. cloudflared) that opens outbound-only
// connections to an external network, such as an edge or an overlay, and relays its traffic to
// Cloud Run services with internal-only ingress. It needs no public IP, load balancer or open port.
//
// Connectors run on a network with Private Google Access and a private run.app DNS zone, so
// service traffic stays internal. Two runtimes (see Runtime):
//   - VM (default, cheaper): Podman on an e2-micro with external IPv6 for edge traffic, within the
//     free tier.
//   - Cloud Run worker pool: managed, with Direct VPC egress (private-ranges-only) and Cloud Run's
//     built-in internet egress, ~$26/mo per replica.
//
// See: docs/design/tunnel-connector.md
package connector
