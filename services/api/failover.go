// Automatic failover for Postgres databases with read replicas. Every 10 seconds the
// primary of each database with failover on is checked; after 3 failed checks in a row
// (30 seconds) a streaming replica is promoted and takes the primary's place: its data
// volume becomes the database's, and the primary's container is recreated on it with the
// usual name, private address and port, so linked services reconnect to it as before. The
// other replicas follow the new primary; the promoted one is replaced.
//
// The old primary is fenced: removed at once if its node answers, otherwise as soon as
// the node comes back, before it can serve writes as a second primary for long. Its data
// stays on its volume ("previous data") until it's deleted.

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"time"

	"tarmac/api/engines"
)

// How often primaries are checked, and how many failed checks in a row fail one over.
const (
	failoverCheckEvery = 10 * time.Second
	failoverAfter      = 3 // failed checks in a row
)

// runFailover checks every database with failover on, outside suspended workspaces
// (stopped on purpose), every 10 seconds, fencing old
// primaries, and fails one over once its primary has missed failoverAfter checks in a
// row. It runs for as long as the API does.
func (s *server) runFailover() {
	misses := map[string]int{}
	for range time.Tick(failoverCheckEvery) {
		ctx, cancel := context.WithTimeout(context.Background(), failoverCheckEvery)
		var ids []string
		rows, err := s.db.Query(ctx, `SELECT s.id FROM services s WHERE s.failover AND `+activeServiceSQL)
		if err == nil {
			for rows.Next() {
				var id string
				if rows.Scan(&id) == nil {
					ids = append(ids, id)
				}
			}
			rows.Close()
		}
		for _, id := range ids {
			svc, err := s.serviceByID(ctx, id)
			if err != nil || svc.Status != svcReady || svc.ReadReplicas == 0 {
				delete(misses, id)
				continue
			}
			s.fenceStale(ctx, svc)
			if primaryHealthy(ctx, svc) {
				delete(misses, id)
				continue
			}
			misses[id]++
			slog.Warn("database primary isn't answering", "service", svc.Name, "checks", misses[id])
			if misses[id] >= failoverAfter {
				delete(misses, id)
				if err := s.failover(context.Background(), svc); err != nil {
					slog.Error("failover", "service", svc.Name, "err", err)
				}
			}
		}
		cancel()
	}
}

// primaryHealthy says a database's primary answers its engine's ready check within 5
// seconds; one on a node that's down doesn't.
func primaryHealthy(ctx context.Context, svc Service) bool {
	if n := fleet.node(svc.NodeID); n != nil && !n.up.Load() {
		return false
	}
	e, _ := engines.Get(svc.Engine)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return runner.Exec(ctx, svc.Container, e.ReadyCheck(svc.Credentials), io.Discard) == nil
}

// failover promotes a streaming replica to be the database's primary: the old primary
// is removed first (or once its node answers), the replica promoted, and the primary's
// container recreated on the replica's data. It fails if no replica is streaming.
func (s *server) failover(ctx context.Context, svc Service) (err error) {
	e, _ := engines.Get(svc.Engine)
	rep, ok := e.(engines.Replicable)
	if !ok {
		return fmt.Errorf("%s can't fail over", svc.Engine)
	}
	pick := streamingReplica(ctx, svc, rep)
	if pick < 0 {
		s.setServiceState(ctx, svc.ID, svcReady, "the primary isn't answering, and no read replica is streaming to take over")
		return fmt.Errorf("no streaming replica")
	}
	// Recorded only now: while no replica can take over, the health loop tries every few
	// checks, and that's in the server log, not a deployment each time.
	ctx, done := s.beginOp(ctx, svc.ID, opFailover, "the primary stopped answering")
	defer func() { done(err) }()
	opStep(ctx, "promoting read replica %d to primary", pick+1)
	replica := replicaContainer(svc, pick)
	volume := replicaVolumeOf(ctx, replica)
	n, ok := fleet.find(volume)
	if !ok {
		return fmt.Errorf("can't find replica %d's volume", pick+1)
	}
	slog.Warn("failing over", "service", svc.Name, "to replica", pick+1, "node", n.ID)
	s.setServiceState(ctx, svc.ID, svcProvisioning, fmt.Sprintf("failing over to read replica %d", pick+1))

	// Never two primaries: the old one goes first (or once its node is back: fenceStale).
	old := fleet.node(svc.NodeID)
	if err := runner.Remove(withNode(ctx, old), svc.Container); err != nil {
		slog.Warn("the old primary's node didn't answer; it's removed when it does", "service", svc.Name, "node", old.ID)
	}
	if _, err := psql(ctx, svc, replica, "SELECT pg_promote(true, 60)"); err != nil {
		err = errors.New(publicError(err)) // one reference for the service, the log and the record
		s.setServiceState(ctx, svc.ID, svcFailed, "failing over: promoting the replica: "+err.Error())
		return err
	}
	// The promoted replica's data becomes the primary's, under the primary's container.
	runner.Stop(ctx, 30*time.Second, replica)
	runner.Remove(ctx, replica)
	if _, err := s.db.Exec(ctx, `UPDATE services SET data_volume = $2, node_id = $3, container = '' WHERE id = $1`, svc.ID, volume, n.ID); err != nil {
		return err
	}
	svc, err = s.serviceByID(ctx, svc.ID)
	if err != nil {
		return err
	}
	if err := s.startEngine(ctx, svc); err != nil {
		err = errors.New(publicError(err)) // one reference for the service, the log and the record
		s.setServiceState(ctx, svc.ID, svcFailed, "failing over: starting the new primary: "+err.Error())
		return err
	}
	s.setServiceState(ctx, svc.ID, svcReady, "")
	if svc, err = s.serviceByID(ctx, svc.ID); err != nil { // with its new container
		return err
	}
	s.emit(s.serviceEvent(svc, "database.failover", fmt.Sprintf("the primary stopped answering; read replica %d took over", pick+1),
		fmt.Sprintf("/p/%s/%s/%s", svc.env.project.Name, svc.env.Name, svc.Name), map[string]any{"replica": pick + 1}))
	if err := s.setReadReplicas(ctx, svc); err != nil { // replace the one promoted
		slog.Warn("replacing the promoted replica", "service", svc.Name, "err", err)
	}
	return nil
}

// streamingReplica is the first of a database's read replicas that answers its
// engine's replica check within 5 seconds; -1 if none does.
func streamingReplica(ctx context.Context, svc Service, rep engines.Replicable) int {
	for i := range svc.ReadReplicas {
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		up := runner.Exec(cctx, replicaContainer(svc, i), rep.ReplicaReadyCheck(svc.Credentials), io.Discard) == nil
		cancel()
		if up {
			return i
		}
	}
	return -1
}

// fenceReturning removes, from a node that just answered again, every database primary
// that now belongs on another node: one a failover moved away while the node was down.
// It runs before the node's containers are recorded, so nothing is sent to the old one.
func (s *server) fenceReturning(ctx context.Context, n *node) {
	rows, err := s.db.Query(ctx, `SELECT id FROM services WHERE engine <> '' AND node_id IS NOT NULL AND node_id <> $1`, n.ID)
	if err != nil {
		return
	}
	elsewhere := map[string]bool{}
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			elsewhere[id] = true
		}
	}
	rows.Close()
	nctx := withNode(ctx, n)
	list, err := runner.List(nctx, "tarmac.service", true)
	if err != nil {
		return
	}
	for _, in := range list {
		if id := in.Labels["tarmac.service"]; elsewhere[id] && in.Name == engineContainer(Service{ID: id}) {
			slog.Warn("removing an old database primary from a returning node", "node", n.ID, "container", in.Name)
			runner.Remove(nctx, in.Name)
		}
	}
}

// fenceStale removes a database's primary containers on nodes other than its own: an old
// primary a failover moved away from, back with its node.
func (s *server) fenceStale(ctx context.Context, svc Service) {
	for _, n := range fleet.all() {
		if n.ID == svc.NodeID || !n.up.Load() {
			continue
		}
		nctx := withNode(ctx, n)
		list, err := runner.List(nctx, "tarmac.service="+svc.ID, true)
		if err == nil && slices.ContainsFunc(list, func(in InstanceInfo) bool { return in.Name == engineContainer(svc) }) {
			slog.Warn("removing an old primary after a failover", "service", svc.Name, "node", n.ID)
			runner.Remove(nctx, engineContainer(svc))
		}
	}
}
