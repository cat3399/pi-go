package application

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"time"

	"github.com/cat3399/pi-go/internal/agent"
	"github.com/cat3399/pi-go/internal/llm"
)

// Some servers replay content without timestamps, selected models or usage.
// Keep only this locally observed metadata. Never replay a task from a receipt.
type backendReceipt struct {
	InputHash, Model, StopReason string
	TextHash                     string `json:",omitempty"`
	Started, Ended               time.Time
	Usage                        llm.UsageSpec
	UsageReported                *bool               `json:",omitempty"`
	Context                      *agent.ContextUsage `json:",omitempty"`
	SessionCost                  *SessionCost        `json:",omitempty"`
}

func inputHash(blocks []llm.UserContentBlock) string {
	h := sha256.New()
	for _, b := range blocks {
		switch v := b.(type) {
		case llm.TextBlock:
			h.Write([]byte(v.Text()))
		case llm.ImageBlock:
			h.Write([]byte{0})
			h.Write([]byte(v.MediaType()))
			h.Write(v.Data())
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func textHash(blocks []llm.UserContentBlock) string {
	h := sha256.New()
	hasImage := false
	for _, b := range blocks {
		switch v := b.(type) {
		case llm.TextBlock:
			h.Write([]byte(v.Text()))
		case llm.ImageBlock:
			hasImage = true
		}
	}
	if !hasImage {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (x *externalSession) receipts() ([]backendReceipt, error) {
	data, err := os.ReadFile(x.service.bindingPath(x.id) + ".receipts")
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var receipts []backendReceipt
	err = json.Unmarshal(data, &receipts)
	return receipts, err
}

func (h *backendHistory) matchReplay() {
	h.receipt = backendReceipt{}
	h.provenance.Model = "unknown"
	hash := inputHash(h.user)
	for i := h.nextReceipt; i < len(h.receipts); i++ {
		receipt := h.receipts[i]
		if receipt.InputHash == hash {
			h.nextReceipt = i + 1
			h.matchedReceipts++
			h.receipt = receipt
			h.provenance.Model = receipt.Model
			break
		}
	}
}

func (h *backendHistory) now() time.Time {
	if !h.projectedAt.IsZero() {
		return h.projectedAt
	}
	return time.Now()
}
