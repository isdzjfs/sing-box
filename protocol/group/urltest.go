package group

import (
	"context"
	"errors"
	"io"
	"maps"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/outbound"
	"github.com/sagernet/sing-box/common/interrupt"
	"github.com/sagernet/sing-box/common/urltest"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common"
	"github.com/sagernet/sing/common/batch"
	E "github.com/sagernet/sing/common/exceptions"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/common/x/list"
	"github.com/sagernet/sing/service"
	"github.com/sagernet/sing/service/pause"
)

func RegisterURLTest(registry *outbound.Registry) {
	outbound.Register[option.URLTestOutboundOptions](registry, C.TypeURLTest, NewURLTest)
}

var (
	_ adapter.OutboundGroup           = (*URLTest)(nil)
	_ adapter.OutboundGroupIcon       = (*URLTest)(nil)
	_ adapter.InterfaceUpdateListener = (*URLTest)(nil)
	_ adapter.Referrer                = (*URLTest)(nil)
)

const maxURLTestDialAttempts = 2

type urlTestOutboundSnapshot struct {
	outbound   adapter.Outbound
	generation uint64
	ctx        context.Context
}

func (s urlTestOutboundSnapshot) dialContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if s.ctx == nil {
		return ctx, func() {}
	}
	dialCtx, cancel := context.WithCancel(ctx)
	go func() {
		select {
		case <-dialCtx.Done():
		case <-s.ctx.Done():
			cancel()
		}
	}()
	return dialCtx, cancel
}

type URLTest struct {
	outbound.Adapter
	ctx                          context.Context
	outbound                     adapter.OutboundManager
	connection                   adapter.ConnectionManager
	logger                       log.ContextLogger
	tagsAccess                   sync.RWMutex
	tags                         []string
	icon                         string
	link                         string
	interval                     time.Duration
	tolerance                    uint16
	idleTimeout                  time.Duration
	group                        *URLTestGroup
	checkAccess                  sync.Mutex
	interruptExternalConnections bool
}

func NewURLTest(ctx context.Context, router adapter.Router, logger log.ContextLogger, tag string, options option.URLTestOutboundOptions) (adapter.Outbound, error) {
	outbound := &URLTest{
		Adapter:                      outbound.NewAdapter(C.TypeURLTest, tag, []string{N.NetworkTCP, N.NetworkUDP}, options.Outbounds),
		ctx:                          ctx,
		outbound:                     service.FromContext[adapter.OutboundManager](ctx),
		connection:                   service.FromContext[adapter.ConnectionManager](ctx),
		logger:                       logger,
		tags:                         options.Outbounds,
		icon:                         options.Icon,
		link:                         options.URL,
		interval:                     time.Duration(options.Interval),
		tolerance:                    options.Tolerance,
		idleTimeout:                  time.Duration(options.IdleTimeout),
		interruptExternalConnections: options.InterruptExistConnections,
	}
	// Provider-backed groups may start empty and receive members at runtime.
	for i, tag := range outbound.tags {
		if slices.Contains(outbound.tags[:i], tag) {
			return nil, E.New("duplicate tag: ", tag)
		}
	}
	return outbound, nil
}

func (s *URLTest) Start(stage adapter.StartStage, scope *adapter.Scope) error {
	switch stage {
	case adapter.StartStateStart:
		s.tagsAccess.RLock()
		tags := slices.Clone(s.tags)
		s.tagsAccess.RUnlock()
		outbounds := make([]adapter.Outbound, 0, len(tags))
		for i, tag := range tags {
			detour, loaded := s.outbound.Outbound(tag)
			if !loaded {
				return E.New("outbound ", i, " not found: ", tag)
			}
			outbounds = append(outbounds, detour)
		}
		group, err := NewURLTestGroup(s.ctx, s.outbound, s.logger, outbounds, s.link, s.interval, s.tolerance, s.idleTimeout, s.interruptExternalConnections)
		if err != nil {
			return err
		}
		s.group = group
		scope.Add(group.Close)
	case adapter.StartStateStarted:
		s.group.PostStart()
	}
	return nil
}

func (s *URLTest) Now() string {
	if selected := s.NowForNetwork(N.NetworkTCP); selected != "" {
		return selected
	}
	return s.NowForNetwork(N.NetworkUDP)
}

func (s *URLTest) NowForNetwork(network string) string {
	if s.group == nil {
		return ""
	}
	if network == "" {
		network = N.NetworkTCP
	}
	if selected := s.group.selectedOutbound(network).outbound; selected != nil && supportsNetwork(s.outbound, selected, network, make(map[adapter.Outbound]bool)) {
		return selected.Tag()
	}
	// Reporting a fallback must not commit it: the first real selection still
	// needs to interrupt connections dialed through a different fallback.
	if fallback, _ := s.group.Select(network); fallback != nil {
		return fallback.Tag()
	}
	return ""
}

func (s *URLTest) All() []string {
	s.tagsAccess.RLock()
	defer s.tagsAccess.RUnlock()
	return slices.Clone(s.tags)
}

func (s *URLTest) Dependencies() []string {
	return s.All()
}

func (s *URLTest) Icon() string {
	return s.icon
}

func (s *URLTest) TestURL() string {
	return s.link
}

func (s *URLTest) InterruptsExternalConnections() bool {
	return s.interruptExternalConnections || s.group != nil && s.group.interruptExternalConnections
}

func (s *URLTest) References() ([]string, []string) {
	group := s.group
	if group == nil {
		return nil, nil
	}
	group.selectedAccess.RLock()
	defer group.selectedAccess.RUnlock()
	var references []string
	if group.selectedOutboundTCP != nil {
		references = append(references, group.selectedOutboundTCP.Tag())
	}
	if group.selectedOutboundUDP != nil && group.selectedOutboundUDP != group.selectedOutboundTCP {
		references = append(references, group.selectedOutboundUDP.Tag())
	}
	return references, nil
}

func (s *URLTest) Selected(network string) adapter.Outbound {
	if s.group == nil {
		return nil
	}
	outbound := s.group.supportedSelectedOutbound(network).outbound
	if outbound == nil {
		outbound, _ = s.group.Select(network)
	}
	return outbound
}

func (s *URLTest) AttachConnection(closer io.Closer) func() {
	s.group.Touch()
	// Keep registration in the same selection generation as the routed leaf.
	s.group.selectedAccess.RLock()
	detach := s.group.interruptGroup.AddWithGeneration(closer, true, s.group.connectionGeneration)
	s.group.selectedAccess.RUnlock()
	return detach
}

func (s *URLTest) URLTest(ctx context.Context) (map[string]uint16, error) {
	return s.group.URLTest(ctx)
}

func (s *URLTest) CheckOutbounds() {
	s.group.Touch()
	s.group.CheckOutbounds(true)
}

func (s *URLTest) PerformUpdateCheck() {
	if s.group.performUpdateCheck() {
		s.group.history.NotifyUpdated()
	}
}

func (s *URLTest) InterfaceUpdated(ctx context.Context) {
	group := s.group
	if group == nil {
		return
	}
	if group.pause.IsDevicePaused() || group.pause.IsNetworkPaused() {
		return
	}
	go func() {
		s.checkAccess.Lock()
		defer s.checkAccess.Unlock()
		if ctx.Err() != nil {
			return
		}
		group.CheckOutbounds(true)
	}()
}

func (s *URLTest) UpdateOutbounds(tags []string) error {
	outbounds := make([]adapter.Outbound, 0, len(tags))
	for i, tag := range tags {
		detour, loaded := s.outbound.Outbound(tag)
		if !loaded {
			return E.New("outbound ", i, " not found: ", tag)
		}
		outbounds = append(outbounds, detour)
	}
	s.tagsAccess.Lock()
	s.tags = slices.Clone(tags)
	s.tagsAccess.Unlock()
	if s.group != nil {
		s.group.UpdateOutbounds(outbounds)
	}
	return nil
}

func (s *URLTest) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	s.group.Touch()
	networkName := N.NetworkName(network)
	switch networkName {
	case N.NetworkTCP:
	case N.NetworkUDP:
	default:
		return nil, E.Extend(N.ErrUnknownNetwork, network)
	}

	for attempt := 0; attempt < maxURLTestDialAttempts; attempt++ {
		snapshot := s.group.supportedSelectedOutbound(networkName)
		outbound := snapshot.outbound
		if outbound == nil {
			outbound, _ = s.group.Select(networkName)
		}
		if outbound == nil {
			return nil, E.New("missing supported outbound")
		}
		dialCtx, cancel := snapshot.dialContext(ctx)
		conn, err := outbound.DialContext(dialCtx, network, destination)
		cancel()
		if err == nil {
			// The selected outbound can change while the underlying dial is in progress.
			trackedConn, selected := s.group.newSelectedConn(ctx, networkName, outbound, snapshot.generation, conn, interrupt.IsExternalConnectionFromContext(ctx))
			if !selected {
				_ = conn.Close()
				continue
			}
			return trackedConn, nil
		}
		// A selection update can cancel an in-flight dial; retry with the new
		// selection instead of treating the stale outbound as unavailable.
		if !s.group.isSelectedOutbound(networkName, outbound, snapshot.generation) {
			continue
		}
		return nil, s.handleDialFailure(ctx, outbound, err)
	}
	return nil, E.New("selected outbound changed while dialing")
}

func (s *URLTest) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	s.group.Touch()

	for attempt := 0; attempt < maxURLTestDialAttempts; attempt++ {
		snapshot := s.group.supportedSelectedOutbound(N.NetworkUDP)
		outbound := snapshot.outbound
		if outbound == nil {
			outbound, _ = s.group.Select(N.NetworkUDP)
		}
		if outbound == nil {
			return nil, E.New("missing supported outbound")
		}
		dialCtx, cancel := snapshot.dialContext(ctx)
		conn, err := outbound.ListenPacket(dialCtx, destination)
		cancel()
		if err == nil {
			// The selected outbound can change while the underlying packet dial is in progress.
			trackedConn, selected := s.group.newSelectedPacketConn(ctx, N.NetworkUDP, outbound, snapshot.generation, conn, interrupt.IsExternalConnectionFromContext(ctx))
			if !selected {
				_ = conn.Close()
				continue
			}
			return trackedConn, nil
		}
		// A selection update can cancel an in-flight packet dial; retry with the
		// new selection instead of treating the stale outbound as unavailable.
		if !s.group.isSelectedOutbound(N.NetworkUDP, outbound, snapshot.generation) {
			continue
		}
		return nil, s.handleDialFailure(ctx, outbound, err)
	}
	return nil, E.New("selected outbound changed while listening packet")
}

func (s *URLTest) handleDialFailure(ctx context.Context, outbound adapter.Outbound, err error) error {
	s.logger.ErrorContext(ctx, err)
	if ctx.Err() != nil || E.IsClosedOrCanceled(err) {
		return err
	}
	if failure, ok := errors.AsType[*memberDialError](err); ok {
		outbound = failure.member
	}
	if outbound != nil {
		if _, group := outbound.(adapter.OutboundGroup); !group {
			s.group.history.DeleteURLTestHistory(outbound.Tag(), s.link)
		}
		err = &memberDialError{error: err}
	}
	s.PerformUpdateCheck()
	return err
}

func (s *URLTest) NewConnection(ctx context.Context, conn net.Conn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	ctx = interrupt.ContextWithIsExternalConnection(ctx, true)
	trackedConn := s.group.newPendingInterruptConn(conn)
	ctx = interrupt.ContextWithConnectionTracker(ctx, trackedConn)
	conn = trackedConn
	s.connection.NewConnection(ctx, s, conn, metadata, onClose)
}

func (s *URLTest) NewPacketConnection(ctx context.Context, conn N.PacketConn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	ctx = interrupt.ContextWithIsExternalConnection(ctx, true)
	trackedConn := s.group.newPendingInterruptNetworkPacketConn(conn)
	ctx = interrupt.ContextWithConnectionTracker(ctx, trackedConn)
	conn = trackedConn
	s.connection.NewPacketConnection(ctx, s, conn, metadata, onClose)
}

type URLTestGroup struct {
	ctx                          context.Context
	outbound                     adapter.OutboundManager
	pause                        pause.Manager
	pauseCallback                *list.Element[pause.Callback]
	logger                       log.Logger
	membersAccess                sync.RWMutex
	membersVersion               uint64
	outbounds                    []adapter.Outbound
	link                         string
	interval                     time.Duration
	tolerance                    uint16
	idleTimeout                  time.Duration
	history                      *urltest.HistoryStorage
	checking                     atomic.Bool
	selectedAccess               sync.RWMutex
	selectedOutboundTCP          adapter.Outbound
	selectedOutboundUDP          adapter.Outbound
	tcpGeneration                uint64
	tcpGenerationCtx             context.Context
	tcpGenerationCancel          context.CancelFunc
	udpGeneration                uint64
	udpGenerationCtx             context.Context
	udpGenerationCancel          context.CancelFunc
	connectionGeneration         uint64
	interruptGroup               *interrupt.Group
	interruptExternalConnections bool
	access                       sync.Mutex
	ticker                       *time.Ticker
	close                        chan struct{}
	started                      atomic.Bool
	closed                       atomic.Bool
	lastActive                   common.TypedValue[time.Time]
}

func NewURLTestGroup(ctx context.Context, outboundManager adapter.OutboundManager, logger log.Logger, outbounds []adapter.Outbound, link string, interval time.Duration, tolerance uint16, idleTimeout time.Duration, interruptExternalConnections bool) (*URLTestGroup, error) {
	if interval < 0 || idleTimeout < 0 {
		return nil, E.New("interval and idle_timeout must be positive")
	}
	if interval == 0 {
		interval = C.DefaultURLTestInterval
	}
	if tolerance == 0 {
		tolerance = 50
	}
	if idleTimeout == 0 {
		idleTimeout = C.DefaultURLTestIdleTimeout
	}
	if interval > idleTimeout {
		return nil, E.New("interval must be less or equal than idle_timeout")
	}
	history := service.PtrFromContext[urltest.HistoryStorage](ctx)
	if history == nil {
		return nil, E.New("missing URL test history storage")
	}
	tcpGenerationCtx, tcpGenerationCancel := context.WithCancel(ctx)
	udpGenerationCtx, udpGenerationCancel := context.WithCancel(ctx)
	return &URLTestGroup{
		ctx:                          ctx,
		outbound:                     outboundManager,
		logger:                       logger,
		outbounds:                    outbounds,
		link:                         link,
		interval:                     interval,
		tolerance:                    tolerance,
		idleTimeout:                  idleTimeout,
		history:                      history,
		close:                        make(chan struct{}),
		pause:                        service.FromContext[pause.Manager](ctx),
		tcpGenerationCtx:             tcpGenerationCtx,
		tcpGenerationCancel:          tcpGenerationCancel,
		udpGenerationCtx:             udpGenerationCtx,
		udpGenerationCancel:          udpGenerationCancel,
		interruptGroup:               interrupt.NewGroup(),
		interruptExternalConnections: interruptExternalConnections,
	}, nil
}

func (g *URLTestGroup) PostStart() {
	g.access.Lock()
	defer g.access.Unlock()
	if g.closed.Load() || g.started.Swap(true) {
		return
	}
	g.lastActive.Store(time.Now())
	g.startTickerLocked()
	go g.CheckOutbounds(false)
}

func (g *URLTestGroup) Touch() {
	if !g.started.Load() {
		return
	}
	g.access.Lock()
	defer g.access.Unlock()
	if g.closed.Load() {
		return
	}
	if g.ticker != nil {
		g.lastActive.Store(time.Now())
		return
	}
	g.startTickerLocked()
}

func (g *URLTestGroup) startTickerLocked() {
	ticker := time.NewTicker(g.interval)
	g.ticker = ticker
	g.pauseCallback = pause.RegisterTicker(g.pause, ticker, g.interval, nil)
	go g.loopCheck(ticker, g.close)
}

func (g *URLTestGroup) Close() error {
	g.selectedAccess.Lock()
	if g.tcpGenerationCancel != nil {
		g.tcpGenerationCancel()
		g.tcpGenerationCancel = nil
	}
	if g.udpGenerationCancel != nil {
		g.udpGenerationCancel()
		g.udpGenerationCancel = nil
	}
	g.selectedAccess.Unlock()
	g.access.Lock()
	defer g.access.Unlock()
	if g.closed.Swap(true) {
		return nil
	}
	if g.ticker != nil {
		g.ticker.Stop()
		g.ticker = nil
		g.pause.UnregisterCallback(g.pauseCallback)
		g.pauseCallback = nil
	}
	close(g.close)
	return nil
}

func (g *URLTestGroup) Select(network string) (adapter.Outbound, bool) {
	return g.selectFrom(network, g.outboundsSnapshot())
}

func (g *URLTestGroup) selectFrom(network string, outbounds []adapter.Outbound) (adapter.Outbound, bool) {
	var minDelay uint16
	var minOutbound adapter.Outbound
	selected := g.selectedOutbound(network).outbound
	if selected != nil && slices.Contains(outbounds, selected) && supportsNetwork(g.outbound, selected, network, make(map[adapter.Outbound]bool)) {
		tag, link := URLTestHistoryScope(g.outbound, selected, network, g.link)
		if history := g.history.LoadURLTestHistory(tag, link); history != nil {
			minOutbound = selected
			minDelay = history.Delay
		}
	}
	for _, detour := range outbounds {
		if !supportsNetwork(g.outbound, detour, network, make(map[adapter.Outbound]bool)) {
			continue
		}
		tag, link := URLTestHistoryScope(g.outbound, detour, network, g.link)
		history := g.history.LoadURLTestHistory(tag, link)
		if history == nil {
			continue
		}
		if minOutbound == nil || uint32(minDelay) > uint32(history.Delay)+uint32(g.tolerance) {
			minDelay = history.Delay
			minOutbound = detour
		}
	}
	if minOutbound == nil {
		if selected != nil && slices.Contains(outbounds, selected) && supportsNetwork(g.outbound, selected, network, make(map[adapter.Outbound]bool)) {
			return selected, false
		}
		for _, detour := range outbounds {
			if !supportsNetwork(g.outbound, detour, network, make(map[adapter.Outbound]bool)) {
				continue
			}
			return detour, false
		}
		return nil, false
	}
	return minOutbound, true
}

func (g *URLTestGroup) outboundsSnapshot() []adapter.Outbound {
	g.membersAccess.RLock()
	defer g.membersAccess.RUnlock()
	return slices.Clone(g.outbounds)
}

func (g *URLTestGroup) UpdateOutbounds(outbounds []adapter.Outbound) {
	g.membersAccess.Lock()
	g.outbounds = slices.Clone(outbounds)
	g.membersVersion++

	available := make(map[adapter.Outbound]bool, len(outbounds))
	for _, item := range outbounds {
		available[item] = true
	}
	var updated bool
	g.selectedAccess.Lock()
	if g.selectedOutboundTCP == nil || !available[g.selectedOutboundTCP] {
		g.selectedOutboundTCP = nil
		if g.tcpGenerationCancel != nil {
			g.tcpGenerationCancel()
		}
		g.tcpGeneration++
		g.tcpGenerationCtx, g.tcpGenerationCancel = context.WithCancel(g.ctx)
		updated = true
	}
	if g.selectedOutboundUDP == nil || !available[g.selectedOutboundUDP] {
		g.selectedOutboundUDP = nil
		if g.udpGenerationCancel != nil {
			g.udpGenerationCancel()
		}
		g.udpGeneration++
		g.udpGenerationCtx, g.udpGenerationCancel = context.WithCancel(g.ctx)
		updated = true
	}
	if updated {
		g.connectionGeneration++
	}
	generation := g.connectionGeneration
	g.selectedAccess.Unlock()
	g.membersAccess.Unlock()
	if updated {
		g.interruptGroup.InterruptBefore(generation, g.interruptExternalConnections)
	}
	g.performUpdateCheck()
	g.history.NotifyUpdated()
	go g.CheckOutbounds(true)
}

func (g *URLTestGroup) selectedOutbound(network string) urlTestOutboundSnapshot {
	g.selectedAccess.RLock()
	defer g.selectedAccess.RUnlock()
	snapshot := urlTestOutboundSnapshot{outbound: g.selectedOutboundLocked(network)}
	switch network {
	case N.NetworkTCP:
		snapshot.generation = g.tcpGeneration
		snapshot.ctx = g.tcpGenerationCtx
	case N.NetworkUDP:
		snapshot.generation = g.udpGeneration
		snapshot.ctx = g.udpGenerationCtx
	}
	return snapshot
}

func (g *URLTestGroup) supportedSelectedOutbound(network string) urlTestOutboundSnapshot {
	snapshot := g.selectedOutbound(network)
	// A nested group can lose UDP support when its provider or selector changes.
	// Ordinary outbound capabilities are immutable and need no extra hot-path work.
	if _, nested := snapshot.outbound.(adapter.OutboundGroup); nested && !supportsNetwork(g.outbound, snapshot.outbound, network, make(map[adapter.Outbound]bool)) {
		if g.performUpdateCheck() {
			g.history.NotifyUpdated()
		}
		return g.selectedOutbound(network)
	}
	return snapshot
}

func (g *URLTestGroup) selectedOutboundLocked(network string) adapter.Outbound {
	switch network {
	case N.NetworkTCP:
		return g.selectedOutboundTCP
	case N.NetworkUDP:
		return g.selectedOutboundUDP
	default:
		return nil
	}
}

func (g *URLTestGroup) isSelectedOutbound(network string, outbound adapter.Outbound, generation uint64) bool {
	g.selectedAccess.RLock()
	defer g.selectedAccess.RUnlock()
	return g.isSelectedOutboundLocked(network, outbound, generation)
}

func (g *URLTestGroup) isSelectedOutboundLocked(network string, outbound adapter.Outbound, generation uint64) bool {
	var currentGeneration uint64
	switch network {
	case N.NetworkTCP:
		currentGeneration = g.tcpGeneration
	case N.NetworkUDP:
		currentGeneration = g.udpGeneration
	}
	if generation != currentGeneration {
		return false
	}
	selected := g.selectedOutboundLocked(network)
	return selected == nil || selected == outbound
}

func (g *URLTestGroup) newSelectedConn(ctx context.Context, network string, outbound adapter.Outbound, generation uint64, conn net.Conn, isExternal bool) (net.Conn, bool) {
	g.selectedAccess.RLock()
	defer g.selectedAccess.RUnlock()
	if !g.isSelectedOutboundLocked(network, outbound, generation) {
		return nil, false
	}
	interrupt.RegisterConnectionFromContext(ctx, isExternal, g.connectionGeneration)
	trackedConn := g.interruptGroup.NewPendingConn(conn)
	trackedConn.SetSelectedOutbound(outbound.Type(), outbound.Tag())
	trackedConn.RegisterGeneration(isExternal, g.connectionGeneration)
	return trackedConn, true
}

func (g *URLTestGroup) newSelectedPacketConn(ctx context.Context, network string, outbound adapter.Outbound, generation uint64, conn net.PacketConn, isExternal bool) (net.PacketConn, bool) {
	g.selectedAccess.RLock()
	defer g.selectedAccess.RUnlock()
	if !g.isSelectedOutboundLocked(network, outbound, generation) {
		return nil, false
	}
	interrupt.RegisterConnectionFromContext(ctx, isExternal, g.connectionGeneration)
	return g.interruptGroup.NewPacketConnWithGeneration(conn, isExternal, g.connectionGeneration), true
}

func (g *URLTestGroup) newPendingInterruptConn(conn net.Conn) *interrupt.Conn {
	return g.interruptGroup.NewPendingConn(conn)
}

func (g *URLTestGroup) newPendingInterruptNetworkPacketConn(conn N.PacketConn) *interrupt.NetworkPacketConn {
	return g.interruptGroup.NewPendingNetworkPacketConn(conn)
}

func (g *URLTestGroup) loopCheck(ticker *time.Ticker, closeChan <-chan struct{}) {
	if time.Since(g.lastActive.Load()) > g.interval {
		g.lastActive.Store(time.Now())
		g.CheckOutbounds(false)
	}
	for {
		var tickTime time.Time
		select {
		case <-closeChan:
			return
		case tickTime = <-ticker.C:
		}
		if time.Since(g.lastActive.Load()) > g.idleTimeout {
			g.access.Lock()
			if g.ticker == ticker {
				g.ticker.Stop()
				g.ticker = nil
				g.pause.UnregisterCallback(g.pauseCallback)
				g.pauseCallback = nil
			}
			g.access.Unlock()
			return
		}
		g.checkOutboundsAt(false, tickTime)
	}
}

func (g *URLTestGroup) CheckOutbounds(force bool) {
	_, _ = g.urlTest(g.ctx, force, time.Now())
}

func (g *URLTestGroup) checkOutboundsAt(force bool, checkedAt time.Time) {
	_, _ = g.urlTest(g.ctx, force, checkedAt)
}

func (g *URLTestGroup) URLTest(ctx context.Context) (map[string]uint16, error) {
	return g.urlTest(ctx, true, time.Now())
}

type urlTestResult struct {
	delay uint16
	err   error
}

func (g *URLTestGroup) urlTest(ctx context.Context, force bool, checkedAt time.Time) (map[string]uint16, error) {
	if g.closed.Load() || g.checking.Swap(true) {
		return make(map[string]uint16), nil
	}
	if checkedAt.IsZero() {
		checkedAt = time.Now()
	}
	defer g.checking.Store(false)
	result := urlTestOutboundsAt(ctx, g.outbound, g.history, g.logger, g.outboundsSnapshot(), g.link, g.interval, force, checkedAt)
	g.performUpdateCheck()
	g.history.NotifyUpdated()
	return result, nil
}

type urlTestBatch struct {
	ctx       context.Context
	outbound  adapter.OutboundManager
	history   *urltest.HistoryStorage
	logger    log.Logger
	batch     *batch.Batch[any]
	checkedAt time.Time
	checked   map[string]bool
	groups    []adapter.OutboundGroup
	access    sync.Mutex
	result    map[string]uint16
}

func URLTestOutbounds(ctx context.Context, outboundManager adapter.OutboundManager, history *urltest.HistoryStorage, logger log.Logger, outbounds []adapter.Outbound, link string, interval time.Duration, force bool) map[string]uint16 {
	return urlTestOutboundsAt(ctx, outboundManager, history, logger, outbounds, link, interval, force, time.Now())
}

func urlTestOutboundsAt(ctx context.Context, outboundManager adapter.OutboundManager, history *urltest.HistoryStorage, logger log.Logger, outbounds []adapter.Outbound, link string, interval time.Duration, force bool, checkedAt time.Time) map[string]uint16 {
	if checkedAt.IsZero() {
		checkedAt = time.Now()
	}
	b, _ := batch.New(ctx, batch.WithConcurrencyNum[any](10))
	testBatch := &urlTestBatch{
		ctx:       ctx,
		outbound:  outboundManager,
		history:   history,
		logger:    logger,
		batch:     b,
		checkedAt: checkedAt,
		checked:   make(map[string]bool),
		result:    make(map[string]uint16),
	}
	testBatch.test(outbounds, link, interval, force)
	b.Wait()
	for _, outboundGroup := range testBatch.groups {
		tag, target := URLTestHistoryScope(outboundManager, outboundGroup, N.NetworkTCP, link)
		groupHistory := history.LoadURLTestHistory(tag, target)
		if groupHistory != nil {
			testBatch.result[outboundGroup.Tag()] = groupHistory.Delay
		}
	}
	return testBatch.result
}

func (b *urlTestBatch) test(outbounds []adapter.Outbound, link string, interval time.Duration, force bool) {
	for _, detour := range outbounds {
		tag := detour.Tag()
		if b.checked[tag] {
			continue
		}
		switch nested := detour.(type) {
		case *URLTest:
			b.checked[tag] = true
			b.groups = append(b.groups, nested)
			b.batch.Go(tag, func() (any, error) {
				nestedResult, _ := nested.group.urlTest(b.ctx, force, b.checkedAt)
				b.access.Lock()
				maps.Copy(b.result, nestedResult)
				b.access.Unlock()
				return nil, nil
			})
		case adapter.OutboundGroup:
			b.checked[tag] = true
			b.groups = append(b.groups, nested)
			b.test(common.FilterNotNil(common.Map(nested.All(), func(it string) adapter.Outbound {
				member, _ := b.outbound.Outbound(it)
				return member
			})), link, interval, force)
		default:
			realTag := detour.Tag()
			if b.checked[realTag] {
				continue
			}
			b.checked[realTag] = true
			if !b.history.ReserveURLTest(realTag, b.checkedAt, force, link) {
				continue
			}
			b.batch.Go(realTag, func() (any, error) {
				defer b.history.FinishURLTest(realTag, b.checkedAt, link)
				testCtx, cancel := context.WithTimeout(b.ctx, C.TCPTimeout)
				defer cancel()
				testChan := make(chan urlTestResult, 1)
				go func() {
					delay, testErr := urltest.URLTest(testCtx, link, detour)
					testChan <- urlTestResult{delay: delay, err: testErr}
				}()
				var testResult urlTestResult
				select {
				case testResult = <-testChan:
				case <-testCtx.Done():
					testResult.err = testCtx.Err()
				}
				if testResult.err != nil {
					if b.ctx.Err() != nil {
						return nil, nil
					}
					b.logger.Debug("outbound ", tag, " unavailable: ", testResult.err)
					b.history.StoreURLTestFailure(realTag, b.checkedAt, link)
				} else {
					b.logger.Debug("outbound ", tag, " available: ", testResult.delay, "ms")
					b.history.StoreURLTestHistory(realTag, &adapter.URLTestHistory{
						Time:  b.checkedAt,
						Delay: testResult.delay,
					}, link)
					b.access.Lock()
					b.result[tag] = testResult.delay
					b.access.Unlock()
				}
				return nil, nil
			})
		}
	}
}

func (g *URLTestGroup) performUpdateCheck() bool {
	for {
		g.membersAccess.RLock()
		members, version := slices.Clone(g.outbounds), g.membersVersion
		g.membersAccess.RUnlock()
		tcpOutbound, _ := g.selectFrom(N.NetworkTCP, members)
		udpOutbound, _ := g.selectFrom(N.NetworkUDP, members)
		g.membersAccess.RLock()
		if version != g.membersVersion {
			g.membersAccess.RUnlock()
			continue
		}
		// The version check and commit share the member lock, so a completed
		// provider refresh cannot be overwritten by an older selection snapshot.
		updated, generation := g.applySelectedUpdate(tcpOutbound, true, udpOutbound, true)
		g.membersAccess.RUnlock()
		if updated {
			g.interruptGroup.InterruptBefore(generation, g.interruptExternalConnections)
		}
		return updated
	}
}

func (g *URLTestGroup) applySelectedUpdate(tcpOutbound adapter.Outbound, tcpExists bool, udpOutbound adapter.Outbound, udpExists bool) (bool, uint64) {
	g.selectedAccess.Lock()
	defer g.selectedAccess.Unlock()
	var updated bool
	var tcpUpdated bool
	var udpUpdated bool
	if tcpExists || (tcpOutbound != nil && g.selectedOutboundTCP == nil) {
		if g.selectedOutboundTCP != tcpOutbound {
			updated = true
			tcpUpdated = true
		}
		g.selectedOutboundTCP = tcpOutbound
	}
	if udpExists || (udpOutbound != nil && g.selectedOutboundUDP == nil) {
		if g.selectedOutboundUDP != udpOutbound {
			updated = true
			udpUpdated = true
		}
		g.selectedOutboundUDP = udpOutbound
	}
	if updated {
		if tcpUpdated {
			if g.tcpGenerationCancel != nil {
				g.tcpGenerationCancel()
			}
			g.tcpGeneration++
			g.tcpGenerationCtx, g.tcpGenerationCancel = context.WithCancel(g.ctx)
		}
		if udpUpdated {
			if g.udpGenerationCancel != nil {
				g.udpGenerationCancel()
			}
			g.udpGeneration++
			g.udpGenerationCtx, g.udpGenerationCancel = context.WithCancel(g.ctx)
		}
		g.connectionGeneration++
	}
	return updated, g.connectionGeneration
}
