package group

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/outbound"
	"github.com/sagernet/sing-box/common/urltest"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/bufio"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/service"
	"github.com/stretchr/testify/require"
)

func TestURLTestRejectsDuplicateTagsButAllowsEmptyProviderGroup(t *testing.T) {
	ctx := newTestURLTestContext()
	_, err := NewURLTest(ctx, nil, log.NewNOPFactory().Logger(), "auto", option.URLTestOutboundOptions{Outbounds: []string{"node", "node"}})
	require.ErrorContains(t, err, "duplicate tag: node")
	_, err = NewURLTest(ctx, nil, log.NewNOPFactory().Logger(), "auto", option.URLTestOutboundOptions{})
	require.NoError(t, err)
}

func TestURLTestRoutedDialFailureInvalidatesOnlyOwnHistoryScope(t *testing.T) {
	for _, network := range []string{N.NetworkTCP, N.NetworkUDP} {
		t.Run(network, func(t *testing.T) {
			ctx := newTestURLTestContext()
			history := service.PtrFromContext[urltest.HistoryStorage](ctx)
			node := &testURLTestOutbound{tag: "shared"}
			manager := &testURLTestOutboundManager{outbound: node}
			const ownURL = "https://first.invalid/probe"
			const otherURL = "https://second.invalid/probe"
			g, err := NewURLTestGroup(ctx, manager, log.NewNOPFactory().Logger(), []adapter.Outbound{node}, ownURL, time.Minute, 50, time.Minute, false)
			require.NoError(t, err)
			t.Cleanup(func() { g.Close() })
			connectionManager := &testURLTestConnectionManager{}
			outbound := &URLTest{group: g, outbound: manager, link: ownURL, logger: log.NewNOPFactory().Logger(), connection: connectionManager}
			history.StoreURLTestHistory(node.Tag(), &adapter.URLTestHistory{Time: time.Now(), Delay: 10}, ownURL)
			history.StoreURLTestHistory(node.Tag(), &adapter.URLTestHistory{Time: time.Now(), Delay: 20}, otherURL)
			destination := M.ParseSocksaddr("example.invalid:443")
			if network == N.NetworkTCP {
				conn := &testURLTestConn{}
				defer conn.Close()
				outbound.NewConnection(ctx, conn, adapter.InboundContext{}, nil)
				_, err = connectionManager.this.DialContext(connectionManager.ctx, network, destination)
			} else {
				conn := &testURLTestPacketConn{}
				defer conn.Close()
				outbound.NewPacketConnection(ctx, bufio.NewPacketConn(conn), adapter.InboundContext{}, nil)
				_, err = connectionManager.this.ListenPacket(connectionManager.ctx, destination)
			}
			require.Error(t, err)
			require.Nil(t, history.LoadURLTestHistory(node.Tag(), ownURL))
			require.NotNil(t, history.LoadURLTestHistory(node.Tag(), otherURL))
			require.NotNil(t, history.LoadLatestURLTestHistory(node.Tag(), ownURL), "connection failures must preserve visible probe history")
		})
	}
}

func TestURLTestInternalSessionDoesNotRegisterInboundGeneration(t *testing.T) {
	ctx := newTestURLTestContext()
	localConn := &testURLTestConn{}
	remoteConn := &testURLTestConn{}
	old := &testURLTestOutbound{tag: "old", dialFn: func(context.Context, string, M.Socksaddr) (net.Conn, error) { return remoteConn, nil }}
	fresh := &testURLTestOutbound{tag: "fresh"}
	g, err := NewURLTestGroup(ctx, nil, log.NewNOPFactory().Logger(), []adapter.Outbound{old, fresh}, "", time.Minute, 50, time.Minute, false)
	require.NoError(t, err)
	t.Cleanup(func() { g.Close() })
	setTestSelectedTCP(g, old)
	connectionManager := &testURLTestConnectionManager{}
	outbound := &URLTest{group: g, connection: connectionManager}
	outbound.NewConnection(ctx, localConn, adapter.InboundContext{}, nil)
	t.Cleanup(func() { connectionManager.conn.Close() })
	// Shared session dials inherit the inbound context, but their interruption
	// must not register or close the request that has not finished dialing yet.
	sessionCtx := adapter.ContextForMultiplexSession(connectionManager.ctx)
	conn, err := outbound.DialContext(sessionCtx, N.NetworkTCP, M.ParseSocksaddr("example.invalid:443"))
	require.NoError(t, err)
	defer conn.Close()
	updated, generation := g.applySelectedUpdate(fresh, true, nil, false)
	require.True(t, updated)
	g.interruptGroup.InterruptBefore(generation, false)
	require.True(t, remoteConn.Closed(), "the internal session must follow the selection change")
	require.False(t, localConn.Closed(), "an internal session must not bind the inbound to its generation")
}

type blockedNetworkOutbound struct {
	*testURLTestOutbound
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (o *blockedNetworkOutbound) Network() []string {
	o.once.Do(func() {
		close(o.entered)
		<-o.release
	})
	return o.testURLTestOutbound.Network()
}

func TestURLTestRefreshCannotRecommitRemovedMember(t *testing.T) {
	ctx := newTestURLTestContext()
	history := service.PtrFromContext[urltest.HistoryStorage](ctx)
	old := &blockedNetworkOutbound{
		testURLTestOutbound: &testURLTestOutbound{tag: "removed"},
		entered:             make(chan struct{}), release: make(chan struct{}),
	}
	fresh := &testURLTestOutbound{tag: "current"}
	manager := &testURLTestOutboundManager{outbounds: map[string]adapter.Outbound{"removed": old, "current": fresh}}
	g, err := NewURLTestGroup(ctx, manager, log.NewNOPFactory().Logger(), []adapter.Outbound{old}, "", time.Minute, 50, time.Minute, false)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	// Suppress probe I/O; retain the real concurrent selection/update code.
	g.checking.Store(true)
	history.StoreURLTestHistory("removed", &adapter.URLTestHistory{Time: time.Now(), Delay: 10})
	history.StoreURLTestHistory("current", &adapter.URLTestHistory{Time: time.Now(), Delay: 100})
	done := make(chan struct{})
	go func() { g.performUpdateCheck(); close(done) }()
	select {
	case <-old.entered:
	case <-time.After(time.Second):
		t.Fatal("selection did not reach old member")
	}
	g.UpdateOutbounds([]adapter.Outbound{fresh})
	close(old.release)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("selection did not finish")
	}
	if selected := g.selectedOutbound(N.NetworkTCP).outbound; selected != fresh {
		t.Fatalf("removed outbound recommitted after refresh: members=[current], selected=%s", selected.Tag())
	}
}

func TestURLTestDistinctProbeURLsMustNotReuseOtherTargetSuccess(t *testing.T) {
	ctx := newTestURLTestContext()
	history := service.PtrFromContext[urltest.HistoryStorage](ctx)
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(2 * time.Millisecond)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer fixture.Close()
	node := &testURLTestOutbound{tag: "shared", dialFn: func(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
		if destination.Fqdn == "blocked.invalid" {
			return nil, errors.New("second target unavailable")
		}
		return (&net.Dialer{}).DialContext(ctx, network, fixture.Listener.Addr().String())
	}}
	manager := &testURLTestOutboundManager{outbound: node}
	first, err := NewURLTestGroup(ctx, manager, log.NewNOPFactory().Logger(), []adapter.Outbound{node}, "http://first.invalid/probe", time.Minute, 50, time.Minute, false)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := NewURLTestGroup(ctx, manager, log.NewNOPFactory().Logger(), []adapter.Outbound{node}, "http://blocked.invalid/probe", time.Minute, 50, time.Minute, false)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	checkedAt := time.Now()
	first.checkOutboundsAt(false, checkedAt)
	if history.LoadURLTestHistory("shared") == nil {
		t.Fatal("first fixture must succeed")
	}
	second.checkOutboundsAt(false, checkedAt)
	if node.dialCount.Load() != 2 {
		_, healthy := second.Select(N.NetworkTCP)
		t.Fatalf("different target was not probed: dials=%d, blocked-target group treats shared node as tested=%v", node.dialCount.Load(), healthy)
	}
}

func TestURLTestToleranceAdditionMustNotWrap(t *testing.T) {
	ctx := newTestURLTestContext()
	history := service.PtrFromContext[urltest.HistoryStorage](ctx)
	fast := &testURLTestOutbound{tag: "fast"}
	slow := &testURLTestOutbound{tag: "slow"}
	manager := &testURLTestOutboundManager{outbounds: map[string]adapter.Outbound{"fast": fast, "slow": slow}}
	g, err := NewURLTestGroup(ctx, manager, log.NewNOPFactory().Logger(), []adapter.Outbound{fast, slow}, "", time.Minute, 65400, time.Minute, false)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	history.StoreURLTestHistory("fast", &adapter.URLTestHistory{Time: time.Now(), Delay: 100})
	history.StoreURLTestHistory("slow", &adapter.URLTestHistory{Time: time.Now(), Delay: 200})
	setTestSelectedTCP(g, fast)
	if selected, _ := g.Select(N.NetworkTCP); selected != fast {
		t.Fatalf("tolerance overflow picked slower node: selected=%s, fast=100ms, slow=200ms, tolerance=65400ms", selected.Tag())
	}
}

func TestURLTestNegativeIntervalMustBeRejected(t *testing.T) {
	g, err := NewURLTestGroup(newTestURLTestContext(), nil, log.NewNOPFactory().Logger(), nil, "", -time.Second, 50, time.Minute, false)
	if err != nil {
		return
	}
	defer g.Close()
	defer func() {
		if problem := recover(); problem != nil {
			t.Errorf("negative interval accepted and crashed PostStart: %v", problem)
		}
	}()
	g.PostStart()
	t.Error("negative interval was accepted")
}

func TestURLTestNowMustDescribeColdStartDialFallback(t *testing.T) {
	ctx := newTestURLTestContext()
	node := &testURLTestOutbound{tag: "fallback", dialFn: func(context.Context, string, M.Socksaddr) (net.Conn, error) { return &testURLTestConn{}, nil }}
	manager := &testURLTestOutboundManager{outbound: node}
	g, err := NewURLTestGroup(ctx, manager, log.NewNOPFactory().Logger(), []adapter.Outbound{node}, "", time.Minute, 50, time.Minute, false)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	outbound := &URLTest{group: g, outbound: manager}
	conn, err := outbound.DialContext(ctx, N.NetworkTCP, M.ParseSocksaddr("example.invalid:443"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if got := outbound.Now(); got != node.Tag() {
		t.Fatalf("dial used fallback successfully, but Now() reports %q", got)
	}
	if g.selectedOutbound(N.NetworkTCP).outbound != nil || g.tcpGeneration != 0 {
		t.Fatal("display fallback must not commit the initial selection")
	}
}

func TestURLTestRoutedConnectionUsesSelectionGeneration(t *testing.T) {
	ctx := newTestURLTestContext()
	old := &testURLTestOutbound{tag: "old"}
	fresh := &testURLTestOutbound{tag: "fresh"}
	manager := &testURLTestOutboundManager{outbounds: map[string]adapter.Outbound{"old": old, "fresh": fresh}}
	g, err := NewURLTestGroup(ctx, manager, log.NewNOPFactory().Logger(), []adapter.Outbound{old, fresh}, "", time.Minute, 50, time.Minute, true)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	setTestSelectedTCP(g, old)
	outbound := &URLTest{group: g}
	oldConn := &testURLTestConn{}
	detachOld := outbound.AttachConnection(oldConn)
	defer detachOld()
	updated, generation := g.applySelectedUpdate(fresh, true, nil, false)
	if !updated {
		t.Fatal("selection change was not recorded")
	}
	g.interruptGroup.InterruptBefore(generation, true)
	if !oldConn.Closed() {
		t.Fatal("routed connection from the old selection stayed open")
	}
	freshConn := &testURLTestConn{}
	detachFresh := outbound.AttachConnection(freshConn)
	defer detachFresh()
	g.interruptGroup.InterruptBefore(generation, true)
	if freshConn.Closed() {
		t.Fatal("connection attached after the selection change was interrupted")
	}
}

func TestURLTestNestedTCPOnlyGroupMustNotWinUDPSelection(t *testing.T) {
	ctx := newTestURLTestContext()
	history := service.PtrFromContext[urltest.HistoryStorage](ctx)
	tcpOnly := &testURLTestOutbound{tag: "tcp-only", network: []string{N.NetworkTCP}}
	udp := &testURLTestOutbound{tag: "udp-capable", listenPacketFn: func(context.Context, M.Socksaddr) (net.PacketConn, error) {
		return &testURLTestPacketConn{}, nil
	}}
	manager := &testURLTestOutboundManager{outbounds: map[string]adapter.Outbound{"tcp-only": tcpOnly, "udp-capable": udp}}
	ctx = service.ContextWith[adapter.OutboundManager](ctx, manager)
	create := func(tag string, members []string) *URLTest {
		item, err := NewURLTest(ctx, nil, log.NewNOPFactory().Logger(), tag, option.URLTestOutboundOptions{Outbounds: members})
		if err != nil {
			t.Fatal(err)
		}
		g := item.(*URLTest)
		manager.outbounds[tag] = g
		scope := adapter.NewScope(ctx, log.NewNOPFactory().Logger())
		if err := g.Start(adapter.StartStateStart, scope); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { scope.Close() })
		return g
	}
	inner := create("inner", []string{"tcp-only"})
	outer := create("outer", []string{"inner", "udp-capable"})
	history.StoreURLTestHistory("tcp-only", &adapter.URLTestHistory{Time: time.Now(), Delay: 10})
	history.StoreURLTestHistory("udp-capable", &adapter.URLTestHistory{Time: time.Now(), Delay: 100})
	inner.PerformUpdateCheck()
	outer.PerformUpdateCheck()
	conn, err := outer.ListenPacket(ctx, M.ParseSocksaddr("example.invalid:443"))
	if err != nil {
		t.Fatalf("healthy UDP alternative ignored: outer UDP selection=%s, error=%v, alternate UDP dials=%d", outer.group.selectedOutbound(N.NetworkUDP).outbound.Tag(), err, udp.listenCount.Load())
	}
	conn.Close()
	if got := outer.NowForNetwork(N.NetworkUDP); got != "udp-capable" {
		t.Fatalf("UDP chain reports wrong selected member: %s", got)
	}
	// Start using the inner group for UDP, then remove its only UDP member.
	inner.group.checking.Store(true)
	inner.group.UpdateOutbounds([]adapter.Outbound{udp})
	outer.group.applySelectedUpdate(nil, false, inner, true)
	inner.group.UpdateOutbounds([]adapter.Outbound{tcpOnly})
	conn, err = outer.ListenPacket(ctx, M.ParseSocksaddr("example.invalid:443"))
	if err != nil {
		t.Fatalf("nested member refresh must move UDP to the healthy alternative: %v", err)
	}
	conn.Close()
	if got := outer.NowForNetwork(N.NetworkUDP); got != "udp-capable" {
		t.Fatalf("stale UDP selection survived nested refresh: %s", got)
	}
}

func TestNestedURLTestDialFailureKeepsReplacementHistory(t *testing.T) {
	for _, network := range []string{N.NetworkTCP, N.NetworkUDP} {
		t.Run(network, func(t *testing.T) {
			ctx := newTestURLTestContext()
			history := service.PtrFromContext[urltest.HistoryStorage](ctx)
			var cause error = context.Canceled
			failed := &testURLTestOutbound{tag: "failed",
				dialFn:         func(context.Context, string, M.Socksaddr) (net.Conn, error) { return nil, cause },
				listenPacketFn: func(context.Context, M.Socksaddr) (net.PacketConn, error) { return nil, cause },
			}
			backup := &testURLTestOutbound{tag: "backup"}
			nodes := map[string]adapter.Outbound{failed.Tag(): failed, backup.Tag(): backup}
			manager := &testURLTestOutboundManager{outbounds: nodes}
			newGroup := func(tag string, link string, members ...adapter.Outbound) *URLTest {
				t.Helper()
				logger := log.NewNOPFactory().Logger()
				g, err := NewURLTestGroup(ctx, manager, logger, members, link, time.Minute, 50, time.Minute, false)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, g.Close()) })
				return &URLTest{Adapter: outbound.NewAdapter("urltest", tag, nil, nil), group: g, outbound: manager, link: link, logger: logger}
			}
			inner := newGroup("inner", "https://inner.invalid/", failed, backup)
			nodes[inner.Tag()] = inner
			outer := newGroup("outer", "https://outer.invalid/", inner)
			now := time.Now()
			history.StoreURLTestHistory(failed.Tag(), &adapter.URLTestHistory{Time: now, Delay: 10}, inner.link)
			history.StoreURLTestHistory(backup.Tag(), &adapter.URLTestHistory{Time: now, Delay: 100}, inner.link)
			history.StoreURLTestHistory(failed.Tag(), &adapter.URLTestHistory{Time: now, Delay: 20}, outer.link)
			inner.PerformUpdateCheck()
			outer.PerformUpdateCheck()
			dial := func() error {
				if network == N.NetworkUDP {
					_, err := outer.ListenPacket(ctx, M.Socksaddr{})
					return err
				}
				_, err := outer.DialContext(ctx, network, M.Socksaddr{})
				return err
			}
			require.ErrorIs(t, dial(), context.Canceled)
			require.NotNil(t, history.LoadURLTestHistory(failed.Tag(), inner.link))
			require.Equal(t, failed.Tag(), inner.NowForNetwork(network))
			cause = errors.New("dial failed")
			require.ErrorIs(t, dial(), cause)
			require.Equal(t, backup.Tag(), inner.NowForNetwork(network))
			require.Nil(t, history.LoadURLTestHistory(failed.Tag(), inner.link))
			require.NotNil(t, history.LoadURLTestHistory(backup.Tag(), inner.link))
			require.NotNil(t, history.LoadURLTestHistory(failed.Tag(), outer.link))
		})
	}
}

func TestURLTestSelectorSwitchDuringFailedDial(t *testing.T) {
	ctx := newTestURLTestContext()
	logger := log.NewNOPFactory().Logger()
	failed := &testURLTestOutbound{tag: "failed"}
	backup := &testURLTestOutbound{tag: "backup"}
	manager := &testURLTestOutboundManager{outbounds: map[string]adapter.Outbound{failed.Tag(): failed, backup.Tag(): backup}}
	ctx = service.ContextWith[adapter.OutboundManager](ctx, manager)
	node, err := NewSelector(ctx, nil, logger, "manual", option.SelectorOutboundOptions{Outbounds: []string{failed.Tag(), backup.Tag()}})
	require.NoError(t, err)
	selector := node.(*Selector)
	require.NoError(t, selector.Start(adapter.StartStateStart, nil))
	cause := errors.New("dial failed")
	failed.dialFn = func(context.Context, string, M.Socksaddr) (net.Conn, error) {
		require.True(t, selector.SelectOutbound(backup.Tag()))
		return nil, cause
	}
	const link = "https://outer.invalid/"
	group, err := NewURLTestGroup(ctx, manager, logger, []adapter.Outbound{selector}, link, time.Minute, 50, time.Minute, false)
	require.NoError(t, err)
	defer group.Close()
	outer := &URLTest{group: group, outbound: manager, link: link, logger: logger}
	history := service.PtrFromContext[urltest.HistoryStorage](ctx)
	for _, node := range []adapter.Outbound{failed, backup} {
		history.StoreURLTestHistory(node.Tag(), &adapter.URLTestHistory{Time: time.Now(), Delay: 10}, link)
	}
	_, err = outer.DialContext(ctx, N.NetworkTCP, M.Socksaddr{})
	require.ErrorIs(t, err, cause)
	require.Nil(t, history.LoadURLTestHistory(failed.Tag(), link))
	require.NotNil(t, history.LoadURLTestHistory(backup.Tag(), link))
}

func TestClosedURLTestDoesNotRestartTicker(t *testing.T) {
	group := newTestURLTestGroup(t, time.Minute, time.Minute)
	require.NoError(t, group.Close())
	group.PostStart()
	group.Touch()
	require.Nil(t, group.ticker)
	require.NoError(t, group.Close())
}
