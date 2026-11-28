package admin

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"github.com/codex2api/database"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/codex2api/internal/localusage"
	"github.com/gin-gonic/gin"
)

func (h *Handler) registerLocalUsage(r *gin.Engine) {
	secret := strings.TrimSpace(os.Getenv(localusage.SecretEnv))
	if secret == "" {
		return
	}
	if len(secret) < 32 {
		log.Printf("%s 至少需要 32 个字符，本地 Codex 用量上报未启用", localusage.SecretEnv)
		return
	}
	expected := sha256.Sum256([]byte("Bearer " + secret))
	r.POST(localusage.Path+localusage.GeneratedImageSuffix, func(c *gin.Context) {
		presented := sha256.Sum256([]byte(c.GetHeader("Authorization")))
		if subtle.ConstantTimeCompare(presented[:], expected[:]) != 1 {
			c.Status(http.StatusUnauthorized)
			return
		}
		var a localusage.GeneratedImage
		decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, localusage.MaxGeneratedImageBody))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&a) != nil || decoder.Decode(new(json.RawMessage)) != io.EOF || !a.Valid() {
			c.Status(http.StatusBadRequest)
			return
		}
		err := h.db.StoreLocalGeneratedImage(c.Request.Context(), a)
		if errors.Is(err, database.ErrGeneratedImagePending) {
			c.Status(http.StatusConflict)
			return
		}
		if err != nil {
			c.Status(http.StatusServiceUnavailable)
			return
		}
		c.Status(http.StatusNoContent)
	})
	r.POST(localusage.Path, func(c *gin.Context) {
		presented := sha256.Sum256([]byte(c.GetHeader("Authorization")))
		if subtle.ConstantTimeCompare(presented[:], expected[:]) != 1 {
			c.Status(http.StatusUnauthorized)
			return
		}

		var batch localusage.Batch
		body := http.MaxBytesReader(c.Writer, c.Request.Body, localusage.MaxBody)
		decoder := json.NewDecoder(body)
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&batch); err != nil || len(batch.Events)+len(batch.QuotaSamples) == 0 || len(batch.Events)+len(batch.QuotaSamples) > localusage.MaxBatch {
			c.Status(http.StatusBadRequest)
			return
		}
		if decoder.Decode(new(json.RawMessage)) != io.EOF {
			c.Status(http.StatusBadRequest)
			return
		}
		now := time.Now()
		for _, event := range batch.Events {
			if !event.Valid(now) || event.ID != strings.ToLower(event.ID) || !event.Conversation.Valid() {
				c.Status(http.StatusBadRequest)
				return
			}
		}
		validSamples := batch.QuotaSamples[:0]
		for _, sample := range batch.QuotaSamples {
			if sample.Valid(now) {
				validSamples = append(validSamples, sample)
			}
		}
		if len(batch.Events)+len(validSamples) == 0 {
			c.Status(http.StatusBadRequest)
			return
		}
		batch.QuotaSamples = validSamples
		if len(batch.Events) > 0 {
			h.NotifyQuotaRequest()
		}
		if err := h.db.RecordLocalUsageBatchFromIP(c.Request.Context(), batch, c.ClientIP()); err != nil {
			log.Printf("写入本地 Codex 用量失败: %v", err)
			c.Status(http.StatusServiceUnavailable)
			return
		}
		c.Header("X-Codex-Usage-Protocol", "2")
		c.Status(http.StatusNoContent)
	})
}
