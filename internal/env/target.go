package env

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
)

// Target is a location, not a connection. Primary workspace and active
// execution target share path semantics, but are selected independently.
type Target struct {
	EnvironmentID string
	CWD           string
	PathStyle     PathStyle
}

func (t Target) SameLocation(other Target) bool {
	return t.EnvironmentID == other.EnvironmentID && t.PathStyle == other.PathStyle &&
		PathKey(t.PathStyle, t.CWD) == PathKey(other.PathStyle, other.CWD)
}

// ResolveTarget checks a directory on its owning host. The caller chooses the
// base (empty when crossing hosts). A missing ID is never an implicit switch.
func ResolveTarget(ctx context.Context, d Driver, base, cwd string) (Target, error) {
	if d == nil || d.FileIO() == nil {
		return Target{}, ErrUnsupported
	}
	if err := ValidateID(d.ID()); err != nil {
		return Target{}, err
	}
	path, err := ResolveEnvPath(ctx, d, base, strings.TrimSpace(cwd))
	if err != nil {
		return Target{}, err
	}
	if !IsAbsPath(d.PathStyle(), path) {
		return Target{}, fmt.Errorf("cwd must be an absolute path on environment %q: %s", d.ID(), path)
	}
	info, err := d.FileIO().Stat(ctx, path)
	if err != nil {
		return Target{}, fmt.Errorf("working directory %q on environment %q: %w", path, d.ID(), err)
	}
	if !info.IsDir {
		return Target{}, fmt.Errorf("working directory %q on environment %q is not a directory", path, d.ID())
	}
	return Target{EnvironmentID: d.ID(), CWD: path, PathStyle: d.PathStyle()}, nil
}

// Binding validates a session's explicit choice, even if the connection has
// already recovered. It does not retain a driver or keep its transport alive.
type Binding struct {
	id      string
	epoch   *atomic.Uint64
	version uint64
}

func (b Binding) Valid() bool { return b.epoch == nil || b.epoch.Load() == b.version }

type bindingKey struct{}

func (b Binding) Context(ctx context.Context) context.Context {
	if b.epoch == nil {
		return ctx
	}
	return context.WithValue(ctx, bindingKey{}, b)
}

func checkBinding(ctx context.Context) error {
	if ctx != nil {
		if b, ok := ctx.Value(bindingKey{}).(Binding); ok && !b.Valid() {
			return fmt.Errorf("%w: environment %q disconnected, explicitly select an environment with env use", ErrOffline, b.id)
		}
	}
	return nil
}

// Bind samples the current epoch without initiating network I/O.
func (m *Manager) Bind(id string) (Binding, error) {
	if err := ValidateID(id); err != nil {
		return Binding{}, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	epoch := m.epochs[id]
	if epoch == nil || m.closed {
		return Binding{}, fmt.Errorf("%w: environment %q", ErrNotFound, id)
	}
	return Binding{id: id, epoch: epoch, version: epoch.Load()}, nil
}

type connectionEpoch struct{ epoch *atomic.Uint64 }

func (e connectionEpoch) invalidate() {
	if e.epoch != nil {
		e.epoch.Add(1)
	}
}

func (m *Manager) installDriverLocked(id string, d Driver, replaceTarget bool) {
	epoch := m.epochs[id]
	if epoch == nil {
		epoch = new(atomic.Uint64)
		m.epochs[id] = epoch
	} else if replaceTarget {
		epoch.Add(1)
	}
	switch drv := d.(type) {
	case *SSHDriver:
		drv.epoch = epoch
	case *WorkerDriver:
		drv.epoch = epoch
	case *DockerDriver:
		drv.epoch = epoch
	}
	m.drivers[id] = d
}

// Changes to display names and process options are live configuration changes.
// Changing the host or user invalidates existing sessions before replacement.
func sameEndpoint(a, b Config) bool {
	if a.Driver != b.Driver {
		return false
	}
	switch a.Driver {
	case DriverLocal:
		return true
	case DriverSSH:
		return a.SSH != nil && b.SSH != nil && a.SSH.Host == b.SSH.Host && a.SSH.Port == b.SSH.Port && a.SSH.User == b.SSH.User
	case DriverDocker:
		return a.Docker != nil && b.Docker != nil && *a.Docker == *b.Docker
	case DriverWorker:
		return a.Worker != nil && b.Worker != nil && a.Worker.TokenHash == b.Worker.TokenHash
	}
	return false
}

type targetKey struct{}

// WithTarget pins the location for a batch. Resolving the transport remains
// per-operation so credential and non-identity config updates take effect.
func WithTarget(ctx context.Context, t Target) context.Context {
	return context.WithValue(ctx, targetKey{}, t)
}
func TargetFrom(ctx context.Context) (Target, bool) {
	if ctx == nil {
		return Target{}, false
	}
	t, ok := ctx.Value(targetKey{}).(Target)
	return t, ok
}

// UnavailableFiles keeps a remote project's path semantics while allowing
// callers to load Core resources without inventing a driver or a connection.
type UnavailableFiles struct {
	Target
	Driver DriverKind
}

func (f UnavailableFiles) ID() string           { return f.EnvironmentID }
func (f UnavailableFiles) Kind() DriverKind     { return f.Driver }
func (f UnavailableFiles) PathStyle() PathStyle { return f.Target.PathStyle }
func (f UnavailableFiles) FileIO() FileIO       { return nil }
func (f UnavailableFiles) SnapshotInfo() Info {
	return Info{ID: f.ID(), Driver: f.Kind(), PathStyle: f.PathStyle(), Status: StatusOffline}
}
