package admin

import (
	"context"
	"time"

	"github.com/codex2api/proxy"
)

func (h *Handler) StartAdaptiveCodexQuotaProbe(ctx context.Context) {
	accountID := h.db.AdaptiveCodexQuotaAccount()
	if accountID <= 0 {
		return
	}
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		var lastProbe time.Time
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				if now.Sub(lastProbe) < 2*time.Minute {
					continue
				}
				account := h.store.FindByID(accountID)
				if account == nil || account.SkipsUsageWindowLimits() {
					continue
				}
				probeCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
				if due, err := h.db.AdaptiveCodexQuotaProbeDue(probeCtx, now); err == nil && due {
					lastProbe = now
					usage, resp, err := proxy.QueryWhamUsage(probeCtx, account, h.store.ResolveProxyForAccount(account))
					if err != nil && resp != nil {
						_ = resp.Body.Close()
					}
					if err == nil && usage != nil {
						proxy.ApplyWhamUsage(h.store, account, usage)
					}
				}
				cancel()
			}
		}
	}()
}
