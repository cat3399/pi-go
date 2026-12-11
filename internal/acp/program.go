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
		} `json:"_meta"`
	}
	AuthMethods []struct{ ID, Name, Type string }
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
	Content, RawInput, RawOutput, Locations, Cost                   json.RawMessage
	ConfigOptions                                                   []Option
	AvailableCommands                                               []struct{ Name, Description string }
	Used, Size                                                      uint64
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
