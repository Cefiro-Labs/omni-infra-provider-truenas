package provisioner

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/siderolabs/omni/client/pkg/omni/resources/omni"
	"github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configpatcher"
	"github.com/siderolabs/talos/pkg/machinery/config/generate"
	"github.com/siderolabs/talos/pkg/machinery/config/machine"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func formatOf(t *testing.T, version string) talosFormat {
	t.Helper()

	contract, err := config.ParseContractFromVersion(version)
	require.NoError(t, err)

	return talosFormat{contract: contract}
}

// metalMode is the validation mode of a machine that installs Talos to a disk.
type metalMode struct{}

func (metalMode) String() string        { return "metal" }
func (metalMode) RequiresInstall() bool { return true }
func (metalMode) InContainer() bool     { return false }

// applyToGeneratedConfig patches a machine config generated the way Omni does it
// for a cluster created with a Talos version, and validates the result.
func applyToGeneratedConfig(t *testing.T, version string, role machine.Type, patches ...[]byte) (string, error) {
	t.Helper()

	contract, err := config.ParseContractFromVersion(version)
	require.NoError(t, err)

	kubernetes := "1.33.0"
	if contract.MultidocKubernetesConfigSupported() {
		kubernetes = "1.36.0"
	}

	input, err := generate.NewInput("test", "https://10.0.0.1:6443", kubernetes, generate.WithVersionContract(contract), generate.WithInstallDisk("/dev/vda"))
	require.NoError(t, err)

	cfg, err := input.Config(role)
	require.NoError(t, err)

	loaded := make([]configpatcher.Patch, 0, len(patches))

	for _, patch := range patches {
		p, loadErr := configpatcher.LoadPatch(patch)
		if loadErr != nil {
			return "", loadErr
		}

		loaded = append(loaded, p)
	}

	out, err := configpatcher.Apply(configpatcher.WithConfig(cfg), loaded)
	if err != nil {
		return "", err
	}

	patched, err := out.Config()
	if err != nil {
		return "", err
	}

	if _, err = patched.ValidateAsClient(metalMode{}); err != nil {
		return "", err
	}

	encoded, err := out.Bytes()

	return string(encoded), err
}

// Every patch the provider writes has to give a valid config with every Talos
// version a cluster can have been created with.
func TestPatches_ValidWithEveryTalosFormat(t *testing.T) {
	t.Parallel()

	for _, version := range []string{"v1.10.0", "v1.11.0", "v1.12.0", "v1.13.0", "v1.14.0", "v1.15.0"} {
		for _, role := range []machine.Type{machine.TypeControlPlane, machine.TypeWorker} {
			t.Run(version+"/"+role.String(), func(t *testing.T) {
				t.Parallel()

				format := formatOf(t, version)

				subnets, err := buildSubnetsPatch(format, "192.168.1.0/24", role == machine.TypeControlPlane)
				require.NoError(t, err)

				longhorn, err := buildLonghornPatch(format)
				require.NoError(t, err)

				volumes, err := buildUserVolumePatch([]AdditionalDisk{{Size: 100, Name: LonghornVolumeName}})
				require.NoError(t, err)

				mtu, err := buildMTUPatch([]nicMTUConfig{{mac: "02:00:00:00:00:01", mtu: 9000}})
				require.NoError(t, err)

				nics, err := buildAdditionalNICInterfacesPatch([]nicInterfaceConfig{
					{mac: "02:00:00:00:00:01", dhcp: true},
					{mac: "02:00:00:00:00:02", address: "10.20.0.50/24"},
				})
				require.NoError(t, err)

				out, err := applyToGeneratedConfig(t, version, role, subnets, longhorn, volumes, mtu, nics)
				require.NoError(t, err)

				assert.Contains(t, out, "validSubnets:")
				assert.Contains(t, out, "iscsi_tcp")
				assert.Contains(t, out, "10.20.0.50/24")
				assert.Equal(t, role == machine.TypeControlPlane, strings.Contains(out, "advertisedSubnets:"))
			})
		}
	}
}

// The reason talosFormat exists: the pre-1.14 patches break newer clusters.
func TestPatches_OldFormatIsRejectedByNewClusters(t *testing.T) {
	t.Parallel()

	old := formatOf(t, "v1.13.0")

	subnets, err := buildSubnetsPatch(old, "192.168.1.0/24", false)
	require.NoError(t, err)

	_, err = applyToGeneratedConfig(t, "v1.14.0", machine.TypeWorker, subnets)
	require.Error(t, err)

	longhorn, err := buildLonghornPatch(old)
	require.NoError(t, err)

	_, err = applyToGeneratedConfig(t, "v1.14.0", machine.TypeWorker, longhorn)
	require.Error(t, err)
}

func TestBuildSubnetsPatch_InvalidSubnets(t *testing.T) {
	t.Parallel()

	for _, version := range []string{"v1.13.0", "v1.14.0", "v1.15.0"} {
		_, err := buildSubnetsPatch(formatOf(t, version), "not-a-subnet", true)
		require.Error(t, err, version)
	}
}

// seedCluster creates what Omni has for a cluster whose workers are autoprovisioned.
func seedCluster(t *testing.T, st state.State, createdWith string) {
	t.Helper()

	requestSet := omni.NewMachineRequestSet("home-workers")
	requestSet.Metadata().Labels().Set(omni.LabelMachineSet, "home-workers")

	machineSet := omni.NewMachineSet("home-workers")
	machineSet.Metadata().Labels().Set(omni.LabelCluster, "home")

	version := omni.NewClusterConfigVersion("home")
	version.TypedSpec().Value.Version = createdWith

	for _, res := range []resource.Resource{requestSet, machineSet, version} {
		require.NoError(t, st.Create(t.Context(), res))
	}
}

type failingGetState struct {
	state.State
	err error
}

func (s failingGetState) Get(context.Context, resource.Pointer, ...state.GetOption) (resource.Resource, error) {
	return nil, s.err
}

func TestTalosFormatFor(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name          string
		operatorState func(t *testing.T) state.State
		setID         string
		machine       string
		wantDocuments bool
		wantGuessed   bool
		err           string
	}{
		{
			name: "cluster created before 1.14 and upgraded since", setID: "home-workers", machine: "v1.14.2",
			operatorState: func(t *testing.T) state.State {
				st := newTestState()
				seedCluster(t, st, "v1.13.4")

				return st
			},
		},
		{
			name: "cluster created with 1.14", setID: "home-workers", machine: "v1.14.2", wantDocuments: true,
			operatorState: func(t *testing.T) state.State {
				st := newTestState()
				seedCluster(t, st, "v1.14.0")

				return st
			},
		},
		{name: "no Operator key", setID: "home-workers", machine: "v1.14.2", wantDocuments: true, wantGuessed: true},
		{
			name: "machine outside a cluster", machine: "v1.13.0", wantGuessed: true,
			operatorState: func(*testing.T) state.State { return newTestState() },
		},
		{
			name: "cluster not found", setID: "home-workers", machine: "v1.14.2", wantDocuments: true, wantGuessed: true,
			operatorState: func(*testing.T) state.State { return newTestState() },
		},
		{
			name: "key without access", setID: "home-workers", machine: "v1.14.2", wantDocuments: true, wantGuessed: true,
			operatorState: func(*testing.T) state.State {
				return failingGetState{err: status.Error(codes.PermissionDenied, "no")}
			},
		},
		{
			name: "Omni unreachable", setID: "home-workers", machine: "v1.14.2", err: "connection lost",
			operatorState: func(*testing.T) state.State { return failingGetState{err: errors.New("connection lost")} },
		},
		{name: "no version", setID: "home-workers", machine: "latest", err: "cannot determine the Talos config format"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var opts []Option
			if tt.operatorState != nil {
				opts = append(opts, WithOperatorState(tt.operatorState(t)))
			}

			format, err := newFakeTrueNAS(t).provisioner(opts...).talosFormatFor(
				t.Context(), testLogger(), newTestRequest("m", tt.machine, tt.setID, "").Context)
			if tt.err != "" {
				require.ErrorContains(t, err, tt.err)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.wantDocuments, format.kubeletDocuments())
			assert.Equal(t, tt.wantGuessed, format.guessed)
		})
	}
}
