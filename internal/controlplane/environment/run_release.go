package environment

import "context"

// RunReleaseCoordinator drains the recorded Run generation before lifecycle
// reduces the Worker to zero replicas. Lifecycle keeps the operation lock.
type RunReleaseCoordinator interface {
	ReleasePod(context.Context, Container) string
	DrainRelease(context.Context, Container, func(context.Context) error) (handled, scaled bool, err error)
}

func (c *Service) SetRunReleaseCoordinator(coordinator RunReleaseCoordinator) {
	c.runRelease = coordinator
}

func (c *Service) releasePod(ctx context.Context, worker Container) string {
	if c.runRelease == nil {
		return ""
	}
	return c.runRelease.ReleasePod(ctx, worker)
}

func (c *Service) drainRunRelease(ctx context.Context, worker Container) (bool, bool, error) {
	if c.runRelease == nil {
		return false, false, nil
	}
	return c.runRelease.DrainRelease(ctx, worker, func(ctx context.Context) error {
		return c.scaleReleased(ctx, worker)
	})
}

func (c *Service) scaleReleased(ctx context.Context, worker Container) error {
	ctx, cancel := context.WithTimeout(ctx, activateOpTimeout)
	defer cancel()
	return c.operator.Scale(ctx, refsFromStoredOrID(worker, c.namespace()), 0)
}

func (c *Service) stopReleased(ctx context.Context, worker Container) (bool, error) {
	handled, scaled, err := c.drainRunRelease(ctx, worker)
	if handled || err != nil {
		return scaled, err
	}
	err = c.scaleReleased(ctx, worker)
	return err == nil, err
}
