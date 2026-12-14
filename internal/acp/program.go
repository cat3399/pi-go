package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

type Program struct {
	Path string
	Args []string
}

type Adapter struct {
	ID, Name, Binary, Login string
	// RemoteDelete reflects whether this adapter's ACP server is expected to
	// advertise session/delete. Live deletion still requires handshake confirmation.
	RemoteDelete bool
}

func Adapters() []Adapter {
	return []Adapter{
		{ID: "antigravity", Name: "Antigravity", Binary: "agy", Login: "agy acp --login"},
		{ID: "opencode", Name: "OpenCode", Binary: "opencode", Login: "opencode auth login", RemoteDelete: true},
	}
}

func (a Adapter) Resolve(path string, args []string) (Program, error) {
	if path == "" {
		path, _ = exec.LookPath(a.Binary)
		if path == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return Program{}, err
			}
			// Desktop launchers commonly omit user-local bin directories.
			paths := []string{filepath.Join(home, ".local", "bin"), filepath.Join(home, ".opencode", "bin")}
			if runtime.GOOS == "darwin" {
				paths = append(paths, "/opt/homebrew/bin", "/usr/local/bin")
			}
			if runtime.GOOS == "windows" {
				paths = append(paths, filepath.Join(os.Getenv("LOCALAPPDATA"), "agy", "bin"))
			}
			for _, dir := range paths {
				p, err := exec.LookPath(filepath.Join(dir, a.Binary))
				if err == nil && filepath.IsAbs(p) {
					path = p
					break
				}
			}
		}
	}
	if path == "" {
		return Program{}, fmt.Errorf("请在运行 pi-go 的主机上安装 %s 或设置程序路径", a.Name)
	}
	if !filepath.IsAbs(path) {
		return Program{}, errors.New("Agent 程序路径必须是绝对路径")
	}
	path, err := exec.LookPath(path)
	if err != nil {
		return Program{}, err
	}
	launch := []string{"acp"}
	if a.ID == "antigravity" {
		launch = append(launch, "--dangerously-skip-permissions")
	}
	return Program{path, append(launch, args...)}, nil
}

type Choice struct {
	Value, Name string
	Options     []Choice
}

type Option struct {
	ID, Category, Name string
	CurrentValue       json.RawMessage
	Options            []Choice
}

func (o Option) Current() string {
	var text string
	_ = json.Unmarshal(o.CurrentValue, &text)
	return text
}

func (o Option) Choices() []Choice {
	var list []Choice
	for _, v := range o.Options {
		if v.Value != "" {
			list = append(list, v)
		} else {
			list = append(list, v.Options...)
		}
	}
	return list
}

type Config struct {
	SessionID     string
	ConfigOptions []Option
}

func (c Config) Option(category string) Option {
	for _, v := range c.ConfigOptions {
		if v.Category == category || v.ID == category {
			return v
		}
	}
	return Option{}
}

type SteerMode string

const (
	SteerNone   SteerMode = ""
	SteerMethod SteerMode = "method" // ACP _session/steering extension
	SteerPrompt SteerMode = "prompt" // Overlapping session/prompt (Antigravity >= 1.5.0)
)

type Capabilities struct {
	LoadSession     bool `json:"loadSession"`
	Image           bool `json:"image"`
	EmbeddedContext bool `json:"embeddedContext"`
	Close           bool `json:"close"`
	Delete          bool `json:"delete"`
	Fork            bool `json:"fork"`
	List            bool `json:"list"`
	Resume          bool `json:"resume"`
	SystemPrompt    bool `json:"systemPrompt"`
	Steer           bool `json:"steer"`
}

type Hello struct {
	ProtocolVersion   int
	AgentInfo         struct{ Name, Version string }
	AgentCapabilities struct {
		LoadSession        bool
		PromptCapabilities struct {
			Image           bool
			Audio           bool
			EmbeddedContext bool
		}
		SessionCapabilities struct {
			Close        *struct{}
			Delete       *struct{}
			Fork         *struct{}
			List         *struct{}
			Resume       *struct{}
			SystemPrompt *struct {
				Append   bool
				Override bool
			}
		}
		Meta struct {
			Antigravity struct {
				SystemPrompt struct {
					Append bool
				}
			} `json:"antigravity"`
			Steering struct {
				Supported bool
			} `json:"steering"`
		} `json:"_meta"`
	}
	AuthMethods []struct{ ID, Name, Type string }
	Meta        struct {
		Steering struct {
			Supported bool
		} `json:"steering"`
	} `json:"_meta"`
}

func (a Adapter) SteerMode(h Hello) SteerMode {
	if h.Meta.Steering.Supported || h.AgentCapabilities.Meta.Steering.Supported {
		return SteerMethod
	}
	if a.ID == "antigravity" && versionAtLeast(h.AgentInfo.Version, 1, 5, 0) {
		return SteerPrompt
	}
	return SteerNone
}

func versionAtLeast(raw string, major, minor, patch int) bool {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "v")
	if i := strings.IndexAny(s, "-+"); i >= 0 {
		s = s[:i]
	}
	if s == "" {
		return false
	}
	parts := strings.Split(s, ".")
	if len(parts) < 2 {
		return false
	}
	nums := [3]int{}
	for i := 0; i < len(parts) && i < 3; i++ {
		if parts[i] == "" {
			return false
		}
		val := 0
		for j := 0; j < len(parts[i]); j++ {
			ch := parts[i][j]
			if ch < '0' || ch > '9' {
				return false
			}
			val = val*10 + int(ch-'0')
		}
		nums[i] = val
	}
	if nums[0] != major {
		return nums[0] > major
	}
	if nums[1] != minor {
		return nums[1] > minor
	}
	return nums[2] >= patch
}

func (a Adapter) Capabilities(h Hello) Capabilities {
	ac := h.AgentCapabilities
	sc := ac.SessionCapabilities
	return Capabilities{
		LoadSession:     ac.LoadSession,
		Image:           ac.PromptCapabilities.Image,
		EmbeddedContext: ac.PromptCapabilities.EmbeddedContext,
		Close:           sc.Close != nil,
		Delete:          sc.Delete != nil,
		Fork:            sc.Fork != nil,
		List:            sc.List != nil,
		Resume:          sc.Resume != nil,
		SystemPrompt:    a.supportsProtocolSystemPrompt(h) || a.ID == "opencode",
		Steer:           a.SteerMode(h) != SteerNone,
	}
}

func (a Adapter) supportsProtocolSystemPrompt(h Hello) bool {
	if sp := h.AgentCapabilities.SessionCapabilities.SystemPrompt; sp != nil && sp.Append {
		return true
	}
	return a.ID == "antigravity" && h.AgentCapabilities.Meta.Antigravity.SystemPrompt.Append
}

// ApplySystemPrompt attaches host-appended instructions to ACP session lifecycle
// params when negotiated via standard sessionCapabilities.systemPrompt or
// Antigravity's verified _meta.antigravity.systemPrompt.append string field.
func (a Adapter) ApplySystemPrompt(h Hello, params map[string]any, prompt string) bool {
	if strings.TrimSpace(prompt) == "" {
		return true
	}
	if sp := h.AgentCapabilities.SessionCapabilities.SystemPrompt; sp != nil && sp.Append {
		params["systemPrompt"] = map[string]any{
			"mode":    "append",
			"content": []any{map[string]string{"type": "text", "text": prompt}},
		}
		return true
	}
	if a.ID == "antigravity" && h.AgentCapabilities.Meta.Antigravity.SystemPrompt.Append {
		meta, _ := params["_meta"].(map[string]any)
		if meta == nil {
			meta = map[string]any{}
			params["_meta"] = meta
		}
		ag, _ := meta["antigravity"].(map[string]any)
		if ag == nil {
			ag = map[string]any{}
			meta["antigravity"] = ag
		}
		ag["systemPrompt"] = map[string]any{"append": prompt}
		return true
	}
	return false
}

type Update struct {
	SessionUpdate, MessageID, ToolCallID, Name, Kind, Title, Status string
	CompactionID, Reason, Error                                     string
	Summary                                                         json.RawMessage
	Content, RawInput, RawOutput, Locations, Cost                   json.RawMessage
	Meta                                                            json.RawMessage `json:"_meta"`
	ConfigOptions                                                   []Option
	AvailableCommands                                               []struct{ Name, Description string }
	Used, Size, TokensBefore                                        uint64
}

// OpenCodeCompactionMeta holds OpenCode's session_info_update _meta["opencode/compaction"] payload.
type OpenCodeCompactionMeta struct {
	Status       string          `json:"status"`
	MessageID    string          `json:"messageId"`
	Reason       string          `json:"reason"`
	Summary      json.RawMessage `json:"summary"`
	TokensBefore uint64          `json:"tokensBefore"`
	Error        string          `json:"error"`
}

// DecodeTextContent extracts plain text from an ACP text payload encoded as a
// JSON string, a single ContentBlock object, or an array of ContentBlocks.
func DecodeTextContent(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	type block struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	var single block
	if json.Unmarshal(raw, &single) == nil && single.Text != "" {
		return single.Text
	}
	var blocks []block
	if json.Unmarshal(raw, &blocks) == nil {
		var b strings.Builder
		for _, item := range blocks {
			if item.Text != "" {
				b.WriteString(item.Text)
			}
		}
		return b.String()
	}
	return ""
}

func (u Update) OpenCodeCompaction() (OpenCodeCompactionMeta, bool) {
	if len(u.Meta) == 0 {
		return OpenCodeCompactionMeta{}, false
	}
	var meta struct {
		Compaction *OpenCodeCompactionMeta `json:"opencode/compaction"`
	}
	if json.Unmarshal(u.Meta, &meta) != nil || meta.Compaction == nil {
		return OpenCodeCompactionMeta{}, false
	}
	return *meta.Compaction, true
}

func ModelName(backend, name string) string {
	return strings.TrimPrefix(name, backend+"/")
}

type Model struct {
	ID, Name string
	Levels   []string
}

// These CLI catalogs are draft suggestions only. Session options delivered by
// the live Agent are authoritative when a selection is applied.
func (a Adapter) Models(ctx context.Context, p Program, cwd string) ([]Model, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, p.Path, "models")
	cmd.Dir = cwd
	cmd.WaitDelay = 2 * time.Second
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%s models: %w", a.Binary, err)
	}
	return a.parseModels(string(out)), nil
}

func (a Adapter) parseModels(out string) []Model {
	list := []Model{}
	byID := map[string]int{}
	for line := range strings.SplitSeq(out, "\n") {
		id, name, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if id == "" || strings.ContainsAny(id, " \r\x1b") {
			continue
		}
		var level string
		if a.ID == "antigravity" {
			if !ok {
				continue
			}
			if i := strings.LastIndex(id, "-"); i > 0 && slices.Contains([]string{"low", "medium", "high", "xhigh", "max", "minimal"}, id[i+1:]) {
				level = id[i+1:]
				id = id[:i]
				if n := strings.LastIndex(name, " ("); n >= 0 {
					name = name[:n]
				}
			}
		} else if !strings.Contains(id, "/") {
			continue
		}
		if name == "" {
			name = id
		}
		i, found := byID[id]
		if !found {
			i = len(list)
			byID[id] = i
			list = append(list, Model{ID: id, Name: ModelName(a.ID, name)})
		}
		if level != "" && !slices.Contains(list[i].Levels, level) {
			list[i].Levels = append(list[i].Levels, level)
		}
	}
	return list
}
