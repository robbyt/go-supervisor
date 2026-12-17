package httpcluster

import (
	"context"
	"net/http"
	"testing"

	"github.com/robbyt/go-supervisor/runnables/httpserver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// createTestHTTPConfig creates a test httpserver config
func createTestHTTPConfig(t *testing.T, addr string) *httpserver.Config {
	t.Helper()
	route, err := httpserver.NewRouteFromHandlerFunc(
		"test",
		"/",
		func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	routes := httpserver.Routes{*route}
	config, err := httpserver.NewConfig(addr, routes)
	if err != nil {
		t.Fatal(err)
	}
	return config
}

// createTestServerEntry creates a test server entry with runtime state
func createTestServerEntry(
	t *testing.T,
	id string,
	config *httpserver.Config,
	withRuntime bool,
) *serverEntry {
	t.Helper()
	entry := &serverEntry{
		id:     id,
		config: config,
		action: actionNone,
	}

	if withRuntime {
		_, cancel := context.WithCancel(t.Context())
		// Set minimal runtime state for testing
		entry.cancel = cancel
		// Set a non-nil runner to indicate the server is running
		entry.runner = &httpserver.Runner{}
	}

	return entry
}

func TestNewEntries_EmptyPrevious(t *testing.T) {
	t.Run("nil previous state", func(t *testing.T) {
		configs := map[string]*httpserver.Config{
			"server1": createTestHTTPConfig(t, ":8001"),
			"server2": createTestHTTPConfig(t, ":8002"),
		}

		entries := newEntries(configs)

		assert.Equal(t, 2, entries.count(), "Should have 2 entries")

		toStart, toStop := entries.getPendingActions()
		assert.Len(t, toStart, 2, "Both servers should be marked for start")
		assert.Empty(t, toStop, "No servers should be marked for stop")
		assert.Contains(t, toStart, "server1", "server1 should be marked for start")
		assert.Contains(t, toStart, "server2", "server2 should be marked for start")

		entry1 := entries.get("server1")
		require.NotNil(t, entry1, "server1 entry should exist")
		assert.Equal(t, "server1", entry1.id, "Entry should have correct ID")
		assert.Equal(t, actionStart, entry1.action, "Entry should be marked for start")
		assert.Nil(t, entry1.runner, "New entry should not have runtime state")
	})

	t.Run("empty previous state", func(t *testing.T) {
		previous := &entries{servers: make(map[string]*serverEntry)}
		configs := map[string]*httpserver.Config{
			"server1": createTestHTTPConfig(t, ":8001"),
		}
		desiredEntries := newEntries(configs)

		entries := previous.buildPendingEntries(desiredEntries).(*entries)

		assert.Equal(t, 1, entries.count())
		toStart, toStop := entries.getPendingActions()
		assert.Len(t, toStart, 1)
		assert.Empty(t, toStop)
		assert.Contains(t, toStart, "server1")
	})
}

func TestNewEntries_ServerRemoval(t *testing.T) {
	t.Run("remove running server", func(t *testing.T) {
		// Setup previous state with running server
		previous := &entries{
			servers: map[string]*serverEntry{
				"server1": createTestServerEntry(
					t,
					"server1",
					createTestHTTPConfig(t, ":8001"),
					true,
				),
			},
		}

		// New config without server1
		configs := map[string]*httpserver.Config{}

		desiredEntries := newEntries(configs)
		entries := previous.buildPendingEntries(desiredEntries).(*entries)

		assert.Equal(t, 1, entries.count()) // Server marked for stop
		toStart, toStop := entries.getPendingActions()
		assert.Empty(t, toStart)
		assert.Len(t, toStop, 1)
		assert.Contains(t, toStop, "server1")

		entry := entries.get("server1")
		require.NotNil(t, entry)
		assert.Equal(t, actionStop, entry.action)
		assert.NotNil(t, entry.runner, "Runtime state should be preserved for stopping")
	})

	t.Run("remove non-running server", func(t *testing.T) {
		// Setup previous state with non-running server
		previous := &entries{
			servers: map[string]*serverEntry{
				"server1": createTestServerEntry(
					t,
					"server1",
					createTestHTTPConfig(t, ":8001"),
					false,
				),
			},
		}

		// New config without server1
		configs := map[string]*httpserver.Config{}

		desiredEntries := newEntries(configs)
		entries := previous.buildPendingEntries(desiredEntries).(*entries)

		assert.Equal(t, 0, entries.count()) // Server not copied (no runtime to stop)
		toStart, toStop := entries.getPendingActions()
		assert.Empty(t, toStart)
		assert.Empty(t, toStop)
	})

	t.Run("remove with nil config", func(t *testing.T) {
		previous := &entries{
			servers: map[string]*serverEntry{
				"server1": createTestServerEntry(
					t,
					"server1",
					createTestHTTPConfig(t, ":8001"),
					true,
				),
			},
		}

		// Explicit nil config for server1
		configs := map[string]*httpserver.Config{
			"server1": nil,
		}

		desiredEntries := newEntries(configs)
		entries := previous.buildPendingEntries(desiredEntries).(*entries)

		assert.Equal(t, 1, entries.count())
		toStart, toStop := entries.getPendingActions()
		assert.Empty(t, toStart)
		assert.Len(t, toStop, 1)
		assert.Contains(t, toStop, "server1")
	})
}

func TestNewEntries_ServerAddition(t *testing.T) {
	t.Run("add new server", func(t *testing.T) {
		previous := &entries{
			servers: map[string]*serverEntry{
				"server1": createTestServerEntry(
					t,
					"server1",
					createTestHTTPConfig(t, ":8001"),
					true,
				),
			},
		}

		configs := map[string]*httpserver.Config{
			"server1": createTestHTTPConfig(t, ":8001"), // Unchanged
			"server2": createTestHTTPConfig(t, ":8002"), // New
		}

		desiredEntries := newEntries(configs)
		entries := previous.buildPendingEntries(desiredEntries).(*entries)

		assert.Equal(t, 2, entries.count())
		toStart, toStop := entries.getPendingActions()
		assert.Len(t, toStart, 1)
		assert.Empty(t, toStop)
		assert.Contains(t, toStart, "server2")

		// Check server1 unchanged
		entry1 := entries.get("server1")
		require.NotNil(t, entry1)
		assert.Equal(t, actionNone, entry1.action)

		// Check server2 new
		entry2 := entries.get("server2")
		require.NotNil(t, entry2)
		assert.Equal(t, actionStart, entry2.action)
		assert.Nil(t, entry2.runner)
	})
}

func TestNewEntries_ServerConfigChange(t *testing.T) {
	t.Run("config change running server", func(t *testing.T) {
		previous := &entries{
			servers: map[string]*serverEntry{
				"server1": createTestServerEntry(
					t,
					"server1",
					createTestHTTPConfig(t, ":8001"),
					true,
				),
			},
		}

		configs := map[string]*httpserver.Config{
			"server1": createTestHTTPConfig(t, ":8002"), // Changed port
		}

		desiredEntries := newEntries(configs)
		entries := previous.buildPendingEntries(desiredEntries).(*entries)

		assert.Equal(t, 1, entries.count(), "A restart should use one entry")
		toStart, toStop := entries.getPendingActions()
		assert.Len(t, toStart, 1)
		assert.Len(t, toStop, 1)

		assert.Contains(t, toStop, "server1")
		stopEntry := previous.get("server1")
		require.NotNil(t, stopEntry)
		assert.Equal(t, actionNone, stopEntry.action)
		assert.NotNil(t, stopEntry.runner)
		assert.Equal(
			t,
			":8001",
			stopEntry.config.ListenAddr,
			"Stop entry should preserve old config",
		)

		assert.Contains(t, toStart, "server1")
		startEntry := entries.get("server1")
		require.NotNil(t, startEntry)
		assert.Equal(t, actionRestart, startEntry.action)
		assert.Nil(t, startEntry.runner)
		assert.Equal(t, ":8002", startEntry.config.ListenAddr, "Start entry should have new config")
		assert.Equal(t, "server1", startEntry.id, "Start entry should preserve original ID")
	})

	t.Run("config change non-running server", func(t *testing.T) {
		previous := &entries{
			servers: map[string]*serverEntry{
				"server1": createTestServerEntry(
					t,
					"server1",
					createTestHTTPConfig(t, ":8001"),
					false,
				),
			},
		}

		configs := map[string]*httpserver.Config{
			"server1": createTestHTTPConfig(t, ":8002"), // Changed port
		}

		desiredEntries := newEntries(configs)
		entries := previous.buildPendingEntries(desiredEntries).(*entries)

		assert.Equal(t, 1, entries.count(), "Non-running server config change should just update")
		toStart, toStop := entries.getPendingActions()
		assert.Len(t, toStart, 1)
		assert.Empty(t, toStop)
		assert.Contains(t, toStart, "server1")

		entry := entries.get("server1")
		require.NotNil(t, entry)
		assert.Equal(t, actionStart, entry.action)
		assert.Equal(t, ":8002", entry.config.ListenAddr, "Entry should have updated config")
	})

	t.Run("config unchanged", func(t *testing.T) {
		config := createTestHTTPConfig(t, ":8001")
		previous := &entries{
			servers: map[string]*serverEntry{
				"server1": createTestServerEntry(t, "server1", config, true),
			},
		}

		configs := map[string]*httpserver.Config{
			"server1": config,
		}

		desiredEntries := newEntries(configs)
		entries := previous.buildPendingEntries(desiredEntries).(*entries)

		assert.Equal(t, 1, entries.count())
		toStart, toStop := entries.getPendingActions()
		assert.Empty(t, toStart)
		assert.Empty(t, toStop)

		entry := entries.get("server1")
		require.NotNil(t, entry)
		assert.Equal(t, actionNone, entry.action)
	})
}

func TestEntriesCommit(t *testing.T) {
	t.Run("commit with mixed actions", func(t *testing.T) {
		// Create entries with various actions
		entries := &entries{
			servers: map[string]*serverEntry{
				"keep": {
					id:     "keep",
					config: createTestHTTPConfig(t, ":8001"),
					action: actionNone,
				},
				"stop": {
					id:     "stop",
					config: createTestHTTPConfig(t, ":8002"),
					action: actionStop,
				},
				"start": {
					id:     "start",
					config: createTestHTTPConfig(t, ":8003"),
					action: actionStart,
				},
				"restart": {
					id:     "restart",
					config: createTestHTTPConfig(t, ":8004"),
					action: actionStart,
				},
			},
		}

		committed := entries.commit()

		assert.Equal(t, 3, committed.count(), "Stop entries should be removed after commit")

		keepEntry := committed.get("keep")
		require.NotNil(t, keepEntry, "Keep entry should remain")
		assert.Equal(t, actionNone, keepEntry.action, "Keep entry should have no action")

		assert.Nil(t, committed.get("stop"), "Stop entry should be removed")

		startEntry := committed.get("start")
		require.NotNil(t, startEntry, "Start entry should remain")
		assert.Equal(t, actionNone, startEntry.action, "Start entry action should be reset")

		restartEntry := committed.get("restart")
		require.NotNil(t, restartEntry, "Restart entry should remain")
		assert.Equal(t, "restart", restartEntry.id, "Restart entry should preserve ID")
		assert.Equal(t, actionNone, restartEntry.action, "Restart entry action should be reset")
	})
}

func TestEntriesSetRuntime(t *testing.T) {
	t.Run("set runtime for existing entry", func(t *testing.T) {
		entries := &entries{
			servers: map[string]*serverEntry{
				"server1": {
					id:     "server1",
					config: createTestHTTPConfig(t, ":8001"),
					action: actionStart,
				},
			},
		}

		_, cancel := context.WithCancel(t.Context())
		defer cancel()

		updated := entries.setRuntime("server1", nil, cancel)

		require.NotNil(t, updated)
		assert.Equal(t, 1, updated.count())

		entry := updated.get("server1")
		require.NotNil(t, entry)
		assert.NotNil(t, entry.cancel, "cancel should be set")
		assert.Equal(t, actionStart, entry.action, "Action should be preserved")

		originalEntry := entries.get("server1")
		assert.Nil(t, originalEntry.cancel, "Original entries should be unchanged")
	})

	t.Run("set runtime for non-existing entry", func(t *testing.T) {
		entries := &entries{
			servers: map[string]*serverEntry{},
		}

		_, cancel := context.WithCancel(t.Context())
		defer cancel()

		updated := entries.setRuntime("nonexistent", nil, cancel)

		assert.Nil(t, updated)
	})
}

func TestEntriesClearRuntime(t *testing.T) {
	t.Run("clear runtime for existing entry", func(t *testing.T) {
		_, cancel := context.WithCancel(t.Context())
		entries := &entries{
			servers: map[string]*serverEntry{
				"server1": {
					id:     "server1",
					config: createTestHTTPConfig(t, ":8001"),
					cancel: cancel,
					action: actionStop,
				},
			},
		}

		updated := entries.clearRuntime("server1")

		require.NotNil(t, updated)
		assert.Equal(t, 1, updated.count())

		entry := updated.get("server1")
		require.NotNil(t, entry)
		assert.Nil(t, entry.cancel)
		assert.Equal(t, actionStop, entry.action, "Action should be preserved")

		originalEntry := entries.get("server1")
		assert.NotNil(t, originalEntry.cancel, "Original entries should be unchanged")
	})

	t.Run("clear runtime for non-existing entry", func(t *testing.T) {
		entries := &entries{
			servers: map[string]*serverEntry{},
		}

		updated := entries.clearRuntime("nonexistent")

		assert.Nil(t, updated)
	})
}

func TestEntriesHelperMethods(t *testing.T) {
	entries := &entries{
		servers: map[string]*serverEntry{
			"start1": {action: actionStart},
			"start2": {action: actionStart},
			"stop1":  {action: actionStop},
			"none1":  {action: actionNone},
		},
	}

	t.Run("count", func(t *testing.T) {
		assert.Equal(t, 4, entries.count())
	})

	t.Run("countByAction", func(t *testing.T) {
		assert.Equal(t, 2, entries.countByAction(actionStart))
		assert.Equal(t, 1, entries.countByAction(actionStop))
		assert.Equal(t, 1, entries.countByAction(actionNone))
	})

	t.Run("getPendingActions", func(t *testing.T) {
		toStart, toStop := entries.getPendingActions()

		assert.Len(t, toStart, 2)
		assert.Len(t, toStop, 1)

		assert.Contains(t, toStart, "start1")
		assert.Contains(t, toStart, "start2")
		assert.Contains(t, toStop, "stop1")
	})

	t.Run("get", func(t *testing.T) {
		entry := entries.get("start1")
		require.NotNil(t, entry)
		assert.Equal(t, actionStart, entry.action)

		assert.Nil(t, entries.get("nonexistent"))
	})
}

func TestEntriesImmutability(t *testing.T) {
	t.Run("newEntries doesn't modify previous", func(t *testing.T) {
		original := &entries{
			servers: map[string]*serverEntry{
				"server1": createTestServerEntry(
					t,
					"server1",
					createTestHTTPConfig(t, ":8001"),
					true,
				),
			},
		}

		configs := map[string]*httpserver.Config{
			"server1": createTestHTTPConfig(t, ":8002"), // Different config
		}

		desiredEntries := newEntries(configs)
		newEntries := original.buildPendingEntries(desiredEntries).(*entries)

		// Original should be unchanged
		assert.Equal(t, 1, original.count())
		originalEntry := original.get("server1")
		require.NotNil(t, originalEntry)
		assert.Equal(t, actionNone, originalEntry.action)
		assert.Equal(t, ":8001", originalEntry.config.ListenAddr)

		// New entries should have changes
		assert.Equal(t, 1, newEntries.count())
		assert.Equal(t, actionRestart, newEntries.get("server1").action)
		assert.Equal(t, actionStart, desiredEntries.get("server1").action)
	})

	t.Run("setRuntime doesn't modify original", func(t *testing.T) {
		original := &entries{
			servers: map[string]*serverEntry{
				"server1": createTestServerEntry(
					t,
					"server1",
					createTestHTTPConfig(t, ":8001"),
					false,
				),
			},
		}

		_, cancel := context.WithCancel(t.Context())
		defer cancel()

		updated := original.setRuntime("server1", nil, cancel)

		// Original unchanged
		originalEntry := original.get("server1")
		assert.Nil(t, originalEntry.cancel)

		// Updated has runtime
		updatedEntry := updated.get("server1")
		assert.NotNil(t, updatedEntry.cancel)
	})
}

func TestComplexScenarios(t *testing.T) {
	t.Run("multiple changes in one update", func(t *testing.T) {
		previous := &entries{
			servers: map[string]*serverEntry{
				"keep": createTestServerEntry(t, "keep", createTestHTTPConfig(t, ":8001"), true),
				"remove": createTestServerEntry(
					t,
					"remove",
					createTestHTTPConfig(t, ":8002"),
					true,
				),
				"change": createTestServerEntry(
					t,
					"change",
					createTestHTTPConfig(t, ":8003"),
					true,
				),
			},
		}

		configs := map[string]*httpserver.Config{
			"keep":   createTestHTTPConfig(t, ":8001"),
			"change": createTestHTTPConfig(t, ":8004"),
			"add":    createTestHTTPConfig(t, ":8005"),
		}

		desiredEntries := newEntries(configs)
		entries := previous.buildPendingEntries(desiredEntries).(*entries)

		assert.Equal(
			t,
			4,
			entries.count(),
			"Should have entries for keep, remove, change, add",
		)

		toStart, toStop := entries.getPendingActions()
		assert.Len(t, toStart, 2, "Should start changed server and new server")
		assert.Len(t, toStop, 2, "Should stop removed server and old changed server")
		assert.Equal(t, actionNone, entries.get("keep").action)
		assert.Equal(t, actionStop, entries.get("remove").action)
		assert.ElementsMatch(t, []string{"remove", "change"}, toStop)
		assert.ElementsMatch(t, []string{"change", "add"}, toStart)
		assert.Equal(t, actionRestart, entries.get("change").action)
		assert.Equal(t, actionStart, entries.get("add").action)

		committed := entries.commit()
		assert.Equal(t, 3, committed.count(), "After commit should have 3 running servers")
		assert.NotNil(t, committed.get("keep"), "Keep server should remain")
		assert.NotNil(t, committed.get("change"), "Changed server should remain")
		assert.NotNil(t, committed.get("add"), "Added server should remain")
		assert.Nil(t, committed.get("remove"), "Removed server should be gone")
		assert.Equal(t, actionNone, committed.get("change").action)
	})
}

func TestPendingEntries_UnchangedWithoutRuntime(t *testing.T) {
	config := createTestHTTPConfig(t, ":8001")
	previous := &entries{servers: map[string]*serverEntry{
		"server1": createTestServerEntry(t, "server1", config, false),
		"nil":     nil,
	}}
	desired := newEntries(map[string]*httpserver.Config{"server1": config})
	pending := previous.buildPendingEntries(desired)
	require.Equal(t, 1, pending.count())
	require.Equal(t, actionNone, pending.get("server1").action)
	require.Nil(t, pending.get("server1").runner)
}
