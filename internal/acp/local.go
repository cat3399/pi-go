package acp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os/exec"
	"strings"
	"time"

	"github.com/cat3399/pi-go/internal/llm"
)

// TurnRef identifies a locally observed turn. Supplementary data is optional:
// a missing or ambiguous match cannot change the ACP conversation.
type TurnRef struct {
	InputHash, TextHash, Model string
	Started, Ended             time.Time
}

func (t TurnRef) matches(text string, start time.Time, precision time.Duration) bool {
	if t.Started.IsZero() || !t.Ended.After(t.Started) ||
		start.Before(t.Started.Truncate(precision)) || start.After(t.Ended) {
		return false
	}
	hash := sha256.Sum256([]byte(text))
	got := hex.EncodeToString(hash[:])
	return t.InputHash == got || (t.TextHash != "" && t.TextHash == got)
}

type SearchRef struct {
	Turn          TurnRef
	CallID, Query string
	Ambiguous     bool // disables fallback by query alone
}

type RequestTiming struct {
	Output     uint64
	Generation time.Duration
	// Usage is per model request, never the aggregate ACP prompt usage.
	// Nil means the local reader cannot report that breakdown.
	Usage *llm.Usage
}
type Measurement struct {
	Requests      []RequestTiming
	Generation    time.Duration // total time streaming model responses, excluding tool execution
	SessionUSD    *float64
	ContextWindow uint64 // optional effective per-request/compaction budget from local storage
}

// CompactionRecord is a locally observed compaction checkpoint read from an
// external Agent's local storage when ACP itself omits compaction events.
// Supplementary data is optional: missing or unparseable records are ignored.
type CompactionRecord struct {
	ID             string
	StepIndex      int
	CreatedAt      time.Time
	CompletedAt    time.Time
	TokensBefore   uint64
	Summary        string
	Manual         bool
	AnchorUserStep int
	AnchorUserHash string
	NextUserStep   int
	NextUserHash   string
}

// HashNormalizedUserText computes a stable hash of trimmed user input text for
// resilient checkpoint placement across DB, transcript and ACP replay.
func HashNormalizedUserText(text string) string {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(trimmed))
	return hex.EncodeToString(sum[:])
}

// Readers are bound to a specific Agent session and executable at open time.
// There is no client-supplied file path or query in a lookup.
type LocalSession struct {
	SearchOutput  func(context.Context, SearchRef) string
	Measure       func(context.Context, TurnRef, uint64) Measurement
	Compactions   func(context.Context) []CompactionRecord
	ContextWindow func(context.Context, string) uint64
}

func (a Adapter) LocalSession(p Program, cwd, id string) LocalSession {
	switch a.ID {
	case "antigravity":
		return antigravitySession(p, id)
	case "opencode":
		return opencodeSession(p, cwd, id)
	default:
		return LocalSession{}
	}
}

type exportBuffer []byte

func (b *exportBuffer) Write(p []byte) (int, error) {
	if len(p) > (32<<20)-len(*b) {
		return 0, errors.New("oversize session detail")
	}
	*b = append(*b, p...)
	return len(p), nil
}

func readDetails(ctx context.Context, cwd, path string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	var buf exportBuffer
	cmd.Dir, cmd.Stdout, cmd.WaitDelay = cwd, &buf, time.Second
	err := cmd.Run()
	return buf, err
}
