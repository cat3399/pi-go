package env

import (
	"errors"
	"fmt"
	"strings"
)

const LocalID = "local"

type DriverKind string

const (
	DriverLocal  DriverKind = "local"
	DriverSSH    DriverKind = "ssh"
	DriverDocker DriverKind = "docker"
	DriverWorker DriverKind = "worker"
)

type PathStyle string

const (
	PathStylePOSIX   PathStyle = "posix"
	PathStyleWindows PathStyle = "windows"
)

type Status string

const (
	StatusOnline     Status = "online"
	StatusReady      Status = "ready"
	StatusOffline    Status = "offline"
	StatusConnecting Status = "connecting"
	StatusError      Status = "error"
)

var (
	ErrNotFound       = errors.New("env: not found")
	ErrOffline        = errors.New("env: offline")
	ErrUnsupported    = errors.New("env: unsupported")
	ErrNotRegularFile = errors.New("env: not a regular file")
	ErrInvalidConfig  = errors.New("env: invalid config")
	ErrAccessDenied   = errors.New("env: access denied")
	ErrInterrupted    = errors.New("env: interrupted")
)

type Capabilities struct {
	Exec   bool `json:"exec"`
	FileIO bool `json:"fileIo"`
	PTY    bool `json:"pty"`
	Search bool `json:"search"`
}

type SSHConfig struct {
	Host                  string `json:"host,omitempty"`
	Port                  int    `json:"port,omitempty"`
	User                  string `json:"user,omitempty"`
	IdentityFile          string `json:"identityFile,omitempty"`
	Password              string `json:"password,omitempty"`
	HasPassword           bool   `json:"hasPassword,omitempty"`
	KnownHosts            string `json:"knownHosts,omitempty"`
	InsecureIgnoreHostKey bool   `json:"insecureIgnoreHostKey,omitempty"`
	UseSSHConfig          *bool  `json:"useSshConfig,omitempty"`
}

type DockerConfig struct {
	Container string `json:"container,omitempty"`
	Host      string `json:"host,omitempty"`
	User      string `json:"user,omitempty"`
	Binary    string `json:"binary,omitempty"`
}

type WorkerConfig struct {
	TokenHash    string   `json:"tokenHash,omitempty"`
	HasToken     bool     `json:"hasToken,omitempty"`
	AllowedRoots []string `json:"allowedRoots,omitempty"`
}

type Config struct {
	ID            string            `json:"id"`
	Name          string            `json:"name,omitempty"`
	Description   string            `json:"description,omitempty"`
	Driver        DriverKind        `json:"driver"`
	DefaultCWD    string            `json:"defaultCwd,omitempty"`
	ShellPath     string            `json:"shellPath,omitempty"`
	CommandPrefix string            `json:"commandPrefix,omitempty"`
	Env           map[string]string `json:"env,omitempty"`
	SSH           *SSHConfig        `json:"ssh,omitempty"`
	Docker        *DockerConfig     `json:"docker,omitempty"`
	Worker        *WorkerConfig     `json:"worker,omitempty"`
}

// Clone returns a deep copy of c without modifying secrets.
func (c Config) Clone() Config {
	out := c
	if c.Env != nil {
		out.Env = make(map[string]string, len(c.Env))
		for k, v := range c.Env {
			out.Env[k] = v
		}
	}
	if c.SSH != nil {
		sshCopy := *c.SSH
		if c.SSH.UseSSHConfig != nil {
			v := *c.SSH.UseSSHConfig
			sshCopy.UseSSHConfig = &v
		}
		out.SSH = &sshCopy
	}
	if c.Docker != nil {
		dockerCopy := *c.Docker
		out.Docker = &dockerCopy
	}
	if c.Worker != nil {
		workerCopy := *c.Worker
		if c.Worker.AllowedRoots != nil {
			workerCopy.AllowedRoots = append([]string(nil), c.Worker.AllowedRoots...)
		}
		out.Worker = &workerCopy
	}
	return out
}

// HasPassword reports whether the config has an SSH password configured.
func (c Config) HasPassword() bool {
	return c.SSH != nil && (c.SSH.Password != "" || c.SSH.HasPassword)
}

// HasToken reports whether the config has a worker pairing token configured.
func (c Config) HasToken() bool {
	return c.Worker != nil && (c.Worker.TokenHash != "" || c.Worker.HasToken)
}

// Redacted returns a deep copy of c with secret material blanked and
// presence flags (HasPassword, HasToken) populated.
func (c Config) Redacted() Config {
	out := c.Clone()
	if out.SSH != nil {
		if out.SSH.Password != "" {
			out.SSH.HasPassword = true
		}
		out.SSH.Password = ""
	}
	if out.Worker != nil {
		if out.Worker.TokenHash != "" {
			out.Worker.HasToken = true
		}
		out.Worker.TokenHash = ""
	}
	return out
}

// Validate checks structural validity of an environment configuration.
func (c Config) Validate() error {
	id := strings.TrimSpace(c.ID)
	if err := ValidateID(id); err != nil {
		return err
	}
	switch c.Driver {
	case DriverLocal:
		// local driver is always valid structurally
	case DriverSSH:
		if id == LocalID {
			return fmt.Errorf("%w: %q is reserved for the local driver", ErrInvalidConfig, LocalID)
		}
		if c.SSH == nil || strings.TrimSpace(c.SSH.Host) == "" {
			return fmt.Errorf("%w: ssh host is required", ErrInvalidConfig)
		}
		if c.SSH.Port < 0 || c.SSH.Port > 65535 {
			return fmt.Errorf("%w: ssh port %d out of range", ErrInvalidConfig, c.SSH.Port)
		}
	case DriverDocker:
		if id == LocalID {
			return fmt.Errorf("%w: %q is reserved for the local driver", ErrInvalidConfig, LocalID)
		}
		if c.Docker == nil || strings.TrimSpace(c.Docker.Container) == "" {
			return fmt.Errorf("%w: docker container is required", ErrInvalidConfig)
		}
		if !isValidDockerContainerName(c.Docker.Container) {
			return fmt.Errorf("%w: invalid docker container %q", ErrInvalidConfig, c.Docker.Container)
		}
	case DriverWorker:
		if id == LocalID {
			return fmt.Errorf("%w: %q is reserved for the local driver", ErrInvalidConfig, LocalID)
		}
	default:
		return fmt.Errorf("%w: unsupported driver %q", ErrInvalidConfig, c.Driver)
	}
	for k, v := range c.Env {
		if k == "" || strings.Contains(k, "=") || strings.IndexByte(k, 0) >= 0 {
			return fmt.Errorf("%w: invalid env key %q", ErrInvalidConfig, k)
		}
		if strings.IndexByte(v, 0) >= 0 {
			return fmt.Errorf("%w: invalid env value for %q", ErrInvalidConfig, k)
		}
	}
	return nil
}

// isValidDockerContainerName validates container names/IDs against
// ^[A-Za-z0-9][A-Za-z0-9_.-]*$ to prevent docker CLI option injection.
func isValidDockerContainerName(name string) bool {
	if len(name) == 0 {
		return false
	}
	for i := 0; i < len(name); i++ {
		ch := name[i]
		isAlphaNum := (ch >= 'a' && ch <= 'z') ||
			(ch >= 'A' && ch <= 'Z') ||
			(ch >= '0' && ch <= '9')
		if i == 0 {
			if !isAlphaNum {
				return false
			}
			continue
		}
		if !isAlphaNum && ch != '_' && ch != '.' && ch != '-' {
			return false
		}
	}
	return true
}

type Info struct {
	ID           string       `json:"id"`
	Name         string       `json:"name,omitempty"`
	Description  string       `json:"description,omitempty"`
	Driver       DriverKind   `json:"driver"`
	OS           string       `json:"os,omitempty"`
	Arch         string       `json:"arch,omitempty"`
	PathStyle    PathStyle    `json:"pathStyle,omitempty"`
	DefaultCWD   string       `json:"defaultCwd,omitempty"`
	HomeDir      string       `json:"homeDir,omitempty"`
	Status       Status       `json:"status"`
	LastError    string       `json:"lastError,omitempty"`
	Capabilities Capabilities `json:"capabilities"`
	Config       Config       `json:"config"`
}

type ProjectKey struct {
	EnvID string `json:"envId"`
	Path  string `json:"path"`
}

// NormalizeID trims whitespace and maps an empty ID to LocalID.
func NormalizeID(id string) string {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return LocalID
	}
	return trimmed
}

// ValidateID checks that id is 1..64 characters of [a-zA-Z0-9._-] and not "." or "..".
func ValidateID(id string) error {
	if len(id) == 0 || len(id) > 64 {
		return fmt.Errorf("%w: environment id length must be 1..64 characters", ErrInvalidConfig)
	}
	if id == "." || id == ".." {
		return fmt.Errorf("%w: invalid environment id %q", ErrInvalidConfig, id)
	}
	for i := 0; i < len(id); i++ {
		ch := id[i]
		valid := (ch >= 'a' && ch <= 'z') ||
			(ch >= 'A' && ch <= 'Z') ||
			(ch >= '0' && ch <= '9') ||
			ch == '.' || ch == '_' || ch == '-'
		if !valid {
			return fmt.Errorf("%w: invalid character %q in environment id %q", ErrInvalidConfig, ch, id)
		}
	}
	return nil
}
