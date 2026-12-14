package admin

import (
	"context"
	"github.com/gin-gonic/gin"
	"net/http"
	"time"
)

// NotifyQuotaRequest coalesces arrivals without blocking the model request.
func (h *Handler) NotifyQuotaRequest() {
	select {
	case h.quotaRequests <- struct{}{}:
	default:
	}
}

func (h *Handler) StartAdaptiveCodexQuotaProbe(ctx context.Context) {
	accountID := h.db.AdaptiveCodexQuotaAccount()
	if accountID <= 0 {
		return
	}
	h.quotaRequests = make(chan struct{}, 1)
	go runQuotaProbes(ctx, h.quotaRequests, 5*time.Second, 30*time.Second, func() {
		account := h.store.FindByID(accountID)
		if !supportsCodexWhamRefresh(account) || account.SkipsUsageWindowLimits() {
			return
		}
		probeCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		_ = h.refreshCodexWhamSnapshot(probeCtx, account)
	})
}

func runQuotaProbes(ctx context.Context, requests <-chan struct{}, minInterval, idleInterval time.Duration, probe func()) {
	timer := time.NewTimer(idleInterval)
	defer timer.Stop()
	var lastStart time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-requests:
			if wait := time.Until(lastStart.Add(minInterval)); wait > 0 {
				timer.Reset(wait)
				continue
			}
		case <-timer.C:
		}
		if ctx.Err() != nil {
			return
		}
		lastStart = time.Now()
		timer.Reset(idleInterval)
		probe()
	}
}

func (h *Handler) SetQuotaRate(c *gin.Context) {
	var input struct {
		Model string  `json:"model" binding:"required,max=256"`
		Speed string  `json:"speed" binding:"required,max=64"`
		Auto  bool    `json:"auto"`
		Rate  float64 `json:"usd_per_percent"`
	}
	if err := c.ShouldBindJSON(&input); err != nil || (!input.Auto && input.Rate <= 0) || (input.Auto && input.Rate != 0) {
		writeError(c, http.StatusBadRequest, "请选择模型和计价档，并输入正数金额或恢复自动换算")
		return
	}
	if err := h.db.SetQuotaModelRate(c.Request.Context(), input.Model, input.Speed, input.Rate); err != nil {
		writeError(c, http.StatusConflict, err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{"usd_per_percent": input.Rate})
}
