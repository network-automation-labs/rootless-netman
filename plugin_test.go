package netman

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"go.podman.io/common/libnetwork/types"
)

// fakeNetmanClient is a minimal Netman client fake for testing Plugin, which
// only ever calls Inspect/Connect/Disconnect through the RPC client interface.
type fakeNetmanClient struct {
	inspectNetwork types.Network
	inspectErr     error
}

func (f *fakeNetmanClient) Inspect(name string) (types.Network, error) {
	return f.inspectNetwork, f.inspectErr
}

func (f *fakeNetmanClient) Connect(options *SetupNetworkOptions) (types.StatusBlock, error) {
	panic("not used by this test")
}

func (f *fakeNetmanClient) Disconnect(options *TeardownNetworkOptions) error {
	panic("not used by this test")
}

// TestPluginInspectForcesNoneIPAMDriver verifies that the "create" plugin
// command never propagates the daemon's own host-local IPAM driver into a
// tenant's network definition. Each tenant runs its own independent Podman
// process with its own IPAM database; if the daemon's host-local setting
// were copied through verbatim, every tenant would pre-allocate addresses
// on its own with no visibility into any other tenant or the daemon's
// shared pool, causing cross-tenant IP collisions.
func TestPluginInspectForcesNoneIPAMDriver(t *testing.T) {
	client := &fakeNetmanClient{
		inspectNetwork: types.Network{
			Name:        "systemd-traefik",
			ID:          "deadbeef",
			Driver:      DriverName,
			IPAMOptions: map[string]string{types.Driver: types.HostLocalIPAMDriver},
		},
	}

	var out bytes.Buffer
	p := &Plugin{
		reader: json.NewDecoder(strings.NewReader(`{"name":"systemd-traefik","id":"deadbeef","driver":"` + DriverName + `"}`)),
		writer: json.NewEncoder(&out),
		Netman: client,
	}

	p.Inspect()

	var result types.Network
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	if got := result.IPAMOptions[types.Driver]; got != types.NoneIPAMDriver {
		t.Fatalf("expected ipam driver %q, got %q", types.NoneIPAMDriver, got)
	}
}
