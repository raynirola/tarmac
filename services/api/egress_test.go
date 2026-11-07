// Tests for the nodes' network policy (egress.go) and the storage relay that's its one
// opening (storage_relay.go).

package main

import (
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// testFleet is a fleet like deploy/nodes.example.json's: the local node and a remote
// cluster behind the tunnel's relays.
func testFleet() *nodeFleet {
	f := &nodeFleet{nodes: map[string]*node{localNode: {ID: localNode, Cluster: localNode}},
		clusters: map[string]*cluster{localNode: {ID: localNode}, "mini": {ID: "mini", S3Endpoint: "http://192.168.64.1:18333"}}}
	f.cfg.Relay.Listen, f.cfg.Relay.Registry, f.cfg.Socks = "192.168.64.1:18333", "192.168.64.1:15050", "127.0.0.1:1081"
	for id, addr := range map[string]string{"node-1": "192.168.64.2", "node-2": "192.168.64.3"} {
		f.nodes[id] = &node{ID: id, Cluster: "mini", Address: addr}
	}
	return f
}

// TestEgressPolicyDenies keeps containers from metadata, every node and the relays,
// and lets builders reach the mirrors only on the local node.
func TestEgressPolicyDenies(t *testing.T) {
	t.Setenv("TARMAC_EGRESS_DENY", "10.9.0.0/16, not-an-address, 1.2.3.4;reboot")
	f := testFleet()
	remote := f.egressPolicyFor(f.nodes["node-1"])
	for _, want := range []string{"169.254.0.0/16", "192.168.64.1", "192.168.64.2", "192.168.64.3", "10.9.0.0/16"} {
		if !slices.Contains(remote.Deny, want) {
			t.Errorf("deny list %v lacks %s", remote.Deny, want)
		}
	}
	for _, bad := range []string{"not-an-address", "1.2.3.4;reboot", "127.0.0.1", ""} {
		if slices.Contains(remote.Deny, bad) {
			t.Errorf("deny list %v has %q", remote.Deny, bad)
		}
	}
	if len(remote.MirrorPorts) != 0 {
		t.Errorf("a remote node opened the mirrors' ports: %v", remote.MirrorPorts)
	}
	if local := f.egressPolicyFor(f.nodes[localNode]); !slices.Equal(local.MirrorPorts, []int{5051, 5052}) {
		t.Errorf("local mirror ports = %v, want 5051 and 5052", local.MirrorPorts)
	}
	if remote.StoragePort != storageRelayPort {
		t.Errorf("storage port = %d, want %d", remote.StoragePort, storageRelayPort)
	}
}

// TestEgressScript checks the rules the script installs: replies pass, container traffic
// is checked, published ports and the node itself are refused, and the openings are
// only the ones meant.
func TestEgressScript(t *testing.T) {
	p := egressPolicy{Deny: []string{"169.254.0.0/16", "192.168.64.1"}, MirrorPorts: []int{5051}, StoragePort: storageRelayPort}
	s := p.script()
	for _, want := range []string{
		`deny="169.254.0.0/16 192.168.64.1"`,
		"-A TARMAC-FORWARD -m conntrack --ctstate RELATED,ESTABLISHED -j RETURN",
		"-A TARMAC-FORWARD -i docker0 -j TARMAC-FORWARD-CTR",
		"-A TARMAC-FORWARD -i br-+ -j TARMAC-FORWARD-CTR",
		"-A TARMAC-FORWARD -i docker_gwbridge -j TARMAC-FORWARD-CTR",
		"-A TARMAC-FORWARD-CTR -i docker0 -p tcp -m conntrack --ctstate DNAT --ctorigdstport 5051 -j RETURN",
		"-A TARMAC-FORWARD-CTR -m conntrack --ctstate DNAT -j REJECT",
		`for d in $deny $nets $gws; do echo "-A TARMAC-FORWARD-CTR -d $d -j REJECT"; done`,
		"-A TARMAC-INPUT-CTR -i br-tm-storage -p tcp --dport 18333 -j RETURN",
		"-A TARMAC-INPUT-CTR -i docker0 -p tcp --dport 5051 -j RETURN",
		"-A TARMAC-INPUT-CTR -j REJECT",
		"iptables-restore -w --noflush",
		`iptables -w -C INPUT -j TARMAC-INPUT 2>/dev/null || iptables -w -I INPUT 1 -j TARMAC-INPUT`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("script lacks %q", want)
		}
	}
	// The mirrors' exception comes before published ports are refused, and DNS before
	// the node's own networks are.
	if strings.Index(s, "--ctorigdstport 5051") > strings.Index(s, "--ctstate DNAT -j REJECT") {
		t.Error("the mirrors' exception comes after published ports are refused")
	}
	if strings.Index(s, "--dport 53 -j RETURN") > strings.Index(s, "for d in $deny") {
		t.Error("DNS is allowed after the node's networks are refused")
	}
	if strings.Contains(egressPolicy{}.script(), "--dport 5051") {
		t.Error("a policy without mirrors opened their port")
	}
	if sh, err := exec.LookPath("sh"); err == nil {
		if out, err := exec.Command(sh, "-n", "-c", s).CombinedOutput(); err != nil {
			t.Errorf("script isn't valid sh: %v: %s", err, out)
		}
	}
}

// TestPolicyStatus reports a node's policy to operators.
func TestPolicyStatus(t *testing.T) {
	p := &networkPolicies{state: map[string]policyState{}, kicks: make(chan string, 1)}
	if got := p.status("n"); got != "not in place yet" {
		t.Errorf("before any attempt: %q", got)
	}
	p.record("n", errTest("iptables-restore isn't installed"))
	if got := p.status("n"); got != "not in place: iptables-restore isn't installed" {
		t.Errorf("after a failure: %q", got)
	}
	p.record("n", nil)
	if got := p.status("n"); got != "ok" {
		t.Errorf("after it's applied: %q", got)
	}
	t.Setenv("TARMAC_NETWORK_POLICY", "off")
	if got := p.status("n"); !strings.HasPrefix(got, "off") {
		t.Errorf("turned off: %q", got)
	}
	p.kick("a")
	p.kick("b") // full: dropped, not blocking
	if id := <-p.kicks; id != "a" {
		t.Errorf("kicked %q, want a", id)
	}
}

// errTest is an error with a fixed message.
type errTest string

// Error is the message.
func (e errTest) Error() string { return string(e) }

// TestStorageUpstream is where each node's relay forwards: a remote cluster's endpoint,
// else the local store.
func TestStorageUpstream(t *testing.T) {
	saved := fleet
	defer func() { fleet = saved }()
	fleet = testFleet()
	if got := storageUpstream(fleet.nodes["node-1"]); got != "192.168.64.1:18333" {
		t.Errorf("remote upstream = %q", got)
	}
	if got := storageUpstream(fleet.nodes[localNode]); got != "127.0.0.1:8333" {
		t.Errorf("local upstream = %q", got)
	}
	for in, want := range map[string]string{"http://s3.internal": "s3.internal:80", "https://s3.internal": "s3.internal:443", "nope": ""} {
		if got := endpointHostPort(in); got != want {
			t.Errorf("endpointHostPort(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestGatewayOf finds the storage network's gateway, from its subnet if it isn't listed.
func TestGatewayOf(t *testing.T) {
	if gw, err := gatewayOf([]ipamConfig{{Subnet: "172.20.0.0/16", Gateway: "172.20.0.1"}}); err != nil || gw != "172.20.0.1" {
		t.Errorf("listed gateway: %q, %v", gw, err)
	}
	if gw, err := gatewayOf([]ipamConfig{{Subnet: "fd00::/64"}, {Subnet: "172.21.0.0/16"}}); err != nil || gw != "172.21.0.1" {
		t.Errorf("from the subnet: %q, %v", gw, err)
	}
	if _, err := gatewayOf(nil); err == nil {
		t.Error("no configs gave a gateway")
	}
}

// TestStorageAccessSpec puts an archiving database on the storage network too, naming
// the relay, without touching its own network or the caller's hosts.
func TestStorageAccessSpec(t *testing.T) {
	hosts := []string{"db.internal:10.0.0.9"}
	spec := InstanceSpec{Name: "db", Image: "postgres", Network: "tarmac-env", Aliases: []string{"db"}, ExtraHosts: hosts}
	withStorageAccess(&spec, "tarmac-storage:172.20.0.1")
	if len(hosts) != 1 {
		t.Error("withStorageAccess changed the caller's hosts")
	}
	c, err := spec.create()
	if err != nil {
		t.Fatal(err)
	}
	if c.HostConfig.NetworkMode != "tarmac-env" {
		t.Errorf("network mode = %q", c.HostConfig.NetworkMode)
	}
	eps := c.NetworkingConfig.EndpointsConfig
	if len(eps) != 2 || !slices.Equal(eps["tarmac-env"].Aliases, []string{"db"}) || len(eps[storageNetwork].Aliases) != 0 {
		t.Errorf("endpoints = %+v", eps)
	}
	if !slices.Contains(c.HostConfig.ExtraHosts, "tarmac-storage:172.20.0.1") || c.Labels["tarmac.storage"] != "1" {
		t.Errorf("hosts %v, labels %v", c.HostConfig.ExtraHosts, c.Labels)
	}
	args := strings.Join(spec.args(), " ")
	if !strings.Contains(args, "--network tarmac-env") || !strings.Contains(args, "--network "+storageNetwork) {
		t.Errorf("docker run args: %s", args)
	}
	if storageEndpoint != "http://tarmac-storage:18333" {
		t.Errorf("storage endpoint = %s", storageEndpoint)
	}
}

// TestPushedDigest pins a transfer to the digest the push stored.
func TestPushedDigest(t *testing.T) {
	ref := "127.0.0.1:5050/tarmac/svc_a:dep_b"
	digests := `["127.0.0.1:5050/tarmac/svc_other@sha256:aaa","127.0.0.1:5050/tarmac/svc_a@sha256:bbb"]`
	if got := pushedDigest(digests, ref); got != "127.0.0.1:5050/tarmac/svc_a@sha256:bbb" {
		t.Errorf("pushedDigest = %q", got)
	}
	if got := pushedDigest(`[]`, ref); got != "" {
		t.Errorf("no digests gave %q", got)
	}
	if got := pushedDigest(`not json`, ref); got != "" {
		t.Errorf("bad output gave %q", got)
	}
}
