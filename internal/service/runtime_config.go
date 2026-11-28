package service

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

const runtimeConfigTTL = 5 * time.Second

// StartRuntimeConfigRefresh keeps request-time settings and storage clients in
// sync across replicas. SMTP checks the same expiry when the relay is used.
func StartRuntimeConfigRefresh(ctx context.Context, settings *SettingsService, storage *StorageConfigService, logger *slog.Logger) func() {
	ctx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	for name, refresh := range map[string]func(context.Context) error{
		"settings": settings.Reload,
		"storage":  storage.reload,
	} {
		workers.Go(func() {
			ticker := time.NewTicker(runtimeConfigTTL)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					refreshCtx, cancel := context.WithTimeout(ctx, runtimeConfigTTL)
					err := refresh(refreshCtx)
					cancel()
					if err != nil && ctx.Err() == nil {
						logger.Error("could not refresh runtime configuration", "component", name, "error", err)
					}
				}
			}
		})
	}
	return func() {
		cancel()
		workers.Wait()
	}
}
