package sql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/TwiN/gatus/v5/storage/store/common/paging"
	"github.com/TwiN/logr"
	"github.com/lib/pq"
)

const (
	defaultPostgresReconnectCooldown = 5 * time.Second
	defaultPostgresReconnectTimeout  = 5 * time.Second
	maxBadConnRetries                = 2
)

var errPostgresReadOnly = errors.New("postgres session is read-only")

type queryRower interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type managedDB struct {
	db           *sql.DB
	connector    *postgresFailoverConnector
	gen          uint64
	mu           sync.Mutex
	refs         int
	retired      bool
	closed       bool
	drainStarted bool
	drainDone    chan struct{}
	onClose      func(*managedDB)
}

func (m *managedDB) rawConnFor(dc any) net.Conn {
	if m == nil || m.connector == nil {
		return nil
	}
	return m.connector.rawConnFor(dc)
}

func (m *managedDB) release() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.refs--
	shouldClose := m.retired && m.refs == 0 && !m.closed
	var onClose func(*managedDB)
	if shouldClose {
		m.closed = true
		onClose = m.onClose
		if m.drainDone != nil {
			close(m.drainDone)
			m.drainDone = nil
		}
	}
	m.mu.Unlock()
	if shouldClose {
		if onClose != nil {
			onClose(m)
		}
		if m.db != nil {
			go func(d *sql.DB) {
				_ = d.Close()
			}(m.db)
		}
	}
}

func (m *managedDB) retire(drainTimeout time.Duration) {
	if m == nil {
		return
	}
	if m.db != nil {
		// Stop retaining idle sockets immediately once the pool is retired.
		m.db.SetMaxIdleConns(0)
	}
	m.mu.Lock()
	m.retired = true
	shouldClose := m.refs == 0 && !m.closed
	var onClose func(*managedDB)
	var doneCh chan struct{}
	startDrain := false
	if shouldClose {
		m.closed = true
		onClose = m.onClose
		if m.drainDone != nil {
			close(m.drainDone)
			m.drainDone = nil
		}
	} else if !m.closed && !m.drainStarted {
		m.drainStarted = true
		if m.drainDone == nil {
			m.drainDone = make(chan struct{})
		}
		doneCh = m.drainDone
		startDrain = true
	}
	m.mu.Unlock()
	if shouldClose {
		if onClose != nil {
			onClose(m)
		}
		if m.db != nil {
			go func(d *sql.DB) {
				_ = d.Close()
			}(m.db)
		}
		return
	}
	if startDrain {
		if drainTimeout <= 0 {
			drainTimeout = defaultPostgresReconnectTimeout
		}
		go func(done <-chan struct{}, timeout time.Duration) {
			timer := time.NewTimer(timeout)
			defer timer.Stop()
			select {
			case <-done:
				return
			case <-timer.C:
			}
			m.mu.Lock()
			if m.closed {
				m.mu.Unlock()
				return
			}
			m.closed = true
			cb := m.onClose
			if m.drainDone != nil {
				close(m.drainDone)
				m.drainDone = nil
			}
			m.mu.Unlock()
			if cb != nil {
				cb(m)
			}
			if m.connector != nil {
				m.connector.abortAll()
			}
			if m.db != nil {
				_ = m.db.Close()
			}
		}(doneCh, drainTimeout)
	}
}

func (m *managedDB) forceClose() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.retired = true
	shouldClose := !m.closed
	m.closed = true
	if m.drainDone != nil {
		close(m.drainDone)
		m.drainDone = nil
	}
	m.mu.Unlock()
	if m.connector != nil {
		m.connector.abortAll()
	}
	if shouldClose && m.db != nil {
		_ = m.db.Close()
	}
}

type reconnectAttempt struct {
	done chan struct{}
	ok   bool
}

func isPostgresReadOnlyCode(err error) bool {
	if err == nil {
		return false
	}
	var pqErr *pq.Error
	if !errors.As(err, &pqErr) {
		return false
	}
	return string(pqErr.Code) == "25006"
}

func isPostgresFeatureNotSupportedCode(err error) bool {
	if err == nil {
		return false
	}
	var pqErr *pq.Error
	if !errors.As(err, &pqErr) {
		return false
	}
	return string(pqErr.Code) == "0A000"
}

func isPostgresReadOnlyCandidate(err error) bool {
	return isPostgresReadOnlyCode(err) || isPostgresFeatureNotSupportedCode(err)
}

func verifyPostgresWritableQueryer(ctx context.Context, q queryRower) error {
	var inRecovery bool
	var defaultTxReadOnly string
	var txReadOnly string
	err := q.QueryRowContext(
		ctx,
		"SELECT pg_is_in_recovery(), current_setting('default_transaction_read_only'), current_setting('transaction_read_only')",
	).Scan(&inRecovery, &defaultTxReadOnly, &txReadOnly)
	if err != nil {
		return err
	}
	if inRecovery || strings.EqualFold(defaultTxReadOnly, "on") || strings.EqualFold(txReadOnly, "on") {
		return errPostgresReadOnly
	}
	return nil
}

func postgresPerHostConnectTimeout(totalTimeout time.Duration, hostCount int) time.Duration {
	if totalTimeout <= 0 {
		return 0
	}
	if hostCount <= 1 {
		if totalTimeout < time.Second {
			return time.Second
		}
		return totalTimeout.Truncate(time.Second)
	}
	perHost := (totalTimeout / time.Duration(hostCount)).Truncate(time.Second)
	if perHost < time.Second {
		perHost = time.Second
	}
	return perHost
}

func postgresAttemptBudget(totalTimeout time.Duration, hostCount int, perHost time.Duration) time.Duration {
	if hostCount <= 1 || perHost <= 0 {
		return totalTimeout
	}
	needed := time.Duration(hostCount)*perHost + 2*time.Second
	if needed > totalTimeout {
		return needed
	}
	return totalTimeout
}

func buildPostgresConfig(dsn string, totalTimeout time.Duration, forceReadWrite bool) (pq.Config, time.Duration, error) {
	cfg, err := pq.NewConfig(dsn)
	if err != nil {
		return pq.Config{}, 0, err
	}
	if forceReadWrite || cfg.TargetSessionAttrs == "" || cfg.TargetSessionAttrs == "any" {
		cfg.TargetSessionAttrs = "read-write"
	}
	hostCount := 1 + len(cfg.Multi)
	attemptBudget := totalTimeout
	if totalTimeout > 0 {
		perHost := postgresPerHostConnectTimeout(totalTimeout, hostCount)
		if cfg.ConnectTimeout <= 0 || cfg.ConnectTimeout > perHost {
			cfg.ConnectTimeout = perHost
		}
		attemptBudget = postgresAttemptBudget(totalTimeout, hostCount, cfg.ConnectTimeout)
	}
	return cfg, attemptBudget, nil
}

func splitPostgresHostConfigs(cfg pq.Config) []pq.Config {
	hosts := make([]pq.Config, 0, 1+len(cfg.Multi))
	first := cfg.Clone()
	first.Multi = nil
	hosts = append(hosts, first)
	for _, m := range cfg.Multi {
		next := cfg.Clone()
		next.Multi = nil
		next.Host = m.Host
		next.Hostaddr = m.Hostaddr
		next.Port = m.Port
		hosts = append(hosts, next)
	}
	return hosts
}

type probeConnTracker struct {
	mu     sync.Mutex
	closed bool
	conns  []net.Conn
}

func (p *probeConnTracker) track(conn net.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return false
	}
	p.conns = append(p.conns, conn)
	return true
}

func (p *probeConnTracker) abort() {
	p.mu.Lock()
	p.closed = true
	conns := p.conns
	p.conns = nil
	p.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

func (p *probeConnTracker) release() {
	p.mu.Lock()
	p.conns = nil
	p.mu.Unlock()
}

type ctxCancelDialer struct {
	hostCtx       context.Context
	hostCancel    context.CancelFunc
	cancelTimeout time.Duration
	base          net.Dialer
	dialHook      func(ctx context.Context, network, address string) (net.Conn, error)
	mu            sync.Mutex
	conns         []net.Conn
	cancelled     bool
	completed     bool
	probe         *probeConnTracker
	wrapConn      func(net.Conn) net.Conn
}

type clampedDeadlineConn struct {
	net.Conn
	maxDeadline time.Time
}

func (c *clampedDeadlineConn) clamp(t time.Time) time.Time {
	if t.IsZero() || t.After(c.maxDeadline) {
		return c.maxDeadline
	}
	return t
}

func (c *clampedDeadlineConn) SetDeadline(t time.Time) error {
	return c.Conn.SetDeadline(c.clamp(t))
}

func (c *clampedDeadlineConn) SetReadDeadline(t time.Time) error {
	return c.Conn.SetReadDeadline(c.clamp(t))
}

func (c *clampedDeadlineConn) SetWriteDeadline(t time.Time) error {
	return c.Conn.SetWriteDeadline(c.clamp(t))
}

func (d *ctxCancelDialer) boundPostConnectConn(ctx context.Context, conn net.Conn) net.Conn {
	deadline := time.Now().Add(d.cancelTimeout)
	if d.cancelTimeout <= 0 {
		deadline = time.Now().Add(defaultPostgresReconnectTimeout)
	}
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	_ = conn.SetDeadline(deadline)
	return &clampedDeadlineConn{Conn: conn, maxDeadline: deadline}
}

func (d *ctxCancelDialer) Dial(network, address string) (net.Conn, error) {
	d.mu.Lock()
	completed := d.completed
	d.mu.Unlock()
	if completed {
		timeout := d.cancelTimeout
		if timeout <= 0 {
			timeout = defaultPostgresReconnectTimeout
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		conn, err := d.base.DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		return d.boundPostConnectConn(ctx, conn), nil
	}
	return d.DialContext(d.hostCtx, network, address)
}

func (d *ctxCancelDialer) DialTimeout(network, address string, timeout time.Duration) (net.Conn, error) {
	d.mu.Lock()
	completed := d.completed
	d.mu.Unlock()
	if completed {
		if d.cancelTimeout > 0 && (timeout <= 0 || d.cancelTimeout < timeout) {
			timeout = d.cancelTimeout
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		conn, err := d.base.DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		return d.boundPostConnectConn(ctx, conn), nil
	}
	ctx, cancel := context.WithTimeout(d.hostCtx, timeout)
	defer cancel()
	return d.DialContext(ctx, network, address)
}

func (d *ctxCancelDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	d.mu.Lock()
	completed := d.completed
	cancelled := d.cancelled
	probe := d.probe
	d.mu.Unlock()
	if completed {
		// Once the initial Connect handshake completes, lib/pq reuses this dialer for
		// out-of-band query cancellation requests. Bound the socket deadline so a peer
		// that accepts the cancel connection without closing cannot strand lib/pq's
		// cancel goroutine waiting for EOF.
		conn, err := d.base.DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		return d.boundPostConnectConn(ctx, conn), nil
	}
	if cancelled {
		if err := d.hostCtx.Err(); err != nil {
			return nil, err
		}
		return nil, context.Canceled
	}
	if err := d.hostCtx.Err(); err != nil {
		return nil, err
	}
	var (
		conn net.Conn
		err  error
	)
	if d.dialHook != nil {
		conn, err = d.dialHook(d.hostCtx, network, address)
	} else {
		conn, err = d.base.DialContext(d.hostCtx, network, address)
	}
	if err != nil {
		return nil, err
	}
	if d.wrapConn != nil {
		conn = d.wrapConn(conn)
	}
	d.mu.Lock()
	if d.cancelled {
		d.mu.Unlock()
		_ = conn.Close()
		if err := d.hostCtx.Err(); err != nil {
			return nil, err
		}
		return nil, context.Canceled
	}
	d.conns = append(d.conns, conn)
	d.mu.Unlock()
	if probe != nil && !probe.track(conn) {
		_ = conn.Close()
		return nil, context.Canceled
	}
	return conn, nil
}

func (d *ctxCancelDialer) cancelActive() {
	d.mu.Lock()
	if d.completed {
		d.mu.Unlock()
		return
	}
	d.cancelled = true
	cancelFn := d.hostCancel
	conns := d.conns
	d.conns = nil
	d.mu.Unlock()
	if cancelFn != nil {
		cancelFn()
	}
	for _, c := range conns {
		_ = c.Close()
	}
}

type trackingNetConn struct {
	net.Conn
	mu      sync.Mutex
	closed  bool
	onClose func()
}

func (c *trackingNetConn) setOnClose(fn func()) {
	c.mu.Lock()
	alreadyClosed := c.closed
	if !alreadyClosed {
		c.onClose = fn
	}
	c.mu.Unlock()
	if alreadyClosed && fn != nil {
		fn()
	}
}

func (c *trackingNetConn) Close() error {
	err := c.Conn.Close()
	c.mu.Lock()
	var fn func()
	if !c.closed {
		c.closed = true
		fn = c.onClose
		c.onClose = nil
	}
	c.mu.Unlock()
	if fn != nil {
		fn()
	}
	return err
}

func (d *ctxCancelDialer) detachAfterConnect() net.Conn {
	d.mu.Lock()
	d.completed = true
	conns := d.conns
	d.conns = nil
	d.probe = nil
	d.mu.Unlock()
	// Close any earlier socket abandoned by lib/pq during SSL fallback (e.g. sslmode=prefer),
	// leaving only the final winning socket open and keeping zero net.Conn references.
	for i := 0; i+1 < len(conns); i++ {
		_ = conns[i].Close()
	}
	if len(conns) == 0 {
		return nil
	}
	return conns[len(conns)-1]
}

type postgresFailoverConnector struct {
	dsn               string
	totalTimeout      time.Duration
	forceReadWrite    bool
	hosts             []pq.Config
	perHostTimeout    time.Duration
	loadBalanceRandom bool
	preferStandby     bool
	dialHook          func(ctx context.Context, network, address string) (net.Conn, error)
	pinMu             sync.RWMutex
	pinnedHost        int
	probeTracker      *probeConnTracker
	liveMu            sync.RWMutex
	aborted           bool
	activeDialers     map[*ctxCancelDialer]struct{}
	liveConns         map[driver.Conn]net.Conn
	driver            driver.Driver
}

func newPostgresFailoverConnector(cfg pq.Config, perHostTimeout time.Duration, pinnedHost int, probeTracker *probeConnTracker) (*postgresFailoverConnector, error) {
	baseConnector, err := pq.NewConnectorConfig(cfg)
	if err != nil {
		return nil, err
	}
	preferStandby := cfg.TargetSessionAttrs == pq.TargetSessionAttrsPreferStandby
	hosts := splitPostgresHostConfigs(cfg)
	for i := range hosts {
		if preferStandby {
			// Handle prefer-standby in the multi-host loop so lib/pq v1.12.3 never enters
			// its single-host restartAll fallback loop after context cancellation.
			hosts[i].TargetSessionAttrs = pq.TargetSessionAttrsStandby
		}
		if _, err := pq.NewConnectorConfig(hosts[i]); err != nil {
			return nil, err
		}
	}
	if perHostTimeout <= 0 && cfg.ConnectTimeout > 0 {
		perHostTimeout = cfg.ConnectTimeout
	}
	return &postgresFailoverConnector{
		hosts:             hosts,
		perHostTimeout:    perHostTimeout,
		loadBalanceRandom: cfg.LoadBalanceHosts == pq.LoadBalanceHostsRandom,
		preferStandby:     preferStandby,
		pinnedHost:        pinnedHost,
		probeTracker:      probeTracker,
		activeDialers:     make(map[*ctxCancelDialer]struct{}),
		liveConns:         make(map[driver.Conn]net.Conn),
		driver:            baseConnector.Driver(),
	}, nil
}

func (c *postgresFailoverConnector) unpin() {
	c.pinMu.Lock()
	c.pinnedHost = -1
	tracker := c.probeTracker
	c.probeTracker = nil
	c.pinMu.Unlock()
	if tracker != nil {
		tracker.release()
	}
}

func (c *postgresFailoverConnector) registerDialer(d *ctxCancelDialer) bool {
	c.liveMu.Lock()
	defer c.liveMu.Unlock()
	if c.aborted {
		return false
	}
	c.activeDialers[d] = struct{}{}
	return true
}

func (c *postgresFailoverConnector) unregisterDialer(d *ctxCancelDialer) {
	c.liveMu.Lock()
	delete(c.activeDialers, d)
	c.liveMu.Unlock()
}

func (c *postgresFailoverConnector) registerLiveConn(dc driver.Conn, nc net.Conn) bool {
	if dc == nil || nc == nil {
		return true
	}
	c.liveMu.Lock()
	if c.aborted {
		c.liveMu.Unlock()
		return false
	}
	c.liveConns[dc] = nc
	c.liveMu.Unlock()
	return true
}

func (c *postgresFailoverConnector) unregisterLiveConn(dc driver.Conn) {
	if dc == nil {
		return
	}
	c.liveMu.Lock()
	delete(c.liveConns, dc)
	c.liveMu.Unlock()
}

func (c *postgresFailoverConnector) abortAll() {
	c.liveMu.Lock()
	c.aborted = true
	dialers := make([]*ctxCancelDialer, 0, len(c.activeDialers))
	for d := range c.activeDialers {
		dialers = append(dialers, d)
	}
	c.activeDialers = make(map[*ctxCancelDialer]struct{})
	conns := make([]net.Conn, 0, len(c.liveConns))
	for _, nc := range c.liveConns {
		conns = append(conns, nc)
	}
	c.liveConns = make(map[driver.Conn]net.Conn)
	c.liveMu.Unlock()

	c.pinMu.Lock()
	tracker := c.probeTracker
	c.probeTracker = nil
	c.pinMu.Unlock()
	if tracker != nil {
		tracker.abort()
	}
	for _, d := range dialers {
		d.cancelActive()
	}
	for _, nc := range conns {
		_ = nc.Close()
	}
}

func (c *postgresFailoverConnector) rawConnFor(dc any) net.Conn {
	driverConn, ok := dc.(driver.Conn)
	if !ok || driverConn == nil {
		return nil
	}
	c.liveMu.RLock()
	nc := c.liveConns[driverConn]
	c.liveMu.RUnlock()
	return nc
}

func normalizeConnectErr(err error) error {
	if err != nil && errors.Is(err, driver.ErrBadConn) {
		return fmt.Errorf("postgres connection closed during startup: %s", err.Error())
	}
	return err
}

func (c *postgresFailoverConnector) connectHost(ctx context.Context, hostCfg pq.Config, perHostTimeout time.Duration, tracker *probeConnTracker, verifyResponsive bool) (driver.Conn, error) {
	var (
		hostCtx    context.Context
		hostCancel context.CancelFunc
	)
	if perHostTimeout > 0 {
		hostCtx, hostCancel = context.WithTimeout(ctx, perHostTimeout)
	} else {
		hostCtx, hostCancel = context.WithCancel(ctx)
	}
	defer hostCancel()

	var (
		trackedMu   sync.Mutex
		trackedList []*trackingNetConn
	)
	dialer := &ctxCancelDialer{
		hostCtx:       hostCtx,
		hostCancel:    hostCancel,
		cancelTimeout: perHostTimeout,
		dialHook:      c.dialHook,
		probe:         tracker,
		wrapConn: func(nc net.Conn) net.Conn {
			tc := &trackingNetConn{Conn: nc}
			trackedMu.Lock()
			trackedList = append(trackedList, tc)
			trackedMu.Unlock()
			return tc
		},
	}
	if !c.registerDialer(dialer) {
		return nil, context.Canceled
	}
	defer c.unregisterDialer(dialer)

	stop := context.AfterFunc(hostCtx, dialer.cancelActive)
	pqConnector, err := pq.NewConnectorConfig(hostCfg)
	if err != nil {
		stop()
		return nil, err
	}
	pqConnector.Dialer(dialer)

	conn, err := pqConnector.Connect(hostCtx)
	if err == nil && verifyResponsive {
		if pinger, ok := conn.(driver.Pinger); ok {
			if pingErr := pinger.Ping(hostCtx); pingErr != nil {
				ctxErr := hostCtx.Err()
				stop()
				_ = conn.Close()
				dialer.cancelActive()
				if ctxErr != nil {
					return nil, ctxErr
				}
				return nil, normalizeConnectErr(pingErr)
			}
		}
	}
	stopped := stop()
	if err != nil {
		ctxErr := hostCtx.Err()
		dialer.cancelActive()
		if ctxErr != nil {
			return nil, ctxErr
		}
		return nil, normalizeConnectErr(err)
	}
	if !stopped {
		_ = conn.Close()
		if ctxErr := hostCtx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, context.Canceled
	}
	rawConn := dialer.detachAfterConnect()
	if rawConn != nil {
		if !c.registerLiveConn(conn, rawConn) {
			_ = rawConn.Close()
			_ = conn.Close()
			return nil, context.Canceled
		}
		if tc, ok := rawConn.(*trackingNetConn); ok {
			tc.setOnClose(func() {
				c.unregisterLiveConn(conn)
			})
		}
	}
	_ = trackedList
	return conn, nil
}

func (c *postgresFailoverConnector) hostOrder() []int {
	n := len(c.hosts)
	if c.loadBalanceRandom && n > 1 {
		return rand.Perm(n)
	}
	order := make([]int, n)
	for i := 0; i < n; i++ {
		order[i] = i
	}
	return order
}

func postgresConnectorPerHostTimeout(totalTimeout time.Duration, cfg pq.Config) time.Duration {
	hostCount := 1 + len(cfg.Multi)
	if totalTimeout > 0 {
		return postgresPerHostProbeBudget(totalTimeout, hostCount, cfg.ConnectTimeout)
	}
	return cfg.ConnectTimeout
}

func (c *postgresFailoverConnector) resolveHosts() ([]pq.Config, time.Duration, bool, bool, error) {
	if c.dsn == "" {
		return c.hosts, c.perHostTimeout, c.loadBalanceRandom, c.preferStandby, nil
	}
	cfg, _, err := buildPostgresConfig(c.dsn, c.totalTimeout, c.forceReadWrite)
	if err != nil {
		return nil, 0, false, false, err
	}
	preferStandby := cfg.TargetSessionAttrs == pq.TargetSessionAttrsPreferStandby
	hosts := splitPostgresHostConfigs(cfg)
	for i := range hosts {
		if preferStandby {
			hosts[i].TargetSessionAttrs = pq.TargetSessionAttrsStandby
		}
	}
	return hosts, postgresConnectorPerHostTimeout(c.totalTimeout, cfg), cfg.LoadBalanceHosts == pq.LoadBalanceHostsRandom, preferStandby, nil
}

func (c *postgresFailoverConnector) Connect(ctx context.Context) (driver.Conn, error) {
	c.pinMu.RLock()
	pinned := c.pinnedHost
	tracker := c.probeTracker
	c.pinMu.RUnlock()
	if pinned >= 0 && pinned < len(c.hosts) {
		return c.connectHost(ctx, c.hosts[pinned], c.perHostTimeout, tracker, true)
	}

	hosts, perHostTimeout, loadBalanceRandom, preferStandby, err := c.resolveHosts()
	if err != nil {
		return nil, err
	}
	n := len(hosts)
	var order []int
	if loadBalanceRandom && n > 1 {
		order = rand.Perm(n)
	} else {
		order = make([]int, n)
		for i := 0; i < n; i++ {
			order[i] = i
		}
	}
	passes := []pq.TargetSessionAttrs{""}
	if preferStandby {
		passes = []pq.TargetSessionAttrs{pq.TargetSessionAttrsStandby, pq.TargetSessionAttrsAny}
	}
	var errs []error
	for _, tsaOverride := range passes {
		if err := ctx.Err(); err != nil {
			break
		}
		errs = errs[:0]
		for _, idx := range order {
			if err := ctx.Err(); err != nil {
				break
			}
			hostCfg := hosts[idx]
			if tsaOverride != "" {
				hostCfg.TargetSessionAttrs = tsaOverride
			}
			conn, err := c.connectHost(ctx, hostCfg, perHostTimeout, tracker, true)
			if err == nil {
				return conn, nil
			}
			errs = append(errs, fmt.Errorf("connecting to %s:%d: %w", hostCfg.Host, hostCfg.Port, err))
		}
	}
	if len(errs) == 0 && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if n == 1 && len(errs) == 1 {
		return nil, errors.Unwrap(errs[0])
	}
	return nil, fmt.Errorf("pq: could not connect to any of the hosts:\n%w", errors.Join(errs...))
}

func (c *postgresFailoverConnector) Driver() driver.Driver {
	return c.driver
}

func postgresPerHostProbeBudget(totalTimeout time.Duration, hostCount int, cfgConnectTimeout time.Duration) time.Duration {
	if totalTimeout > 0 && totalTimeout < time.Second {
		if hostCount <= 1 {
			return totalTimeout
		}
		perHost := totalTimeout / time.Duration(hostCount)
		if perHost <= 0 {
			return totalTimeout
		}
		return perHost
	}
	if cfgConnectTimeout > 0 {
		return cfgConnectTimeout
	}
	return postgresPerHostConnectTimeout(totalTimeout, hostCount)
}

func openPostgresDB(dsn string, totalTimeout time.Duration, forceReadWrite bool) (*sql.DB, *postgresFailoverConnector, time.Duration, error) {
	cfg, attemptBudget, err := buildPostgresConfig(dsn, totalTimeout, forceReadWrite)
	if err != nil {
		return nil, nil, 0, err
	}
	perHostTimeout := postgresConnectorPerHostTimeout(totalTimeout, cfg)
	connector, err := newPostgresFailoverConnector(cfg, perHostTimeout, -1, nil)
	if err != nil {
		return nil, nil, 0, err
	}
	connector.dsn = dsn
	connector.totalTimeout = totalTimeout
	connector.forceReadWrite = forceReadWrite
	return sql.OpenDB(connector), connector, attemptBudget, nil
}

func (s *Store) initPool(db *sql.DB) {
	s.initPoolWithConnector(db, nil)
}

func (s *Store) initPoolWithConnector(db *sql.DB, connector *postgresFailoverConnector) {
	s.dbMu.Lock()
	defer s.dbMu.Unlock()
	s.nextPoolGen++
	s.dbPool = &managedDB{
		db:        db,
		connector: connector,
		gen:       s.nextPoolGen,
		onClose:   s.forgetRetiredPool,
	}
	s.db = db
}

func (s *Store) forgetRetiredPool(pool *managedDB) {
	s.dbMu.Lock()
	delete(s.retiredPools, pool)
	s.dbMu.Unlock()
}

func (s *Store) acquireDB() (*managedDB, func()) {
	s.dbMu.RLock()
	pool := s.dbPool
	if pool != nil {
		pool.mu.Lock()
		if !pool.closed {
			pool.refs++
			pool.mu.Unlock()
			s.dbMu.RUnlock()
			return pool, pool.release
		}
		pool.mu.Unlock()
		s.dbMu.RUnlock()
		return pool, func() {}
	}
	db := s.db
	s.dbMu.RUnlock()
	return &managedDB{db: db, gen: 0}, func() {}
}

func (s *Store) currentPoolGen() uint64 {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	if s.dbPool != nil {
		return s.dbPool.gen
	}
	return 0
}

func (s *Store) cacheKeyPrefix(poolGen uint64) string {
	return fmt.Sprintf("g%d:", poolGen)
}

func (s *Store) scopedCacheKey(poolGen uint64, endpointKey string, p *paging.EndpointStatusParams) string {
	return s.cacheKeyPrefix(poolGen) + generateCacheKey(endpointKey, p)
}

func (s *Store) effectiveReconnectTimeout() time.Duration {
	if s.reconnectTimeout > 0 {
		return s.reconnectTimeout
	}
	return defaultPostgresReconnectTimeout
}

func (s *Store) effectiveReconnectBudget() time.Duration {
	timeout := s.effectiveReconnectTimeout()
	if s.driver == "postgres" && s.openDBFunc == nil {
		if _, budget, err := buildPostgresConfig(s.path, timeout, true); err == nil && budget > timeout {
			return budget
		}
	}
	return timeout
}

func (s *Store) lifecycleContext() context.Context {
	s.dbMu.Lock()
	defer s.dbMu.Unlock()
	if s.closeCtx == nil {
		s.closeCtx, s.closeCancel = context.WithCancel(context.Background())
		if s.closed {
			s.closeCancel()
		}
	}
	return s.closeCtx
}

func (s *Store) probeSingleReconnectTarget(openFn func() (*sql.DB, error), budget time.Duration, onTimeout func()) *sql.DB {
	type probeResult struct {
		db *sql.DB
	}
	lifecycleCtx := s.lifecycleContext()
	if lifecycleCtx.Err() != nil {
		return nil
	}
	probeCh := make(chan probeResult, 1)
	ctx, cancel := context.WithTimeout(lifecycleCtx, budget)
	go func() {
		defer close(probeCh)
		openedDB, openErr := openFn()
		if openErr != nil {
			logr.Errorf("[sql.reconnectOnReadOnly] Failed to open new PostgreSQL connection pool: %s", openErr.Error())
			probeCh <- probeResult{}
			return
		}
		if pingErr := openedDB.PingContext(ctx); pingErr != nil {
			_ = openedDB.Close()
			logr.Errorf("[sql.reconnectOnReadOnly] Failed to ping new PostgreSQL connection pool: %s", pingErr.Error())
			probeCh <- probeResult{}
			return
		}
		if checkErr := s.checkPostgresWritable(ctx, openedDB); checkErr != nil {
			_ = openedDB.Close()
			logr.Warnf("[sql.reconnectOnReadOnly] New PostgreSQL connection pool is not writable yet: %s", checkErr.Error())
			probeCh <- probeResult{}
			return
		}
		probeCh <- probeResult{db: openedDB}
	}()

	var newDB *sql.DB
	select {
	case res := <-probeCh:
		newDB = res.db
	case <-ctx.Done():
		if lifecycleCtx.Err() == nil {
			logr.Errorf("[sql.reconnectOnReadOnly] Timed out reconnecting PostgreSQL connection pool after %s", budget)
		}
		if onTimeout != nil {
			onTimeout()
		}
		go func() {
			if res, ok := <-probeCh; ok && res.db != nil {
				_ = res.db.Close()
			}
		}()
	}
	cancel()
	return newDB
}

func (s *Store) openAndVerifyReconnectPool(budget time.Duration) (*sql.DB, *postgresFailoverConnector) {
	if s.lifecycleContext().Err() != nil {
		return nil, nil
	}
	if s.openDBFunc != nil {
		return s.probeSingleReconnectTarget(func() (*sql.DB, error) {
			return s.openDBFunc(s.driver, s.path)
		}, budget, nil), nil
	}
	if s.driver != "postgres" {
		return s.probeSingleReconnectTarget(func() (*sql.DB, error) {
			return sql.Open(s.driver, s.path)
		}, budget, nil), nil
	}
	timeout := s.effectiveReconnectTimeout()
	cfg, _, err := buildPostgresConfig(s.path, timeout, true)
	if err != nil {
		logr.Errorf("[sql.reconnectOnReadOnly] Failed to parse PostgreSQL DSN: %s", err.Error())
		return nil, nil
	}
	hostCount := 1 + len(cfg.Multi)
	perHostBudget := postgresPerHostProbeBudget(timeout, hostCount, cfg.ConnectTimeout)
	order := make([]int, hostCount)
	if cfg.LoadBalanceHosts == pq.LoadBalanceHostsRandom && hostCount > 1 {
		order = rand.Perm(hostCount)
	} else {
		for idx := 0; idx < hostCount; idx++ {
			order[idx] = idx
		}
	}
	for _, hostIdx := range order {
		if s.lifecycleContext().Err() != nil {
			return nil, nil
		}
		tracker := &probeConnTracker{}
		connector, connErr := newPostgresFailoverConnector(cfg, perHostBudget, hostIdx, tracker)
		if connErr != nil {
			logr.Errorf("[sql.reconnectOnReadOnly] Failed to build PostgreSQL connector: %s", connErr.Error())
			continue
		}
		connector.dsn = s.path
		connector.totalTimeout = timeout
		connector.forceReadWrite = true
		abortCandidate := func() {
			tracker.abort()
			connector.abortAll()
		}
		db := s.probeSingleReconnectTarget(func() (*sql.DB, error) {
			return sql.OpenDB(connector), nil
		}, perHostBudget, abortCandidate)
		if db != nil {
			connector.unpin()
			return db, connector
		}
		abortCandidate()
	}
	return nil, nil
}

func (s *Store) checkPostgresWritable(ctx context.Context, q queryRower) error {
	if s.verifyWritableFunc != nil {
		return s.verifyWritableFunc(ctx, q)
	}
	return verifyPostgresWritableQueryer(ctx, q)
}

func (s *Store) currentTime() time.Time {
	if s.nowFunc != nil {
		return s.nowFunc()
	}
	return time.Now()
}

func (s *Store) ensureWriteConn(pool *managedDB, conn **sql.Conn) error {
	if *conn != nil {
		return nil
	}
	nextConn, err := pool.db.Conn(context.Background())
	if err != nil {
		return err
	}
	*conn = nextConn
	return nil
}

func isRetryableBadConnErr(err error) bool {
	return errors.Is(err, driver.ErrBadConn) || errors.Is(err, sql.ErrConnDone)
}

func (s *Store) beginWriteTx(pool *managedDB, conn **sql.Conn) (*sql.Tx, error) {
	if err := s.ensureWriteConn(pool, conn); err != nil {
		return nil, err
	}
	var tx *sql.Tx
	var err error
	for i := 0; i <= maxBadConnRetries; i++ {
		tx, err = (*conn).BeginTx(context.Background(), nil)
		if !isRetryableBadConnErr(err) {
			return tx, err
		}
		_ = (*conn).Close()
		*conn = nil
		if i == maxBadConnRetries {
			return nil, err
		}
		nextConn, connErr := pool.db.Conn(context.Background())
		if connErr != nil {
			return nil, connErr
		}
		*conn = nextConn
	}
	return tx, err
}

func (s *Store) execWriteOnConn(pool *managedDB, conn **sql.Conn, query string, args ...any) (sql.Result, error) {
	if err := s.ensureWriteConn(pool, conn); err != nil {
		return nil, err
	}
	var res sql.Result
	var err error
	for i := 0; i <= maxBadConnRetries; i++ {
		res, err = (*conn).ExecContext(context.Background(), query, args...)
		if !isRetryableBadConnErr(err) {
			return res, err
		}
		_ = (*conn).Close()
		*conn = nil
		if i == maxBadConnRetries {
			return nil, err
		}
		nextConn, connErr := pool.db.Conn(context.Background())
		if connErr != nil {
			return nil, connErr
		}
		*conn = nextConn
	}
	return res, err
}

func (s *Store) queryWriteOnConn(pool *managedDB, conn **sql.Conn, query string, args ...any) (*sql.Rows, error) {
	if err := s.ensureWriteConn(pool, conn); err != nil {
		return nil, err
	}
	var rows *sql.Rows
	var err error
	for i := 0; i <= maxBadConnRetries; i++ {
		rows, err = (*conn).QueryContext(context.Background(), query, args...)
		if !isRetryableBadConnErr(err) {
			return rows, err
		}
		_ = (*conn).Close()
		*conn = nil
		if i == maxBadConnRetries {
			return nil, err
		}
		nextConn, connErr := pool.db.Conn(context.Background())
		if connErr != nil {
			return nil, connErr
		}
		*conn = nextConn
	}
	return rows, err
}

func (s *Store) probeErrorReadOnlyBounded(failedPool *managedDB, failedConn *sql.Conn, release func(), err error) (bool, bool) {
	if isPostgresReadOnlyCode(err) {
		return true, false
	}
	if !isPostgresFeatureNotSupportedCode(err) {
		return false, false
	}
	if failedConn == nil {
		return false, false
	}
	var rawConn net.Conn
	if failedPool != nil {
		_ = failedConn.Raw(func(driverConn any) error {
			rawConn = failedPool.rawConnFor(driverConn)
			return nil
		})
	}
	timeout := s.effectiveReconnectTimeout()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	probeCh := make(chan error, 1)
	go func() {
		defer close(probeCh)
		probeCh <- s.checkPostgresWritable(ctx, failedConn)
	}()

	select {
	case probeErr := <-probeCh:
		cancel()
		return errors.Is(probeErr, errPostgresReadOnly), false
	case <-ctx.Done():
		cancel()
		if rawConn != nil {
			// Force-close the stalled TCP socket so lib/pq's read returns immediately
			// rather than leaking the goroutine and holding the retired pool ref open.
			_ = rawConn.Close()
		}
		go func() {
			<-probeCh
			if failedConn != nil {
				_ = failedConn.Close()
			}
			if release != nil {
				release()
			}
		}()
		return false, true
	}
}

func (s *Store) withWriteConn(fn func(pool *managedDB, conn **sql.Conn) error) error {
	pool, release := s.acquireDB()
	conn, err := pool.db.Conn(context.Background())
	if err != nil {
		reconnected, cleanupDelegated := s.reconnectOnReadOnlyWithCleanup(pool, nil, release, err)
		if !cleanupDelegated {
			release()
		}
		if reconnected {
			return s.runWriteConnOnce(fn)
		}
		return err
	}
	err = fn(pool, &conn)
	var reconnected bool
	var cleanupDelegated bool
	if err != nil {
		reconnected, cleanupDelegated = s.reconnectOnReadOnlyWithCleanup(pool, conn, release, err)
	}
	if !cleanupDelegated {
		if conn != nil {
			_ = conn.Close()
		}
		release()
	}
	if reconnected {
		return s.runWriteConnOnce(fn)
	}
	return err
}

func (s *Store) runWriteConnOnce(fn func(pool *managedDB, conn **sql.Conn) error) error {
	pool, release := s.acquireDB()
	defer release()
	conn, err := pool.db.Conn(context.Background())
	if err != nil {
		return err
	}
	defer func() {
		if conn != nil {
			_ = conn.Close()
		}
	}()
	return fn(pool, &conn)
}

func (s *Store) reconnectOnReadOnly(failedPool *managedDB, failedConn *sql.Conn, err error) bool {
	reconnected, _ := s.reconnectOnReadOnlyWithCleanup(failedPool, failedConn, nil, err)
	return reconnected
}

func (s *Store) reconnectOnReadOnlyWithCleanup(failedPool *managedDB, failedConn *sql.Conn, release func(), err error) (bool, bool) {
	if s.driver != "postgres" || failedPool == nil || !isPostgresReadOnlyCandidate(err) {
		return false, false
	}
	isReadOnly, cleanupDelegated := s.probeErrorReadOnlyBounded(failedPool, failedConn, release, err)
	if !isReadOnly {
		return false, cleanupDelegated
	}

	budget := s.effectiveReconnectBudget()

	s.reconnectMu.Lock()
	s.dbMu.RLock()
	closed := s.closed
	current := s.dbPool
	s.dbMu.RUnlock()
	if closed {
		s.reconnectMu.Unlock()
		return false, cleanupDelegated
	}
	if current != failedPool {
		s.reconnectMu.Unlock()
		return true, cleanupDelegated
	}
	if attempt := s.inFlightReconnect; attempt != nil {
		s.reconnectMu.Unlock()
		timer := time.NewTimer(budget)
		defer timer.Stop()
		select {
		case <-attempt.done:
			return attempt.ok, cleanupDelegated
		case <-timer.C:
			return false, cleanupDelegated
		}
	}

	now := s.currentTime()
	if s.reconnectCooldown > 0 && !s.lastReconnectAttempt.IsZero() && now.Sub(s.lastReconnectAttempt) < s.reconnectCooldown {
		s.reconnectMu.Unlock()
		return false, cleanupDelegated
	}
	s.lastReconnectAttempt = now
	attempt := &reconnectAttempt{done: make(chan struct{})}
	s.inFlightReconnect = attempt
	s.reconnectMu.Unlock()

	newDB, newConnector := s.openAndVerifyReconnectPool(budget)

	var oldPool *managedDB
	ok := false

	s.reconnectMu.Lock()
	if newDB != nil {
		s.dbMu.Lock()
		if !s.closed {
			if s.dbPool == failedPool {
				s.nextPoolGen++
				oldPool = s.dbPool
				if oldPool != nil {
					if s.retiredPools == nil {
						s.retiredPools = make(map[*managedDB]struct{})
					}
					s.retiredPools[oldPool] = struct{}{}
				}
				s.dbPool = &managedDB{
					db:        newDB,
					connector: newConnector,
					gen:       s.nextPoolGen,
					onClose:   s.forgetRetiredPool,
				}
				s.db = newDB
				newDB = nil
				ok = true
			} else {
				ok = true
			}
		}
		s.dbMu.Unlock()
		if ok {
			s.lastReconnectAttempt = time.Time{}
			if s.writeThroughCache != nil {
				_ = s.writeThroughCache.DeleteKeysByPattern("*")
			}
		}
	}
	attempt.ok = ok
	if s.inFlightReconnect == attempt {
		s.inFlightReconnect = nil
	}
	close(attempt.done)
	s.reconnectMu.Unlock()

	if newDB != nil {
		if newConnector != nil {
			newConnector.abortAll()
		}
		_ = newDB.Close()
	}
	if oldPool != nil {
		logr.Infof("[sql.reconnectOnReadOnly] Reconnected PostgreSQL connection pool after read-only/recovery error")
		oldPool.retire(s.effectiveReconnectTimeout())
	}
	return ok, cleanupDelegated
}
