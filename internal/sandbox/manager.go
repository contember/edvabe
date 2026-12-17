package sandbox

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/contember/edvabe/internal/agent"
	"github.com/contember/edvabe/internal/runtime"
)

// Sentinel errors so handlers can discriminate without string matching.
var (
	// ErrNotFound is returned when a lookup targets a sandbox ID the
	// Manager has no record of.
	ErrNotFound = errors.New("sandbox: not found")
	// ErrExpired is returned when a sandbox is still in the map but its
	// ExpiresAt has lapsed — the next EnforceTimeouts pass will reap it.
	ErrExpired = errors.New("sandbox: expired")
)

// Clock is a tiny injection point so tests can drive EnforceTimeouts
// deterministically without wall-clock sleeping. Production uses
// realClock which defers to time.Now.
type Clock interface {
	Now() time.Time
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

const (
	// DefaultImage is the image tag used when CreateOptions.TemplateID
	// is empty. Phase 1 resolves every templateID to this.
	DefaultImage = "edvabe/base:latest"
	// DefaultDomain is the host:port edvabe reports back in the
	// Sandbox.domain field so SDKs route data-plane calls back to us.
	DefaultDomain = "localhost:3000"
	// DefaultTimeout is applied when CreateOptions.Timeout <= 0.
	DefaultTimeout = 5 * time.Minute
	// WatchdogInterval is the ticker cadence of Run's EnforceTimeouts
	// loop. Chosen to be much smaller than the smallest realistic
	// timeout while still being cheap.
	WatchdogInterval = 1 * time.Second
	// DefaultFreezeDuration caps how long a paused sandbox stays in
	// `docker pause` (holding RAM) before being demoted to `docker
	// stop` to free host memory. A day covers the "pause overnight,
	// resume next morning" case without letting forgotten sandboxes
	// hog RAM forever.
	DefaultFreezeDuration = 24 * time.Hour
	// DefaultMaxFrozen caps how many sandboxes can hold RAM via docker
	// pause at once. Further pauses demote the oldest frozen sandbox
	// first (LRU by PausedAt). Zero disables the cap.
	DefaultMaxFrozen = 10
	// DefaultStoppedGCAfter is how long a stopped (demoted) sandbox
	// lingers before the reaper destroys it to reclaim disk. A month
	// is generous; users who pause work for longer than that can
	// snapshot explicitly.
	DefaultStoppedGCAfter = 30 * 24 * time.Hour
	// defaultUser and defaultWorkdir match the E2B SDK expectations —
	// see docs/05-architecture.md and the task 6 /init smoke test.
	defaultUser    = "user"
	defaultWorkdir = "/home/user"
)

// TemplateResolver maps a client-facing template identifier (alias or
// UUID) onto a concrete image tag plus the template's startCmd /
// readyCmd. The sandbox manager consults it at Create time — in
// Phase 1 this returns the base image unconditionally; Phase 3
// supplies an adapter backed by the template store so user templates
// resolve transparently. Returning ErrTemplateNotFound falls back to
// the base image for backward compatibility with Phase 1 callers.
type TemplateResolver interface {
	Resolve(idOrAlias string) (TemplateResolution, error)
}

// TemplateResolution is the resolver's output.
type TemplateResolution struct {
	ImageTag string
	StartCmd string
	ReadyCmd string
	// CPUCount caps the sandbox to this many CPU cores via cgroup
	// quota. Zero means unlimited (Docker default) — matching the
	// pre-resource-limits behaviour.
	CPUCount int
	// MemoryMB caps the sandbox's RSS. Zero means unlimited.
	MemoryMB int
}

// ErrTemplateNotFound signals the resolver has no record of the given
// template. The manager treats this as "use the base image" so
// Phase 1 sandbox IDs like "base" and empty strings keep working.
var ErrTemplateNotFound = errors.New("sandbox: template not found")

// Manager holds the in-memory sandbox registry and drives create /
// destroy / timeout enforcement. It owns no HTTP machinery — callers in
// internal/api consume it through its exported methods.
type Manager struct {
	rt        runtime.Runtime
	ap        agent.AgentProvider
	clock     Clock
	baseImage string
	domain    string
	resolver  TemplateResolver

	freezeDuration time.Duration
	maxFrozen      int
	stoppedGCAfter time.Duration

	mu        sync.RWMutex
	sandboxes map[string]*Sandbox
}

// PausePolicy reports the configured limits used by the reaper. Exposed
// so the dashboard / doctor can surface the effective policy.
type PausePolicy struct {
	FreezeDuration time.Duration
	MaxFrozen      int
	StoppedGCAfter time.Duration
}

// PausePolicy returns the limits the reaper enforces.
func (m *Manager) PausePolicy() PausePolicy {
	return PausePolicy{
		FreezeDuration: m.freezeDuration,
		MaxFrozen:      m.maxFrozen,
		StoppedGCAfter: m.stoppedGCAfter,
	}
}

// Options configures NewManager.
type Options struct {
	Runtime   runtime.Runtime
	Agent     agent.AgentProvider
	Clock     Clock
	BaseImage string
	Domain    string
	// Resolver maps templateID → (image, startCmd, readyCmd). Optional:
	// when nil, every create resolves to BaseImage (Phase 1 behaviour).
	Resolver TemplateResolver
	// FreezeDuration is how long Pause keeps a sandbox in `docker pause`
	// before the reaper demotes it to `docker stop`. Zero defaults to
	// DefaultFreezeDuration. Negative disables demotion entirely.
	FreezeDuration time.Duration
	// MaxFrozen caps how many sandboxes hold RAM in docker-pause state
	// at once. Zero defaults to DefaultMaxFrozen; negative disables the
	// cap.
	MaxFrozen int
	// StoppedGCAfter is how long a demoted (stopped) sandbox lingers
	// before the reaper destroys it. Zero defaults to
	// DefaultStoppedGCAfter. Negative disables GC.
	StoppedGCAfter time.Duration
}

// NewManager constructs a Manager. Runtime and Agent are required.
func NewManager(opts Options) (*Manager, error) {
	if opts.Runtime == nil {
		return nil, fmt.Errorf("sandbox: NewManager: Runtime is required")
	}
	if opts.Agent == nil {
		return nil, fmt.Errorf("sandbox: NewManager: Agent is required")
	}
	if opts.Clock == nil {
		opts.Clock = realClock{}
	}
	if opts.BaseImage == "" {
		opts.BaseImage = DefaultImage
	}
	if opts.Domain == "" {
		opts.Domain = DefaultDomain
	}
	if opts.FreezeDuration == 0 {
		opts.FreezeDuration = DefaultFreezeDuration
	}
	if opts.MaxFrozen == 0 {
		opts.MaxFrozen = DefaultMaxFrozen
	}
	if opts.StoppedGCAfter == 0 {
		opts.StoppedGCAfter = DefaultStoppedGCAfter
	}
	return &Manager{
		rt:             opts.Runtime,
		ap:             opts.Agent,
		clock:          opts.Clock,
		baseImage:      opts.BaseImage,
		domain:         opts.Domain,
		resolver:       opts.Resolver,
		freezeDuration: opts.FreezeDuration,
		maxFrozen:      opts.MaxFrozen,
		stoppedGCAfter: opts.StoppedGCAfter,
		sandboxes:      make(map[string]*Sandbox),
	}, nil
}

// Domain is the host:port edvabe reports in Sandbox responses.
func (m *Manager) Domain() string { return m.domain }

// Rehydrate repopulates the sandbox registry from containers already on
// the runtime. Called once on startup so paused / running sandboxes
// survive edvabe restarts. Sandbox-level metadata (template id, tokens,
// on-timeout) is recovered from Docker labels stamped at Create time;
// Mutable fields that aren't persisted (ExpiresAt, PausedAt) get
// defaults: ExpiresAt = now + defaultTimeout for running sandboxes
// (SDK typically re-extends via SetTimeout anyway), PausedAt = now for
// paused sandboxes (the reaper will then hold them for FreezeDuration
// before demoting, which is conservative but safe).
//
// Per-container failures are logged and skipped — one orphan must not
// prevent edvabe from starting. Containers labeled edvabe.managed=true
// but missing the sandbox-id label are left alone; the operator can
// reap them by hand.
func (m *Manager) Rehydrate(ctx context.Context, defaultTimeout time.Duration) (int, error) {
	if defaultTimeout <= 0 {
		defaultTimeout = DefaultTimeout
	}
	managed, err := m.rt.ListManaged(ctx)
	if err != nil {
		return 0, fmt.Errorf("sandbox: rehydrate: list managed: %w", err)
	}

	now := m.clock.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, mc := range managed {
		// Skip sandboxes already live in the registry — a later
		// Rehydrate call (or a second one on a warmed Manager) must
		// not clobber in-memory mutable state with stale labels.
		if _, exists := m.sandboxes[mc.SandboxID]; exists {
			continue
		}
		s := sandboxFromManaged(mc)
		if s.State == StatePaused {
			s.PausedAt = now
			// Give paused sandboxes a nominal ExpiresAt in the past so
			// the running-TTL reaper ignores them (only the pause-cycle
			// reaper applies). Connect now skips ExpiresAt for paused
			// sandboxes (see manager.Connect).
			s.ExpiresAt = mc.CreatedAt
		} else {
			s.ExpiresAt = now.Add(defaultTimeout)
		}
		if s.OnTimeout == "" {
			s.OnTimeout = OnTimeoutKill
		}
		m.sandboxes[mc.SandboxID] = s
		n++
	}
	return n, nil
}

// CreateOptions is the subset of the NewSandbox request body the Manager
// cares about. The control-plane handler translates HTTP JSON into this.
type CreateOptions struct {
	TemplateID string
	Alias      string
	Metadata   map[string]string
	EnvVars    map[string]string
	Timeout    time.Duration
	// OnTimeout controls what EnforceTimeouts does when this sandbox
	// expires. Empty string defaults to OnTimeoutKill (Phase 1 behaviour).
	OnTimeout OnTimeoutMode
	// CPUCount / MemoryMB override the template's resource limits for
	// this one sandbox. Zero leaves the template value in place; to
	// explicitly request unlimited on a capped template, pass a
	// negative number.
	CPUCount int
	MemoryMB int
}

// Create mints a fresh sandbox, starts its container via the runtime,
// pings and initializes the in-sandbox agent, and registers the result.
// On any mid-flight failure the container is force-removed so nothing
// leaks to the runtime.
func (m *Manager) Create(ctx context.Context, opts CreateOptions) (*Sandbox, error) {
	if opts.Timeout <= 0 {
		opts.Timeout = DefaultTimeout
	}
	if opts.OnTimeout == "" {
		opts.OnTimeout = OnTimeoutKill
	}
	templateID := opts.TemplateID
	if templateID == "" {
		templateID = "base"
	}

	resolution := m.resolveTemplate(templateID)

	// Resource limits: per-sandbox override wins over the template's
	// default. A negative override is the "unlimited" escape hatch.
	cpuCount := resolution.CPUCount
	if opts.CPUCount > 0 {
		cpuCount = opts.CPUCount
	} else if opts.CPUCount < 0 {
		cpuCount = 0
	}
	memoryMB := resolution.MemoryMB
	if opts.MemoryMB > 0 {
		memoryMB = opts.MemoryMB
	} else if opts.MemoryMB < 0 {
		memoryMB = 0
	}

	id := NewSandboxID()
	envdToken := NewEnvdToken()
	trafficToken := NewTrafficToken()

	labels := buildSandboxLabels(&Sandbox{
		TemplateID:   templateID,
		Alias:        opts.Alias,
		EnvdToken:    envdToken,
		TrafficToken: trafficToken,
		OnTimeout:    opts.OnTimeout,
	})

	handle, err := m.rt.Create(ctx, runtime.CreateRequest{
		SandboxID:  id,
		Image:      resolution.ImageTag,
		EnvVars:    opts.EnvVars,
		Metadata:   opts.Metadata,
		Timeout:    opts.Timeout,
		AgentPort:  m.ap.Port(),
		AgentToken: envdToken,
		StartCmd:   resolution.StartCmd,
		ReadyCmd:   resolution.ReadyCmd,
		CPUCount:   cpuCount,
		MemoryMB:   memoryMB,
		Labels:     labels,
	})
	if err != nil {
		return nil, fmt.Errorf("sandbox: create %q: runtime: %w", id, err)
	}

	endpoint := fmt.Sprintf("http://%s:%d", handle.AgentHost, handle.AgentPort)
	if err := m.ap.Ping(ctx, endpoint); err != nil {
		_ = m.rt.Destroy(ctx, id)
		return nil, fmt.Errorf("sandbox: create %q: agent ping: %w", id, err)
	}
	if err := m.ap.InitAgent(ctx, endpoint, agent.InitConfig{
		AccessToken:    envdToken,
		EnvVars:        opts.EnvVars,
		DefaultUser:    defaultUser,
		DefaultWorkdir: defaultWorkdir,
	}); err != nil {
		_ = m.rt.Destroy(ctx, id)
		return nil, fmt.Errorf("sandbox: create %q: agent init: %w", id, err)
	}

	// readyCmd is a template-defined command that must exit 0 before
	// the sandbox is considered fully booted. The fast path (no
	// readyCmd) returns immediately — WaitReady short-circuits on the
	// empty string and never touches envd.
	if resolution.ReadyCmd != "" {
		readyCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
		err := m.ap.WaitReady(readyCtx, endpoint, resolution.ReadyCmd, envdToken)
		cancel()
		if err != nil {
			_ = m.rt.Destroy(ctx, id)
			return nil, fmt.Errorf("sandbox: create %q: ready probe: %w", id, err)
		}
	}

	now := m.clock.Now()
	s := &Sandbox{
		ID:           id,
		TemplateID:   templateID,
		Alias:        opts.Alias,
		ContainerID:  handle.ContainerID,
		AgentHost:    handle.AgentHost,
		AgentPort:    handle.AgentPort,
		EnvdToken:    envdToken,
		TrafficToken: trafficToken,
		State:        StateRunning,
		OnTimeout:    opts.OnTimeout,
		Metadata:     cloneMap(opts.Metadata),
		EnvVars:      cloneMap(opts.EnvVars),
		CreatedAt:    now,
		ExpiresAt:    now.Add(opts.Timeout),
		CPUCount:     cpuCount,
		MemoryMB:     memoryMB,
	}

	m.mu.Lock()
	m.sandboxes[id] = s
	m.mu.Unlock()

	return s, nil
}

// resolveTemplate consults the injected resolver (if any) and falls
// back to the base image whenever the resolver has no record of the
// given ID. This keeps Phase 1 callers (`templateID: "base"`) working
// even while Phase 3 lets new callers hand in arbitrary user-template
// aliases.
func (m *Manager) resolveTemplate(templateID string) TemplateResolution {
	if m.resolver != nil {
		if r, err := m.resolver.Resolve(templateID); err == nil {
			if r.ImageTag == "" {
				r.ImageTag = m.baseImage
			}
			return r
		}
	}
	return TemplateResolution{ImageTag: m.baseImage}
}

// Get returns the sandbox by ID or ErrNotFound.
func (m *Manager) Get(id string) (*Sandbox, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	s, ok := m.sandboxes[id]
	if !ok {
		return nil, ErrNotFound
	}
	return s, nil
}

// Refresh returns the sandbox like Get, after recording its container's
// live state (see syncContainerState).
func (m *Manager) Refresh(ctx context.Context, id string) (*Sandbox, error) {
	s, err := m.Get(id)
	if err != nil {
		return nil, err
	}
	if err := m.syncContainerState(ctx, s); err != nil {
		return nil, fmt.Errorf("sandbox: refresh %q: %w", id, err)
	}
	return s, nil
}

// List returns a snapshot slice of all registered sandboxes. Order is
// unspecified — callers that need stable ordering should sort.
func (m *Manager) List() []*Sandbox {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*Sandbox, 0, len(m.sandboxes))
	for _, s := range m.sandboxes {
		out = append(out, s)
	}
	return out
}

// Destroy removes the sandbox from the registry and stops its container.
// Registry is the source of truth: if runtime.Destroy fails after the
// sandbox is removed from the map, the error propagates but the
// Manager's state is still coherent. Stray containers can be reaped
// later via the edvabe.sandbox.id label.
func (m *Manager) Destroy(ctx context.Context, id string) error {
	m.mu.Lock()
	_, ok := m.sandboxes[id]
	if !ok {
		m.mu.Unlock()
		return ErrNotFound
	}
	delete(m.sandboxes, id)
	m.mu.Unlock()

	if err := m.rt.Destroy(ctx, id); err != nil {
		return fmt.Errorf("sandbox: destroy %q: %w", id, err)
	}
	return nil
}

// SetTimeout resets the sandbox TTL from the current clock. Returns
// ErrNotFound if the sandbox is unknown or ErrExpired if a *running*
// sandbox's TTL already lapsed. Paused sandboxes are exempt — same
// reasoning as Manager.Connect: they live on the pause-cycle reaper
// (FreezeDuration → demote, StoppedGCAfter → destroy), not the
// running-TTL. Extending a paused sandbox's timeout is normal SDK
// flow (e.g. `sandbox.setTimeout(...)` ahead of `connect()`).
func (m *Manager) SetTimeout(id string, timeout time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sandboxes[id]
	if !ok {
		return ErrNotFound
	}
	now := m.clock.Now()
	if s.State != StatePaused && !s.ExpiresAt.After(now) {
		return ErrExpired
	}
	s.ExpiresAt = now.Add(timeout)
	return nil
}

// Connect renews the TTL on a live sandbox and returns the current
// snapshot. A paused sandbox is resumed through the runtime: frozen
// sandboxes get `docker unpause` (instant), stopped ones get `docker
// start` followed by a fresh agent Ping + InitAgent so envd has the
// access token again. The container's live state decides the path, so a
// container stopped or paused outside edvabe is resumed the same way.
// resumed reports whether the sandbox was paused, which the API answers
// with 201 instead of 200.
func (m *Manager) Connect(ctx context.Context, id string, timeout time.Duration) (s *Sandbox, resumed bool, err error) {
	// The SDKs may omit the timeout (Python 2.64 sends `{}`); the API default is 300 s.
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	if err := m.syncContainerStateByID(ctx, id); err != nil {
		return nil, false, fmt.Errorf("sandbox: connect %q: %w", id, err)
	}
	m.mu.Lock()
	s, ok := m.sandboxes[id]
	if !ok {
		m.mu.Unlock()
		return nil, false, ErrNotFound
	}
	now := m.clock.Now()
	// ExpiresAt tracks the running-sandbox TTL. Paused sandboxes have
	// their own lifecycle (FreezeDuration → demote, StoppedGCAfter →
	// destroy), so the expiry check shouldn't block resuming them —
	// otherwise any pause that outlives the original TTL is un-resumable.
	if s.State != StatePaused && !s.ExpiresAt.After(now) {
		m.mu.Unlock()
		return nil, false, ErrExpired
	}
	priorState := s.State
	priorMode := s.PauseMode
	// Like E2B, connect only extends a running sandbox's TTL, never shortens it.
	if expires := now.Add(timeout); priorState == StatePaused || expires.After(s.ExpiresAt) {
		s.ExpiresAt = expires
	}
	m.mu.Unlock()

	if priorState != StatePaused {
		return s, false, nil
	}

	switch priorMode {
	case PauseStopped:
		if err := m.resumeStopped(ctx, s); err != nil {
			return nil, false, fmt.Errorf("sandbox: connect %q: resume stopped: %w", id, err)
		}
	default:
		if err := m.rt.Unpause(ctx, id); err != nil {
			return nil, false, fmt.Errorf("sandbox: connect %q: unpause: %w", id, err)
		}
	}

	m.mu.Lock()
	s.setState(StateRunning, "", time.Time{})
	m.mu.Unlock()
	return s, true, nil
}

// syncContainerState records the container's live state in the registry,
// so one stopped, paused or unpaused outside edvabe (docker stop, a crash)
// takes the matching resume path. A removed container drops the sandbox.
func (m *Manager) syncContainerState(ctx context.Context, s *Sandbox) error {
	m.mu.RLock()
	gen := s.stateGen
	m.mu.RUnlock()
	state, err := m.rt.State(ctx, s.ID)
	if errors.Is(err, runtime.ErrContainerNotFound) {
		m.mu.Lock()
		if m.sandboxes[s.ID] == s {
			delete(m.sandboxes, s.ID)
		}
		m.mu.Unlock()
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("container state: %w", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if s.stateGen != gen {
		// Another call changed the state while Docker was read; the reading is stale.
		return nil
	}
	now := m.clock.Now()
	switch state {
	case runtime.ContainerStateStopped:
		if s.State != StatePaused {
			s.setState(StatePaused, PauseStopped, now)
		} else if s.PauseMode != PauseStopped {
			s.setState(StatePaused, PauseStopped, s.PausedAt)
		}
	case runtime.ContainerStatePaused:
		if s.State != StatePaused {
			s.setState(StatePaused, PauseFrozen, now)
		}
	case runtime.ContainerStateRunning:
		// A stopped sandbox keeps its mode: envd was restarted and needs /init.
		if s.State == StatePaused && s.PauseMode == PauseFrozen {
			s.setState(StateRunning, "", time.Time{})
			if !s.ExpiresAt.After(now) {
				s.ExpiresAt = now.Add(DefaultTimeout)
			}
		}
	}
	return nil
}

func (m *Manager) syncContainerStateByID(ctx context.Context, id string) error {
	s, err := m.Get(id)
	if err != nil {
		return err
	}
	return m.syncContainerState(ctx, s)
}

// resumeStopped boots a demoted sandbox: `docker start`, re-resolve the
// agent endpoint (bridge IP may have changed), then Ping + InitAgent so
// envd has the access token and env vars it had at Create time.
func (m *Manager) resumeStopped(ctx context.Context, s *Sandbox) error {
	if err := m.rt.Start(ctx, s.ID); err != nil {
		return fmt.Errorf("runtime start: %w", err)
	}
	host, port, err := m.rt.AgentEndpoint(s.ID)
	if err != nil {
		return fmt.Errorf("agent endpoint: %w", err)
	}
	endpoint := fmt.Sprintf("http://%s:%d", host, port)
	if err := m.ap.Ping(ctx, endpoint); err != nil {
		return fmt.Errorf("agent ping: %w", err)
	}
	if err := m.ap.InitAgent(ctx, endpoint, agent.InitConfig{
		AccessToken:    s.EnvdToken,
		EnvVars:        s.EnvVars,
		DefaultUser:    defaultUser,
		DefaultWorkdir: defaultWorkdir,
	}); err != nil {
		return fmt.Errorf("agent init: %w", err)
	}
	m.mu.Lock()
	s.AgentHost = host
	s.AgentPort = port
	m.mu.Unlock()
	return nil
}

// Pause freezes the container via runtime.Pause and flips the
// sandbox's State to paused with PauseMode=frozen. The sandbox stays
// in the registry — Connect unpauses it. Long-paused sandboxes are
// demoted to PauseStopped by the reaper; see EnforceTimeouts.
func (m *Manager) Pause(ctx context.Context, id string) error {
	if err := m.syncContainerStateByID(ctx, id); err != nil {
		return fmt.Errorf("sandbox: pause %q: %w", id, err)
	}
	m.mu.Lock()
	s, ok := m.sandboxes[id]
	if !ok {
		m.mu.Unlock()
		return ErrNotFound
	}
	if s.State == StatePaused {
		m.mu.Unlock()
		return nil
	}
	m.mu.Unlock()

	if err := m.rt.Pause(ctx, id); err != nil {
		return fmt.Errorf("sandbox: pause %q: %w", id, err)
	}
	m.mu.Lock()
	s.setState(StatePaused, PauseFrozen, m.clock.Now())
	m.mu.Unlock()
	return nil
}

// Stop forces a sandbox into the stopped (docker stop) paused substate
// regardless of current state. Running sandboxes skip the freeze and go
// straight to stop; frozen sandboxes are unpaused first so `docker
// stop` can send signals to the processes; already-stopped sandboxes
// are a no-op. Exists so dashboard / ops flows can reclaim RAM without
// waiting for FreezeDuration.
func (m *Manager) Stop(ctx context.Context, id string) error {
	if err := m.syncContainerStateByID(ctx, id); err != nil {
		return fmt.Errorf("sandbox: stop %q: %w", id, err)
	}
	m.mu.Lock()
	s, ok := m.sandboxes[id]
	if !ok {
		m.mu.Unlock()
		return ErrNotFound
	}
	if s.State == StatePaused && s.PauseMode == PauseStopped {
		m.mu.Unlock()
		return nil
	}
	priorMode := s.PauseMode
	m.mu.Unlock()

	if priorMode == PauseFrozen {
		if err := m.rt.Unpause(ctx, id); err != nil {
			return fmt.Errorf("sandbox: stop %q: unpause-before-stop: %w", id, err)
		}
	}
	if err := m.rt.Stop(ctx, id); err != nil {
		return fmt.Errorf("sandbox: stop %q: %w", id, err)
	}
	m.mu.Lock()
	s.setState(StatePaused, PauseStopped, m.clock.Now())
	m.mu.Unlock()
	return nil
}

// Resume brings a paused sandbox back to running without touching its
// TTL — unlike Connect, which also renews the deadline. Exists for
// dashboard / ops flows that want to inspect a paused sandbox without
// silently extending its life. No-op for already-running sandboxes.
func (m *Manager) Resume(ctx context.Context, id string) error {
	if err := m.syncContainerStateByID(ctx, id); err != nil {
		return fmt.Errorf("sandbox: resume %q: %w", id, err)
	}
	m.mu.Lock()
	s, ok := m.sandboxes[id]
	if !ok {
		m.mu.Unlock()
		return ErrNotFound
	}
	if s.State != StatePaused {
		m.mu.Unlock()
		return nil
	}
	priorMode := s.PauseMode
	m.mu.Unlock()

	switch priorMode {
	case PauseStopped:
		if err := m.resumeStopped(ctx, s); err != nil {
			return fmt.Errorf("sandbox: resume %q: %w", id, err)
		}
	default:
		if err := m.rt.Unpause(ctx, id); err != nil {
			return fmt.Errorf("sandbox: resume %q: unpause: %w", id, err)
		}
	}
	m.mu.Lock()
	s.setState(StateRunning, "", time.Time{})
	m.mu.Unlock()
	return nil
}

// SnapshotInfo is the return shape for Snapshot — the caller needs the
// tag to reference later and the point-in-time the snapshot was taken
// at for audit/logging.
type SnapshotInfo struct {
	Name      string
	ImageTag  string
	CreatedAt time.Time
}

// Snapshot captures a container's writable filesystem layer as a new
// image tag via runtime.Commit. It is NOT a memory snapshot — running
// processes are not preserved. Pausing the sandbox first gives a
// consistent filesystem view but is not required.
func (m *Manager) Snapshot(ctx context.Context, id, name string) (*SnapshotInfo, error) {
	m.mu.RLock()
	_, ok := m.sandboxes[id]
	m.mu.RUnlock()
	if !ok {
		return nil, ErrNotFound
	}
	if name == "" {
		name = "snap-" + m.clock.Now().UTC().Format("20060102-150405")
	}
	tag := fmt.Sprintf("edvabe/snapshot-%s:%s", id, name)
	if err := m.rt.Commit(ctx, id, tag); err != nil {
		return nil, fmt.Errorf("sandbox: snapshot %q: %w", id, err)
	}
	return &SnapshotInfo{
		Name:      name,
		ImageTag:  tag,
		CreatedAt: m.clock.Now(),
	}, nil
}

// EnforceTimeouts walks the registry and applies the three scheduled
// transitions:
//
//  1. Running sandboxes whose ExpiresAt has lapsed: OnTimeoutKill
//     destroys them, OnTimeoutPause freezes them via runtime.Pause.
//  2. Frozen sandboxes paused longer than FreezeDuration, or any excess
//     beyond MaxFrozen (oldest PausedAt first): demoted via
//     runtime.Stop to free host RAM.
//  3. Stopped sandboxes paused longer than StoppedGCAfter: destroyed
//     to reclaim disk.
//
// Returns the IDs touched by this sweep (killed + paused + demoted +
// gc'd). Runtime errors are logged implicitly by being returned from
// the underlying calls; failures don't abort the sweep so one stuck
// sandbox can't starve the others.
func (m *Manager) EnforceTimeouts(ctx context.Context) []string {
	m.mu.Lock()
	now := m.clock.Now()
	type expiredEntry struct {
		id  string
		sbx *Sandbox
		gen uint64
	}
	var toKill []string
	var toPause []expiredEntry
	var toDemote []expiredEntry
	var toGC []string

	var frozen []expiredEntry
	for id, s := range m.sandboxes {
		if s.State == StatePaused {
			switch s.PauseMode {
			case PauseFrozen:
				if m.freezeDuration > 0 && now.Sub(s.PausedAt) >= m.freezeDuration {
					toDemote = append(toDemote, expiredEntry{id: id, sbx: s})
				} else {
					frozen = append(frozen, expiredEntry{id: id, sbx: s})
				}
			case PauseStopped:
				if m.stoppedGCAfter > 0 && now.Sub(s.PausedAt) >= m.stoppedGCAfter {
					toGC = append(toGC, id)
					delete(m.sandboxes, id)
				}
			}
			continue
		}
		if !s.ExpiresAt.After(now) {
			if s.OnTimeout == OnTimeoutPause {
				toPause = append(toPause, expiredEntry{id: id, sbx: s, gen: s.stateGen})
			} else {
				toKill = append(toKill, id)
				delete(m.sandboxes, id)
			}
		}
	}

	// LRU eviction for the frozen cap: if we're over MaxFrozen after
	// accounting for ones about to get demoted by age, demote the
	// oldest-paused excess so the count lands at the cap.
	if m.maxFrozen > 0 && len(frozen) > m.maxFrozen {
		sort.Slice(frozen, func(i, j int) bool {
			return frozen[i].sbx.PausedAt.Before(frozen[j].sbx.PausedAt)
		})
		excess := len(frozen) - m.maxFrozen
		toDemote = append(toDemote, frozen[:excess]...)
	}
	m.mu.Unlock()

	for _, id := range toKill {
		_ = m.rt.Destroy(ctx, id)
	}

	touched := append([]string(nil), toKill...)
	for _, e := range toPause {
		m.mu.Lock()
		if e.sbx.stateGen != e.gen || e.sbx.ExpiresAt.After(now) {
			// A pause, connect or timeout change since the snapshot; the next sweep decides.
			m.mu.Unlock()
			continue
		}
		m.mu.Unlock()
		if err := m.rt.Pause(ctx, e.id); err != nil {
			state, stateErr := m.rt.State(ctx, e.id)
			m.mu.Lock()
			if e.sbx.stateGen != e.gen {
				// Another call changed the sandbox since the snapshot; the next sweep decides.
				m.mu.Unlock()
				continue
			}
			switch {
			case stateErr == nil && state == runtime.ContainerStateStopped:
				// A container stopped outside edvabe cannot be frozen; keep its files.
				e.sbx.setState(StatePaused, PauseStopped, now)
				m.mu.Unlock()
				touched = append(touched, e.id)
				continue
			case stateErr == nil && state == runtime.ContainerStatePaused:
				// Already paused outside edvabe: that is the frozen state the timeout wants.
				e.sbx.setState(StatePaused, PauseFrozen, now)
				m.mu.Unlock()
				touched = append(touched, e.id)
				continue
			case stateErr != nil && !errors.Is(stateErr, runtime.ErrContainerNotFound):
				// The state is unknown (a transient Docker error); retry on the next sweep.
				m.mu.Unlock()
				continue
			}
			// Pause failed — fall back to destroy so we don't leave a
			// half-state sandbox behind.
			delete(m.sandboxes, e.id)
			m.mu.Unlock()
			_ = m.rt.Destroy(ctx, e.id)
			touched = append(touched, e.id)
			continue
		}
		m.mu.Lock()
		if e.sbx.stateGen == e.gen && !e.sbx.ExpiresAt.After(now) {
			e.sbx.setState(StatePaused, PauseFrozen, now)
			m.mu.Unlock()
			touched = append(touched, e.id)
			continue
		}
		// A connect resumed the sandbox while Docker was pausing it; undo the freeze.
		resumed := e.sbx.State == StateRunning
		m.mu.Unlock()
		if resumed {
			if err := m.rt.Unpause(ctx, e.id); err != nil {
				// The registry says running; the next connect syncs to frozen and unpauses.
				slog.Default().Warn("watchdog: undo pause of a resumed sandbox", "sandbox", e.id, "err", err)
			}
		}
	}
	for _, e := range toDemote {
		if err := m.rt.Stop(ctx, e.id); err != nil {
			// Demote failed — leave the sandbox as-is; the next sweep
			// will retry. Better to keep RAM for one more tick than
			// orphan the container.
			continue
		}
		m.mu.Lock()
		e.sbx.setState(StatePaused, PauseStopped, now)
		m.mu.Unlock()
		touched = append(touched, e.id)
	}
	for _, id := range toGC {
		_ = m.rt.Destroy(ctx, id)
		touched = append(touched, id)
	}
	return touched
}

// Run drives a ticker-based timeout watchdog until ctx is cancelled.
// Intended to be launched as a goroutine from the serve subcommand.
// Pass 0 for interval to use WatchdogInterval.
func (m *Manager) Run(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = WatchdogInterval
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.EnforceTimeouts(ctx)
		}
	}
}

func cloneMap(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
