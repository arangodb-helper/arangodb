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

package service

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/arangodb-helper/arangodb/pkg/definitions"
)

// goodbyeTestServers fakes the coordinator and dbserver of a single peer and records the shutdown requests they get.
type goodbyeTestServers struct {
	mutex          sync.Mutex
	shutdowns      []string // "<server ID> <method> <request URI>"
	shutdownStatus int
}

func (g *goodbyeTestServers) handler(serverID string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/_admin/server/id":
			_, _ = w.Write([]byte(`{"error":false,"code":200,"id":"` + serverID + `"}`))
		case r.URL.Path == "/_admin/cluster/cleanOutServer":
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"error":false,"code":202,"id":"1"}`))
		case r.URL.Path == "/_admin/cluster/numberOfServers":
			_, _ = w.Write([]byte(`{"error":false,"code":200,"cleanedServers":["PRMR-1"],"numberOfCoordinators":null,"numberOfDBServers":null}`))
		case strings.HasSuffix(r.URL.Path, "/_admin/shutdown"):
			g.mutex.Lock()
			g.shutdowns = append(g.shutdowns, serverID+" "+r.Method+" "+r.URL.RequestURI())
			g.mutex.Unlock()
			w.WriteHeader(g.shutdownStatus)
			if g.shutdownStatus == http.StatusOK {
				_, _ = w.Write([]byte(`"OK"`))
			} else {
				_, _ = w.Write([]byte(`{"error":true,"code":` + strconv.Itoa(g.shutdownStatus) + `,"errorNum":4,"errorMessage":"failed"}`))
			}
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":true,"code":404,"errorNum":404,"errorMessage":"unknown path"}`))
		}
	})
}

// start listens on the coordinator and dbserver port of a peer and returns the base port of that peer.
func (g *goodbyeTestServers) start(t *testing.T) int {
	t.Helper()
	for attempt := 0; attempt < 50; attempt++ {
		coordinator, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		base := coordinator.Addr().(*net.TCPAddr).Port - definitions.PortOffsetCoordinator
		dbserver, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(base+definitions.PortOffsetDBServer)))
		if err != nil {
			// Port is in use, try another pair
			_ = coordinator.Close()
			continue
		}
		for serverID, listener := range map[string]net.Listener{"CRDN-1": coordinator, "PRMR-1": dbserver} {
			server := httptest.NewUnstartedServer(g.handler(serverID))
			_ = server.Listener.Close()
			server.Listener = listener
			server.Start()
			t.Cleanup(server.Close)
		}
		return base
	}
	t.Fatal("no free pair of ports found")
	return 0
}

func newGoodbyeTestService(t *testing.T, port int) *Service {
	s := &Service{
		id:    "master",
		log:   zerolog.Nop(),
		state: stateRunningMaster,
		cfg:   Config{DataDir: t.TempDir()},
	}
	s.runtimeClusterManager.myPeers = ClusterConfig{
		AllPeers: []Peer{{ID: "leaving", Address: "127.0.0.1", Port: port}},
	}
	return s
}

func TestHandleGoodbyeRemovesServersFromCluster(t *testing.T) {
	servers := &goodbyeTestServers{shutdownStatus: http.StatusOK}
	s := newGoodbyeTestService(t, servers.start(t))

	removed, err := s.HandleGoodbye("leaving", false)
	require.NoError(t, err)
	require.True(t, removed)
	require.Equal(t, []string{
		"PRMR-1 DELETE /_admin/shutdown?remove_from_cluster=1",
		"CRDN-1 DELETE /_admin/shutdown?remove_from_cluster=1",
	}, servers.shutdowns)

	_, found := s.runtimeClusterManager.myPeers.PeerByID("leaving")
	require.False(t, found)
}

func TestHandleGoodbyeShutdownFails(t *testing.T) {
	for _, force := range []bool{false, true} {
		t.Run("force="+strconv.FormatBool(force), func(t *testing.T) {
			servers := &goodbyeTestServers{shutdownStatus: http.StatusInternalServerError}
			s := newGoodbyeTestService(t, servers.start(t))

			removed, err := s.HandleGoodbye("leaving", force)
			require.Equal(t, force, removed)
			require.Equal(t, force, err == nil, "unexpected error: %v", err)

			// The peer is only dropped when the removal is forced.
			_, found := s.runtimeClusterManager.myPeers.PeerByID("leaving")
			require.Equal(t, !force, found)
		})
	}
}
