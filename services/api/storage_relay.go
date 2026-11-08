// How databases reach object storage for point-in-time archives, when nothing else on a
// node may (egress.go). Each node has a storage network (a bridge whose containers
// can't reach one another) and a relay on that network's gateway address, forwarding to
// object storage as the node itself reaches it. A database with point-in-time restore
// on, and the archiver's one-off commands, join that network and reach the store as
// tarmac-storage:18333, the same name on every node. The node's policy lets only the
// storage network reach the relay, and the store still needs the workspace's
// credentials (storage_accounts.go).

package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sync"
)

// The storage network, its bridge (the policy names it), the name databases reach the
// store by, and the relay.
const (
	storageNetwork   = "tarmac-storage"
	storageBridge    = "br-tm-storage" // at most 15 characters: an interface name
	storageHost      = "tarmac-storage"
	storageRelayPort = 18333
	storageRelay     = "tarmac-storage-relay"
)

// storageEndpoint is object storage as databases and archivers reach it, on any node.
var storageEndpoint = fmt.Sprintf("http://%s:%d", storageHost, storageRelayPort)

// storageAccessLocks keeps two starts from setting up the same node's relay at once,
// without one slow node holding up the others.
var storageAccessLocks nodeLocks

// nodeLocks is a mutex per node.
type nodeLocks struct {
	mu sync.Mutex
	m  map[string]*sync.Mutex
}

// of is node id's mutex.
func (l *nodeLocks) of(id string) *sync.Mutex {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.m == nil {
		l.m = map[string]*sync.Mutex{}
	}
	if l.m[id] == nil {
		l.m[id] = &sync.Mutex{}
	}
	return l.m[id]
}

// storageUpstream is where node n itself reaches object storage: a remote cluster's
// s3_endpoint (the tunnel's relay on the SSH host), else PITR_S3_UPSTREAM, by default
// compose's store on this Docker host's loopback.
func storageUpstream(n *node) string {
	if c := fleet.clusters[n.Cluster]; c != nil && c.overlay() && c.S3Endpoint != "" {
		if hp := endpointHostPort(c.S3Endpoint); hp != "" {
			return hp
		}
	}
	return env("PITR_S3_UPSTREAM", "127.0.0.1:8333")
}

// endpointHostPort is a URL's host:port, with the scheme's default port if it has none
// ("" if it isn't a URL with a host).
func endpointHostPort(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	port := u.Port()
	if port == "" {
		port = map[string]string{"https": "443"}[u.Scheme]
		if port == "" {
			port = "80"
		}
	}
	return net.JoinHostPort(u.Hostname(), port)
}

// storageNetworkCreate is the storage network's create request: a bridge with a fixed
// interface name, whose containers can't reach each other.
func storageNetworkCreate() map[string]any {
	return map[string]any{"Driver": "bridge", "Labels": map[string]string{"tarmac.network": "storage"},
		"Options": map[string]string{"com.docker.network.bridge.name": storageBridge, "com.docker.network.bridge.enable_icc": "false"}}
}

// ensureStorageAccess readies node n for a container that reaches object storage: the
// storage network and its relay. It returns the /etc/hosts entry that names the relay.
func ensureStorageAccess(ctx context.Context, n *node) (string, error) {
	mu := storageAccessLocks.of(n.ID)
	mu.Lock()
	defer mu.Unlock()
	ctx = withNode(ctx, n)
	if err := ensureNetworkOn(ctx, storageNetwork, storageNetworkCreate()); err != nil {
		return "", fmt.Errorf("storage network: %w", err)
	}
	gw, err := networkGateway(ctx, n, storageNetwork)
	if err != nil {
		return "", fmt.Errorf("storage network: %w", err)
	}
	if err := ensureStorageRelay(ctx, gw, storageUpstream(n)); err != nil {
		return "", fmt.Errorf("storage relay: %w", err)
	}
	return storageHost + ":" + gw, nil
}

// networkGateway is a network's gateway address on node n: the host's address on it.
func networkGateway(ctx context.Context, n *node, name string) (string, error) {
	var inspect struct{ IPAM struct{ Config []ipamConfig } }
	err := onNode(ctx, n, func(c *engineClient) error {
		return c.Call(ctx, http.MethodGet, "/networks/"+name, nil, nil, &inspect)
	})
	if err != nil {
		return "", err
	}
	return gatewayOf(inspect.IPAM.Config)
}

// ipamConfig is one of a network's address ranges, as Docker describes it.
type ipamConfig struct{ Subnet, Gateway string }

// gatewayOf is the first IPv4 gateway among a network's IPAM configs, or, where one
// isn't listed, its subnet's first address (Docker's default).
func gatewayOf(configs []ipamConfig) (string, error) {
	for _, c := range configs {
		if ip := net.ParseIP(c.Gateway); ip != nil && ip.To4() != nil {
			return ip.String(), nil
		}
		if ip, ipnet, err := net.ParseCIDR(c.Subnet); err == nil && ip.To4() != nil {
			gw := ipnet.IP.To4()
			gw = net.IPv4(gw[0], gw[1], gw[2], gw[3]+1)
			return gw.String(), nil
		}
	}
	return "", fmt.Errorf("no IPv4 gateway")
}

// storageRelaySpec is what a relay on gw does: listen there and forward to upstream,
// run from image. It labels the relay, so a changed one is replaced.
func storageRelaySpec(gw, upstream, image string) string {
	return fmt.Sprintf("%s:%d-%s %s", gw, storageRelayPort, upstream, image)
}

// ensureStorageRelay runs the node's storage relay (on the context's node) if one with
// this spec isn't running: socat on the host's network, bound to the storage network's
// gateway only. Its caller holds the node's storageAccessLocks, so two never replace
// the relay at once.
func ensureStorageRelay(ctx context.Context, gw, upstream string) error {
	image := helperImage()
	spec := storageRelaySpec(gw, upstream, image)
	if list, err := runner.List(ctx, "tarmac.storage-relay="+spec, false); err == nil && len(list) > 0 {
		return nil
	}
	docker(ctx, io.Discard, "rm", "-f", storageRelay)
	return docker(ctx, io.Discard, "run", "-d", "--name", storageRelay, "--network", "host", "--restart", "unless-stopped",
		"--label", "tarmac.storage-relay="+spec, image,
		fmt.Sprintf("TCP-LISTEN:%d,bind=%s,fork,reuseaddr", storageRelayPort, gw), "TCP:"+upstream)
}

// withStorageAccess puts spec on the storage network too, with hosts (from
// ensureStorageAccess) naming the relay.
func withStorageAccess(spec *InstanceSpec, hosts string) {
	spec.ExtraNetworks = append(spec.ExtraNetworks, storageNetwork)
	spec.ExtraHosts = append(slices.Clone(spec.ExtraHosts), hosts)
}
