package formschema

import (
	"context"
	"fmt"
	"time"

	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/siderolabs/omni/client/pkg/omni/resources/infra"
	"go.uber.org/zap"
)

// DefaultRefreshInterval is how often the form is compared with the host.
const DefaultRefreshInterval = 10 * time.Minute

// Refresher keeps the form that Omni shows up to date while the provider runs,
// so that a new pool or GPU appears without a restart.
type Refresher struct {
	ProviderID string
	State      state.State
	Interval   time.Duration
	Logger     *zap.Logger

	// Render returns the current schema. On an error the published one stays:
	// a host that does not answer for a moment must not take the lists away.
	Render func(ctx context.Context) (string, error)
}

// Run refreshes the form until ctx is done. The provider SDK publishes the
// first version, so the first refresh comes one interval later.
func (r *Refresher) Run(ctx context.Context) {
	interval := r.Interval
	if interval <= 0 {
		interval = DefaultRefreshInterval
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := r.refresh(ctx); err != nil && ctx.Err() == nil {
				r.Logger.Warn("could not refresh the machine class form, keeping the current one", zap.Error(err))
			}
		}
	}
}

func (r *Refresher) refresh(ctx context.Context) error {
	schema, err := r.Render(ctx)
	if err != nil {
		return err
	}

	ptr := infra.NewProviderStatus(r.ProviderID).Metadata()

	status, err := safe.StateGet[*infra.ProviderStatus](ctx, r.State, ptr)
	if err != nil {
		return fmt.Errorf("read the provider status: %w", err)
	}

	if status.TypedSpec().Value.Schema == schema {
		return nil
	}

	if _, err = safe.StateUpdateWithConflicts(ctx, r.State, ptr, func(res *infra.ProviderStatus) error {
		res.TypedSpec().Value.Schema = schema

		return nil
	}); err != nil {
		return fmt.Errorf("update the provider status: %w", err)
	}

	r.Logger.Info("the host's pools, interfaces or devices changed, updated the machine class form")

	return nil
}
