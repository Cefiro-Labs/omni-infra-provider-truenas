package provisioner

import (
	"context"
	"fmt"

	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/siderolabs/omni/client/pkg/infra/provision"
	"github.com/siderolabs/omni/client/pkg/omni/resources/omni"
	"github.com/siderolabs/talos/pkg/machinery/config"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/bearbinary/omni-infra-provider-truenas/internal/resources"
)

// talosFormat is the machine config format a cluster uses.
//
// Talos 1.14 moved the kubelet settings out of the v1alpha1 document into
// documents of their own, 1.15 did the same for etcd, and a config that carries
// both forms is rejected. What counts is the version the cluster was *created*
// with: Omni keeps generating configs in that format after an upgrade.
type talosFormat struct {
	contract *config.VersionContract
	// guessed is set when the cluster's original version could not be read and
	// the machine's own Talos version was used instead.
	guessed bool
}

// kubeletDocuments reports that kubelet settings are separate documents.
func (f talosFormat) kubeletDocuments() bool {
	return f.contract != nil && f.contract.MultidocKubernetesConfigSupported()
}

// etcdDocuments reports that etcd settings are separate documents.
func (f talosFormat) etcdDocuments() bool {
	return f.contract != nil && f.contract.EtcdMultidocConfig()
}

// talosFormatFor determines the config format of the cluster a machine is
// created for.
func (p *Provisioner) talosFormatFor(ctx context.Context, logger *zap.Logger, pctx provision.Context[*resources.Machine]) (talosFormat, error) {
	machineContract, err := config.ParseContractFromVersion(pctx.GetTalosVersion())
	if err != nil {
		return talosFormat{}, fmt.Errorf("cannot determine the Talos config format for version %q: %w", pctx.GetTalosVersion(), err)
	}

	guess := talosFormat{contract: machineContract, guessed: true}

	setID, ok := pctx.GetMachineRequestSetID()
	if !ok || p.operatorState == nil {
		return guess, nil
	}

	version, err := clusterCreationVersion(ctx, p.operatorState, setID)
	if err != nil {
		if state.IsNotFoundError(err) || status.Code(err) == codes.PermissionDenied {
			logger.Warn("cannot read the Talos version the cluster was created with — assuming the machine's version",
				zap.String("machine_request_set", setID),
				zap.Error(err),
			)

			return guess, nil
		}

		// Config patches are written once per machine, so a wrong guess would
		// stick. Try again instead.
		return talosFormat{}, fmt.Errorf("failed to read the Talos version the cluster of %q was created with: %w", setID, err)
	}

	if version == "" {
		return guess, nil
	}

	contract, err := config.ParseContractFromVersion(version)
	if err != nil {
		return talosFormat{}, fmt.Errorf("cannot determine the Talos config format for version %q: %w", version, err)
	}

	return talosFormat{contract: contract}, nil
}

// clusterCreationVersion returns the Talos version the cluster behind a
// MachineRequestSet was created with, or "" when the set is not part of a
// cluster.
func clusterCreationVersion(ctx context.Context, st state.State, requestSetID string) (string, error) {
	machineSetID := requestSetID

	requestSet, err := safe.StateGetByID[*omni.MachineRequestSet](ctx, st, requestSetID)
	if err != nil && !state.IsNotFoundError(err) {
		return "", err
	}

	if err == nil {
		if id, ok := requestSet.Metadata().Labels().Get(omni.LabelMachineSet); ok && id != "" {
			machineSetID = id
		}
	}

	machineSet, err := safe.StateGetByID[*omni.MachineSet](ctx, st, machineSetID)
	if err != nil {
		return "", err
	}

	cluster, ok := machineSet.Metadata().Labels().Get(omni.LabelCluster)
	if !ok {
		return "", nil
	}

	version, err := safe.StateGetByID[*omni.ClusterConfigVersion](ctx, st, cluster)
	if err != nil {
		return "", err
	}

	return version.TypedSpec().Value.Version, nil
}
