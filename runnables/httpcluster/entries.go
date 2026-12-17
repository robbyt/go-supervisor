package httpcluster

import (
	"context"
	"maps"

	"github.com/robbyt/go-supervisor/runnables/httpserver"
)

// action represents the pending action for a server entry.
type action string

const (
	actionNone    action = "none"    // No change needed
	actionStart   action = "start"   // Server needs to be started
	actionStop    action = "stop"    // Server needs to be stopped
	actionRestart action = "restart" // Stop the current runner and start its replacement
)

// serverEntry represents a server entry with configuration, runtime state, and pending action.
type serverEntry struct {
	id     string
	config *httpserver.Config

	// Runtime state - nil if server is not running
	runner httpServerRunner
	// cancel terminates the per-server goroutine. It's set when the server
	// starts and called from the cluster's stop path to remove this server
	// without disturbing siblings. The per-server ctx itself is owned by the
	// goroutine closure (see createAndStartServer); this struct holds only
	// the cancel handle.
	cancel context.CancelFunc

	// Pending action for the commit phase
	action action
}

// Ensure the entries collection object implements entriesManager, used by the Runnable
var _ entriesManager = (*entries)(nil)

// entries is an immutable collection of server entries with pending actions.
// Once created, it is not modified - only replaced with a new instance.
type entries struct {
	servers map[string]*serverEntry
}

// newEntries creates a new entries collection from desired configuration.
// This is used for initial creation only.
func newEntries(desiredConfigs map[string]*httpserver.Config) *entries {
	servers := make(map[string]*serverEntry)

	for id, config := range desiredConfigs {
		if config == nil {
			continue
		}
		servers[id] = &serverEntry{
			id:     id,
			config: config,
			action: actionStart,
		}
	}

	return &entries{servers: servers}
}

// removeEntry creates a new entries collection with the specified entry removed.
func (e *entries) removeEntry(id string) entriesManager {
	_, exists := e.servers[id]
	if !exists {
		return e
	}

	newServers := make(map[string]*serverEntry, len(e.servers)-1)
	for k, v := range e.servers {
		if k != id {
			newServers[k] = v
		}
	}

	return &entries{servers: newServers}
}

// getPendingActions returns lists of server IDs grouped by their pending action.
func (e *entries) getPendingActions() (toStart, toStop []string) {
	toStart = make([]string, 0, len(e.servers))
	toStop = make([]string, 0, len(e.servers))
	for id, entry := range e.servers {
		switch entry.action {
		case actionStart:
			toStart = append(toStart, id)
		case actionStop:
			toStop = append(toStop, id)
		case actionRestart:
			toStop = append(toStop, id)
			toStart = append(toStart, id)
		}
	}
	return toStart, toStop
}

// get returns a server entry by ID, or nil if not found.
func (e *entries) get(id string) *serverEntry {
	return e.servers[id]
}

// count returns the total number of server entries.
func (e *entries) count() int {
	return len(e.servers)
}

// countByAction returns the number of entries with the specified action.
func (e *entries) countByAction(a action) int {
	count := 0
	for _, entry := range e.servers {
		if entry.action == a {
			count++
		}
	}
	return count
}

// commit creates a new entries collection with all actions marked as complete.
// Called after all pending actions have been executed.
// It removes entries marked for stop and clears all action flags.
func (e *entries) commit() entriesManager {
	servers := make(map[string]*serverEntry)

	for id, entry := range e.servers {
		if entry.action == actionStop {
			// Don't copy stopped servers
			continue
		}
		// Copy entry with action cleared
		servers[id] = &serverEntry{
			id:     entry.id,
			config: entry.config,
			runner: entry.runner,
			cancel: entry.cancel,
			action: actionNone,
		}
	}

	return &entries{servers: servers}
}

// setRuntime creates a new entries collection with updated runtime state for a server.
// This is used during the commit phase to record that a server has been started.
// Returns nil if the server doesn't exist.
func (e *entries) setRuntime(
	id string,
	runner httpServerRunner,
	cancel context.CancelFunc,
) entriesManager {
	_, exists := e.servers[id]
	if !exists {
		return nil
	}

	// Create new entries with all the same servers
	newServers := make(map[string]*serverEntry, len(e.servers))
	for k, v := range e.servers {
		if k == id {
			// Create new entry with updated runtime
			newServers[k] = &serverEntry{
				id:     v.id,
				config: v.config,
				runner: runner,
				cancel: cancel,
				action: v.action, // Preserve action
			}
		} else {
			// Copy existing entry
			newServers[k] = v
		}
	}

	return &entries{servers: newServers}
}

// clearRuntime creates a new entries collection with cleared runtime state for a server.
// This is used during the commit phase to record that a server has been stopped.
// Returns nil if the server doesn't exist.
func (e *entries) clearRuntime(id string) entriesManager {
	_, exists := e.servers[id]
	if !exists {
		return nil
	}

	// Create new entries with all the same servers
	newServers := make(map[string]*serverEntry, len(e.servers))
	for k, v := range e.servers {
		if k == id {
			// Create new entry with cleared runtime
			newServers[k] = &serverEntry{
				id:     v.id,
				config: v.config,
				action: v.action, // Preserve action
				// Runtime fields set to nil
			}
		} else {
			// Copy existing entry
			newServers[k] = v
		}
	}

	return &entries{servers: newServers}
}

// buildPendingEntries plans one action per caller-supplied ID. A restart
// stops the runner in the current snapshot and starts the desired entry.
// Stop actions never need to invent an ID that might name another server.
func (e *entries) buildPendingEntries(desired entriesManager) entriesManager {
	desiredEntries, ok := desired.(*entries)
	if !ok {
		return e
	}

	servers := maps.Clone(desiredEntries.servers)
	for id, old := range e.servers {
		if old == nil {
			continue
		}
		next := servers[id]
		switch {
		case next == nil:
			if old.runner != nil {
				stop := *old
				stop.action = actionStop
				servers[id] = &stop
			}
		case old.config.Equal(next.config):
			keep := *old
			keep.action = actionNone
			servers[id] = &keep
		case old.runner != nil:
			restart := *next
			restart.action = actionRestart
			servers[id] = &restart
		}
	}

	return &entries{servers: servers}
}
