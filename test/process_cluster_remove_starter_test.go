//
// DISCLAIMER
//
// Copyright 2026 ArangoDB GmbH, Cologne, Germany
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
//
// Copyright holder is ArangoDB GmbH, Cologne, Germany
//

package test

import (
	"context"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	driver "github.com/arangodb/go-driver/v2/arangodb"

	"github.com/arangodb-helper/arangodb/client"
	"github.com/arangodb-helper/arangodb/service"
)

// TestProcessClusterRemoveStarter removes a starter (without agent) from a running cluster and
// checks that its dbserver, coordinator and peer entry are gone.
func TestProcessClusterRemoveStarter(t *testing.T) {
	removeArangodProcesses(t)
	testMatch(t, testModeProcess, starterModeCluster, false)

	joins := "localhost:6000,localhost:7000,localhost:8000"
	members := map[int]MembersConfig{
		6000: {"node1", 6000, t.TempDir(), BoolPtr(true), nil},
		7000: {"node2", 7000, t.TempDir(), BoolPtr(true), nil},
		8000: {"node3", 8000, t.TempDir(), BoolPtr(true), nil},
	}
	for port, m := range members {
		m.Process = spawnMemberProcess(t, m.Port, m.DataDir, joins, "--cluster.start-agent=true")
		defer closeProcess(t, m.Process, m.ID)
		members[port] = m
	}
	waitForCluster(t, members, time.Now())

	// A peer with an agent cannot be removed, so the leaving starter runs without one.
	leaving := MembersConfig{"node4", 9000, t.TempDir(), BoolPtr(false), nil}
	leaving.Process = spawnMemberProcess(t, leaving.Port, leaving.DataDir, joins, "--cluster.start-agent=false")
	defer closeProcess(t, leaving.Process, leaving.ID)
	waitForCluster(t, map[int]MembersConfig{leaving.Port: leaving}, time.Now())

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	leavingEndpoint := "http://localhost:9000"
	leavingStarter := NewStarterClient(t, leavingEndpoint)
	leavingInfo, err := leavingStarter.ID(ctx)
	require.NoError(t, err)

	var leavingServers []driver.ServerID
	for _, serverType := range []client.ServerType{client.ServerTypeDBServer, client.ServerTypeCoordinator} {
		c, err := CreateClient(t, leavingEndpoint, serverType, nil)
		require.NoError(t, err)
		// The server can still be in startup mode, in which it answers with 503.
		var id string
		require.Eventually(t, func() bool {
			id, err = c.ServerID(ctx)
			return err == nil
		}, time.Minute, time.Second, "%s of the leaving starter is not ready", serverType)
		leavingServers = append(leavingServers, driver.ServerID(id))
	}

	coordinator, err := CreateClient(t, "http://localhost:6000", client.ServerTypeCoordinator, nil)
	require.NoError(t, err)
	health, err := coordinator.Health(ctx)
	require.NoError(t, err)
	for _, id := range leavingServers {
		require.Contains(t, health.Health, id)
	}

	// Stop the leaving starter with goodbye, as `arangodb remove starter` does.
	require.NoError(t, leavingStarter.Shutdown(ctx, true))
	WaitUntilStarterExit(t, time.Minute, 0, leaving.Process)

	require.Eventually(t, func() bool {
		health, err := coordinator.Health(ctx)
		if err != nil {
			t.Logf("Failed to get cluster health: %s", describe(err))
			return false
		}
		for _, id := range leavingServers {
			if _, found := health.Health[id]; found {
				return false
			}
		}
		return true
	}, time.Minute, time.Second, "servers %v are still part of the cluster", leavingServers)

	// The remaining starters learn about the removed peer from the master.
	for _, m := range members {
		require.Eventually(t, func() bool {
			cfg, _, err := service.ReadSetupConfig(zerolog.Nop(), m.DataDir)
			if err != nil {
				return false
			}
			_, found := cfg.Peers.PeerByID(leavingInfo.ID)
			return !found && len(cfg.Peers.AllPeers) == len(members)
		}, time.Minute, time.Second, "removed peer is still in setup.json of %s", m.ID)
	}

	waitForCallFunction(t, getShutdownCalls(members)...)
}
