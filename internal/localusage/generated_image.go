package localusage

import (
	"bytes"
	"encoding/hex"
	"image/png"
)

const GeneratedImageSuffix = "/generated-image"
const MaxGeneratedImageBytes = 4 << 20
const MaxGeneratedImageBody = (MaxGeneratedImageBytes+2)/3*4 + 512

// GeneratedImage enriches an existing usage event, without adding usage.
type GeneratedImage struct {
	EventID string `json:"event_id"`
	PNG     []byte `json:"png"`
}

func (a GeneratedImage) Valid() bool {
	if len(a.EventID) != 32 || len(a.PNG) == 0 || len(a.PNG) > MaxGeneratedImageBytes {
		return false
	}
	b, err := hex.DecodeString(a.EventID)
	if err != nil || hex.EncodeToString(b) != a.EventID {
		return false
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(a.PNG))
	return err == nil && cfg.Width > 0 && cfg.Height > 0 && cfg.Width <= 8192 && cfg.Height <= 8192 && cfg.Width*cfg.Height <= 32<<20
}
