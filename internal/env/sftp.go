package env

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// SFTP v3 protocol constants (draft-ietf-secsh-filexfer-02).
const (
	sftpProtocolVersion = 3
	sftpMaxPacketSize   = 16 << 20
	sftpChunkSize       = 32 * 1024

	sshFXPInit     = 1
	sshFXPVersion  = 2
	sshFXPOpen     = 3
	sshFXPClose    = 4
	sshFXPRead     = 5
	sshFXPWrite    = 6
	sshFXPLstat    = 7
	sshFXPFstat    = 8
	sshFXPSetstat  = 9
	sshFXPOpendir  = 11
	sshFXPReaddir  = 12
	sshFXPRemove   = 13
	sshFXPMkdir    = 14
	sshFXPRmdir    = 15
	sshFXPRealpath = 16
	sshFXPStat     = 17
	sshFXPRename   = 18
	sshFXPReadlink = 19
	sshFXPStatus   = 101
	sshFXPHandle   = 102
	sshFXPData     = 103
	sshFXPName     = 104
	sshFXPAttrs    = 105
	sshFXPExtended = 200

	sshFXFRead  = 0x00000001
	sshFXFWrite = 0x00000002
	sshFXFCreat = 0x00000008
	sshFXFTrunc = 0x00000010
	sshFXFExcl  = 0x00000020

	sshAttrSize        = 0x00000001
	sshAttrUIDGID      = 0x00000002
	sshAttrPermissions = 0x00000004
	sshAttrACModTime   = 0x00000008
	sshAttrExtended    = 0x80000000

	sshFXOK               = 0
	sshFXEOF              = 1
	sshFXNoSuchFile       = 2
	sshFXPermissionDenied = 3
	sshFXFailure          = 4
	sshFXBadMessage       = 5
	sshFXNoConnection     = 6
	sshFXConnectionLost   = 7
	sshFXOpUnsupported    = 8

	sftpExtPosixRename = "posix-rename@openssh.com"
)

type sftpStatusError struct {
	Code uint32
	Msg  string
}

func (e *sftpStatusError) Error() string {
	if e.Msg != "" {
		return fmt.Sprintf("sftp status %d: %s", e.Code, e.Msg)
	}
	return fmt.Sprintf("sftp status %d", e.Code)
}

func (e *sftpStatusError) Unwrap() error {
	switch e.Code {
	case sshFXNoSuchFile:
		return os.ErrNotExist
	case sshFXPermissionDenied:
		return ErrAccessDenied
	case sshFXOpUnsupported:
		return ErrUnsupported
	case sshFXEOF:
		return io.EOF
	default:
		return nil
	}
}

type sftpPacket struct {
	typ  byte
	data []byte
	err  error
}

type sftpAttrs struct {
	Flags uint32
	Size  uint64
	UID   uint32
	GID   uint32
	Mode  uint32 // POSIX st_mode
	ATime uint32
	MTime uint32
}

type sftpNameEntry struct {
	Filename string
	Longname string
	Attrs    sftpAttrs
}

// sftpClient is a lightweight, multiplexed pure-Go SFTP v3 client over an io.ReadWriteCloser.
type sftpClient struct {
	rwc        io.ReadWriteCloser
	writeMu    sync.Mutex
	mu         sync.Mutex
	pending    map[uint32]chan sftpPacket
	closed     bool
	closeErr   error
	nextID     atomic.Uint32
	extensions map[string]string
	done       chan struct{}
	closeOnce  sync.Once
}

func newSFTPClient(ctx context.Context, rwc io.ReadWriteCloser) (*sftpClient, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	c := &sftpClient{
		rwc:        rwc,
		pending:    make(map[uint32]chan sftpPacket),
		extensions: make(map[string]string),
		done:       make(chan struct{}),
	}

	// Send SSH_FXP_INIT (version 3).
	var initBody [4]byte
	binary.BigEndian.PutUint32(initBody[:], sftpProtocolVersion)
	if err := c.writePacket(sshFXPInit, initBody[:]); err != nil {
		_ = rwc.Close()
		return nil, fmt.Errorf("sftp init write: %w", err)
	}

	// Read SSH_FXP_VERSION with context awareness.
	type verResult struct {
		typ  byte
		body []byte
		err  error
	}
	verCh := make(chan verResult, 1)
	go func() {
		typ, body, err := readSFTPPacket(rwc)
		verCh <- verResult{typ: typ, body: body, err: err}
	}()

	select {
	case <-ctx.Done():
		_ = rwc.Close()
		return nil, interruptedErr(ctx)
	case res := <-verCh:
		if res.err != nil {
			_ = rwc.Close()
			if ctx.Err() != nil {
				return nil, interruptedErr(ctx)
			}
			return nil, fmt.Errorf("sftp version read: %w", res.err)
		}
		if res.typ != sshFXPVersion {
			_ = rwc.Close()
			return nil, fmt.Errorf("sftp: expected SSH_FXP_VERSION (2), got %d", res.typ)
		}
		dec := newSFTPDecoder(res.body)
		ver, err := dec.u32()
		if err != nil {
			_ = rwc.Close()
			return nil, fmt.Errorf("sftp version decode: %w", err)
		}
		if ver == 0 {
			_ = rwc.Close()
			return nil, errors.New("sftp: invalid server version 0")
		}
		for dec.remaining() > 0 {
			name, err := dec.str()
			if err != nil {
				break
			}
			val, err := dec.str()
			if err != nil {
				break
			}
			c.extensions[name] = val
		}
	}

	go c.readLoop()
	return c, nil
}

func (c *sftpClient) IsClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func (c *sftpClient) Close() error {
	var err error
	c.closeOnce.Do(func() {
		c.failAll(errors.New("sftp: client closed"))
		err = c.rwc.Close()
	})
	return err
}

func (c *sftpClient) readLoop() {
	defer close(c.done)
	for {
		typ, body, err := readSFTPPacket(c.rwc)
		if err != nil {
			c.failAll(err)
			return
		}
		if len(body) < 4 {
			c.failAll(errors.New("sftp: packet missing request id"))
			return
		}
		reqID := binary.BigEndian.Uint32(body[:4])
		payload := body[4:]

		c.mu.Lock()
		ch := c.pending[reqID]
		delete(c.pending, reqID)
		c.mu.Unlock()
		if ch != nil {
			ch <- sftpPacket{typ: typ, data: payload}
		}
	}
}

func (c *sftpClient) failAll(err error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	c.closeErr = err
	pending := c.pending
	c.pending = nil
	c.mu.Unlock()

	for _, ch := range pending {
		ch <- sftpPacket{err: err}
	}
}

func (c *sftpClient) writePacket(typ byte, body []byte) error {
	pktLen := uint32(1 + len(body))
	var hdr [5]byte
	binary.BigEndian.PutUint32(hdr[:4], pktLen)
	hdr[4] = typ

	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if _, err := c.rwc.Write(hdr[:]); err != nil {
		return err
	}
	if len(body) > 0 {
		if _, err := c.rwc.Write(body); err != nil {
			return err
		}
	}
	return nil
}

func (c *sftpClient) roundTrip(ctx context.Context, typ byte, encodeBody func(*sftpEncoder)) (sftpPacket, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return sftpPacket{}, interruptedErr(ctx)
	}
	id := c.nextID.Add(1)
	ch := make(chan sftpPacket, 1)

	c.mu.Lock()
	if c.closed {
		err := c.closeErr
		c.mu.Unlock()
		return sftpPacket{}, err
	}
	c.pending[id] = ch
	c.mu.Unlock()

	var enc sftpEncoder
	enc.u32(id)
	if encodeBody != nil {
		encodeBody(&enc)
	}

	if err := c.writePacket(typ, enc.bytes()); err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		c.failAll(err)
		return sftpPacket{}, err
	}

	select {
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return sftpPacket{}, interruptedErr(ctx)
	case pkt := <-ch:
		if pkt.err != nil {
			return sftpPacket{}, pkt.err
		}
		return pkt, nil
	}
}

func readSFTPPacket(r io.Reader) (byte, []byte, error) {
	var lenBuf [4]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return 0, nil, err
	}
	length := binary.BigEndian.Uint32(lenBuf[:])
	if length < 1 || length > sftpMaxPacketSize {
		return 0, nil, fmt.Errorf("sftp: invalid packet length %d", length)
	}
	buf := make([]byte, length)
	if _, err := io.ReadFull(r, buf); err != nil {
		return 0, nil, err
	}
	return buf[0], buf[1:], nil
}

func decodeSFTPStatus(data []byte) error {
	dec := newSFTPDecoder(data)
	code, err := dec.u32()
	if err != nil {
		return err
	}
	msg, _ := dec.str()
	if code == sshFXOK {
		return nil
	}
	return &sftpStatusError{Code: code, Msg: msg}
}

func (c *sftpClient) Stat(ctx context.Context, p string) (FileInfo, error) {
	if p == "" {
		return FileInfo{}, fmt.Errorf("%w: empty path", ErrInvalidConfig)
	}
	pkt, err := c.roundTrip(ctx, sshFXPStat, func(e *sftpEncoder) { e.str(p) })
	if err != nil {
		return FileInfo{}, err
	}
	if pkt.typ == sshFXPStatus {
		return FileInfo{}, decodeSFTPStatus(pkt.data)
	}
	if pkt.typ != sshFXPAttrs {
		return FileInfo{}, fmt.Errorf("sftp stat: unexpected packet type %d", pkt.typ)
	}
	attrs, err := decodeSFTPAttrs(newSFTPDecoder(pkt.data))
	if err != nil {
		return FileInfo{}, err
	}
	return sftpAttrsToFileInfo(p, attrs, ""), nil
}

func (c *sftpClient) Lstat(ctx context.Context, p string) (FileInfo, error) {
	if p == "" {
		return FileInfo{}, fmt.Errorf("%w: empty path", ErrInvalidConfig)
	}
	pkt, err := c.roundTrip(ctx, sshFXPLstat, func(e *sftpEncoder) { e.str(p) })
	if err != nil {
		return FileInfo{}, err
	}
	if pkt.typ == sshFXPStatus {
		return FileInfo{}, decodeSFTPStatus(pkt.data)
	}
	if pkt.typ != sshFXPAttrs {
		return FileInfo{}, fmt.Errorf("sftp lstat: unexpected packet type %d", pkt.typ)
	}
	attrs, err := decodeSFTPAttrs(newSFTPDecoder(pkt.data))
	if err != nil {
		return FileInfo{}, err
	}
	info := sftpAttrsToFileInfo(p, attrs, "")
	if info.IsSymlink {
		if target, err := c.Readlink(ctx, p); err == nil {
			info.Target = target
		}
	}
	return info, nil
}

func (c *sftpClient) fstat(ctx context.Context, handle []byte) (sftpAttrs, error) {
	pkt, err := c.roundTrip(ctx, sshFXPFstat, func(e *sftpEncoder) { e.bytesVal(handle) })
	if err != nil {
		return sftpAttrs{}, err
	}
	if pkt.typ == sshFXPStatus {
		return sftpAttrs{}, decodeSFTPStatus(pkt.data)
	}
	if pkt.typ != sshFXPAttrs {
		return sftpAttrs{}, fmt.Errorf("sftp fstat: unexpected packet type %d", pkt.typ)
	}
	return decodeSFTPAttrs(newSFTPDecoder(pkt.data))
}

func (c *sftpClient) Readlink(ctx context.Context, p string) (string, error) {
	if p == "" {
		return "", fmt.Errorf("%w: empty path", ErrInvalidConfig)
	}
	pkt, err := c.roundTrip(ctx, sshFXPReadlink, func(e *sftpEncoder) { e.str(p) })
	if err != nil {
		return "", err
	}
	if pkt.typ == sshFXPStatus {
		return "", decodeSFTPStatus(pkt.data)
	}
	if pkt.typ != sshFXPName {
		return "", fmt.Errorf("sftp readlink: unexpected packet type %d", pkt.typ)
	}
	entries, err := decodeSFTPNames(pkt.data)
	if err != nil || len(entries) == 0 {
		return "", fmt.Errorf("sftp readlink: invalid response")
	}
	return entries[0].Filename, nil
}

func (c *sftpClient) Realpath(ctx context.Context, p string) (string, error) {
	if p == "" {
		return "", fmt.Errorf("%w: empty path", ErrInvalidConfig)
	}
	pkt, err := c.roundTrip(ctx, sshFXPRealpath, func(e *sftpEncoder) { e.str(p) })
	if err != nil {
		return "", err
	}
	if pkt.typ == sshFXPStatus {
		return "", decodeSFTPStatus(pkt.data)
	}
	if pkt.typ != sshFXPName {
		return "", fmt.Errorf("sftp realpath: unexpected packet type %d", pkt.typ)
	}
	entries, err := decodeSFTPNames(pkt.data)
	if err != nil || len(entries) == 0 {
		return "", fmt.Errorf("sftp realpath: invalid response")
	}
	return CleanPath(PathStylePOSIX, entries[0].Filename), nil
}

func (c *sftpClient) ReadDir(ctx context.Context, dir string) ([]DirEntry, error) {
	if dir == "" {
		return nil, fmt.Errorf("%w: empty path", ErrInvalidConfig)
	}
	pkt, err := c.roundTrip(ctx, sshFXPOpendir, func(e *sftpEncoder) { e.str(dir) })
	if err != nil {
		return nil, err
	}
	if pkt.typ == sshFXPStatus {
		return nil, decodeSFTPStatus(pkt.data)
	}
	if pkt.typ != sshFXPHandle {
		return nil, fmt.Errorf("sftp opendir: unexpected packet type %d", pkt.typ)
	}
	handle, err := newSFTPDecoder(pkt.data).bytesVal()
	if err != nil {
		return nil, err
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = c.closeHandle(closeCtx, handle)
	}()

	cleanDir := CleanPath(PathStylePOSIX, dir)
	var out []DirEntry
	for {
		rpkt, err := c.roundTrip(ctx, sshFXPReaddir, func(e *sftpEncoder) { e.bytesVal(handle) })
		if err != nil {
			return nil, err
		}
		if rpkt.typ == sshFXPStatus {
			stErr := decodeSFTPStatus(rpkt.data)
			if errors.Is(stErr, io.EOF) {
				break
			}
			return nil, stErr
		}
		if rpkt.typ != sshFXPName {
			return nil, fmt.Errorf("sftp readdir: unexpected packet type %d", rpkt.typ)
		}
		names, err := decodeSFTPNames(rpkt.data)
		if err != nil {
			return nil, err
		}
		for _, ne := range names {
			if ne.Filename == "" || ne.Filename == "." || ne.Filename == ".." {
				continue
			}
			fullPath := JoinPath(PathStylePOSIX, cleanDir, ne.Filename)
			fi := sftpAttrsToFileInfo(fullPath, ne.Attrs, "")
			out = append(out, DirEntry{
				Name:      ne.Filename,
				Path:      fullPath,
				Size:      fi.Size,
				Mode:      fi.Mode,
				ModTime:   fi.ModTime,
				IsDir:     fi.IsDir,
				IsSymlink: fi.IsSymlink,
				IsRegular: fi.IsRegular,
			})
		}
	}
	return out, nil
}

func (c *sftpClient) openFile(ctx context.Context, p string, flags uint32, perm fs.FileMode) ([]byte, error) {
	pkt, err := c.roundTrip(ctx, sshFXPOpen, func(e *sftpEncoder) {
		e.str(p)
		e.u32(flags)
		if perm != 0 {
			e.u32(sshAttrPermissions)
			e.u32(uint32(perm.Perm()))
		} else {
			e.u32(0)
		}
	})
	if err != nil {
		return nil, err
	}
	if pkt.typ == sshFXPStatus {
		return nil, decodeSFTPStatus(pkt.data)
	}
	if pkt.typ != sshFXPHandle {
		return nil, fmt.Errorf("sftp open: unexpected packet type %d", pkt.typ)
	}
	return newSFTPDecoder(pkt.data).bytesVal()
}

func (c *sftpClient) closeHandle(ctx context.Context, handle []byte) error {
	pkt, err := c.roundTrip(ctx, sshFXPClose, func(e *sftpEncoder) { e.bytesVal(handle) })
	if err != nil {
		return err
	}
	if pkt.typ == sshFXPStatus {
		return decodeSFTPStatus(pkt.data)
	}
	return nil
}

func (c *sftpClient) OpenRead(ctx context.Context, p string) (io.ReadCloser, FileInfo, error) {
	info, err := c.Stat(ctx, p)
	if err != nil {
		return nil, FileInfo{}, err
	}
	if !info.IsRegular {
		return nil, FileInfo{}, fmt.Errorf("%w: %s", ErrNotRegularFile, p)
	}
	handle, err := c.openFile(ctx, p, sshFXFRead, 0)
	if err != nil {
		return nil, FileInfo{}, err
	}
	if attrs, err := c.fstat(ctx, handle); err == nil {
		fi := sftpAttrsToFileInfo(p, attrs, "")
		if !fi.IsRegular {
			_ = c.closeHandle(context.Background(), handle)
			return nil, FileInfo{}, fmt.Errorf("%w: %s", ErrNotRegularFile, p)
		}
		info = fi
	}
	return &sftpFileReader{
		client: c,
		handle: handle,
		ctx:    ctx,
	}, info, nil
}

type sftpFileReader struct {
	client    *sftpClient
	handle    []byte
	ctx       context.Context
	offset    uint64
	buf       []byte
	eof       bool
	closeOnce sync.Once
	closeErr  error
	onClose   func()
}

func (r *sftpFileReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(r.buf) > 0 {
		n := copy(p, r.buf)
		r.buf = r.buf[n:]
		return n, nil
	}
	if r.eof {
		return 0, io.EOF
	}
	reqLen := uint32(len(p))
	if reqLen > sftpChunkSize {
		reqLen = sftpChunkSize
	}
	pkt, err := r.client.roundTrip(r.ctx, sshFXPRead, func(e *sftpEncoder) {
		e.bytesVal(r.handle)
		e.u64(r.offset)
		e.u32(reqLen)
	})
	if err != nil {
		return 0, err
	}
	if pkt.typ == sshFXPStatus {
		stErr := decodeSFTPStatus(pkt.data)
		if errors.Is(stErr, io.EOF) {
			r.eof = true
			return 0, io.EOF
		}
		return 0, stErr
	}
	if pkt.typ != sshFXPData {
		return 0, fmt.Errorf("sftp read: unexpected packet type %d", pkt.typ)
	}
	chunk, err := newSFTPDecoder(pkt.data).bytesVal()
	if err != nil {
		return 0, err
	}
	if len(chunk) == 0 {
		r.eof = true
		return 0, io.EOF
	}
	r.offset += uint64(len(chunk))
	n := copy(p, chunk)
	if n < len(chunk) {
		r.buf = append(r.buf[:0], chunk[n:]...)
	}
	return n, nil
}

func (r *sftpFileReader) Close() error {
	r.closeOnce.Do(func() {
		if r.onClose != nil {
			defer r.onClose()
		}
		closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		r.closeErr = r.client.closeHandle(closeCtx, r.handle)
	})
	return r.closeErr
}

func (c *sftpClient) WriteAtomic(ctx context.Context, p string, r io.Reader, perm fs.FileMode, mode WriteMode) error {
	if p == "" {
		return fmt.Errorf("%w: empty path", ErrInvalidConfig)
	}
	if perm == 0 {
		perm = 0o644
	}
	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	cleanTarget := CleanPath(PathStylePOSIX, p)
	dir := DirPath(PathStylePOSIX, cleanTarget)
	tmpPath := JoinPath(PathStylePOSIX, dir, ".pi-env-tmp-"+hex.EncodeToString(rnd[:]))

	handle, err := c.openFile(ctx, tmpPath, sshFXFWrite|sshFXFCreat|sshFXFTrunc|sshFXFExcl, perm.Perm())
	if err != nil {
		return err
	}
	cleanupTmp := true
	handleOpen := true
	defer func() {
		if handleOpen {
			closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = c.closeHandle(closeCtx, handle)
			cancel()
		}
		if cleanupTmp {
			rmCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = c.Remove(rmCtx, tmpPath)
			cancel()
		}
	}()

	if r != nil {
		buf := make([]byte, sftpChunkSize)
		var offset uint64
		for {
			if err := ctx.Err(); err != nil {
				return interruptedErr(ctx)
			}
			n, readErr := r.Read(buf)
			if n > 0 {
				chunk := buf[:n]
				pkt, err := c.roundTrip(ctx, sshFXPWrite, func(e *sftpEncoder) {
					e.bytesVal(handle)
					e.u64(offset)
					e.bytesVal(chunk)
				})
				if err != nil {
					return err
				}
				if pkt.typ != sshFXPStatus {
					return fmt.Errorf("sftp write: unexpected packet type %d", pkt.typ)
				}
				if err := decodeSFTPStatus(pkt.data); err != nil {
					return err
				}
				offset += uint64(n)
			}
			if errors.Is(readErr, io.EOF) {
				break
			}
			if readErr != nil {
				return readErr
			}
		}
	}

	// Ensure permissions are applied even if server umask modified initial open attrs.
	if err := c.setPerm(ctx, tmpPath, perm.Perm()); err != nil {
		// Best-effort: some minimal servers omit setstat.
		_ = err
	}

	if err := c.closeHandle(ctx, handle); err != nil {
		return err
	}
	handleOpen = false

	if err := c.renameAtomic(ctx, tmpPath, cleanTarget, mode); err != nil {
		return err
	}
	cleanupTmp = false
	return nil
}

func (c *sftpClient) setPerm(ctx context.Context, p string, perm fs.FileMode) error {
	pkt, err := c.roundTrip(ctx, sshFXPSetstat, func(e *sftpEncoder) {
		e.str(p)
		e.u32(sshAttrPermissions)
		e.u32(uint32(perm.Perm()))
	})
	if err != nil {
		return err
	}
	if pkt.typ == sshFXPStatus {
		return decodeSFTPStatus(pkt.data)
	}
	return nil
}

func (c *sftpClient) renameAtomic(ctx context.Context, oldPath, newPath string, mode WriteMode) error {
	if _, ok := c.extensions[sftpExtPosixRename]; ok && mode == WriteReplace {
		pkt, err := c.roundTrip(ctx, sshFXPExtended, func(e *sftpEncoder) {
			e.str(sftpExtPosixRename)
			e.str(oldPath)
			e.str(newPath)
		})
		if err != nil {
			return err
		}
		if pkt.typ == sshFXPStatus {
			return decodeSFTPStatus(pkt.data)
		}
		return nil
	}

	// Standard SFTP v3 rename fails if destination already exists.
	pkt, err := c.roundTrip(ctx, sshFXPRename, func(e *sftpEncoder) {
		e.str(oldPath)
		e.str(newPath)
	})
	if err != nil {
		return err
	}
	if pkt.typ == sshFXPStatus {
		stErr := decodeSFTPStatus(pkt.data)
		if stErr == nil {
			return nil
		}
		if mode == WriteCreate {
			if _, err := c.Lstat(ctx, newPath); err == nil {
				return fs.ErrExist
			}
			return stErr
		}
		var statusErr *sftpStatusError
		if errors.As(stErr, &statusErr) && statusErr.Code == sshFXFailure {
			// Destination may already exist; remove and retry rename.
			if rmErr := c.removeFile(ctx, newPath); rmErr == nil {
				pkt2, err2 := c.roundTrip(ctx, sshFXPRename, func(e *sftpEncoder) {
					e.str(oldPath)
					e.str(newPath)
				})
				if err2 != nil {
					return err2
				}
				if pkt2.typ == sshFXPStatus {
					return decodeSFTPStatus(pkt2.data)
				}
				return nil
			}
		}
		return stErr
	}
	return nil
}

func (c *sftpClient) MkdirAll(ctx context.Context, p string, perm fs.FileMode) error {
	if p == "" {
		return fmt.Errorf("%w: empty path", ErrInvalidConfig)
	}
	if perm == 0 {
		perm = 0o755
	}
	clean := CleanPath(PathStylePOSIX, p)
	if info, err := c.Stat(ctx, clean); err == nil {
		if info.IsDir {
			return nil
		}
		return fmt.Errorf("mkdir %q: file exists and is not a directory", clean)
	}
	// Walk upward to find existing ancestor, then create downward.
	var missing []string
	cur := clean
	for {
		missing = append(missing, cur)
		parent := DirPath(PathStylePOSIX, cur)
		if parent == cur || parent == "." || parent == "" {
			break
		}
		if info, err := c.Stat(ctx, parent); err == nil {
			if !info.IsDir {
				return fmt.Errorf("mkdir %q: parent %q is not a directory", clean, parent)
			}
			break
		}
		cur = parent
	}
	for i := len(missing) - 1; i >= 0; i-- {
		dir := missing[i]
		pkt, err := c.roundTrip(ctx, sshFXPMkdir, func(e *sftpEncoder) {
			e.str(dir)
			e.u32(sshAttrPermissions)
			e.u32(uint32(perm.Perm()))
		})
		if err != nil {
			return err
		}
		if pkt.typ == sshFXPStatus {
			if stErr := decodeSFTPStatus(pkt.data); stErr != nil {
				if info, statErr := c.Stat(ctx, dir); statErr == nil && info.IsDir {
					continue
				}
				return stErr
			}
		}
	}
	return nil
}

func (c *sftpClient) removeFile(ctx context.Context, p string) error {
	pkt, err := c.roundTrip(ctx, sshFXPRemove, func(e *sftpEncoder) { e.str(p) })
	if err != nil {
		return err
	}
	if pkt.typ == sshFXPStatus {
		return decodeSFTPStatus(pkt.data)
	}
	return nil
}

func (c *sftpClient) removeDir(ctx context.Context, p string) error {
	pkt, err := c.roundTrip(ctx, sshFXPRmdir, func(e *sftpEncoder) { e.str(p) })
	if err != nil {
		return err
	}
	if pkt.typ == sshFXPStatus {
		return decodeSFTPStatus(pkt.data)
	}
	return nil
}

func (c *sftpClient) Remove(ctx context.Context, p string) error {
	if p == "" {
		return fmt.Errorf("%w: empty path", ErrInvalidConfig)
	}
	info, err := c.Lstat(ctx, p)
	if err != nil {
		return err
	}
	if info.IsDir && !info.IsSymlink {
		return c.removeDir(ctx, p)
	}
	return c.removeFile(ctx, p)
}

func (c *sftpClient) RemoveAll(ctx context.Context, p string) error {
	if p == "" {
		return fmt.Errorf("%w: empty path", ErrInvalidConfig)
	}
	info, err := c.Lstat(ctx, p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if !info.IsDir || info.IsSymlink {
		err = c.removeFile(ctx, p)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	entries, err := c.ReadDir(ctx, p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, entry := range entries {
		if err := c.RemoveAll(ctx, entry.Path); err != nil {
			return err
		}
	}
	err = c.removeDir(ctx, p)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func decodeSFTPAttrs(dec *sftpDecoder) (sftpAttrs, error) {
	var a sftpAttrs
	flags, err := dec.u32()
	if err != nil {
		return a, err
	}
	a.Flags = flags
	if flags&sshAttrSize != 0 {
		if a.Size, err = dec.u64(); err != nil {
			return a, err
		}
	}
	if flags&sshAttrUIDGID != 0 {
		if a.UID, err = dec.u32(); err != nil {
			return a, err
		}
		if a.GID, err = dec.u32(); err != nil {
			return a, err
		}
	}
	if flags&sshAttrPermissions != 0 {
		if a.Mode, err = dec.u32(); err != nil {
			return a, err
		}
	}
	if flags&sshAttrACModTime != 0 {
		if a.ATime, err = dec.u32(); err != nil {
			return a, err
		}
		if a.MTime, err = dec.u32(); err != nil {
			return a, err
		}
	}
	if flags&sshAttrExtended != 0 {
		count, err := dec.u32()
		if err != nil {
			return a, err
		}
		for i := uint32(0); i < count; i++ {
			if _, err := dec.str(); err != nil {
				return a, err
			}
			if _, err := dec.str(); err != nil {
				return a, err
			}
		}
	}
	return a, nil
}

func decodeSFTPNames(data []byte) ([]sftpNameEntry, error) {
	dec := newSFTPDecoder(data)
	count, err := dec.u32()
	if err != nil {
		return nil, err
	}
	maxEntries := dec.remaining() / 12
	prealloc := int(count)
	if prealloc < 0 || prealloc > maxEntries {
		prealloc = maxEntries
	}
	entries := make([]sftpNameEntry, 0, prealloc)
	for i := uint32(0); i < count; i++ {
		name, err := dec.str()
		if err != nil {
			return nil, err
		}
		longname, err := dec.str()
		if err != nil {
			return nil, err
		}
		attrs, err := decodeSFTPAttrs(dec)
		if err != nil {
			return nil, err
		}
		entries = append(entries, sftpNameEntry{
			Filename: name,
			Longname: longname,
			Attrs:    attrs,
		})
	}
	return entries, nil
}

func sftpAttrsToFileInfo(p string, attrs sftpAttrs, linkTarget string) FileInfo {
	mode := posixModeToFSMode(attrs.Mode)
	info := FileInfo{
		Name:      BasePath(PathStylePOSIX, p),
		Path:      CleanPath(PathStylePOSIX, p),
		Size:      int64(attrs.Size),
		Mode:      mode,
		IsDir:     mode.IsDir(),
		IsSymlink: mode&fs.ModeSymlink != 0,
		IsRegular: mode.IsRegular(),
		Target:    linkTarget,
	}
	if attrs.Flags&sshAttrACModTime != 0 {
		info.ModTime = time.Unix(int64(attrs.MTime), 0)
	}
	return info
}

func posixModeToFSMode(posix uint32) fs.FileMode {
	fm := fs.FileMode(posix & 0o777)
	if posix&0o4000 != 0 {
		fm |= fs.ModeSetuid
	}
	if posix&0o2000 != 0 {
		fm |= fs.ModeSetgid
	}
	if posix&0o1000 != 0 {
		fm |= fs.ModeSticky
	}
	switch posix & 0o170000 {
	case 0o040000:
		fm |= fs.ModeDir
	case 0o120000:
		fm |= fs.ModeSymlink
	case 0o010000:
		fm |= fs.ModeNamedPipe
	case 0o020000:
		fm |= fs.ModeDevice | fs.ModeCharDevice
	case 0o060000:
		fm |= fs.ModeDevice
	case 0o140000:
		fm |= fs.ModeSocket
	case 0o100000:
		// regular file: zero type bits in fs.FileMode
	case 0:
		// If server omitted file type bits entirely, leave regular.
	default:
		fm |= fs.ModeIrregular
	}
	return fm
}

type sftpEncoder struct {
	buf bytes.Buffer
}

func (e *sftpEncoder) u32(v uint32) {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], v)
	e.buf.Write(b[:])
}

func (e *sftpEncoder) u64(v uint64) {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], v)
	e.buf.Write(b[:])
}

func (e *sftpEncoder) str(s string) {
	e.u32(uint32(len(s)))
	e.buf.WriteString(s)
}

func (e *sftpEncoder) bytesVal(b []byte) {
	e.u32(uint32(len(b)))
	e.buf.Write(b)
}

func (e *sftpEncoder) bytes() []byte {
	return e.buf.Bytes()
}

type sftpDecoder struct {
	data []byte
	pos  int
}

func newSFTPDecoder(data []byte) *sftpDecoder {
	return &sftpDecoder{data: data}
}

func (d *sftpDecoder) remaining() int {
	return len(d.data) - d.pos
}

func (d *sftpDecoder) u32() (uint32, error) {
	if d.pos+4 > len(d.data) {
		return 0, io.ErrUnexpectedEOF
	}
	v := binary.BigEndian.Uint32(d.data[d.pos : d.pos+4])
	d.pos += 4
	return v, nil
}

func (d *sftpDecoder) u64() (uint64, error) {
	if d.pos+8 > len(d.data) {
		return 0, io.ErrUnexpectedEOF
	}
	v := binary.BigEndian.Uint64(d.data[d.pos : d.pos+8])
	d.pos += 8
	return v, nil
}

func (d *sftpDecoder) bytesVal() ([]byte, error) {
	n, err := d.u32()
	if err != nil {
		return nil, err
	}
	if int(n) < 0 || d.pos+int(n) > len(d.data) {
		return nil, io.ErrUnexpectedEOF
	}
	out := make([]byte, n)
	copy(out, d.data[d.pos:d.pos+int(n)])
	d.pos += int(n)
	return out, nil
}

func (d *sftpDecoder) str() (string, error) {
	b, err := d.bytesVal()
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func isSFTPProtocolError(err error) bool {
	var st *sftpStatusError
	return errors.As(err, &st) ||
		errors.Is(err, ErrNotRegularFile) ||
		errors.Is(err, ErrInvalidConfig) ||
		errors.Is(err, ErrInterrupted) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded)
}

func isSubsystemRejected(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "request failed") || strings.Contains(lower, "subsystem")
}
