package presenter

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Nomadcxx/sysc-notify/internal/state"
	"github.com/Nomadcxx/sysc-notify/protocol"
)

const (
	socketName                 = "presenter.v1.sock"
	RequiredCapability         = "notification-state"
	RequiredLifetimeCapability = "presentation-lifetime"
	handshakeTimeout           = 5 * time.Second
)

type Server struct {
	runtimeDir string
	uid        uint32
	peerUID    atomic.Uint32

	mu         sync.Mutex
	owner      *state.Owner
	listener   *net.UnixListener
	socketPath string
	current    *connection
	preparing  *connection
	nextGen    uint64
	started    bool
	closing    bool

	// conns holds every live handle, not just current/preparing. A connection
	// that is still in its handshake is in neither field, so Close would
	// otherwise wait for a peer that nothing ever closes.
	conns map[*connection]struct{}

	stop      chan struct{}
	done      chan error
	closeOnce sync.Once
	wg        sync.WaitGroup

	// accept replaces AcceptUnix in tests. Production leaves it nil.
	accept func() (*net.UnixConn, error)
}

func NewAt(runtimeDir string) *Server {
	uid := uint32(os.Geteuid())
	s := &Server{runtimeDir: runtimeDir, uid: uid, stop: make(chan struct{}), done: make(chan error, 1), conns: make(map[*connection]struct{})}
	s.peerUID.Store(uid)
	return s
}

func New() *Server { return NewAt(os.Getenv("XDG_RUNTIME_DIR")) }

func (s *Server) Serve(owner *state.Owner) error {
	if s == nil || owner == nil {
		return errors.New("presenter: missing server dependency")
	}
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return errors.New("presenter: server already started")
	}
	s.started = true
	s.owner = owner
	s.mu.Unlock()

	listener, path, err := listenRuntime(s.runtimeDir, s.uid)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.listener = listener
	s.socketPath = path
	s.mu.Unlock()
	s.wg.Add(1)
	go s.acceptLoop()
	return nil
}

func (s *Server) SocketPath() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.socketPath
}

func (s *Server) Done() <-chan error { return s.done }

func (s *Server) Close() error {
	if s == nil {
		return nil
	}
	var result error
	s.closeOnce.Do(func() {
		close(s.stop)
		s.mu.Lock()
		listener, path := s.listener, s.socketPath
		s.closing = true
		conns := make([]*connection, 0, len(s.conns))
		for c := range s.conns {
			conns = append(conns, c)
		}
		s.mu.Unlock()
		if listener != nil {
			result = errors.Join(result, listener.Close())
		}
		// Failing the socket unblocks readHello, the handshake writes, readLoop
		// and writeLoop. fail is idempotent through failOnce.
		for _, c := range conns {
			c.fail()
		}
		s.wg.Wait()
		if path != "" {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				result = errors.Join(result, err)
			}
		}
		close(s.done)
	})
	return result
}

func (s *Server) Publish(event state.Event) bool {
	if event.Snapshot != nil {
		return s.publishSnapshot(event)
	}
	if event.Delta == nil {
		return true
	}
	if event.Sequence == 0 || event.Delta.Validate() != nil {
		return false
	}
	payload, err := marshalEnvelope(string(event.Delta.Kind), 0, event.Sequence, *event.Delta)
	if err != nil {
		return false
	}
	message := outbound{data: payload, sequence: event.Sequence}
	s.mu.Lock()
	preparing, current := s.preparing, s.current
	var prepared, published = true, true
	var resync, plannedResync bool
	var resyncGeneration uint64
	if preparing != nil {
		prepared = preparing.prepare(message)
	}
	if current != nil {
		published, resync = current.enqueueDelta(message)
		if resync {
			resyncGeneration = current.generation
			// Register the resync goroutine while still holding s.mu so it
			// cannot race Server.Close's wg.Wait. A resync requested as the
			// server is shutting down is dropped, not spawned: the owner is
			// about to close and the connection is being failed anyway.
			if !s.closing {
				s.wg.Add(1)
				plannedResync = true
			}
		}
	}
	s.mu.Unlock()
	if plannedResync {
		// Ask the owner off the Publish path: Publish is called by the owner
		// goroutine, and requestResync calls Owner.Do, which would deadlock.
		go func() {
			defer s.wg.Done()
			s.requestResync(resyncGeneration)
		}()
	}
	return prepared && published
}

// publishSnapshot delivers a resync snapshot built by the owner. It is scoped
// to the connection whose generation requested it, and only while that
// connection still needs a rebase.
func (s *Server) publishSnapshot(event state.Event) bool {
	frame, err := marshalSnapshot(*event.Snapshot)
	if err != nil {
		return false
	}
	s.mu.Lock()
	current := s.current
	s.mu.Unlock()
	if current == nil {
		return true
	}
	if event.Generation != 0 && current.generation != event.Generation {
		return true
	}
	return current.enqueueSnapshot(frame, event.Snapshot.Sequence)
}

// requestResync asks the owner for a fresh snapshot for one presenter
// generation. It runs outside the Publish path so the owner goroutine cannot
// block waiting on itself.
func (s *Server) requestResync(generation uint64) {
	s.mu.Lock()
	owner := s.owner
	s.mu.Unlock()
	if owner == nil {
		return
	}
	if _, err := owner.Do(context.Background(), state.Command{Kind: state.PresenterResync, Generation: generation}); err != nil {
		// Without the snapshot the connection would silently drop every delta.
		// Fail it instead so the shell reconnects and rebuilds from a snapshot.
		s.mu.Lock()
		current := s.current
		s.mu.Unlock()
		if current != nil && current.generation == generation {
			current.fail()
		}
	}
}

func (s *Server) acceptLoop() {
	defer s.wg.Done()
	backoff := time.Millisecond
	for {
		conn, err := s.acceptConn()
		if err != nil {
			if s.stopping() {
				return
			}
			// ponytail: transient accepts (EMFILE, ECONNABORTED) must not tear
			// down FDO. Close() always closes stop before the listener, so a
			// stop-less permanent failure retries at the 1s floor.
			log.Printf("presenter: accept: %v", err)
			timer := time.NewTimer(backoff)
			select {
			case <-s.stop:
				timer.Stop()
				return
			case <-timer.C:
			}
			if backoff < time.Second {
				backoff *= 2
			}
			continue
		}
		backoff = time.Millisecond
		s.wg.Add(1)
		go s.handle(conn)
	}
}

func (s *Server) stopping() bool {
	select {
	case <-s.stop:
		return true
	default:
		return false
	}
}

func (s *Server) acceptConn() (*net.UnixConn, error) {
	if s.accept != nil {
		return s.accept()
	}
	return s.listener.AcceptUnix()
}

func (s *Server) handle(socket *net.UnixConn) {
	defer s.wg.Done()
	c := newConnection(socket, 0)
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		_ = socket.Close()
		return
	}
	s.conns[c] = struct{}{}
	s.mu.Unlock()
	writerStarted := false
	defer func() {
		c.fail()
		if writerStarted {
			<-c.writerDone
		}
		s.connectionDone(c)
	}()
	uid, err := peerUID(socket)
	if err != nil || uid != s.peerUID.Load() {
		return
	}
	if err := socket.SetDeadline(time.Now().Add(handshakeTimeout)); err != nil {
		return
	}
	hello, err := readHello(socket)
	if err != nil || !hasCapability(hello.Capabilities, RequiredCapability) ||
		!hasCapability(hello.Capabilities, RequiredLifetimeCapability) {
		return
	}
	if err := socket.SetDeadline(time.Time{}); err != nil {
		return
	}
	c.producer = hasCapability(hello.Capabilities, protocol.CapabilityBatteryProducer)

	s.mu.Lock()
	if s.closing || s.preparing != nil {
		s.mu.Unlock()
		return
	}
	s.nextGen++
	if s.nextGen == 0 {
		s.nextGen++
	}
	c.generation = s.nextGen
	s.preparing = c
	owner := s.owner
	s.mu.Unlock()

	snapshot, err := owner.Snapshot(context.Background())
	if err != nil || snapshot.Validate() != nil {
		return
	}
	serviceHello := protocol.Hello{
		Major: protocol.ProtocolMajor, Minor: protocol.ProtocolMinor, Role: protocol.RolePresenter,
		Capabilities: []string{RequiredCapability, RequiredLifetimeCapability, protocol.CapabilityBatteryProducer, protocol.CapabilityProducerActions, "actions", "history", "inline-reply"},
	}
	helloFrame, err := marshalEnvelope(protocol.KindHello, 0, 0, serviceHello)
	if err != nil {
		return
	}
	snapshotFrame, err := marshalSnapshot(snapshot)
	if err != nil {
		return
	}
	// Commit the handoff before any client-visible byte. Writing the frames
	// first let a peer finish its handshake while s.preparing still named this
	// connection, so the next dial was closed as a concurrent handshake
	// (sysc-1014: "read frame length: EOF" flakes on CI back-to-back connects).
	s.mu.Lock()
	if s.closing || s.preparing != c || !c.activate(snapshot.Sequence) {
		if s.preparing == c {
			s.preparing = nil
		}
		s.mu.Unlock()
		return
	}
	old := s.current
	s.current = c
	s.preparing = nil
	s.mu.Unlock()
	var previous uint64
	if old != nil {
		old.fail()
		previous = old.generation
	}
	// Bind this generation before readLoop. PresenterLost retires the replaced
	// generation, so commands arriving on the old generation afterwards are
	// rejected by the generation gate.
	_, _ = owner.Do(context.Background(), state.Command{
		Kind: state.PresenterLost, Generation: previous, NextGeneration: c.generation,
	})

	if err := socket.SetWriteDeadline(time.Now().Add(handshakeTimeout)); err != nil {
		return
	}
	if err := protocol.WriteFrame(socket, helloFrame); err != nil {
		return
	}
	if err := protocol.WriteFrame(socket, snapshotFrame); err != nil {
		return
	}
	if err := socket.SetWriteDeadline(time.Time{}); err != nil {
		return
	}

	writerStarted = true
	go c.writeLoop()
	c.readLoop(owner)
}

func (s *Server) connectionDone(c *connection) {
	s.mu.Lock()
	delete(s.conns, c)
	wasCurrent := s.current == c
	if wasCurrent {
		s.current = nil
	}
	if s.preparing == c {
		s.preparing = nil
	}
	owner := s.owner
	s.mu.Unlock()
	if wasCurrent && owner != nil {
		_, _ = owner.Do(context.Background(), state.Command{Kind: state.PresenterLost, Generation: c.generation})
	}
}

func listenRuntime(runtimeDir string, uid uint32) (*net.UnixListener, string, error) {
	if runtimeDir == "" {
		return nil, "", errors.New("presenter: XDG_RUNTIME_DIR is empty")
	}
	abs, err := filepath.Abs(runtimeDir)
	if err != nil {
		return nil, "", err
	}
	if err := rejectSymlinkComponents(abs); err != nil {
		return nil, "", err
	}
	if err := validateDirectory(abs, uid, 0o700); err != nil {
		return nil, "", err
	}
	dir := filepath.Join(abs, "sysc-notify")
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, "", fmt.Errorf("presenter: create runtime directory: %w", err)
	}
	if err := validateDirectory(dir, uid, 0o700); err != nil {
		return nil, "", err
	}
	path := filepath.Join(dir, socketName)
	if err := removeStaleSocket(path, uid); err != nil {
		return nil, "", err
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, "", fmt.Errorf("presenter: listen: %w", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = listener.Close()
		_ = os.Remove(path)
		return nil, "", fmt.Errorf("presenter: secure socket: %w", err)
	}
	if err := validateSocket(path, uid); err != nil {
		_ = listener.Close()
		_ = os.Remove(path)
		return nil, "", err
	}
	return listener, path, nil
}

func validateDirectory(path string, uid uint32, mode os.FileMode) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("presenter: inspect directory: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || info.Mode().Perm() != mode || fileUID(info) != uid {
		return fmt.Errorf("presenter: unsafe runtime directory %q (mode %o uid %d, want mode %o uid %d)", path, info.Mode().Perm(), fileUID(info), mode, uid)
	}
	return nil
}

func validateSocket(path string, uid uint32) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSocket == 0 || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o600 || fileUID(info) != uid {
		return fmt.Errorf("presenter: unsafe socket %q", path)
	}
	return nil
}

func removeStaleSocket(path string, uid uint32) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSocket == 0 || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o600 || fileUID(info) != uid {
		return fmt.Errorf("presenter: unsafe existing socket %q", path)
	}
	conn, dialErr := net.DialTimeout("unix", path, 50*time.Millisecond)
	if dialErr == nil {
		_ = conn.Close()
		return fmt.Errorf("presenter: socket already active")
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("presenter: remove stale socket: %w", err)
	}
	return nil
}

func rejectSymlinkComponents(path string) error {
	current := string(filepath.Separator)
	relative := strings.TrimPrefix(filepath.Clean(path), current)
	for _, part := range strings.Split(relative, string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("presenter: symlink path component %q", current)
		}
	}
	return nil
}

func fileUID(info os.FileInfo) uint32 {
	return info.Sys().(*syscall.Stat_t).Uid
}

func peerUID(conn *net.UnixConn) (uint32, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	var credential *unix.Ucred
	var controlErr error
	if err := raw.Control(func(fd uintptr) {
		credential, controlErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if controlErr != nil {
		return 0, controlErr
	}
	return credential.Uid, nil
}

func readHello(conn net.Conn) (protocol.Hello, error) {
	frame, err := protocol.ReadFrame(conn)
	if err != nil {
		return protocol.Hello{}, err
	}
	var envelope protocol.Envelope
	if err := protocol.DecodeStrict(frame, &envelope); err != nil {
		return protocol.Hello{}, err
	}
	if err := envelope.Validate(); err != nil || envelope.Kind != protocol.KindHello {
		return protocol.Hello{}, errors.New("presenter: expected hello")
	}
	var hello protocol.Hello
	if err := protocol.DecodeStrict(envelope.Payload, &hello); err != nil {
		return protocol.Hello{}, err
	}
	if err := hello.Validate(protocol.RolePresenter); err != nil {
		return protocol.Hello{}, err
	}
	return hello, nil
}

func hasCapability(capabilities []string, required string) bool {
	for _, capability := range capabilities {
		if capability == required {
			return true
		}
	}
	return false
}

// marshalSnapshot frames the handshake snapshot within MaxFrameSize. Each
// record may carry a wire image, and together they can outgrow one frame, so
// images are dropped oldest first, active before history, until it fits. The
// records still arrive; the shell shows those without their image.
//
// The frame is marshalled once. Dropping an image used to re-marshal the
// whole snapshot, so a snapshot that only fits without its images cost three
// passes over the payload. The cost of an image follows from its bytes, so
// the images that fit are chosen before the single marshal.
func marshalSnapshot(snapshot protocol.Snapshot) ([]byte, error) {
	return marshalSnapshotWithin(snapshot, int(protocol.MaxFrameSize))
}

// marshalSnapshotWithin frames the handshake snapshot within the given limit.
func marshalSnapshotWithin(snapshot protocol.Snapshot, limit int) ([]byte, error) {
	return marshalSnapshotWithinCost(snapshot, limit, wireImageCost)
}

// marshalSnapshotWithinCost frames the handshake snapshot within the given
// limit, pricing the images with the given cost function. The cost function
// is a parameter so the backstop can be exercised: a model that under-prices
// an image has to still produce a frame inside the limit.
func marshalSnapshotWithinCost(snapshot protocol.Snapshot, limit int, cost func(*protocol.Image) int) ([]byte, error) {
	// The records are copied before the images are removed: the snapshot the
	// caller owns must keep its images.
	bodies := snapshot
	bodies.Active = append([]protocol.Notification(nil), snapshot.Active...)
	bodies.History = append([]protocol.HistoryEntry(nil), snapshot.History...)
	for i := range bodies.Active {
		bodies.Active[i].Image = nil
	}
	for i := range bodies.History {
		bodies.History[i].Image = nil
	}
	base, err := marshalEnvelope(protocol.KindSnapshot, 0, snapshot.Sequence, bodies)
	if err != nil {
		return nil, err
	}
	if len(base) > limit {
		return nil, errors.New("presenter: snapshot exceeds frame size without images")
	}
	images := make([]wireImage, 0, len(snapshot.Active)+len(snapshot.History))
	for i := range snapshot.Active {
		if snapshot.Active[i].Image != nil {
			images = append(images, wireImage{image: snapshot.Active[i].Image, active: i, history: -1})
		}
	}
	for i := range snapshot.History {
		if snapshot.History[i].Image != nil {
			images = append(images, wireImage{image: snapshot.History[i].Image, active: -1, history: i})
		}
	}
	// The newest images are kept: the list is walked from the end and the
	// first image that does not fit ends the run, so the images that are
	// dropped are the oldest ones.
	budget := limit - len(base)
	kept := make([]wireImage, 0, len(images))
	for i := len(images) - 1; i >= 0; i-- {
		price := cost(images[i].image)
		if price > budget {
			break
		}
		budget -= price
		kept = append(kept, images[i])
	}
	// The images were taken from the end of the list, so the kept slice runs
	// newest first. Turning it around puts the oldest first, which is the
	// one the backstop below gives up.
	for i, j := 0, len(kept)-1; i < j; i, j = i+1, j-1 {
		kept[i], kept[j] = kept[j], kept[i]
	}
	for _, image := range kept {
		if image.active >= 0 {
			bodies.Active[image.active].Image = image.image
		} else {
			bodies.History[image.history].Image = image.image
		}
	}
	frame, err := marshalEnvelope(protocol.KindSnapshot, 0, snapshot.Sequence, bodies)
	if err != nil {
		return nil, err
	}
	// The cost model is exact, so the frame fits by construction. The loop
	// is the backstop: a frame that went over anyway gives up its oldest
	// image and is written again, the way the framing behaved before the
	// cost model existed. A handshake that cannot hold the snapshot is a
	// worse outcome than a snapshot without one image.
	for len(frame) > limit && len(kept) > 0 {
		oldest := kept[0]
		kept = kept[1:]
		if oldest.active >= 0 {
			bodies.Active[oldest.active].Image = nil
		} else {
			bodies.History[oldest.history].Image = nil
		}
		if frame, err = marshalEnvelope(protocol.KindSnapshot, 0, snapshot.Sequence, bodies); err != nil {
			return nil, err
		}
	}
	if len(frame) > limit {
		return nil, errors.New("presenter: snapshot exceeds frame size without images")
	}
	return frame, nil
}

// wireImage is one image in a snapshot and the record that carries it.
type wireImage struct {
	image   *protocol.Image
	active  int
	history int
}

// wireImageCost is the number of bytes an image adds to a marshalled frame:
// the base64 payload and the JSON object around it. The object is measured
// from the field names and the escaped media type, so the budget matches the
// frame that is written.
func wireImageCost(image *protocol.Image) int {
	// The object is what the image field adds to its record: the separating
	// comma, the key, and the punctuation of the object itself. The media
	// type, the two dimensions and the payload are counted on top of it.
	// The comma belongs in the constant: the image field sits between other
	// fields, so the frame writes a separator before it, and an estimate
	// that left the separator out was a byte short for every image.
	const objectOverhead = len(`,"image":{"media_type":"","width":,"height":,"data":""}`)
	cost := objectOverhead + escapedJSONLen(image.MediaType)
	cost += len(strconv.FormatUint(uint64(image.Width), 10))
	cost += len(strconv.FormatUint(uint64(image.Height), 10))
	return cost + base64.StdEncoding.EncodedLen(len(image.Data))
}

// escapedJSONLen is the length of s once encoding/json has escaped it. The
// media type is the only free-form string in an image, and one that needs
// escaping would otherwise make the frame larger than the budget.
func escapedJSONLen(s string) int {
	raw, err := json.Marshal(s)
	if err != nil {
		return 6 * len(s)
	}
	return len(raw) - 2
}
