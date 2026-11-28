package admin

import (
	"context"
	"time"
)

func (h *Handler) StartAdaptiveCodexQuotaProbe(ctx context.Context) {
	accountID := h.db.AdaptiveCodexQuotaAccount()
	if accountID <= 0 {
		return
	}
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		var nextProbe time.Time
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				if now.Before(nextProbe) {
					continue
				}
				account := h.store.FindByID(accountID)
				if !supportsCodexWhamRefresh(account) || account.SkipsUsageWindowLimits() {
					continue
				}
				probeCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
				if due, err := h.db.AdaptiveCodexQuotaProbeDue(probeCtx, now); err == nil && due {
					nextProbe = now.Add(30 * time.Second)
					if err := h.refreshCodexWhamSnapshot(probeCtx, account); err != nil {
						nextProbe = now.Add(2 * time.Minute)
					}
				}
				cancel()
			}
		}
	}()
}
