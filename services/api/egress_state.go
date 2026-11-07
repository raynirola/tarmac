// Keeping each node's network policy (egress.go) in place: applying it when a node
// comes back and every few minutes, checking every minute that it's still there, and
// what operators (and only operators) are told about it.

package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"
)

// policyState is a node's network policy as last applied or checked: when, and what
// was wrong. A failed apply stands until an apply succeeds: a check that finds the
// earlier rules still there doesn't mean the policy wanted now is in place.
type policyState struct {
	At       time.Time
	ApplyErr string // the last apply's error
	CheckErr string // what the last check, since the last apply, found missing
}

// err is what's wrong with the policy, "" if nothing.
func (s policyState) err() string {
	if s.ApplyErr != "" {
		return s.ApplyErr
	}
	return s.CheckErr
}

// networkPolicies tracks each node's policy, and takes requests to apply one now.
type networkPolicies struct {
	mu    sync.Mutex
	state map[string]policyState // node ID → last attempt or check
	kicks chan string            // node IDs to apply now
}

// nodePolicies is every node's network policy. runNetworkPolicy applies them.
var nodePolicies = &networkPolicies{state: map[string]policyState{}, kicks: make(chan string, 32)}

// networkPolicyOff says the operator turned the policy off (TARMAC_NETWORK_POLICY=off).
func networkPolicyOff() bool { return strings.EqualFold(os.Getenv("TARMAC_NETWORK_POLICY"), "off") }

// kick asks for node id's policy to be applied now (a node that came back may have
// rebooted); it never blocks.
func (p *networkPolicies) kick(id string) {
	select {
	case p.kicks <- id:
	default:
	}
}

// record notes an apply (applied) or a check on node id, logging when the policy goes
// in or isn't in place. An apply sets the policy's state; a check can only make it
// worse, never clearing a failed apply.
func (p *networkPolicies) record(id string, applied bool, err error) {
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	p.mu.Lock()
	prev, seen := p.state[id]
	st := prev
	st.At, st.CheckErr = time.Now(), msg
	if applied {
		st.ApplyErr, st.CheckErr = msg, ""
	}
	p.state[id] = st
	p.mu.Unlock()
	switch {
	case err != nil:
		slog.Error("a node's network policy isn't in place: its containers can reach the node and the platform", "node", id, "err", err)
	case st.err() == "" && (!seen || prev.err() != ""):
		slog.Info("network policy in place", "node", id)
	}
}

// status is node id's policy for operators: "ok", or what's wrong. A policy not seen
// in place for networkPolicyStale (its node unreachable, say) isn't ok.
func (p *networkPolicies) status(id string) string {
	if networkPolicyOff() {
		return "off (TARMAC_NETWORK_POLICY=off): containers can reach the node and the platform"
	}
	p.mu.Lock()
	st, ok := p.state[id]
	p.mu.Unlock()
	switch {
	case !ok:
		return "not in place yet"
	case st.err() != "":
		return "not in place: " + st.err()
	case time.Since(st.At) > networkPolicyStale:
		return fmt.Sprintf("not checked for %s", time.Since(st.At).Round(time.Minute))
	}
	if n := storagePendingOn(id); n > 0 {
		return fmt.Sprintf("in place, but %d archiving database(s) aren't on the storage network yet: their archives fall behind", n)
	}
	return "ok"
}

// apply applies node n's policy now, recording how it went.
func (p *networkPolicies) apply(n *node) {
	ctx, cancel := context.WithTimeout(context.Background(), networkPolicyTimeout)
	defer cancel()
	p.record(n.ID, true, applyNetworkPolicy(ctx, n))
}

// check makes sure node n's policy is still in place (the policy wanted now, its
// chains, the jumps to them, the boot-time unit), re-applying it if not. On a node
// where it can't be kept across a reboot, whose rules are all there, it's left to the
// next apply: re-applying every minute would only fail the same way.
func (p *networkPolicies) check(n *node) {
	ctx, cancel := context.WithTimeout(context.Background(), networkPolicyCheckTime)
	err := verifyNetworkPolicy(ctx, n)
	cancel()
	p.record(n.ID, false, err)
	if err != nil && !p.onlyNotKept(n.ID, err) {
		p.apply(n)
	}
}

// onlyNotKept says node id's last apply put the rules in place but couldn't keep them
// across a reboot (policyNotKept), and that all the check found missing, in err, is
// what comes of that: the policy's boot-time copy, which such an apply doesn't save
// (policyUnsaved), and the boot-time unit and Docker's need of it. A policy that
// changed since ("the current policy") is applied, so it takes effect within a minute
// there too.
func (p *networkPolicies) onlyNotKept(id string, err error) bool {
	p.mu.Lock()
	applyErr := p.state[id].ApplyErr
	p.mu.Unlock()
	_, items, ok := strings.Cut(err.Error(), "missing: ")
	if !strings.HasPrefix(applyErr, policyNotKept) || !ok {
		return false
	}
	for _, item := range strings.Split(items, ", ") {
		if item != policyUnsaved && !strings.Contains(item, "boot-time") && !strings.HasPrefix(item, "Docker's") {
			return false
		}
	}
	return true
}

// runNetworkPolicy applies every reachable node's policy now and every
// networkPolicyEvery, checks it every networkPolicyCheckEvery, and applies a node's
// whenever it's kicked (it came back). After each apply, it moves the node's archiving
// databases onto its storage network if they aren't yet (in the background; a move
// that failed is tried again then). One goroutine does it all, so a node's policy is
// never applied twice at once.
func (s *server) runNetworkPolicy() {
	if networkPolicyOff() {
		slog.Warn("TARMAC_NETWORK_POLICY=off: containers on the nodes can reach the nodes and the platform's services")
		return
	}
	warnUnpinnedHelper()
	each := func(f func(*node)) {
		for _, n := range fleet.all() {
			if n.up.Load() {
				f(n)
			}
		}
	}
	applyAll := func() {
		each(func(n *node) {
			nodePolicies.apply(n)
			go s.moveToStorageNetwork(n)
		})
	}
	each(nodePolicies.apply) // databases move once recovery is done (recreateForStorageNetwork)
	apply := time.NewTicker(networkPolicyEvery)
	defer apply.Stop()
	check := time.NewTicker(networkPolicyCheckEvery)
	defer check.Stop()
	for {
		select {
		case <-apply.C:
			applyAll()
		case <-check.C:
			each(nodePolicies.check)
		case id := <-nodePolicies.kicks:
			if n := fleet.node(id); n.ID == id && n.up.Load() {
				nodePolicies.apply(n)
				go s.moveToStorageNetwork(n)
			}
		}
	}
}

// policyCheck names the health checks of the nodes' policies: "network policy <node>".
const policyCheck = "network policy"

// policyChecksFor leaves checks' per-node policy entries for operators. Anyone else
// gets one entry in their place, "network policy": "ok" or "not ok", without which
// nodes or why.
func policyChecksFor(checks map[string]string, operator bool) {
	if operator {
		return
	}
	found, ok := false, true
	for k, v := range checks {
		if strings.HasPrefix(k, policyCheck+" ") {
			found, ok = true, ok && v == "ok"
			delete(checks, k)
		}
	}
	if found {
		checks[policyCheck] = map[bool]string{true: "ok", false: "not ok"}[ok]
	}
}
