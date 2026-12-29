package env

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

const (
	workerWSReadLimit          = 4 << 20
	workerStreamChunkSize      = 32 * 1024
	workerReadDirChunkMaxBytes = 256 * 1024
	workerHandshakeTimeout     = 10 * time.Second
	workerPingTimeout          = 10 * time.Second

	frameHello        uint8 = 1
	frameHelloAck     uint8 = 2
	framePing         uint8 = 3
	framePong         uint8 = 4
	frameConfigUpdate uint8 = 5
	frameMetadata     uint8 = 6
	frameReq          uint8 = 10
	frameResp         uint8 = 11
	frameData         uint8 = 12
	frameEOF          uint8 = 13
	frameCancel       uint8 = 14
	frameResize       uint8 = 15
	frameExit         uint8 = 16
	frameErr          uint8 = 17
)

type workerFrame struct {
	streamID uint32
	typ      uint8
	payload  []byte
}

func encodeWorkerFrame(streamID uint32, typ uint8, payload []byte) []byte {
	buf := make([]byte, 5+len(payload))
	binary.BigEndian.PutUint32(buf[0:4], streamID)
	buf[4] = typ
	copy(buf[5:], payload)
	return buf
}

func decodeWorkerFrame(raw []byte) (workerFrame, error) {
	if len(raw) < 5 {
		return workerFrame{}, errors.New("worker: truncated frame")
	}
	return workerFrame{
		streamID: binary.BigEndian.Uint32(raw[0:4]),
		typ:      raw[4],
		payload:  raw[5:],
	}, nil
}

// WorkerMetadata can change without replacing the execution endpoint.
type WorkerMetadata struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

type workerHello struct {
	ID           string    `json:"id"`
	Name         string    `json:"name,omitempty"`
	Description  string    `json:"description,omitempty"`
	OS           string    `json:"os,omitempty"`
	Arch         string    `json:"arch,omitempty"`
	PathStyle    PathStyle `json:"pathStyle,omitempty"`
	DefaultCWD   string    `json:"defaultCwd,omitempty"`
	HomeDir      string    `json:"homeDir,omitempty"`
	AllowedRoots []string  `json:"allowedRoots,omitempty"`
}

type workerHelloAck struct {
	OK           bool     `json:"ok"`
	Error        string   `json:"error,omitempty"`
	EnvID        string   `json:"envId,omitempty"`
	AllowedRoots []string `json:"allowedRoots,omitempty"`
}

type workerPong struct {
	OS         string    `json:"os,omitempty"`
	Arch       string    `json:"arch,omitempty"`
	PathStyle  PathStyle `json:"pathStyle,omitempty"`
	DefaultCWD string    `json:"defaultCwd,omitempty"`
	HomeDir    string    `json:"homeDir,omitempty"`
}

type workerConfigUpdate struct {
	AllowedRoots []string `json:"allowedRoots"`
}

type workerRPCRequest struct {
	Method        string      `json:"method"`
	Command       string      `json:"command,omitempty"`
	Args          []string    `json:"args,omitempty"`
	WorkingDir    string      `json:"workingDir,omitempty"`
	EnvOverlay    []string    `json:"envOverlay,omitempty"`
	UnsetEnv      []string    `json:"unsetEnv,omitempty"`
	ShellPath     string      `json:"shellPath,omitempty"`
	CommandPrefix string      `json:"commandPrefix,omitempty"`
	StdoutOnly    bool        `json:"stdoutOnly,omitempty"`
	Cols          int         `json:"cols,omitempty"`
	Rows          int         `json:"rows,omitempty"`
	Path          string      `json:"path,omitempty"`
	Perm          fs.FileMode `json:"perm,omitempty"`
}

type workerRPCResponse struct {
	OK       bool       `json:"ok,omitempty"`
	FileInfo *FileInfo  `json:"fileInfo,omitempty"`
	Entries  []DirEntry `json:"entries,omitempty"`
	Path     string     `json:"path,omitempty"`
}

type workerResize struct {
	Cols int `json:"cols"`
	Rows int `json:"rows"`
}

type workerExit struct {
	Code      int    `json:"code"`
	HasCode   bool   `json:"hasCode"`
	Error     string `json:"error,omitempty"`
	ErrorKind string `json:"errorKind,omitempty"`
}

type workerErrorPayload struct {
	Message string `json:"message"`
	Kind    string `json:"kind,omitempty"`
}

func classifyWorkerError(err error) workerErrorPayload {
	if err == nil {
		return workerErrorPayload{}
	}
	kind := ""
	switch {
	case errors.Is(err, os.ErrNotExist):
		kind = "not_exist"
	case errors.Is(err, ErrNotFound):
		kind = "not_found"
	case errors.Is(err, ErrNotRegularFile):
		kind = "not_regular"
	case errors.Is(err, ErrAccessDenied) || errors.Is(err, os.ErrPermission):
		kind = "access_denied"
	case errors.Is(err, ErrUnsupported):
		kind = "unsupported"
	case errors.Is(err, ErrInterrupted):
		kind = "interrupted"
	case errors.Is(err, ErrOffline):
		kind = "offline"
	case errors.Is(err, ErrInvalidConfig):
		kind = "invalid_config"
	}
	return workerErrorPayload{Message: err.Error(), Kind: kind}
}

func reconstructWorkerError(p workerErrorPayload) error {
	if p.Message == "" && p.Kind == "" {
		return nil
	}
	switch p.Kind {
	case "not_exist":
		return fmt.Errorf("%w: %s", os.ErrNotExist, p.Message)
	case "not_found":
		return fmt.Errorf("%w: %s", ErrNotFound, p.Message)
	case "not_regular":
		return fmt.Errorf("%w: %s", ErrNotRegularFile, p.Message)
	case "access_denied":
		return fmt.Errorf("%w: %s", ErrAccessDenied, p.Message)
	case "unsupported":
		return fmt.Errorf("%w: %s", ErrUnsupported, p.Message)
	case "interrupted":
		return fmt.Errorf("%w: %s", ErrInterrupted, p.Message)
	case "offline":
		return fmt.Errorf("%w: %s", ErrOffline, p.Message)
	case "invalid_config":
		return fmt.Errorf("%w: %s", ErrInvalidConfig, p.Message)
	default:
		return errors.New(p.Message)
	}
}

const workerStreamMaxOverflowBytes = 16 << 20

type workerHubStream struct {
	ch            chan workerFrame
	stop          chan struct{}
	stopOnce      sync.Once
	mu            sync.Mutex
	stopped       bool
	overflow      []workerFrame
	overflowBytes int
	draining      bool
	stalledErr    error
}

func newWorkerHubStream() *workerHubStream {
	return &workerHubStream{
		ch:   make(chan workerFrame, 64),
		stop: make(chan struct{}),
	}
}

func (s *workerHubStream) closeStop(err error) {
	s.mu.Lock()
	s.stopped = true
	if err != nil && s.stalledErr == nil {
		s.stalledErr = err
	}
	s.overflow = nil
	s.overflowBytes = 0
	s.mu.Unlock()
	s.stopOnce.Do(func() {
		close(s.stop)
	})
}

func (s *workerHubStream) err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stalledErr != nil {
		return s.stalledErr
	}
	return ErrOffline
}

// workerHubConn manages one live multiplexed WebSocket connection on the Hub side.
type workerHubConn struct {
	ws         *websocket.Conn
	writeMu    sync.Mutex
	streamsMu  sync.Mutex
	streams    map[uint32]*workerHubStream
	nextStream atomic.Uint32
	drainWG    sync.WaitGroup
	done       chan struct{}
	closeOnce  sync.Once
}

func newWorkerHubConn(ws *websocket.Conn) *workerHubConn {
	ws.SetReadLimit(workerWSReadLimit)
	return &workerHubConn{
		ws:      ws,
		streams: make(map[uint32]*workerHubStream),
		done:    make(chan struct{}),
	}
}

func (c *workerHubConn) writeFrame(ctx context.Context, streamID uint32, typ uint8, payload []byte) error {
	if ctx == nil {
		ctx = context.Background()
	}
	raw := encodeWorkerFrame(streamID, typ, payload)
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := c.ws.Write(ctx, websocket.MessageBinary, raw); err != nil {
		c.close()
		return err
	}
	return nil
}

func (c *workerHubConn) writeJSON(ctx context.Context, streamID uint32, typ uint8, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.writeFrame(ctx, streamID, typ, data)
}

func (c *workerHubConn) registerStream() (uint32, *workerHubStream, error) {
	id := c.nextStream.Add(1)
	if id == 0 {
		id = c.nextStream.Add(1)
	}
	entry := newWorkerHubStream()
	c.streamsMu.Lock()
	select {
	case <-c.done:
		c.streamsMu.Unlock()
		return 0, nil, ErrOffline
	default:
	}
	c.streams[id] = entry
	c.streamsMu.Unlock()
	return id, entry, nil
}

func (c *workerHubConn) unregisterStream(id uint32) {
	c.streamsMu.Lock()
	entry := c.streams[id]
	delete(c.streams, id)
	c.streamsMu.Unlock()
	if entry != nil {
		entry.closeStop(nil)
	}
}

func (c *workerHubConn) close() {
	c.closeOnce.Do(func() {
		close(c.done)
		_ = c.ws.Close(websocket.StatusNormalClosure, "closed")
	})
}

func (c *workerHubConn) deliverFrame(id uint32, entry *workerHubStream, frame workerFrame) {
	entry.mu.Lock()
	if entry.stopped {
		entry.mu.Unlock()
		return
	}
	if !entry.draining {
		select {
		case entry.ch <- frame:
			entry.mu.Unlock()
			return
		case <-entry.stop:
			entry.mu.Unlock()
			return
		default:
		}
	}
	frameCost := len(frame.payload) + 64
	if entry.overflowBytes+frameCost > workerStreamMaxOverflowBytes {
		entry.stopped = true
		entry.overflow = nil
		entry.overflowBytes = 0
		entry.stalledErr = fmt.Errorf("worker stream %d stalled: buffer limit exceeded", id)
		entry.mu.Unlock()
		entry.stopOnce.Do(func() { close(entry.stop) })
		c.streamsMu.Lock()
		if c.streams[id] == entry {
			delete(c.streams, id)
		}
		c.streamsMu.Unlock()
		go func(streamID uint32) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = c.writeFrame(ctx, streamID, frameCancel, nil)
		}(id)
		return
	}
	entry.overflow = append(entry.overflow, frame)
	entry.overflowBytes += frameCost
	startDrain := !entry.draining
	if startDrain {
		entry.draining = true
	}
	entry.mu.Unlock()

	if startDrain {
		c.drainWG.Add(1)
		go c.drainStream(entry)
	}
}

func (c *workerHubConn) drainStream(entry *workerHubStream) {
	defer c.drainWG.Done()
	for {
		entry.mu.Lock()
		if entry.stopped || len(entry.overflow) == 0 {
			entry.draining = false
			entry.mu.Unlock()
			return
		}
		frame := entry.overflow[0]
		entry.overflow[0] = workerFrame{}
		entry.overflow = entry.overflow[1:]
		entry.overflowBytes -= len(frame.payload) + 64
		if len(entry.overflow) == 0 {
			entry.overflow = nil
			entry.overflowBytes = 0
		}
		entry.mu.Unlock()

		select {
		case entry.ch <- frame:
		case <-entry.stop:
			return
		case <-c.done:
			return
		}
	}
}

func (c *workerHubConn) serve(ctx context.Context, driver *WorkerDriver) error {
	defer func() {
		c.close()
		c.streamsMu.Lock()
		for id, entry := range c.streams {
			entry.closeStop(nil)
			delete(c.streams, id)
		}
		c.streamsMu.Unlock()
		c.drainWG.Wait()
	}()

	for {
		_, data, err := c.ws.Read(ctx)
		if err != nil {
			return nil
		}
		frame, err := decodeWorkerFrame(data)
		if err != nil {
			return err
		}
		if frame.streamID == 0 && frame.typ == frameMetadata {
			var display WorkerMetadata
			if err := json.Unmarshal(frame.payload, &display); err != nil {
				return err
			}
			driver.reportMetadata(c, display)
			continue
		}
		c.streamsMu.Lock()
		entry := c.streams[frame.streamID]
		c.streamsMu.Unlock()
		if entry == nil {
			continue
		}
		c.deliverFrame(frame.streamID, entry, frame)
	}
}

// WorkerDriver represents a reverse-connected remote execution worker on the Hub.
type WorkerDriver struct {
	connectionEpoch
	pendingRegistration bool // owned by Manager under persistMu, until the first hello or edit
	mu                  sync.Mutex
	configPushMu        sync.Mutex
	cfg                 Config
	info                Info
	reported            WorkerMetadata
	conn                *workerHubConn
	closed              bool
	onStatusChange      func(Info)
}

// NewWorkerDriver creates a WorkerDriver (initially StatusOffline until a worker attaches).
func NewWorkerDriver(cfg Config) (*WorkerDriver, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if cfg.Driver != DriverWorker {
		return nil, fmt.Errorf("%w: expected worker driver", ErrInvalidConfig)
	}
	cloned := cfg.Clone()
	if cloned.Worker == nil {
		cloned.Worker = &WorkerConfig{}
	}
	if strings.TrimSpace(cloned.Name) == "" {
		cloned.Name = cloned.ID
	}
	return &WorkerDriver{
		cfg: cloned,
		info: Info{
			ID:          cloned.ID,
			Name:        cloned.Name,
			Description: cloned.Description,
			Driver:      DriverWorker,
			PathStyle:   PathStylePOSIX,
			DefaultCWD:  cloned.DefaultCWD,
			Status:      StatusOffline,
			Capabilities: Capabilities{
				Exec:   true,
				FileIO: true,
				PTY:    true,
				Search: true,
			},
			Config: cloned.Redacted(),
		},
	}, nil
}

func (d *WorkerDriver) ID() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.cfg.ID
}

func (d *WorkerDriver) Kind() DriverKind {
	return DriverWorker
}

func (d *WorkerDriver) PathStyle() PathStyle {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.info.PathStyle == "" {
		return PathStylePOSIX
	}
	return d.info.PathStyle
}

// SnapshotInfo returns cached worker status and metadata with ZERO network I/O.
func (d *WorkerDriver) SnapshotInfo() Info {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := d.info
	out.Config = d.cfg.Redacted()
	return out
}

// An explicit server label takes precedence over the device's live label.
func (d *WorkerDriver) applyMetadataLocked() {
	d.info.Name = d.cfg.Name
	if d.cfg.Name == d.cfg.ID && d.reported.Name != "" {
		d.info.Name = d.reported.Name
	}
	d.info.Description = d.cfg.Description
	if d.cfg.Description == "" {
		d.info.Description = d.reported.Description
	}
}

func (d *WorkerDriver) reportMetadata(from *workerHubConn, display WorkerMetadata) {
	d.mu.Lock()
	if d.closed || d.conn != from || d.reported == display {
		d.mu.Unlock()
		return
	}
	d.reported = display
	d.applyMetadataLocked()
	info, cb := d.info, d.onStatusChange
	info.Config = d.cfg.Redacted()
	d.mu.Unlock()
	if cb != nil {
		cb(info)
	}
}

func (d *WorkerDriver) updateConfig(cfg Config) {
	d.mu.Lock()
	cloned := cfg.Clone()
	if cloned.Worker == nil {
		cloned.Worker = &WorkerConfig{}
	}
	if strings.TrimSpace(cloned.Name) == "" {
		cloned.Name = cloned.ID
	}
	d.cfg = cloned
	d.applyMetadataLocked()
	if cloned.DefaultCWD != "" {
		d.info.DefaultCWD = cloned.DefaultCWD
	} else {
		roots := d.configuredAllowedRootsLocked()
		if len(roots) > 0 {
			style := d.info.PathStyle
			if style == "" {
				style = PathStylePOSIX
			}
			if d.info.DefaultCWD == "" || !pathWithinAny(style, roots, CleanPath(style, d.info.DefaultCWD)) {
				d.info.DefaultCWD = CleanPath(style, roots[0])
			}
		}
	}
	d.mu.Unlock()
}

func (d *WorkerDriver) pushCurrentConfig() {
	d.configPushMu.Lock()
	defer d.configPushMu.Unlock()

	d.mu.Lock()
	conn := d.conn
	roots := d.configuredAllowedRootsLocked()
	d.mu.Unlock()
	if conn == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := conn.writeJSON(ctx, 0, frameConfigUpdate, workerConfigUpdate{AllowedRoots: roots}); err != nil {
		// Fail closed so tightening AllowedRoots forces a clean reconnect with
		// fresh AllowedRoots in frameHelloAck rather than silently leaving stale
		// roots active on the worker.
		conn.close()
	}
}

func (d *WorkerDriver) isOnline() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.conn != nil && d.info.Status == StatusOnline && !d.closed
}

func (d *WorkerDriver) currentConn(ctx context.Context) (*workerHubConn, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := checkBinding(ctx); err != nil {
		return nil, err
	}
	if d.closed || d.conn == nil {
		return nil, ErrOffline
	}
	return d.conn, nil
}

func (d *WorkerDriver) configuredAllowedRoots() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.configuredAllowedRootsLocked()
}

func (d *WorkerDriver) configuredAllowedRootsLocked() []string {
	if d.cfg.Worker == nil || len(d.cfg.Worker.AllowedRoots) == 0 {
		return nil
	}
	out := make([]string, 0, len(d.cfg.Worker.AllowedRoots))
	for _, r := range d.cfg.Worker.AllowedRoots {
		r = strings.TrimSpace(r)
		if r != "" {
			out = append(out, r)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (d *WorkerDriver) checkAllowedPath(target string) error {
	d.mu.Lock()
	style := d.info.PathStyle
	if style == "" {
		style = PathStylePOSIX
	}
	base := d.cfg.DefaultCWD
	if base == "" {
		base = d.info.DefaultCWD
	}
	var rawRoots []string
	if d.cfg.Worker != nil && len(d.cfg.Worker.AllowedRoots) > 0 {
		rawRoots = append([]string(nil), d.cfg.Worker.AllowedRoots...)
	}
	d.mu.Unlock()

	if len(rawRoots) == 0 {
		return nil
	}
	roots := make([]string, 0, len(rawRoots))
	for _, r := range rawRoots {
		r = strings.TrimSpace(r)
		if r != "" {
			roots = append(roots, CleanPath(style, r))
		}
	}
	if len(roots) == 0 {
		return nil
	}
	if target == "" {
		return fmt.Errorf("%w: empty path", ErrInvalidConfig)
	}
	candidate := target
	if !IsAbsPath(style, candidate) && base != "" {
		candidate = JoinPath(style, base, candidate)
	}
	candidate = CleanPath(style, candidate)
	for _, root := range roots {
		if PathWithin(style, root, candidate) {
			return nil
		}
	}
	return fmt.Errorf("%w: path %q is outside configured allowed roots", ErrAccessDenied, target)
}

func (d *WorkerDriver) applyReportedDefaultCWDLocked(reported string) {
	if d.cfg.DefaultCWD != "" {
		return
	}
	hubRoots := d.configuredAllowedRootsLocked()
	style := d.info.PathStyle
	if style == "" {
		style = PathStylePOSIX
	}
	if len(hubRoots) > 0 {
		if reported != "" && pathWithinAny(style, hubRoots, CleanPath(style, reported)) {
			d.info.DefaultCWD = reported
		} else if d.info.DefaultCWD == "" || !pathWithinAny(style, hubRoots, CleanPath(style, d.info.DefaultCWD)) {
			d.info.DefaultCWD = CleanPath(style, hubRoots[0])
		}
	} else if reported != "" {
		d.info.DefaultCWD = reported
	}
}

// attach attaches an authenticated WebSocket connection and blocks serving it
// until the connection closes.
func (d *WorkerDriver) attach(ctx context.Context, ws *websocket.Conn, hello workerHello, sentRoots []string) {
	if ctx == nil {
		ctx = context.Background()
	}
	wc := newWorkerHubConn(ws)

	var (
		old        *workerHubConn
		onlineInfo Info
		cb         func(Info)
	)
	lastSentRoots := sentRoots
	for {
		d.mu.Lock()
		if d.closed {
			d.mu.Unlock()
			wc.close()
			return
		}
		hubRoots := d.configuredAllowedRootsLocked()
		if !stringSlicesEqual(hubRoots, lastSentRoots) {
			d.mu.Unlock()
			// Push updated AllowedRoots BEFORE publishing d.conn = wc so the
			// worker is guaranteed to receive frameConfigUpdate strictly ahead
			// of any Hub frameReq on this connection.
			writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			err := wc.writeJSON(writeCtx, 0, frameConfigUpdate, workerConfigUpdate{AllowedRoots: hubRoots})
			cancel()
			if err != nil {
				wc.close()
				return
			}
			lastSentRoots = hubRoots
			continue
		}

		old = d.conn
		if old != nil {
			d.invalidate()
		}
		d.conn = wc
		if hello.OS != "" {
			d.info.OS = hello.OS
		}
		if hello.Arch != "" {
			d.info.Arch = hello.Arch
		}
		if hello.PathStyle != "" {
			d.info.PathStyle = hello.PathStyle
		}
		if hello.HomeDir != "" {
			d.info.HomeDir = hello.HomeDir
		}
		d.applyReportedDefaultCWDLocked(hello.DefaultCWD)
		d.reported = WorkerMetadata{Name: hello.Name, Description: hello.Description}
		d.applyMetadataLocked()
		d.info.Status = StatusOnline
		d.info.LastError = ""
		onlineInfo = d.info
		onlineInfo.Config = d.cfg.Redacted()
		cb = d.onStatusChange
		d.mu.Unlock()
		break
	}

	if old != nil {
		old.close()
	}
	if cb != nil {
		cb(onlineInfo)
	}

	serveErr := wc.serve(ctx, d)

	d.mu.Lock()
	replaced := d.conn != wc
	if !replaced {
		d.invalidate()
		d.conn = nil
		if serveErr != nil {
			d.info.Status = StatusError
			d.info.LastError = serveErr.Error()
		} else {
			d.info.Status = StatusOffline
			d.info.LastError = ""
		}
	}
	offlineInfo := d.info
	offlineInfo.Config = d.cfg.Redacted()
	cb = d.onStatusChange
	d.mu.Unlock()

	if !replaced && cb != nil {
		cb(offlineInfo)
	}
}

func (d *WorkerDriver) Close() error {
	d.mu.Lock()
	d.closed = true
	conn := d.conn
	d.conn = nil
	d.info.Status = StatusOffline
	d.mu.Unlock()
	if conn != nil {
		conn.close()
	}
	return nil
}

func (d *WorkerDriver) Ping(ctx context.Context) (Info, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return d.SnapshotInfo(), interruptedErr(ctx)
	}
	wc, err := d.currentConn(ctx)
	if err != nil {
		return d.SnapshotInfo(), err
	}
	streamID, st, err := wc.registerStream()
	if err != nil {
		return d.SnapshotInfo(), err
	}
	defer wc.unregisterStream(streamID)

	pingCtx, cancel := context.WithTimeout(ctx, workerPingTimeout)
	defer cancel()
	if err := wc.writeFrame(pingCtx, streamID, framePing, nil); err != nil {
		return d.SnapshotInfo(), ErrOffline
	}

	select {
	case <-pingCtx.Done():
		if ctx.Err() != nil {
			return d.SnapshotInfo(), interruptedErr(ctx)
		}
		return d.SnapshotInfo(), fmt.Errorf("%w: worker ping timeout", ErrOffline)
	case <-wc.done:
		return d.SnapshotInfo(), ErrOffline
	case <-st.stop:
		return d.SnapshotInfo(), st.err()
	case frame := <-st.ch:
		if frame.typ != framePong {
			return d.SnapshotInfo(), fmt.Errorf("worker ping: unexpected frame type %d", frame.typ)
		}
		var pong workerPong
		if len(frame.payload) > 0 {
			_ = json.Unmarshal(frame.payload, &pong)
		}
		d.mu.Lock()
		if pong.OS != "" {
			d.info.OS = pong.OS
		}
		if pong.Arch != "" {
			d.info.Arch = pong.Arch
		}
		if pong.PathStyle != "" {
			d.info.PathStyle = pong.PathStyle
		}
		if pong.HomeDir != "" {
			d.info.HomeDir = pong.HomeDir
		}
		d.applyReportedDefaultCWDLocked(pong.DefaultCWD)
		out := d.info
		out.Config = d.cfg.Redacted()
		d.mu.Unlock()
		return out, nil
	}
}

func (d *WorkerDriver) Exec(ctx context.Context, req ExecRequest, sink OutputSink) (ExitStatus, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ExitStatus{}, interruptedErr(ctx)
	}
	wc, err := d.currentConn(ctx)
	if err != nil {
		return ExitStatus{}, err
	}

	d.mu.Lock()
	cfgEnv := d.cfg.Env
	cfgShell := d.cfg.ShellPath
	cfgPrefix := d.cfg.CommandPrefix
	cfgDefaultCWD := d.cfg.DefaultCWD
	foldCase := d.info.PathStyle == PathStyleWindows
	d.mu.Unlock()

	// CRITICAL SECURITY INVARIANT: Ignore req.InheritHostEnv and req.BaseEnv!
	overlay := mergeEnvOverlaysWithUnset(cfgEnv, req.UnsetEnv, req.EnvOverlay, foldCase)

	workDir := req.WorkingDir
	if workDir == "" {
		workDir = cfgDefaultCWD
	}
	if workDir != "" {
		if err := d.checkAllowedPath(workDir); err != nil {
			return ExitStatus{}, err
		}
	}
	if len(req.Args) > 0 && strings.TrimSpace(req.Args[0]) == "" {
		return ExitStatus{}, fmt.Errorf("%w: exec args[0] is empty", ErrInvalidConfig)
	}
	shellPath, prefix := req.shellOptions(cfgShell, cfgPrefix)

	streamID, st, err := wc.registerStream()
	if err != nil {
		return ExitStatus{}, err
	}
	defer wc.unregisterStream(streamID)

	rpcReq := workerRPCRequest{
		Method:        "exec",
		Command:       req.Command,
		Args:          append([]string(nil), req.Args...),
		WorkingDir:    workDir,
		EnvOverlay:    overlay,
		UnsetEnv:      append([]string(nil), req.UnsetEnv...),
		ShellPath:     shellPath,
		CommandPrefix: prefix,
		StdoutOnly:    req.StdoutOnly,
	}
	if err := wc.writeJSON(ctx, streamID, frameReq, rpcReq); err != nil {
		if ctx.Err() != nil {
			return ExitStatus{}, interruptedErr(ctx)
		}
		return ExitStatus{}, ErrOffline
	}

	sendCancel := func() {
		cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = wc.writeFrame(cctx, streamID, frameCancel, nil)
	}

	var sinkErr error
	for {
		select {
		case <-ctx.Done():
			sendCancel()
			return ExitStatus{}, interruptedErr(ctx)
		case <-wc.done:
			return ExitStatus{}, ErrOffline
		case <-st.stop:
			return ExitStatus{}, st.err()
		case frame := <-st.ch:
			switch frame.typ {
			case frameData:
				if sinkErr == nil {
					if err := callOutputSink(sink, append([]byte(nil), frame.payload...)); err != nil {
						sinkErr = err
						sendCancel()
					}
				}
			case frameExit:
				var ex workerExit
				if err := json.Unmarshal(frame.payload, &ex); err != nil {
					return ExitStatus{}, err
				}
				status := ExitStatus{Code: ex.Code, HasCode: ex.HasCode}
				if sinkErr != nil {
					return status, sinkErr
				}
				if ex.Error != "" || ex.ErrorKind != "" {
					return status, reconstructWorkerError(workerErrorPayload{Message: ex.Error, Kind: ex.ErrorKind})
				}
				return status, nil
			case frameErr:
				var ep workerErrorPayload
				_ = json.Unmarshal(frame.payload, &ep)
				return ExitStatus{}, reconstructWorkerError(ep)
			}
		}
	}
}

func (d *WorkerDriver) OpenPTY(ctx context.Context, opts PTYOptions) (PTYSession, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, interruptedErr(ctx)
	}
	wc, err := d.currentConn(ctx)
	if err != nil {
		return nil, err
	}

	d.mu.Lock()
	cfgEnv := d.cfg.Env
	cfgShell := d.cfg.ShellPath
	cfgDefaultCWD := d.cfg.DefaultCWD
	foldCase := d.info.PathStyle == PathStyleWindows
	d.mu.Unlock()

	// CRITICAL SECURITY INVARIANT: Ignore opts.InheritHostEnv and opts.BaseEnv!
	overlay := mergeEnvOverlaysWithUnset(cfgEnv, opts.UnsetEnv, opts.EnvOverlay, foldCase)

	workDir := opts.WorkingDir
	if workDir == "" {
		workDir = cfgDefaultCWD
	}
	if workDir != "" {
		if err := d.checkAllowedPath(workDir); err != nil {
			return nil, err
		}
	}
	shellPath := opts.ShellPath
	if shellPath == "" {
		shellPath = cfgShell
	}

	streamID, st, err := wc.registerStream()
	if err != nil {
		return nil, err
	}

	rpcReq := workerRPCRequest{
		Method:     "pty",
		WorkingDir: workDir,
		ShellPath:  shellPath,
		EnvOverlay: overlay,
		UnsetEnv:   append([]string(nil), opts.UnsetEnv...),
		Cols:       opts.Cols,
		Rows:       opts.Rows,
	}
	if err := wc.writeJSON(ctx, streamID, frameReq, rpcReq); err != nil {
		wc.unregisterStream(streamID)
		if ctx.Err() != nil {
			return nil, interruptedErr(ctx)
		}
		return nil, ErrOffline
	}

	// Wait for PTY open confirmation.
	select {
	case <-ctx.Done():
		cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = wc.writeFrame(cctx, streamID, frameCancel, nil)
		cancel()
		wc.unregisterStream(streamID)
		return nil, interruptedErr(ctx)
	case <-wc.done:
		wc.unregisterStream(streamID)
		return nil, ErrOffline
	case <-st.stop:
		wc.unregisterStream(streamID)
		return nil, st.err()
	case frame := <-st.ch:
		if frame.typ == frameErr {
			wc.unregisterStream(streamID)
			var ep workerErrorPayload
			_ = json.Unmarshal(frame.payload, &ep)
			return nil, reconstructWorkerError(ep)
		}
		if frame.typ != frameResp {
			wc.unregisterStream(streamID)
			return nil, fmt.Errorf("worker pty: unexpected frame type %d", frame.typ)
		}
	}

	pr, pw := io.Pipe()
	ps := &workerPTYSession{
		wc:       wc,
		streamID: streamID,
		pr:       pr,
		pw:       pw,
		waitDone: make(chan struct{}),
	}
	go func() {
		defer wc.unregisterStream(streamID)
		defer close(ps.waitDone)
		for {
			select {
			case <-wc.done:
				ps.waitErr = ErrOffline
				_ = pw.CloseWithError(ErrOffline)
				return
			case <-st.stop:
				ps.waitErr = st.err()
				_ = pw.CloseWithError(ps.waitErr)
				return
			case frame := <-st.ch:
				switch frame.typ {
				case frameData:
					if len(frame.payload) > 0 {
						if _, err := pw.Write(frame.payload); err != nil {
							// Local reader closed.
							return
						}
					}
				case frameEOF:
					_ = pw.Close()
				case frameExit:
					var ex workerExit
					_ = json.Unmarshal(frame.payload, &ex)
					ps.waitStatus = ExitStatus{Code: ex.Code, HasCode: ex.HasCode}
					if ex.Error != "" || ex.ErrorKind != "" {
						ps.waitErr = reconstructWorkerError(workerErrorPayload{Message: ex.Error, Kind: ex.ErrorKind})
					}
					_ = pw.Close()
					return
				case frameErr:
					var ep workerErrorPayload
					_ = json.Unmarshal(frame.payload, &ep)
					ps.waitErr = reconstructWorkerError(ep)
					_ = pw.CloseWithError(ps.waitErr)
					return
				}
			}
		}
	}()
	return ps, nil
}

type workerPTYSession struct {
	wc         *workerHubConn
	streamID   uint32
	pr         *io.PipeReader
	pw         *io.PipeWriter
	waitDone   chan struct{}
	waitStatus ExitStatus
	waitErr    error
	closeOnce  sync.Once
}

func (s *workerPTYSession) Read(p []byte) (int, error) {
	return s.pr.Read(p)
}

func (s *workerPTYSession) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.wc.writeFrame(ctx, s.streamID, frameData, p); err != nil {
		return 0, ErrOffline
	}
	return len(p), nil
}

func (s *workerPTYSession) Resize(cols, rows int) error {
	if cols <= 0 || rows <= 0 {
		return fmt.Errorf("%w: invalid PTY size %dx%d", ErrInvalidConfig, cols, rows)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.wc.writeJSON(ctx, s.streamID, frameResize, workerResize{Cols: cols, Rows: rows}); err != nil {
		return ErrOffline
	}
	return nil
}

func (s *workerPTYSession) Wait() (ExitStatus, error) {
	<-s.waitDone
	return s.waitStatus, s.waitErr
}

func (s *workerPTYSession) Close() error {
	s.closeOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = s.wc.writeFrame(ctx, s.streamID, frameCancel, nil)
		cancel()
		_ = s.pr.Close()
		_ = s.pw.Close()
	})
	return nil
}

func (d *WorkerDriver) FileIO() FileIO {
	return &workerFileIO{driver: d}
}

type workerFileIO struct {
	driver *WorkerDriver
}

func (f *workerFileIO) unaryRPC(ctx context.Context, req workerRPCRequest) (workerRPCResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return workerRPCResponse{}, interruptedErr(ctx)
	}
	if req.Path != "" {
		if err := f.driver.checkAllowedPath(req.Path); err != nil {
			return workerRPCResponse{}, err
		}
	}
	wc, err := f.driver.currentConn(ctx)
	if err != nil {
		return workerRPCResponse{}, err
	}
	streamID, st, err := wc.registerStream()
	if err != nil {
		return workerRPCResponse{}, err
	}
	defer wc.unregisterStream(streamID)

	if err := wc.writeJSON(ctx, streamID, frameReq, req); err != nil {
		if ctx.Err() != nil {
			return workerRPCResponse{}, interruptedErr(ctx)
		}
		return workerRPCResponse{}, ErrOffline
	}

	select {
	case <-ctx.Done():
		cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = wc.writeFrame(cctx, streamID, frameCancel, nil)
		cancel()
		return workerRPCResponse{}, interruptedErr(ctx)
	case <-wc.done:
		return workerRPCResponse{}, ErrOffline
	case <-st.stop:
		return workerRPCResponse{}, st.err()
	case frame := <-st.ch:
		if frame.typ == frameErr {
			var ep workerErrorPayload
			_ = json.Unmarshal(frame.payload, &ep)
			return workerRPCResponse{}, reconstructWorkerError(ep)
		}
		if frame.typ != frameResp {
			return workerRPCResponse{}, fmt.Errorf("worker rpc %s: unexpected frame %d", req.Method, frame.typ)
		}
		var resp workerRPCResponse
		if err := json.Unmarshal(frame.payload, &resp); err != nil {
			return workerRPCResponse{}, err
		}
		return resp, nil
	}
}

func (f *workerFileIO) Stat(ctx context.Context, path string) (FileInfo, error) {
	resp, err := f.unaryRPC(ctx, workerRPCRequest{Method: "stat", Path: path})
	if err != nil {
		return FileInfo{}, err
	}
	if resp.FileInfo == nil {
		return FileInfo{}, errors.New("worker stat: empty response")
	}
	return *resp.FileInfo, nil
}

func (f *workerFileIO) Lstat(ctx context.Context, path string) (FileInfo, error) {
	resp, err := f.unaryRPC(ctx, workerRPCRequest{Method: "lstat", Path: path})
	if err != nil {
		return FileInfo{}, err
	}
	if resp.FileInfo == nil {
		return FileInfo{}, errors.New("worker lstat: empty response")
	}
	return *resp.FileInfo, nil
}

func (f *workerFileIO) Readlink(ctx context.Context, path string) (string, error) {
	resp, err := f.unaryRPC(ctx, workerRPCRequest{Method: "readlink", Path: path})
	if err != nil {
		return "", err
	}
	return resp.Path, nil
}

func (f *workerFileIO) Realpath(ctx context.Context, path string) (string, error) {
	resp, err := f.unaryRPC(ctx, workerRPCRequest{Method: "realpath", Path: path})
	if err != nil {
		return "", err
	}
	return resp.Path, nil
}

func (f *workerFileIO) ReadDir(ctx context.Context, path string) ([]DirEntry, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, interruptedErr(ctx)
	}
	if err := f.driver.checkAllowedPath(path); err != nil {
		return nil, err
	}
	wc, err := f.driver.currentConn(ctx)
	if err != nil {
		return nil, err
	}
	streamID, st, err := wc.registerStream()
	if err != nil {
		return nil, err
	}
	defer wc.unregisterStream(streamID)

	if err := wc.writeJSON(ctx, streamID, frameReq, workerRPCRequest{Method: "readdir", Path: path}); err != nil {
		if ctx.Err() != nil {
			return nil, interruptedErr(ctx)
		}
		return nil, ErrOffline
	}

	out := make([]DirEntry, 0)
	for {
		select {
		case <-ctx.Done():
			cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = wc.writeFrame(cctx, streamID, frameCancel, nil)
			cancel()
			return nil, interruptedErr(ctx)
		case <-wc.done:
			return nil, ErrOffline
		case <-st.stop:
			return nil, st.err()
		case frame := <-st.ch:
			switch frame.typ {
			case frameData:
				if len(frame.payload) > 0 {
					var chunk []DirEntry
					if err := json.Unmarshal(frame.payload, &chunk); err != nil {
						return nil, fmt.Errorf("worker readdir: decode chunk: %w", err)
					}
					out = append(out, chunk...)
				}
			case frameEOF:
				return out, nil
			case frameResp:
				var resp workerRPCResponse
				if err := json.Unmarshal(frame.payload, &resp); err != nil {
					return nil, err
				}
				return resp.Entries, nil
			case frameErr:
				var ep workerErrorPayload
				_ = json.Unmarshal(frame.payload, &ep)
				return nil, reconstructWorkerError(ep)
			default:
				return nil, fmt.Errorf("worker readdir: unexpected frame %d", frame.typ)
			}
		}
	}
}

func (f *workerFileIO) OpenRead(ctx context.Context, path string) (io.ReadCloser, FileInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, FileInfo{}, interruptedErr(ctx)
	}
	if err := f.driver.checkAllowedPath(path); err != nil {
		return nil, FileInfo{}, err
	}
	wc, err := f.driver.currentConn(ctx)
	if err != nil {
		return nil, FileInfo{}, err
	}
	streamID, st, err := wc.registerStream()
	if err != nil {
		return nil, FileInfo{}, err
	}
	if err := wc.writeJSON(ctx, streamID, frameReq, workerRPCRequest{Method: "open_read", Path: path}); err != nil {
		wc.unregisterStream(streamID)
		if ctx.Err() != nil {
			return nil, FileInfo{}, interruptedErr(ctx)
		}
		return nil, FileInfo{}, ErrOffline
	}

	// Wait for metadata header or immediate error (e.g. ErrNotRegularFile).
	var info FileInfo
	select {
	case <-ctx.Done():
		cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = wc.writeFrame(cctx, streamID, frameCancel, nil)
		cancel()
		wc.unregisterStream(streamID)
		return nil, FileInfo{}, interruptedErr(ctx)
	case <-wc.done:
		wc.unregisterStream(streamID)
		return nil, FileInfo{}, ErrOffline
	case <-st.stop:
		wc.unregisterStream(streamID)
		return nil, FileInfo{}, st.err()
	case frame := <-st.ch:
		if frame.typ == frameErr {
			wc.unregisterStream(streamID)
			var ep workerErrorPayload
			_ = json.Unmarshal(frame.payload, &ep)
			return nil, FileInfo{}, reconstructWorkerError(ep)
		}
		if frame.typ != frameResp {
			wc.unregisterStream(streamID)
			return nil, FileInfo{}, fmt.Errorf("worker open_read: unexpected frame %d", frame.typ)
		}
		var resp workerRPCResponse
		if err := json.Unmarshal(frame.payload, &resp); err != nil || resp.FileInfo == nil {
			wc.unregisterStream(streamID)
			return nil, FileInfo{}, errors.New("worker open_read: invalid file info")
		}
		info = *resp.FileInfo
	}

	pr, pw := io.Pipe()
	go func() {
		defer wc.unregisterStream(streamID)
		for {
			select {
			case <-wc.done:
				_ = pw.CloseWithError(ErrOffline)
				return
			case <-st.stop:
				_ = pw.CloseWithError(st.err())
				return
			case frame := <-st.ch:
				switch frame.typ {
				case frameData:
					if len(frame.payload) > 0 {
						if _, err := pw.Write(frame.payload); err != nil {
							return
						}
					}
				case frameEOF:
					_ = pw.Close()
					return
				case frameErr:
					var ep workerErrorPayload
					_ = json.Unmarshal(frame.payload, &ep)
					_ = pw.CloseWithError(reconstructWorkerError(ep))
					return
				}
			}
		}
	}()

	return &workerReadCloser{
		pr:       pr,
		wc:       wc,
		streamID: streamID,
	}, info, nil
}

type workerReadCloser struct {
	pr        *io.PipeReader
	wc        *workerHubConn
	streamID  uint32
	closeOnce sync.Once
}

func (r *workerReadCloser) Read(p []byte) (int, error) {
	return r.pr.Read(p)
}

func (r *workerReadCloser) Close() error {
	var err error
	r.closeOnce.Do(func() {
		r.wc.unregisterStream(r.streamID)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = r.wc.writeFrame(ctx, r.streamID, frameCancel, nil)
		cancel()
		err = r.pr.Close()
	})
	return err
}

func (f *workerFileIO) WriteAtomic(ctx context.Context, path string, r io.Reader, perm fs.FileMode) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return interruptedErr(ctx)
	}
	if err := f.driver.checkAllowedPath(path); err != nil {
		return err
	}
	wc, err := f.driver.currentConn(ctx)
	if err != nil {
		return err
	}
	streamID, st, err := wc.registerStream()
	if err != nil {
		return err
	}
	defer wc.unregisterStream(streamID)

	if err := wc.writeJSON(ctx, streamID, frameReq, workerRPCRequest{
		Method: "write_atomic",
		Path:   path,
		Perm:   perm,
	}); err != nil {
		if ctx.Err() != nil {
			return interruptedErr(ctx)
		}
		return ErrOffline
	}

	sendCancel := func() {
		cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = wc.writeFrame(cctx, streamID, frameCancel, nil)
		cancel()
	}

	if r != nil {
		buf := make([]byte, workerStreamChunkSize)
		for {
			if err := ctx.Err(); err != nil {
				sendCancel()
				return interruptedErr(ctx)
			}
			// Check for early rejection (e.g. ErrAccessDenied) from worker before sending more chunks.
			select {
			case <-wc.done:
				return ErrOffline
			case <-st.stop:
				return st.err()
			case frame := <-st.ch:
				if frame.typ == frameErr {
					var ep workerErrorPayload
					_ = json.Unmarshal(frame.payload, &ep)
					return reconstructWorkerError(ep)
				}
				if frame.typ == frameResp {
					return nil
				}
			default:
			}
			n, rErr := r.Read(buf)
			if n > 0 {
				if err := wc.writeFrame(ctx, streamID, frameData, buf[:n]); err != nil {
					if ctx.Err() != nil {
						return interruptedErr(ctx)
					}
					return ErrOffline
				}
			}
			if errors.Is(rErr, io.EOF) {
				break
			}
			if rErr != nil {
				sendCancel()
				return rErr
			}
		}
	}

	if err := wc.writeFrame(ctx, streamID, frameEOF, nil); err != nil {
		if ctx.Err() != nil {
			return interruptedErr(ctx)
		}
		return ErrOffline
	}

	select {
	case <-ctx.Done():
		sendCancel()
		return interruptedErr(ctx)
	case <-wc.done:
		return ErrOffline
	case <-st.stop:
		return st.err()
	case frame := <-st.ch:
		if frame.typ == frameErr {
			var ep workerErrorPayload
			_ = json.Unmarshal(frame.payload, &ep)
			return reconstructWorkerError(ep)
		}
		if frame.typ != frameResp {
			return fmt.Errorf("worker write_atomic: unexpected frame %d", frame.typ)
		}
		return nil
	}
}

func (f *workerFileIO) MkdirAll(ctx context.Context, path string, perm fs.FileMode) error {
	_, err := f.unaryRPC(ctx, workerRPCRequest{Method: "mkdir_all", Path: path, Perm: perm})
	return err
}

func (f *workerFileIO) Remove(ctx context.Context, path string) error {
	_, err := f.unaryRPC(ctx, workerRPCRequest{Method: "remove", Path: path})
	return err
}

func (f *workerFileIO) RemoveAll(ctx context.Context, path string) error {
	_, err := f.unaryRPC(ctx, workerRPCRequest{Method: "remove_all", Path: path})
	return err
}

// WorkerClientOptions configures a reverse-connecting WorkerClient daemon.
type WorkerClientOptions struct {
	HubURL          string
	Token           string
	ID              string
	Name            string
	Description     string
	DefaultCWD      string
	ShellPath       string
	CommandPrefix   string
	Env             map[string]string
	AllowedRoots    []string
	HTTPClient      *http.Client
	ReconnectDelay  time.Duration
	MaxReconnect    time.Duration
	Once            bool
	MetadataUpdates <-chan WorkerMetadata
	OnConnected     func()
	OnDisconnected  func(error)
}

// RunWorkerClient dials HubURL with Bearer token authentication, exposes a local
// execution environment (optionally confined to AllowedRoots), and automatically
// reconnects with exponential backoff until ctx is canceled. On disconnect, all
// active local exec/PTY operations are terminated fail-fast.
func RunWorkerClient(ctx context.Context, opts WorkerClientOptions) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(opts.HubURL) == "" {
		return fmt.Errorf("%w: worker hub URL is required", ErrInvalidConfig)
	}
	if strings.TrimSpace(opts.Token) == "" {
		return fmt.Errorf("%w: worker token is required", ErrInvalidConfig)
	}

	localCfg := Config{
		ID:            NormalizeID(opts.ID),
		Name:          opts.Name,
		Description:   opts.Description,
		Driver:        DriverLocal,
		DefaultCWD:    opts.DefaultCWD,
		ShellPath:     opts.ShellPath,
		CommandPrefix: opts.CommandPrefix,
		Env:           opts.Env,
	}
	local := NewLocalDriverWithRoots(localCfg, opts.AllowedRoots)
	defer local.Close()

	baseDelay := opts.ReconnectDelay
	if baseDelay <= 0 {
		baseDelay = time.Second
	}
	maxDelay := opts.MaxReconnect
	if maxDelay <= 0 {
		maxDelay = 30 * time.Second
	}
	backoff := baseDelay

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		connected, permanent, err := runWorkerSessionOnce(ctx, &opts, local)
		if permanent {
			return err
		}
		if connected {
			backoff = baseDelay
		}
		if opts.OnDisconnected != nil {
			opts.OnDisconnected(err)
		}
		if opts.Once || ctx.Err() != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		backoff *= 2
		if backoff > maxDelay {
			backoff = maxDelay
		}
	}
}

func runWorkerSessionOnce(ctx context.Context, opts *WorkerClientOptions, local *LocalDriver) (connected bool, permanent bool, err error) {
	dialOpts := &websocket.DialOptions{
		HTTPClient: opts.HTTPClient,
		HTTPHeader: http.Header{
			"Authorization": []string{"Bearer " + opts.Token},
		},
	}
	ws, resp, err := websocket.Dial(ctx, opts.HubURL, dialOpts)
	if err != nil {
		if resp != nil && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
			return false, true, fmt.Errorf("%w: worker authentication rejected (HTTP %d)", ErrAccessDenied, resp.StatusCode)
		}
		return false, false, err
	}
	ws.SetReadLimit(workerWSReadLimit)
	defer ws.Close(websocket.StatusNormalClosure, "shutdown")

	// A change made during backoff belongs in the next hello.
	select {
	case display, ok := <-opts.MetadataUpdates:
		if ok {
			opts.Name, opts.Description = display.Name, display.Description
		}
	default:
	}
	info := local.SnapshotInfo()
	hello := workerHello{
		ID:           opts.ID,
		Name:         opts.Name,
		Description:  opts.Description,
		OS:           info.OS,
		Arch:         info.Arch,
		PathStyle:    info.PathStyle,
		DefaultCWD:   info.DefaultCWD,
		HomeDir:      info.HomeDir,
		AllowedRoots: append([]string(nil), opts.AllowedRoots...),
	}
	helloBytes, err := json.Marshal(hello)
	if err != nil {
		return false, true, err
	}

	hsCtx, hsCancel := context.WithTimeout(ctx, workerHandshakeTimeout)
	err = ws.Write(hsCtx, websocket.MessageBinary, encodeWorkerFrame(0, frameHello, helloBytes))
	if err != nil {
		hsCancel()
		return false, false, err
	}
	_, ackRaw, err := ws.Read(hsCtx)
	hsCancel()
	if err != nil {
		return false, false, err
	}
	ackFrame, err := decodeWorkerFrame(ackRaw)
	if err != nil || ackFrame.typ != frameHelloAck {
		return false, false, errors.New("worker: invalid handshake ack")
	}
	var ack workerHelloAck
	if err := json.Unmarshal(ackFrame.payload, &ack); err != nil {
		return false, false, err
	}
	if !ack.OK {
		return false, true, fmt.Errorf("%w: handshake rejected: %s", ErrAccessDenied, ack.Error)
	}

	// Enforce Hub-configured AllowedRoots (intersected with CLI AllowedRoots)
	// with symlink-safe LocalDriver path checks for the lifetime of this session.
	local.setHubAllowedRoots(ack.AllowedRoots)
	defer local.setHubAllowedRoots(nil)

	if opts.OnConnected != nil {
		opts.OnConnected()
	}

	err = serveWorkerClientConn(ctx, ws, local, opts)
	return true, false, err
}

type workerClientStream struct {
	id       uint32
	cancel   context.CancelFunc
	stop     chan struct{}
	stopOnce sync.Once
	resizeCh chan workerResize

	mu            sync.Mutex
	dataCh        chan []byte
	stopped       bool
	eofQueued     bool
	dataChClosed  bool
	overflow      [][]byte
	overflowBytes int
	draining      bool
	stalledErr    error
}

func (s *workerClientStream) markStopped() {
	s.stopOnce.Do(func() {
		close(s.stop)
	})
}

func (s *workerClientStream) abort() {
	s.mu.Lock()
	s.stopped = true
	s.overflow = nil
	s.overflowBytes = 0
	s.mu.Unlock()
	s.markStopped()
	if s.cancel != nil {
		s.cancel()
	}
}

func (s *workerClientStream) stalledError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stalledErr
}

// deliverData queues payload for this stream WITHOUT ever blocking readLoop.
// If the bounded per-stream overflow limit is exceeded, only this stream is
// aborted so other multiplexed streams and control frames remain responsive.
func (s *workerClientStream) deliverData(connCtx context.Context, payload []byte, wg *sync.WaitGroup) bool {
	s.mu.Lock()
	if s.dataCh == nil || s.stopped || s.eofQueued {
		s.mu.Unlock()
		return false
	}
	payloadCopy := append([]byte(nil), payload...)
	if !s.draining {
		select {
		case s.dataCh <- payloadCopy:
			s.mu.Unlock()
			return false
		case <-s.stop:
			s.mu.Unlock()
			return false
		default:
		}
	}
	frameCost := len(payloadCopy) + 64
	if s.overflowBytes+frameCost > workerStreamMaxOverflowBytes {
		s.stopped = true
		s.overflow = nil
		s.overflowBytes = 0
		s.stalledErr = fmt.Errorf("worker client stream %d stalled: buffer limit exceeded", s.id)
		s.mu.Unlock()
		s.markStopped()
		if s.cancel != nil {
			s.cancel()
		}
		return true
	}
	s.overflow = append(s.overflow, payloadCopy)
	s.overflowBytes += frameCost
	startDrain := !s.draining
	if startDrain {
		s.draining = true
	}
	s.mu.Unlock()

	if startDrain {
		wg.Add(1)
		go s.drainData(connCtx, wg)
	}
	return false
}

// deliverEOF marks EOF in strict FIFO order after any queued overflow chunks.
func (s *workerClientStream) deliverEOF() {
	s.mu.Lock()
	if s.dataCh == nil || s.stopped || s.eofQueued {
		s.mu.Unlock()
		return
	}
	s.eofQueued = true
	if !s.draining && !s.dataChClosed {
		s.dataChClosed = true
		close(s.dataCh)
	}
	s.mu.Unlock()
}

func (s *workerClientStream) drainData(connCtx context.Context, wg *sync.WaitGroup) {
	defer wg.Done()
	for {
		s.mu.Lock()
		if s.stopped {
			s.draining = false
			s.overflow = nil
			s.overflowBytes = 0
			s.mu.Unlock()
			return
		}
		if len(s.overflow) == 0 {
			s.draining = false
			if s.eofQueued && !s.dataChClosed && s.dataCh != nil {
				s.dataChClosed = true
				close(s.dataCh)
			}
			s.mu.Unlock()
			return
		}
		chunk := s.overflow[0]
		s.overflow[0] = nil
		s.overflow = s.overflow[1:]
		s.overflowBytes -= len(chunk) + 64
		if len(s.overflow) == 0 {
			s.overflow = nil
			s.overflowBytes = 0
		}
		ch := s.dataCh
		s.mu.Unlock()

		select {
		case ch <- chunk:
		case <-s.stop:
			s.mu.Lock()
			s.draining = false
			s.overflow = nil
			s.overflowBytes = 0
			s.mu.Unlock()
			return
		case <-connCtx.Done():
			s.mu.Lock()
			s.draining = false
			s.overflow = nil
			s.overflowBytes = 0
			s.mu.Unlock()
			return
		}
	}
}

func serveWorkerClientConn(parentCtx context.Context, ws *websocket.Conn, local *LocalDriver, opts *WorkerClientOptions) error {
	connCtx, connCancel := context.WithCancel(parentCtx)
	var writeMu sync.Mutex
	var streamsMu sync.Mutex
	streams := make(map[uint32]*workerClientStream)
	var wg sync.WaitGroup

	writeFrame := func(streamID uint32, typ uint8, payload []byte) error {
		raw := encodeWorkerFrame(streamID, typ, payload)
		writeMu.Lock()
		defer writeMu.Unlock()
		wctx, cancel := context.WithTimeout(connCtx, 15*time.Second)
		defer cancel()
		return ws.Write(wctx, websocket.MessageBinary, raw)
	}
	writeJSON := func(streamID uint32, typ uint8, v any) error {
		data, err := json.Marshal(v)
		if err != nil {
			return err
		}
		return writeFrame(streamID, typ, data)
	}
	if opts.MetadataUpdates != nil {
		wg.Go(func() {
			for {
				select {
				case <-connCtx.Done():
					return
				case display, ok := <-opts.MetadataUpdates:
					if !ok {
						return
					}
					// Remember the latest label even if this socket fails mid-write.
					opts.Name, opts.Description = display.Name, display.Description
					if writeJSON(0, frameMetadata, display) != nil {
						connCancel()
						return
					}
				}
			}
		})
	}
	writeErr := func(streamID uint32, err error) {
		_ = writeJSON(streamID, frameErr, classifyWorkerError(err))
	}

	cleanupStream := func(id uint32) {
		streamsMu.Lock()
		st := streams[id]
		delete(streams, id)
		streamsMu.Unlock()
		if st != nil {
			st.abort()
		}
	}

	defer func() {
		// Fail-fast cleanup: cancel connCtx so ALL active local execs & PTYs terminate!
		connCancel()
		streamsMu.Lock()
		for id, st := range streams {
			st.abort()
			delete(streams, id)
		}
		streamsMu.Unlock()
		wg.Wait()
	}()

	for {
		_, raw, err := ws.Read(connCtx)
		if err != nil {
			return err
		}
		frame, err := decodeWorkerFrame(raw)
		if err != nil {
			return err
		}

		switch frame.typ {
		case framePing:
			sid := frame.streamID
			wg.Add(1)
			go func() {
				defer wg.Done()
				info := local.SnapshotInfo()
				_ = writeJSON(sid, framePong, workerPong{
					OS:         info.OS,
					Arch:       info.Arch,
					PathStyle:  info.PathStyle,
					DefaultCWD: info.DefaultCWD,
					HomeDir:    info.HomeDir,
				})
			}()

		case frameConfigUpdate:
			// Apply synchronously in readLoop so every subsequent frameReq on this
			// WebSocket deterministically observes the updated Hub AllowedRoots.
			var upd workerConfigUpdate
			if json.Unmarshal(frame.payload, &upd) == nil {
				local.setHubAllowedRoots(upd.AllowedRoots)
			}

		case frameCancel:
			streamsMu.Lock()
			st := streams[frame.streamID]
			streamsMu.Unlock()
			if st != nil {
				st.abort()
			}

		case frameData:
			streamsMu.Lock()
			st := streams[frame.streamID]
			streamsMu.Unlock()
			if st != nil {
				st.deliverData(connCtx, frame.payload, &wg)
			}

		case frameEOF:
			streamsMu.Lock()
			st := streams[frame.streamID]
			streamsMu.Unlock()
			if st != nil {
				st.deliverEOF()
			}

		case frameResize:
			streamsMu.Lock()
			st := streams[frame.streamID]
			streamsMu.Unlock()
			if st != nil && st.resizeCh != nil {
				var r workerResize
				if json.Unmarshal(frame.payload, &r) == nil {
					select {
					case st.resizeCh <- r:
					default:
						select {
						case <-st.resizeCh:
						default:
						}
						select {
						case st.resizeCh <- r:
						default:
						}
					}
				}
			}

		case frameReq:
			var req workerRPCRequest
			if err := json.Unmarshal(frame.payload, &req); err != nil {
				sid := frame.streamID
				decodeErr := fmt.Errorf("%w: decode request: %v", ErrInvalidConfig, err)
				wg.Add(1)
				go func() {
					defer wg.Done()
					writeErr(sid, decodeErr)
				}()
				continue
			}
			sctx, scancel := context.WithCancel(connCtx)
			st := &workerClientStream{
				id:     frame.streamID,
				cancel: scancel,
				stop:   make(chan struct{}),
			}
			if req.Method == "pty" || req.Method == "write_atomic" {
				st.dataCh = make(chan []byte, 64)
			}
			if req.Method == "pty" {
				st.resizeCh = make(chan workerResize, 8)
			}
			streamsMu.Lock()
			streams[frame.streamID] = st
			streamsMu.Unlock()

			wg.Add(1)
			go func(streamID uint32, rpc workerRPCRequest, streamCtx context.Context, stream *workerClientStream) {
				defer wg.Done()
				defer cleanupStream(streamID)
				handleWorkerRPC(streamCtx, local, streamID, rpc, stream, writeFrame, writeJSON, writeErr)
			}(frame.streamID, req, sctx, st)
		}
	}
}

func handleWorkerRPC(
	ctx context.Context,
	local *LocalDriver,
	streamID uint32,
	req workerRPCRequest,
	stream *workerClientStream,
	writeFrame func(uint32, uint8, []byte) error,
	writeJSON func(uint32, uint8, any) error,
	writeErr func(uint32, error),
) {
	switch req.Method {
	case "exec":
		status, err := local.Exec(ctx, ExecRequest{
			Command:       req.Command,
			Args:          req.Args,
			WorkingDir:    req.WorkingDir,
			EnvOverlay:    req.EnvOverlay,
			UnsetEnv:      req.UnsetEnv,
			ShellPath:     req.ShellPath,
			CommandPrefix: req.CommandPrefix,
			StdoutOnly:    req.StdoutOnly,
		}, func(chunk []byte) error {
			return writeFrame(streamID, frameData, chunk)
		})
		ex := workerExit{Code: status.Code, HasCode: status.HasCode}
		if err != nil {
			ep := classifyWorkerError(err)
			ex.Error = ep.Message
			ex.ErrorKind = ep.Kind
		}
		_ = writeJSON(streamID, frameExit, ex)

	case "pty":
		sess, err := local.OpenPTY(ctx, PTYOptions{
			WorkingDir: req.WorkingDir,
			ShellPath:  req.ShellPath,
			EnvOverlay: req.EnvOverlay,
			UnsetEnv:   req.UnsetEnv,
			Cols:       req.Cols,
			Rows:       req.Rows,
		})
		if err != nil {
			writeErr(streamID, err)
			return
		}
		if err := writeJSON(streamID, frameResp, workerRPCResponse{OK: true}); err != nil {
			_ = sess.Close()
			return
		}

		ptyDone := make(chan struct{})
		// Cancel/disconnect watcher kills local PTY immediately (fail-fast).
		go func() {
			select {
			case <-ctx.Done():
				_ = sess.Close()
			case <-ptyDone:
			}
		}()

		// Stdin & resize pump.
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case <-ptyDone:
					return
				case r := <-stream.resizeCh:
					_ = sess.Resize(r.Cols, r.Rows)
				case data, ok := <-stream.dataCh:
					if !ok {
						return
					}
					if _, wErr := sess.Write(data); wErr != nil {
						return
					}
				}
			}
		}()

		// Stdout pump.
		readDone := make(chan struct{})
		go func() {
			defer close(readDone)
			buf := make([]byte, workerStreamChunkSize)
			for {
				n, rErr := sess.Read(buf)
				if n > 0 {
					if wErr := writeFrame(streamID, frameData, buf[:n]); wErr != nil {
						return
					}
				}
				if rErr != nil {
					return
				}
			}
		}()

		status, waitErr := sess.Wait()
		close(ptyDone)
		_ = sess.Close()
		<-readDone
		ex := workerExit{Code: status.Code, HasCode: status.HasCode}
		if waitErr != nil {
			ep := classifyWorkerError(waitErr)
			ex.Error = ep.Message
			ex.ErrorKind = ep.Kind
		}
		_ = writeJSON(streamID, frameExit, ex)

	case "stat":
		info, err := local.FileIO().Stat(ctx, req.Path)
		if err != nil {
			writeErr(streamID, err)
			return
		}
		_ = writeJSON(streamID, frameResp, workerRPCResponse{OK: true, FileInfo: &info})

	case "lstat":
		info, err := local.FileIO().Lstat(ctx, req.Path)
		if err != nil {
			writeErr(streamID, err)
			return
		}
		_ = writeJSON(streamID, frameResp, workerRPCResponse{OK: true, FileInfo: &info})

	case "readlink":
		target, err := local.FileIO().Readlink(ctx, req.Path)
		if err != nil {
			writeErr(streamID, err)
			return
		}
		_ = writeJSON(streamID, frameResp, workerRPCResponse{OK: true, Path: target})

	case "realpath":
		resolved, err := local.FileIO().Realpath(ctx, req.Path)
		if err != nil {
			writeErr(streamID, err)
			return
		}
		_ = writeJSON(streamID, frameResp, workerRPCResponse{OK: true, Path: resolved})

	case "readdir":
		entries, err := local.FileIO().ReadDir(ctx, req.Path)
		if err != nil {
			writeErr(streamID, err)
			return
		}
		if err := sendReadDirChunks(ctx, streamID, entries, writeFrame); err != nil {
			return
		}
		_ = writeFrame(streamID, frameEOF, nil)

	case "open_read":
		rc, info, err := local.FileIO().OpenRead(ctx, req.Path)
		if err != nil {
			writeErr(streamID, err)
			return
		}
		defer rc.Close()
		if err := writeJSON(streamID, frameResp, workerRPCResponse{OK: true, FileInfo: &info}); err != nil {
			return
		}
		buf := make([]byte, workerStreamChunkSize)
		for {
			if err := ctx.Err(); err != nil {
				return
			}
			n, rErr := rc.Read(buf)
			if n > 0 {
				if err := writeFrame(streamID, frameData, buf[:n]); err != nil {
					return
				}
			}
			if errors.Is(rErr, io.EOF) {
				_ = writeFrame(streamID, frameEOF, nil)
				return
			}
			if rErr != nil {
				writeErr(streamID, rErr)
				return
			}
		}

	case "write_atomic":
		pr, pw := io.Pipe()
		writeDone := make(chan struct{})
		go func() {
			for {
				select {
				case <-ctx.Done():
					if se := stream.stalledError(); se != nil {
						_ = pw.CloseWithError(se)
					} else {
						_ = pw.CloseWithError(interruptedErr(ctx))
					}
					return
				case <-writeDone:
					_ = pw.Close()
					return
				case chunk, ok := <-stream.dataCh:
					if !ok {
						_ = pw.Close()
						return
					}
					if _, wErr := pw.Write(chunk); wErr != nil {
						return
					}
				}
			}
		}()
		err := local.FileIO().WriteAtomic(ctx, req.Path, pr, req.Perm)
		close(writeDone)
		_ = pr.Close()
		if se := stream.stalledError(); se != nil {
			err = se
		}
		if err != nil {
			writeErr(streamID, err)
			return
		}
		_ = writeJSON(streamID, frameResp, workerRPCResponse{OK: true})

	case "mkdir_all":
		if err := local.FileIO().MkdirAll(ctx, req.Path, req.Perm); err != nil {
			writeErr(streamID, err)
			return
		}
		_ = writeJSON(streamID, frameResp, workerRPCResponse{OK: true})

	case "remove":
		if err := local.FileIO().Remove(ctx, req.Path); err != nil {
			writeErr(streamID, err)
			return
		}
		_ = writeJSON(streamID, frameResp, workerRPCResponse{OK: true})

	case "remove_all":
		if err := local.FileIO().RemoveAll(ctx, req.Path); err != nil {
			writeErr(streamID, err)
			return
		}
		_ = writeJSON(streamID, frameResp, workerRPCResponse{OK: true})

	default:
		writeErr(streamID, fmt.Errorf("%w: unknown worker method %q", ErrUnsupported, req.Method))
	}
}

func sendReadDirChunks(
	ctx context.Context,
	streamID uint32,
	entries []DirEntry,
	writeFrame func(uint32, uint8, []byte) error,
) error {
	if len(entries) == 0 {
		return nil
	}
	var buf bytes.Buffer
	buf.Grow(workerReadDirChunkMaxBytes)
	countInChunk := 0

	flush := func() error {
		if countInChunk == 0 {
			return nil
		}
		buf.WriteByte(']')
		payload := append([]byte(nil), buf.Bytes()...)
		buf.Reset()
		countInChunk = 0
		return writeFrame(streamID, frameData, payload)
	}

	for i := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		encoded, err := json.Marshal(&entries[i])
		if err != nil {
			return err
		}
		extra := len(encoded) + 1 // closing ']'
		if countInChunk > 0 {
			extra++ // separating ','
		}
		if countInChunk > 0 && buf.Len()+extra > workerReadDirChunkMaxBytes {
			if err := flush(); err != nil {
				return err
			}
		}
		if countInChunk == 0 {
			buf.WriteByte('[')
		} else {
			buf.WriteByte(',')
		}
		buf.Write(encoded)
		countInChunk++
	}
	return flush()
}
