package logic

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/gravitl/netmaker/db"
	"github.com/gravitl/netmaker/logger"
	"github.com/gravitl/netmaker/schema"
	"github.com/gravitl/netmaker/scope"
	"gorm.io/gorm"
)

const (
	// ZOMBIE_TIMEOUT - timeout in hours for checking zombie status
	ZOMBIE_TIMEOUT = 6
	// ZOMBIE_DELETE_TIME - timeout in minutes for zombie node deletion
	ZOMBIE_DELETE_TIME = 10
	// ZOMBIE_TENANT_CHECK_INTERVAL - interval in hours for picking up new and deleted tenants
	ZOMBIE_TENANT_CHECK_INTERVAL = 1
)

var (
	// zombieChans maps tenant ID -> that tenant's zombie-candidate channel.
	zombieChans sync.Map
)

func zombieChan(tenantID string) chan uuid.UUID {
	ch, _ := zombieChans.LoadOrStore(tenantID, make(chan uuid.UUID, 10))
	return ch.(chan uuid.UUID)
}

// CheckZombies - checks if new node has same hostid as existing node
// if so, existing node is added to zombie node quarantine list
// also cleans up nodes past their expiration date
func CheckZombies(ctx context.Context, _node *schema.Node) {
	nodes, err := GetNetworkNodes(ctx, _node.Network.Name)
	if err != nil {
		logger.Log(1, "Failed to retrieve network nodes", _node.Network.Name, err.Error())
		return
	}
	zombies := zombieChan(scope.ID(ctx))
	for _, node := range nodes {
		if node.ID.String() == _node.ID {
			//skip self
			continue
		}
		if node.HostID.String() == _node.HostID {
			logger.Log(0, "adding ", node.ID.String(), " to zombie list")
			zombies <- node.ID
		}
	}
}

// ManageZombies - runs a zombie-management worker for each tenant. Every hour it starts
// workers for new tenants and stops those of deleted ones.
func ManageZombies(ctx context.Context) {
	logger.Log(2, "Zombie management started")
	// tenant ID -> cancel func of that tenant's worker
	workers := make(map[string]context.CancelFunc)
	syncWorkers := func() {
		tenants, err := (&schema.Tenant{}).List(db.WithContext(ctx))
		if err != nil {
			logger.Log(1, "failed to list tenants for zombie management", err.Error())
			return
		}
		current := make(map[string]struct{}, len(tenants))
		for _, tenant := range tenants {
			current[tenant.ID] = struct{}{}
			if _, ok := workers[tenant.ID]; ok {
				continue
			}
			workerCtx, cancel := context.WithCancel(db.WithContext(ctx))
			workers[tenant.ID] = cancel
			go manageTenantZombies(scope.WithContext(workerCtx, scope.TenantScope, tenant.ID))
		}
		for tenantID, cancel := range workers {
			if _, ok := current[tenantID]; !ok {
				logger.Log(1, "stopping zombie management for deleted tenant", tenantID)
				cancel()
				delete(workers, tenantID)
				zombieChans.Delete(tenantID)
			}
		}
	}

	syncWorkers()
	ticker := time.NewTicker(time.Hour * ZOMBIE_TENANT_CHECK_INTERVAL)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			// DeleteNodesCh is left open: other goroutines may still be sending on it,
			// and a send on a closed channel panics.
			return
		case <-ticker.C:
			syncWorkers()
		}
	}
}

// manageTenantZombies - goroutine which adds/removes/deletes nodes from a single tenant's
// zombie node quarantine list.
func manageTenantZombies(ctx context.Context) {
	tenantID := scope.ID(ctx)
	zombieCh := zombieChan(tenantID)
	var zombies []uuid.UUID

	go initializeZombies(ctx)
	go checkPendingRemovalNodes(ctx)
	// Zombie Nodes Cleanup Four Times a Day
	ticker := time.NewTicker(time.Hour * ZOMBIE_TIMEOUT)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case id := <-zombieCh:
			zombies = append(zombies, id)
		case <-ticker.C: // run this check 4 times a day
			logger.Log(3, "checking for zombie nodes", "tenant", tenantID)
			cleanupOrphanedNodes(ctx)
			if len(zombies) > 0 {
				for i := len(zombies) - 1; i >= 0; i-- {
					node, err := GetNodeByID(zombies[i].String())
					if err != nil {
						logger.Log(1, "error retrieving zombie node", zombies[i].String(), err.Error())
						logger.Log(1, "deleting ", node.ID.String(), " from zombie list")
						zombies = append(zombies[:i], zombies[i+1:]...)
						continue
					}
					if time.Since(node.LastCheckIn) > time.Minute*ZOMBIE_DELETE_TIME {
						if err := DeleteNode(ctx, &node, true); err != nil {
							logger.Log(1, "error deleting zombie node", zombies[i].String(), err.Error())
							continue
						}
						node.PendingDelete = true
						node.Action = schema.NODE_DELETE
						DeleteNodesCh <- &node
						logger.Log(1, "deleting zombie node", node.ID.String())
						zombies = append(zombies[:i], zombies[i+1:]...)
					}
				}
			}

		}
	}
}

// cleanupOrphanedNodes removes nodes whose host or network no longer exists.
func cleanupOrphanedNodes(ctx context.Context) {
	nodes, err := GetAllNodes(ctx)
	if err != nil {
		logger.Log(1, "failed to retrieve nodes for orphan cleanup", err.Error())
		return
	}
	for _, n := range nodes {
		node := n
		if node.PendingDelete || node.Action == schema.NODE_DELETE {
			continue
		}
		host := &schema.Host{ID: node.HostID}
		if err := host.Get(ctx); err != nil {
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				logger.Log(0, "error checking host for orphaned node", node.ID.String(), err.Error())
				continue
			}
			logger.Log(0, "orphaned node found (no host record), deleting", node.ID.String())
			if err := DeleteNode(ctx, &node, true); err != nil {
				logger.Log(0, "error deleting orphaned node", node.ID.String(), err.Error())
			}
			continue
		}
		// the network name is only blank if the network record is missing: a node
		// that fails to convert has no ID either.
		if node.ID != uuid.Nil && node.Network == "" {
			logger.Log(0, "orphaned node found (no network record), deleting", node.ID.String())
			if err := DeleteNode(ctx, &node, true); err != nil {
				logger.Log(0, "error deleting orphaned node", node.ID.String(), err.Error())
				continue
			}
			// the host still exists, it and its peers have to be told.
			DeleteNodesCh <- &node
		}
	}
}

func checkPendingRemovalNodes(ctx context.Context) {
	nodes, _ := GetAllNodes(ctx)
	for _, node := range nodes {
		node := node
		pendingDelete := node.PendingDelete || node.Action == schema.NODE_DELETE
		if pendingDelete {
			DeleteNode(ctx, &node, true)
			DeleteNodesCh <- &node
			continue
		}
	}
}

// initializeZombies - populates the zombie quarantine list (should be called from initialization)
func initializeZombies(ctx context.Context) {
	nodes, err := GetAllNodes(ctx)
	if err != nil {
		logger.Log(1, "failed to retrieve nodes", err.Error())
		return
	}
	zombies := zombieChan(scope.ID(ctx))
	for _, node := range nodes {
		othernodes, err := GetNetworkNodes(ctx, node.Network)
		if err != nil {
			logger.Log(1, "failled to retrieve nodes for network", node.Network, err.Error())
			continue
		}
		for _, othernode := range othernodes {
			if node.ID == othernode.ID {
				continue
			}
			if node.HostID == othernode.HostID {
				if node.LastCheckIn.After(othernode.LastCheckIn) {
					zombies <- othernode.ID
					logger.Log(1, "adding", othernode.ID.String(), "to zombie list")
				} else {
					zombies <- node.ID
					logger.Log(1, "adding", node.ID.String(), "to zombie list")
				}
			}
		}
	}
	cleanupOrphanedNodes(ctx)
}
