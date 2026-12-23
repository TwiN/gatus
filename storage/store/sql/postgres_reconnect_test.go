package sql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TwiN/gatus/v5/alerting/alert"
	"github.com/TwiN/gatus/v5/config/endpoint"
	"github.com/TwiN/gatus/v5/config/suite"
	"github.com/TwiN/gatus/v5/storage/store/common/paging"
	"github.com/TwiN/gocache/v2"
	"github.com/lib/pq"
)

type failoverMockState struct {
	mu                sync.Mutex
	inRecovery        bool
	defaultTxReadOnly string
	txReadOnly        string
	readOnlyErr       error
	failOnEventInsert bool
	stallPing         bool
	ignoreCtxOnPing   bool
	unblockPing       chan struct{}
	latePingSuccess   bool
	stallRoleProbe    bool
	unblockRoleProbe  chan struct{}
	badConnOnce       int32
	beginBadConn      bool
	execBadConn       bool
	endpointGroup     string
	endpointName      string
	onEndpointQuery   func()
	beginCount        int
	writeCount        int
	closedConns       int32
}

type failoverMockConnector struct {
	state *failoverMockState
}

func (c *failoverMockConnector) Connect(context.Context) (driver.Conn, error) {
	return &failoverMockConn{state: c.state}, nil
}

func (c *failoverMockConnector) Driver() driver.Driver { return nil }

type sequenceConnector struct {
	mu     sync.Mutex
	states []*failoverMockState
	idx    int
}

func (c *sequenceConnector) Connect(context.Context) (driver.Conn, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	state := c.states[len(c.states)-1]
	if c.idx < len(c.states) {
		state = c.states[c.idx]
		c.idx++
	}
	return &failoverMockConn{state: state}, nil
}

func (c *sequenceConnector) Driver() driver.Driver { return nil }

type failoverMockConn struct {
	state *failoverMockState
}

func (c *failoverMockConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *failoverMockConn) Close() error {
	atomic.AddInt32(&c.state.closedConns, 1)
	return nil
}

func (c *failoverMockConn) Begin() (driver.Tx, error) {
	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	c.state.beginCount++
	if c.state.beginBadConn && atomic.CompareAndSwapInt32(&c.state.badConnOnce, 0, 1) {
		return nil, driver.ErrBadConn
	}
	if c.state.readOnlyErr != nil && !c.state.failOnEventInsert {
		return nil, c.state.readOnlyErr
	}
	return &failoverMockTx{}, nil
}

func (c *failoverMockConn) Ping(ctx context.Context) error {
	c.state.mu.Lock()
	stall := c.state.stallPing
	ignoreCtx := c.state.ignoreCtxOnPing
	unblock := c.state.unblockPing
	lateSuccess := c.state.latePingSuccess
	c.state.mu.Unlock()
	if ignoreCtx {
		if unblock != nil {
			<-unblock
		}
		if lateSuccess {
			return nil
		}
		return errors.New("unblocked late")
	}
	if stall {
		<-ctx.Done()
		return ctx.Err()
	}
	return nil
}

func (c *failoverMockConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	if c.state.execBadConn && atomic.CompareAndSwapInt32(&c.state.badConnOnce, 0, 1) {
		return nil, driver.ErrBadConn
	}
	q := strings.ToUpper(strings.TrimSpace(query))
	if c.state.readOnlyErr != nil {
		if !c.state.failOnEventInsert || strings.Contains(q, "ENDPOINT_EVENTS") {
			return nil, c.state.readOnlyErr
		}
	}
	c.state.writeCount++
	return driver.RowsAffected(1), nil
}

func (c *failoverMockConn) QueryContext(ctx context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	c.state.mu.Lock()
	hook := c.state.onEndpointQuery
	inRecovery := c.state.inRecovery
	stallProbe := c.state.stallRoleProbe
	unblockProbe := c.state.unblockRoleProbe
	defaultRO := c.state.defaultTxReadOnly
	if defaultRO == "" {
		defaultRO = "off"
	}
	txRO := c.state.txReadOnly
	if txRO == "" {
		txRO = "off"
	}
	readOnlyErr := c.state.readOnlyErr
	failOnEventInsert := c.state.failOnEventInsert
	epGroup := c.state.endpointGroup
	if epGroup == "" {
		epGroup = "core"
	}
	epName := c.state.endpointName
	if epName == "" {
		epName = "api"
	}
	c.state.mu.Unlock()

	q := strings.ToUpper(strings.TrimSpace(query))
	if strings.Contains(q, "PG_IS_IN_RECOVERY") {
		if stallProbe {
			if unblockProbe != nil {
				<-unblockProbe
			}
			return nil, errors.New("probe unblocked late")
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return &singleRow{
			cols: []string{"pg_is_in_recovery", "default_transaction_read_only", "transaction_read_only"},
			vals: []driver.Value{inRecovery, defaultRO, txRO},
		}, nil
	}
	if strings.Contains(q, "SELECT ENDPOINT_ID, ENDPOINT_GROUP, ENDPOINT_NAME") {
		if hook != nil {
			hook()
		}
		return &singleRow{
			cols: []string{"endpoint_id", "endpoint_group", "endpoint_name"},
			vals: []driver.Value{int64(1), epGroup, epName},
		}, nil
	}
	if strings.Contains(q, "RETURNING") {
		if readOnlyErr != nil && !failOnEventInsert {
			return nil, readOnlyErr
		}
		c.state.mu.Lock()
		c.state.writeCount++
		c.state.mu.Unlock()
		return &singleRow{cols: []string{"id"}, vals: []driver.Value{int64(1)}}, nil
	}
	if strings.Contains(q, "SELECT COUNT") {
		return &singleRow{cols: []string{"count"}, vals: []driver.Value{int64(0)}}, nil
	}
	if strings.Contains(q, "SELECT ENDPOINT_ID FROM ENDPOINTS") {
		return &singleRow{cols: []string{"endpoint_id"}, vals: []driver.Value{int64(1)}}, nil
	}
	if strings.Contains(q, "SELECT SUITE_ID FROM SUITES") {
		return &singleRow{cols: []string{"suite_id"}, vals: []driver.Value{int64(1)}}, nil
	}
	if strings.Contains(q, "SELECT EXTRACT") || strings.Contains(q, "OLDEST") || strings.Contains(q, "MIN(") {
		return &singleRow{cols: []string{"val"}, vals: []driver.Value{int64(0)}}, nil
	}
	return &emptyRows{cols: []string{"col"}}, nil
}

type failoverMockTx struct{}

func (t *failoverMockTx) Commit() error   { return nil }
func (t *failoverMockTx) Rollback() error { return nil }

type singleRow struct {
	cols []string
	vals []driver.Value
	done bool
}

func (r *singleRow) Columns() []string { return r.cols }
func (r *singleRow) Close() error      { return nil }
func (r *singleRow) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	copy(dest, r.vals)
	return nil
}

type emptyRows struct{ cols []string }

func (r *emptyRows) Columns() []string         { return r.cols }
func (r *emptyRows) Close() error              { return nil }
func (r *emptyRows) Next([]driver.Value) error { return io.EOF }

func newFailoverTestStore(state *failoverMockState, openFn func(driver, path string) (*sql.DB, error)) *Store {
	store := &Store{
		driver:                 "postgres",
		path:                   "postgres://standby.local:5432,primary.local:5432/gatus?sslmode=disable",
		reconnectCooldown:      5 * time.Second,
		reconnectTimeout:       5 * time.Second,
		maximumNumberOfResults: 100,
		maximumNumberOfEvents:  50,
		openDBFunc:             openFn,
	}
	store.initPool(sql.OpenDB(&failoverMockConnector{state: state}))
	return store
}

func TestBuildPostgresConfigPreservesQuotedPasswordAndSetsWritableOptions(t *testing.T) {
	cfg, budget, err := buildPostgresConfig("postgres://user:pass@a,b/gatus?sslmode=disable&connect_timeout=0", 5*time.Second, true)
	if err != nil {
		t.Fatalf("buildPostgresConfig URI failed: %v", err)
	}
	if cfg.TargetSessionAttrs != "read-write" {
		t.Fatalf("expected TargetSessionAttrs=read-write, got %q", cfg.TargetSessionAttrs)
	}
	if cfg.ConnectTimeout != 2*time.Second {
		t.Fatalf("expected per-host ConnectTimeout=2s for 2-host DSN, got %v", cfg.ConnectTimeout)
	}
	if budget < 6*time.Second {
		t.Fatalf("expected attempt budget to cover both hosts plus probe (>=6s), got %v", budget)
	}
	if len(cfg.Multi) != 1 || cfg.Host != "a" || cfg.Multi[0].Host != "b" {
		t.Fatalf("expected multi-host config [a, b], got host=%q multi=%+v", cfg.Host, cfg.Multi)
	}
	if _, err := pq.NewConnectorConfig(cfg); err != nil {
		t.Fatalf("pq.NewConnectorConfig rejected built URI config: %v", err)
	}

	kw := "host=a,b dbname=gatus password = 'x target_session_attrs=any y' target_session_attrs=prefer-standby"
	cfgKW, budgetKW, err := buildPostgresConfig(kw, 5*time.Second, true)
	if err != nil {
		t.Fatalf("buildPostgresConfig keyword DSN failed: %v", err)
	}
	if cfgKW.Password != "x target_session_attrs=any y" {
		t.Fatalf("expected quoted password preserved intact, got %q", cfgKW.Password)
	}
	if cfgKW.TargetSessionAttrs != "read-write" {
		t.Fatalf("expected TargetSessionAttrs overridden to read-write, got %q", cfgKW.TargetSessionAttrs)
	}
	if cfgKW.ConnectTimeout != 2*time.Second {
		t.Fatalf("expected per-host ConnectTimeout=2s for 2-host keyword DSN, got %v", cfgKW.ConnectTimeout)
	}
	if budgetKW < 6*time.Second {
		t.Fatalf("expected keyword attempt budget >=6s, got %v", budgetKW)
	}
	if _, err := pq.NewConnectorConfig(cfgKW); err != nil {
		t.Fatalf("pq.NewConnectorConfig rejected built keyword config: %v", err)
	}

	split := splitPostgresHostConfigs(cfgKW)
	if len(split) != 2 || split[0].Host != "a" || split[1].Host != "b" || len(split[0].Multi) != 0 || len(split[1].Multi) != 0 {
		t.Fatalf("expected splitPostgresHostConfigs to isolate each host cleanly, got %+v", split)
	}
}

func TestVerifyPostgresWritableRejectsStandbyAndReadOnlySession(t *testing.T) {
	ctx := context.Background()

	standbyDB := sql.OpenDB(&failoverMockConnector{state: &failoverMockState{inRecovery: true}})
	defer standbyDB.Close()
	if err := verifyPostgresWritableQueryer(ctx, standbyDB); !errors.Is(err, errPostgresReadOnly) {
		t.Fatalf("expected errPostgresReadOnly for standby, got %v", err)
	}

	defaultRODB := sql.OpenDB(&failoverMockConnector{state: &failoverMockState{inRecovery: false, defaultTxReadOnly: "on"}})
	defer defaultRODB.Close()
	if err := verifyPostgresWritableQueryer(ctx, defaultRODB); !errors.Is(err, errPostgresReadOnly) {
		t.Fatalf("expected errPostgresReadOnly for default_transaction_read_only=on, got %v", err)
	}

	txRODB := sql.OpenDB(&failoverMockConnector{state: &failoverMockState{inRecovery: false, txReadOnly: "on"}})
	defer txRODB.Close()
	if err := verifyPostgresWritableQueryer(ctx, txRODB); !errors.Is(err, errPostgresReadOnly) {
		t.Fatalf("expected errPostgresReadOnly for transaction_read_only=on, got %v", err)
	}

	writableDB := sql.OpenDB(&failoverMockConnector{state: &failoverMockState{inRecovery: false}})
	defer writableDB.Close()
	if err := verifyPostgresWritableQueryer(ctx, writableDB); err != nil {
		t.Fatalf("expected writable primary to pass, got %v", err)
	}
}

func TestReconnectProbesExactFailedConnInMixedPoolOnLocalized0A000(t *testing.T) {
	germanRecoveryErr := &pq.Error{
		Code:    "0A000",
		Message: "Transaktionsmodus Lesen-Schreiben kann während Recovery nicht gesetzt werden",
	}
	// First connection in the pool is a demoted standby; subsequent connections
	// are already on a writable primary. Probing the exact failed *sql.Conn must
	// still observe inRecovery=true and trigger failover reconnect.
	standbyConnState := &failoverMockState{readOnlyErr: germanRecoveryErr, inRecovery: true}
	primaryConnState := &failoverMockState{inRecovery: false}
	newPrimaryState := &failoverMockState{inRecovery: false}

	var openCalls int32
	store := &Store{
		driver:                 "postgres",
		path:                   "postgres://a:5432,b:5432/gatus?sslmode=disable",
		reconnectCooldown:      0,
		reconnectTimeout:       5 * time.Second,
		maximumNumberOfResults: 100,
		maximumNumberOfEvents:  50,
		openDBFunc: func(_, _ string) (*sql.DB, error) {
			atomic.AddInt32(&openCalls, 1)
			return sql.OpenDB(&failoverMockConnector{state: newPrimaryState}), nil
		},
	}
	store.initPool(sql.OpenDB(&sequenceConnector{states: []*failoverMockState{standbyConnState, primaryConnState}}))
	defer store.Close()

	ep := &endpoint.Endpoint{Name: "api", Group: "core"}
	if err := store.InsertEndpointResult(ep, &endpoint.Result{Success: true, Timestamp: time.Now()}); err != nil {
		t.Fatalf("expected localized 0A000 on mixed-pool standby conn to reconnect and succeed, got %v", err)
	}
	if got := atomic.LoadInt32(&openCalls); got != 1 {
		t.Fatalf("expected 1 reconnect call, got %d", got)
	}

	// Unrelated 0A000 on a writable primary must NOT trigger reconnect.
	writableErr := &pq.Error{Code: "0A000", Message: "cross-database references are not implemented"}
	writableState := &failoverMockState{readOnlyErr: writableErr, inRecovery: false}
	var writableOpenCalls int32
	writableStore := newFailoverTestStore(writableState, func(_, _ string) (*sql.DB, error) {
		atomic.AddInt32(&writableOpenCalls, 1)
		return sql.OpenDB(&failoverMockConnector{state: &failoverMockState{}}), nil
	})
	writableStore.reconnectCooldown = 0
	defer writableStore.Close()

	if err := writableStore.InsertEndpointResult(ep, &endpoint.Result{Success: true, Timestamp: time.Now()}); err == nil {
		t.Fatal("expected unrelated 0A000 on writable primary to return error")
	}
	if got := atomic.LoadInt32(&writableOpenCalls); got != 0 {
		t.Fatalf("expected 0 reconnect attempts for unrelated 0A000, got %d", got)
	}
}

func TestPostgresFailoverReconnectsAndRetriesWrites(t *testing.T) {
	oldReplicaErr := &pq.Error{Code: "0A000", Message: "cannot set transaction read-write mode during recovery"}
	oldState := &failoverMockState{readOnlyErr: oldReplicaErr, inRecovery: true}
	stillReplicaState := &failoverMockState{inRecovery: true}
	newPrimaryState := &failoverMockState{inRecovery: false}

	var openCalls int32
	now := time.Now()
	var nowMu sync.Mutex

	store := newFailoverTestStore(oldState, func(_, _ string) (*sql.DB, error) {
		call := atomic.AddInt32(&openCalls, 1)
		if call == 1 {
			return sql.OpenDB(&failoverMockConnector{state: stillReplicaState}), nil
		}
		return sql.OpenDB(&failoverMockConnector{state: newPrimaryState}), nil
	})
	store.nowFunc = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	defer store.Close()

	ep := &endpoint.Endpoint{Name: "api", Group: "core"}
	res := &endpoint.Result{Success: true, Timestamp: time.Now()}

	if err := store.InsertEndpointResult(ep, res); err == nil {
		t.Fatal("expected error when reconnected instance is still in recovery")
	}
	if got := atomic.LoadInt32(&openCalls); got != 1 {
		t.Fatalf("expected 1 reconnect attempt, got %d", got)
	}

	if err := store.InsertEndpointResult(ep, res); err == nil {
		t.Fatal("expected error while within reconnect cooldown")
	}
	if got := atomic.LoadInt32(&openCalls); got != 1 {
		t.Fatalf("expected cooldown to suppress reconnect attempt, got %d", got)
	}

	nowMu.Lock()
	now = now.Add(6 * time.Second)
	nowMu.Unlock()

	if err := store.InsertEndpointResult(ep, res); err != nil {
		t.Fatalf("expected InsertEndpointResult to reconnect and succeed, got %v", err)
	}
	if got := atomic.LoadInt32(&openCalls); got != 2 {
		t.Fatalf("expected 2 total reconnect attempts, got %d", got)
	}
	newPrimaryState.mu.Lock()
	writes := newPrimaryState.writeCount
	newPrimaryState.mu.Unlock()
	if writes == 0 {
		t.Fatal("expected writes to land on new primary pool")
	}

	su := &suite.Suite{Name: "smoke", Group: "core"}
	if err := store.InsertSuiteResult(su, &suite.Result{Success: true, Timestamp: time.Now()}); err != nil {
		t.Fatalf("InsertSuiteResult failed after reconnect: %v", err)
	}
	al := &alert.Alert{Type: alert.TypeCustom, Description: &ep.Name}
	if err := store.UpsertTriggeredEndpointAlert(ep, al); err != nil {
		t.Fatalf("UpsertTriggeredEndpointAlert failed after reconnect: %v", err)
	}
	if err := store.DeleteTriggeredEndpointAlert(ep, al); err != nil {
		t.Fatalf("DeleteTriggeredEndpointAlert failed after reconnect: %v", err)
	}
}

func TestPostgresFailoverMidTransactionEventInsertReconnects(t *testing.T) {
	readOnlyTxErr := &pq.Error{Code: "25006", Message: "cannot execute INSERT in a read-only transaction"}
	oldState := &failoverMockState{readOnlyErr: readOnlyTxErr, failOnEventInsert: true}
	newPrimaryState := &failoverMockState{inRecovery: false}

	var openCalls int32
	store := newFailoverTestStore(oldState, func(_, _ string) (*sql.DB, error) {
		atomic.AddInt32(&openCalls, 1)
		return sql.OpenDB(&failoverMockConnector{state: newPrimaryState}), nil
	})
	store.reconnectCooldown = 0
	defer store.Close()

	ep := &endpoint.Endpoint{Name: "api", Group: "core"}
	if err := store.InsertEndpointResult(ep, &endpoint.Result{Success: true, Timestamp: time.Now()}); err != nil {
		t.Fatalf("expected mid-transaction 25006 to trigger reconnect and retry, got %v", err)
	}
	if got := atomic.LoadInt32(&openCalls); got != 1 {
		t.Fatalf("expected 1 reconnect call, got %d", got)
	}
}

func TestPostgresFailoverContextIgnoringHangClearsInFlightAndRecoversLater(t *testing.T) {
	unblockFirst := make(chan struct{})
	defer close(unblockFirst)

	oldState := &failoverMockState{
		readOnlyErr: &pq.Error{Code: "25006", Message: "read-only"},
		inRecovery:  true,
	}
	hungState := &failoverMockState{ignoreCtxOnPing: true, unblockPing: unblockFirst}
	healthyState := &failoverMockState{inRecovery: false}

	var openCalls int32
	store := newFailoverTestStore(oldState, func(_, _ string) (*sql.DB, error) {
		if atomic.AddInt32(&openCalls, 1) == 1 {
			return sql.OpenDB(&failoverMockConnector{state: hungState}), nil
		}
		return sql.OpenDB(&failoverMockConnector{state: healthyState}), nil
	})
	store.reconnectCooldown = 0
	store.reconnectTimeout = 60 * time.Millisecond
	defer store.Close()

	ep := &endpoint.Endpoint{Name: "api", Group: "core"}
	start := time.Now()
	if err := store.InsertEndpointResult(ep, &endpoint.Result{Success: true, Timestamp: time.Now()}); err == nil {
		t.Fatal("expected error when first reconnect hangs past reconnectTimeout")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("expected hung reconnect leader to abort within reconnectTimeout, took %v", elapsed)
	}

	// Next write must start a fresh reconnect (inFlightReconnect must not be stranded).
	if err := store.InsertEndpointResult(ep, &endpoint.Result{Success: true, Timestamp: time.Now()}); err != nil {
		t.Fatalf("expected subsequent write to reconnect and succeed after hung attempt cleared, got %v", err)
	}
	if got := atomic.LoadInt32(&openCalls); got != 2 {
		t.Fatalf("expected 2 reconnect calls, got %d", got)
	}
}

func TestPostgresFailoverConcurrentWritesReconnectOnce(t *testing.T) {
	oldReplicaErr := &pq.Error{Code: "0A000", Message: "cannot set transaction read-write mode during recovery"}
	oldState := &failoverMockState{readOnlyErr: oldReplicaErr, inRecovery: true}
	newPrimaryState := &failoverMockState{inRecovery: false}

	var openCalls int32
	store := newFailoverTestStore(oldState, func(_, _ string) (*sql.DB, error) {
		atomic.AddInt32(&openCalls, 1)
		time.Sleep(15 * time.Millisecond)
		return sql.OpenDB(&failoverMockConnector{state: newPrimaryState}), nil
	})
	store.reconnectCooldown = 0
	defer store.Close()

	const workers = 8
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ep := &endpoint.Endpoint{Name: fmt.Sprintf("ep-%d", idx), Group: "core"}
			errs <- store.InsertEndpointResult(ep, &endpoint.Result{Success: true, Timestamp: time.Now()})
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent InsertEndpointResult failed: %v", err)
		}
	}
	if got := atomic.LoadInt32(&openCalls); got != 1 {
		t.Fatalf("expected concurrent failovers to share a single reconnect, got %d", got)
	}
}

func TestPostgresFailoverPinsOldPoolScopesCacheAndClosesRetiredOnShutdown(t *testing.T) {
	oldQueryEntered := make(chan struct{})
	releaseOldQuery := make(chan struct{})
	var enteredOnce sync.Once

	oldState := &failoverMockState{
		inRecovery:    true,
		endpointGroup: "core",
		endpointName:  "stale-primary",
		onEndpointQuery: func() {
			enteredOnce.Do(func() {
				close(oldQueryEntered)
			})
			<-releaseOldQuery
		},
	}
	newPrimaryState := &failoverMockState{
		inRecovery:    false,
		endpointGroup: "core",
		endpointName:  "promoted-primary",
	}

	store := newFailoverTestStore(oldState, func(_, _ string) (*sql.DB, error) {
		return sql.OpenDB(&failoverMockConnector{state: newPrimaryState}), nil
	})
	store.reconnectCooldown = 0
	store.writeThroughCache = gocache.NewCache().WithMaxSize(100)

	params := paging.NewEndpointStatusParams()
	oldPool, oldRelease := store.acquireDB()

	readDone := make(chan error, 1)
	go func() {
		_, err := store.GetEndpointStatusByKey("core_api", params)
		readDone <- err
	}()

	<-oldQueryEntered

	if !store.reconnectOnReadOnly(oldPool, nil, &pq.Error{Code: "25006", Message: "read-only"}) {
		t.Fatal("expected failover reconnect to succeed")
	}
	if err := oldPool.db.Ping(); err != nil {
		t.Fatalf("expected old pool to stay open until holders release, got %v", err)
	}

	close(releaseOldQuery)
	if err := <-readDone; err != nil {
		t.Fatalf("expected in-flight read on old pool to finish without database-is-closed error, got %v", err)
	}

	status, err := store.GetEndpointStatusByKey("core_api", params)
	if err != nil {
		t.Fatalf("GetEndpointStatusByKey on new primary failed: %v", err)
	}
	if status.Name != "promoted-primary" {
		t.Fatalf("expected fresh status from promoted primary, got %q", status.Name)
	}

	// Store.Close() must force-close retired pools even while oldRelease still pins oldPool.
	store.Close()
	if err := oldPool.db.Ping(); err == nil {
		t.Fatal("expected Store.Close() to force-close pinned retired pool")
	}
	oldRelease()
}

func TestPostgresReconnectIgnoresSqliteAndClosedStore(t *testing.T) {
	sqliteStore := &Store{driver: "sqlite"}
	if sqliteStore.reconnectOnReadOnly(nil, nil, &pq.Error{Code: "25006", Message: "read-only"}) {
		t.Fatal("sqlite store must never trigger postgres reconnect")
	}

	var openCalls int32
	closedStore := newFailoverTestStore(&failoverMockState{}, func(_, _ string) (*sql.DB, error) {
		atomic.AddInt32(&openCalls, 1)
		return nil, errors.New("should not be called")
	})
	pool, release := closedStore.acquireDB()
	release()
	closedStore.Close()
	if closedStore.reconnectOnReadOnly(pool, nil, &pq.Error{Code: "25006", Message: "read-only"}) {
		t.Fatal("closed store must not reconnect")
	}
	if got := atomic.LoadInt32(&openCalls); got != 0 {
		t.Fatalf("expected 0 open calls on closed store, got %d", got)
	}
}

func TestPostgresFailoverLateSuccessClosesDrainedDBAndHung0A000ProbeIsBounded(t *testing.T) {
	unblockLateSuccess := make(chan struct{})
	lateSuccessState := &failoverMockState{inRecovery: false}
	oldState := &failoverMockState{
		readOnlyErr: &pq.Error{Code: "25006", Message: "read-only"},
		inRecovery:  true,
	}
	healthyState := &failoverMockState{inRecovery: false}

	var openCalls int32
	var verifyCalls int32
	store := newFailoverTestStore(oldState, func(_, _ string) (*sql.DB, error) {
		if atomic.AddInt32(&openCalls, 1) == 1 {
			return sql.OpenDB(&failoverMockConnector{state: lateSuccessState}), nil
		}
		return sql.OpenDB(&failoverMockConnector{state: healthyState}), nil
	})
	// Stall the first writability check past the deadline and then return nil so
	// the worker sends a non-nil DB on probeCh, exercising the drain's close path.
	store.verifyWritableFunc = func(ctx context.Context, q queryRower) error {
		if atomic.AddInt32(&verifyCalls, 1) == 1 {
			<-unblockLateSuccess
			return nil
		}
		return verifyPostgresWritableQueryer(ctx, q)
	}
	store.reconnectCooldown = 0
	store.reconnectTimeout = 50 * time.Millisecond
	defer store.Close()

	ep := &endpoint.Endpoint{Name: "api", Group: "core"}
	if err := store.InsertEndpointResult(ep, &endpoint.Result{Success: true, Timestamp: time.Now()}); err == nil {
		t.Fatal("expected first attempt to time out before late success")
	}
	close(unblockLateSuccess)
	// Wait briefly for the late-success drain to close the abandoned DB.
	deadline := time.Now().Add(time.Second)
	for atomic.LoadInt32(&lateSuccessState.closedConns) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if atomic.LoadInt32(&lateSuccessState.closedConns) == 0 {
		t.Fatal("expected late-succeeding reconnect DB to be closed by drain goroutine")
	}
	if err := store.InsertEndpointResult(ep, &endpoint.Result{Success: true, Timestamp: time.Now()}); err != nil {
		t.Fatalf("expected recovery on next write, got %v", err)
	}

	// Hung 0A000 role probe on a silently dropped standby must also return within reconnectTimeout.
	unblockProbe := make(chan struct{})
	defer close(unblockProbe)
	hungProbeState := &failoverMockState{
		readOnlyErr:      &pq.Error{Code: "0A000", Message: "localized"},
		stallRoleProbe:   true,
		unblockRoleProbe: unblockProbe,
	}
	hungProbeStore := newFailoverTestStore(hungProbeState, func(_, _ string) (*sql.DB, error) {
		return sql.OpenDB(&failoverMockConnector{state: &failoverMockState{}}), nil
	})
	hungProbeStore.reconnectTimeout = 50 * time.Millisecond
	defer hungProbeStore.Close()

	start := time.Now()
	if err := hungProbeStore.InsertEndpointResult(ep, &endpoint.Result{Success: true, Timestamp: time.Now()}); err == nil {
		t.Fatal("expected hung 0A000 probe to fail cleanly")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("expected hung 0A000 role probe to abort within reconnectTimeout, took %v", elapsed)
	}
}

func TestPostgresWriteConnRetriesErrBadConnOnBeginAndExec(t *testing.T) {
	ep := &endpoint.Endpoint{Name: "api", Group: "core"}
	al := &alert.Alert{Type: alert.TypeCustom, Description: &ep.Name}

	beginState := &failoverMockState{beginBadConn: true}
	beginStore := newFailoverTestStore(beginState, nil)
	defer beginStore.Close()
	if err := beginStore.InsertEndpointResult(ep, &endpoint.Result{Success: true, Timestamp: time.Now()}); err != nil {
		t.Fatalf("expected BeginTx ErrBadConn to retry on fresh conn, got %v", err)
	}
	beginState.mu.Lock()
	begins := beginState.beginCount
	beginState.mu.Unlock()
	if begins < 2 {
		t.Fatalf("expected BeginTx to be retried after ErrBadConn, got %d begins", begins)
	}

	execState := &failoverMockState{execBadConn: true}
	execStore := newFailoverTestStore(execState, nil)
	defer execStore.Close()
	if err := execStore.DeleteTriggeredEndpointAlert(ep, al); err != nil {
		t.Fatalf("expected ExecContext ErrBadConn to retry on fresh conn, got %v", err)
	}
	execState.mu.Lock()
	writes := execState.writeCount
	execState.mu.Unlock()
	if writes != 1 {
		t.Fatalf("expected 1 successful exec write after ErrBadConn retry, got %d", writes)
	}

	// Exhausting all ErrBadConn retries must not check out an extra unused connection,
	// and a nil *sql.Conn left by a failed preview checkout must not panic the delete.
	var connectCalls int32
	alwaysBadConnector := &countingBadConnConnector{connectCalls: &connectCalls}
	badStore := &Store{driver: "postgres"}
	badStore.initPool(sql.OpenDB(alwaysBadConnector))
	defer badStore.Close()
	if err := badStore.DeleteTriggeredEndpointAlert(ep, al); !errors.Is(err, driver.ErrBadConn) {
		t.Fatalf("expected driver.ErrBadConn after exhausting retries, got %v", err)
	}
	if got := atomic.LoadInt32(&connectCalls); got != int32(maxBadConnRetries+1) {
		t.Fatalf("expected exactly %d connection checkouts (no extra trailing checkout), got %d", maxBadConnRetries+1, got)
	}

	// Preview query failing replacement checkout leaves *conn == nil; DeleteAllEndpointStatusesNotInKeys must not panic.
	var previewConnects int32
	previewFailStore := &Store{driver: "postgres"}
	previewFailStore.initPool(sql.OpenDB(&failSecondCheckoutConnector{connectCalls: &previewConnects}))
	defer previewFailStore.Close()
	if rows := previewFailStore.DeleteAllEndpointStatusesNotInKeys([]string{"core_api"}); rows != 0 {
		t.Fatalf("expected 0 rows when replacement checkout fails, got %d", rows)
	}
	if got := atomic.LoadInt32(&previewConnects); got < 2 {
		t.Fatalf("expected preview query + replacement checkout attempts, got %d", got)
	}
}

type failSecondCheckoutConnector struct {
	connectCalls *int32
}

func (c *failSecondCheckoutConnector) Connect(context.Context) (driver.Conn, error) {
	if atomic.AddInt32(c.connectCalls, 1) == 1 {
		return &alwaysBadConn{}, nil
	}
	return nil, errors.New("replacement checkout failed")
}

func (c *failSecondCheckoutConnector) Driver() driver.Driver { return nil }

type countingBadConnConnector struct {
	connectCalls *int32
}

func (c *countingBadConnConnector) Connect(context.Context) (driver.Conn, error) {
	atomic.AddInt32(c.connectCalls, 1)
	return &alwaysBadConn{}, nil
}

func (c *countingBadConnConnector) Driver() driver.Driver { return nil }

type alwaysBadConn struct{}

func (c *alwaysBadConn) Prepare(string) (driver.Stmt, error) { return nil, driver.ErrBadConn }
func (c *alwaysBadConn) Close() error                        { return nil }
func (c *alwaysBadConn) Begin() (driver.Tx, error)           { return nil, driver.ErrBadConn }
func (c *alwaysBadConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	return nil, driver.ErrBadConn
}
func (c *alwaysBadConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return nil, driver.ErrBadConn
}

type fakePGHost struct {
	ln                       net.Listener
	mu                       sync.Mutex
	stallTSA                 bool
	stallProbe               bool
	dropProbe                bool
	stallWritability         bool
	stallCancel              bool
	readOnly                 bool
	rejectSSL                bool
	advertiseReadWriteParams bool
	startupDelay             time.Duration
	closedCount              atomic.Int32
	connectCount             atomic.Int32
	cancelCount              atomic.Int32
	cancelClosed             atomic.Int32
	pingCount                atomic.Int32
	writabilityCalls         atomic.Int32
	writabilityClosed        atomic.Int32
	done                     chan struct{}
}

func startFakePGHost(t *testing.T, stallTSA, readOnly bool) *fakePGHost {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}
	h := &fakePGHost{
		ln:       ln,
		stallTSA: stallTSA,
		readOnly: readOnly,
		done:     make(chan struct{}),
	}
	go h.serve()
	t.Cleanup(func() {
		close(h.done)
		_ = ln.Close()
	})
	return h
}

func (h *fakePGHost) setMode(stallTSA, readOnly bool) {
	h.mu.Lock()
	h.stallTSA = stallTSA
	h.readOnly = readOnly
	h.mu.Unlock()
}

func (h *fakePGHost) setStallProbe(stall bool) {
	h.mu.Lock()
	h.stallProbe = stall
	h.mu.Unlock()
}

func (h *fakePGHost) serve() {
	for {
		conn, err := h.ln.Accept()
		if err != nil {
			return
		}
		h.connectCount.Add(1)
		go h.handleConn(conn)
	}
}

func writePGMsg(w io.Writer, typ byte, payload []byte) error {
	var hdr [5]byte
	hdr[0] = typ
	binary.BigEndian.PutUint32(hdr[1:5], uint32(4+len(payload)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if len(payload) > 0 {
		_, err := w.Write(payload)
		return err
	}
	return nil
}

func writePGSimpleResult(w io.Writer, cols []string, vals []string) error {
	// RowDescription ('T')
	var rd []byte
	rd = binary.BigEndian.AppendUint16(rd, uint16(len(cols)))
	for _, col := range cols {
		rd = append(rd, col...)
		rd = append(rd, 0)
		rd = binary.BigEndian.AppendUint32(rd, 0)      // table OID
		rd = binary.BigEndian.AppendUint16(rd, 0)      // attr num
		rd = binary.BigEndian.AppendUint32(rd, 25)     // text OID
		rd = binary.BigEndian.AppendUint16(rd, 0xffff) // typlen -1
		rd = binary.BigEndian.AppendUint32(rd, 0xffffffff)
		rd = binary.BigEndian.AppendUint16(rd, 0) // text format
	}
	if err := writePGMsg(w, 'T', rd); err != nil {
		return err
	}
	// DataRow ('D')
	var dr []byte
	dr = binary.BigEndian.AppendUint16(dr, uint16(len(vals)))
	for _, v := range vals {
		dr = binary.BigEndian.AppendUint32(dr, uint32(len(v)))
		dr = append(dr, v...)
	}
	if err := writePGMsg(w, 'D', dr); err != nil {
		return err
	}
	// CommandComplete ('C') + ReadyForQuery ('Z')
	if err := writePGMsg(w, 'C', append([]byte("SELECT 1"), 0)); err != nil {
		return err
	}
	return writePGMsg(w, 'Z', []byte{'I'})
}

func (h *fakePGHost) handleConn(conn net.Conn) {
	defer func() {
		_ = conn.Close()
		h.closedCount.Add(1)
	}()
	// Read startup packet: [4-byte length][payload]
	var lenBuf [4]byte
	if _, err := io.ReadFull(conn, lenBuf[:]); err != nil {
		return
	}
	pktLen := binary.BigEndian.Uint32(lenBuf[:])
	if pktLen < 4 || pktLen > 65536 {
		return
	}
	startup := make([]byte, pktLen-4)
	if _, err := io.ReadFull(conn, startup); err != nil {
		return
	}
	// Handle CancelRequest (80877102) sent out-of-band by lib/pq on context cancellation.
	if len(startup) >= 4 && binary.BigEndian.Uint32(startup[:4]) == 80877102 {
		h.cancelCount.Add(1)
		h.mu.Lock()
		stallCancel := h.stallCancel
		h.mu.Unlock()
		if stallCancel {
			// Hold the cancel connection open until the client closes it on deadline.
			var buf [1]byte
			_, _ = conn.Read(buf[:])
			h.cancelClosed.Add(1)
		}
		return
	}
	// Handle SSLRequest (80877103) by replying 'N' and reading the real startup packet.
	if len(startup) >= 4 && binary.BigEndian.Uint32(startup[:4]) == 80877103 {
		h.mu.Lock()
		rejectSSL := h.rejectSSL
		h.mu.Unlock()
		if rejectSSL {
			// Reply with an unexpected byte to trigger lib/pq's sslmode=prefer fallback retry.
			_, _ = conn.Write([]byte{'E'})
			var buf [1]byte
			_, _ = conn.Read(buf[:])
			return
		}
		if _, err := conn.Write([]byte{'N'}); err != nil {
			return
		}
		if _, err := io.ReadFull(conn, lenBuf[:]); err != nil {
			return
		}
		pktLen = binary.BigEndian.Uint32(lenBuf[:])
		if pktLen < 4 || pktLen > 65536 {
			return
		}
		startup = make([]byte, pktLen-4)
		if _, err := io.ReadFull(conn, startup); err != nil {
			return
		}
	}
	h.mu.Lock()
	startupDelay := h.startupDelay
	h.mu.Unlock()
	if startupDelay > 0 {
		select {
		case <-time.After(startupDelay):
		case <-h.done:
			return
		}
	}
	// AuthenticationOk ('R', int32(0)), optional PG14+ ParameterStatus ('S'), BackendKeyData ('K'), ReadyForQuery ('Z', 'I')
	if err := writePGMsg(conn, 'R', []byte{0, 0, 0, 0}); err != nil {
		return
	}
	h.mu.Lock()
	advertiseRW := h.advertiseReadWriteParams
	h.mu.Unlock()
	if advertiseRW {
		if err := writePGMsg(conn, 'S', []byte("default_transaction_read_only\x00off\x00")); err != nil {
			return
		}
		if err := writePGMsg(conn, 'S', []byte("in_hot_standby\x00off\x00")); err != nil {
			return
		}
	}
	if err := writePGMsg(conn, 'K', []byte{0, 0, 0, 1, 0, 0, 0, 2}); err != nil {
		return
	}
	if err := writePGMsg(conn, 'Z', []byte{'I'}); err != nil {
		return
	}
	var hdr [5]byte
	for {
		if _, err := io.ReadFull(conn, hdr[:]); err != nil {
			return
		}
		msgType := hdr[0]
		msgLen := binary.BigEndian.Uint32(hdr[1:5])
		if msgLen < 4 || msgLen > 65536 {
			return
		}
		body := make([]byte, msgLen-4)
		if _, err := io.ReadFull(conn, body); err != nil {
			return
		}
		if msgType == 'X' {
			return
		}
		if msgType != 'Q' {
			continue
		}
		query := strings.ToLower(strings.TrimRight(string(body), "\x00"))
		h.mu.Lock()
		stall := h.stallTSA
		stallProbe := h.stallProbe
		dropProbe := h.dropProbe
		stallWritability := h.stallWritability
		ro := h.readOnly
		h.mu.Unlock()
		if strings.Contains(query, "transaction_read_only") && strings.HasPrefix(strings.TrimSpace(query), "show") {
			if stall {
				// Block reading until peer closes the socket or test ends.
				var buf [1]byte
				_, _ = conn.Read(buf[:])
				return
			}
			val := "off"
			if ro {
				val = "on"
			}
			if err := writePGSimpleResult(conn, []string{"transaction_read_only"}, []string{val}); err != nil {
				return
			}
			continue
		}
		if strings.Contains(query, "pg_is_in_recovery") {
			isCombinedWritability := strings.Contains(query, "current_setting")
			if isCombinedWritability {
				h.writabilityCalls.Add(1)
			}
			if stallProbe || (isCombinedWritability && stallWritability) {
				var buf [1]byte
				_, _ = conn.Read(buf[:])
				if isCombinedWritability {
					h.writabilityClosed.Add(1)
				}
				return
			}
			inRec := "f"
			roStr := "off"
			if ro {
				inRec = "t"
				roStr = "on"
			}
			if !isCombinedWritability {
				if err := writePGSimpleResult(conn, []string{"pg_is_in_recovery"}, []string{inRec}); err != nil {
					return
				}
				continue
			}
			if err := writePGSimpleResult(conn,
				[]string{"pg_is_in_recovery", "default_transaction_read_only", "transaction_read_only"},
				[]string{inRec, roStr, roStr},
			); err != nil {
				return
			}
			continue
		}
		if strings.Contains(query, "pg_sleep") {
			// Hold until the client's out-of-band cancel request arrives, then return ErrorResponse 57014.
			deadline := time.Now().Add(2 * time.Second)
			for h.cancelCount.Load() == 0 && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
			errPayload := []byte("SERROR\x00C57014\x00Mcanceled\x00\x00")
			if err := writePGMsg(conn, 'E', errPayload); err != nil {
				return
			}
			if err := writePGMsg(conn, 'Z', []byte{'I'}); err != nil {
				return
			}
			continue
		}
		// Empty query / ping ('Q' with "" or ";")
		if strings.TrimSpace(query) == "" || strings.TrimSpace(query) == ";" {
			if dropProbe {
				return
			}
			if stallProbe {
				var buf [1]byte
				_, _ = conn.Read(buf[:])
				return
			}
			h.pingCount.Add(1)
			if err := writePGMsg(conn, 'I', nil); err != nil {
				return
			}
			if err := writePGMsg(conn, 'Z', []byte{'I'}); err != nil {
				return
			}
			continue
		}
		if err := writePGMsg(conn, 'C', append([]byte("OK"), 0)); err != nil {
			return
		}
		if err := writePGMsg(conn, 'Z', []byte{'I'}); err != nil {
			return
		}
	}
}

func TestPostgresFailoverConnectorBoundsStalledTSAAndPreservesAllHosts(t *testing.T) {
	host1 := startFakePGHost(t, true, false)  // stalls during SHOW transaction_read_only
	host2 := startFakePGHost(t, false, false) // healthy writable primary

	h1, p1, err := net.SplitHostPort(host1.ln.Addr().String())
	if err != nil {
		t.Fatalf("SplitHostPort host1: %v", err)
	}
	h2, p2, err := net.SplitHostPort(host2.ln.Addr().String())
	if err != nil {
		t.Fatalf("SplitHostPort host2: %v", err)
	}
	dsn := fmt.Sprintf("host=%s,%s port=%s,%s user=user password=pass dbname=gatus sslmode=disable", h1, h2, p1, p2)

	// 1. Initial pool (normal checkout with context.Background) must time out host1's
	// stalled target_session_attrs check, close host1's socket, and connect to host2.
	initialDB, _, _, err := openPostgresDB(dsn, 250*time.Millisecond, false)
	if err != nil {
		t.Fatalf("openPostgresDB failed: %v", err)
	}
	defer initialDB.Close()

	start := time.Now()
	conn, err := initialDB.Conn(context.Background())
	if err != nil {
		t.Fatalf("expected initial multi-host checkout to fail over to host2, got %v", err)
	}
	_ = conn.Close()
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("expected stalled host1 checkout to fail over quickly, took %v", elapsed)
	}
	deadline := time.Now().Add(time.Second)
	for host1.closedCount.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if host1.closedCount.Load() == 0 {
		t.Fatal("expected stalled host1 socket to be closed cleanly after per-host timeout")
	}
	if host2.connectCount.Load() == 0 {
		t.Fatal("expected initial checkout to connect to host2")
	}

	// 2. Replacement pool installed by reconnectOnReadOnly must retain ALL configured hosts
	// so a later failover back from host2 to host1 succeeds without losing the DSN.
	store := &Store{
		driver:            "postgres",
		path:              dsn,
		reconnectCooldown: 0,
		reconnectTimeout:  250 * time.Millisecond,
	}
	store.initPool(sql.OpenDB(&failoverMockConnector{state: &failoverMockState{
		readOnlyErr: &pq.Error{Code: "25006", Message: "cannot execute INSERT in a read-only transaction"},
	}}))
	defer store.Close()

	failedPool, release := store.acquireDB()
	reconnected := store.reconnectOnReadOnly(failedPool, nil, &pq.Error{Code: "25006", Message: "read-only"})
	release()
	if !reconnected {
		t.Fatal("expected reconnectOnReadOnly to fail over past stalled host1 to writable host2")
	}

	// Flip roles: host2 becomes read-only, host1 becomes writable primary.
	host2.setMode(false, true)
	host1.setMode(false, false)
	host1Before := host1.connectCount.Load()

	// Force a fresh checkout on the replacement pool (which must still know about host1).
	poolAfter, releaseAfter := store.acquireDB()
	defer releaseAfter()
	poolAfter.db.SetMaxIdleConns(0)
	nextConn, err := poolAfter.db.Conn(context.Background())
	if err != nil {
		t.Fatalf("expected replacement pool to fail over back to host1 when host2 became read-only, got %v", err)
	}
	_ = nextConn.Close()
	if host1.connectCount.Load() <= host1Before {
		t.Fatal("expected replacement pool to reconnect to host1 from preserved multi-host DSN")
	}
}

type previewExhaustThenDeleteConnector struct {
	connectCalls *int32
	deleteCalls  *int32
}

func (c *previewExhaustThenDeleteConnector) Connect(context.Context) (driver.Conn, error) {
	n := atomic.AddInt32(c.connectCalls, 1)
	if n <= int32(maxBadConnRetries+1) {
		return &alwaysBadConn{}, nil
	}
	return &deleteOnlyConn{deleteCalls: c.deleteCalls}, nil
}

func (c *previewExhaustThenDeleteConnector) Driver() driver.Driver { return nil }

type deleteOnlyConn struct {
	deleteCalls *int32
}

func (c *deleteOnlyConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *deleteOnlyConn) Close() error                        { return nil }
func (c *deleteOnlyConn) Begin() (driver.Tx, error)           { return &failoverMockTx{}, nil }
func (c *deleteOnlyConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	if strings.Contains(strings.ToUpper(query), "DELETE FROM") {
		atomic.AddInt32(c.deleteCalls, 1)
		return driver.RowsAffected(2), nil
	}
	return driver.RowsAffected(0), nil
}

func TestPostgresPreviewExhaustedErrBadConnClearsConnForSubsequentDelete(t *testing.T) {
	var epConnects, epDeletes int32
	epStore := &Store{driver: "postgres"}
	epStore.initPool(sql.OpenDB(&previewExhaustThenDeleteConnector{
		connectCalls: &epConnects,
		deleteCalls:  &epDeletes,
	}))
	defer epStore.Close()
	if deleted := epStore.DeleteAllEndpointStatusesNotInKeys([]string{"core_api"}); deleted != 2 {
		t.Fatalf("expected DELETE to reacquire fresh conn and delete 2 endpoint rows after exhausted preview ErrBadConn, got %d", deleted)
	}
	if got := atomic.LoadInt32(&epDeletes); got != 1 {
		t.Fatalf("expected 1 endpoint DELETE execution, got %d", got)
	}
	if got := atomic.LoadInt32(&epConnects); got != int32(maxBadConnRetries+2) {
		t.Fatalf("expected %d checkouts (%d preview + 1 delete), got %d", maxBadConnRetries+2, maxBadConnRetries+1, got)
	}

	var suiteConnects, suiteDeletes int32
	suiteStore := &Store{driver: "postgres"}
	suiteStore.initPool(sql.OpenDB(&previewExhaustThenDeleteConnector{
		connectCalls: &suiteConnects,
		deleteCalls:  &suiteDeletes,
	}))
	defer suiteStore.Close()
	if deleted := suiteStore.DeleteAllSuiteStatusesNotInKeys([]string{"core_suite"}); deleted != 2 {
		t.Fatalf("expected DELETE to reacquire fresh conn and delete 2 suite rows after exhausted preview ErrBadConn, got %d", deleted)
	}
	if got := atomic.LoadInt32(&suiteDeletes); got != 1 {
		t.Fatalf("expected 1 suite DELETE execution, got %d", got)
	}
	if got := atomic.LoadInt32(&suiteConnects); got != int32(maxBadConnRetries+2) {
		t.Fatalf("expected %d checkouts (%d preview + 1 delete), got %d", maxBadConnRetries+2, maxBadConnRetries+1, got)
	}
}

type badRowsNextConnector struct {
	connectCalls *int32
	deleteCalls  *int32
}

func (c *badRowsNextConnector) Connect(context.Context) (driver.Conn, error) {
	if atomic.AddInt32(c.connectCalls, 1) == 1 {
		return &badRowsNextConn{}, nil
	}
	return &deleteOnlyConn{deleteCalls: c.deleteCalls}, nil
}

func (c *badRowsNextConnector) Driver() driver.Driver { return nil }

type badRowsNextConn struct{}

func (c *badRowsNextConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *badRowsNextConn) Close() error                        { return nil }
func (c *badRowsNextConn) Begin() (driver.Tx, error)           { return &failoverMockTx{}, nil }
func (c *badRowsNextConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return &errBadConnRows{}, nil
}
func (c *badRowsNextConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	return nil, driver.ErrBadConn
}

type errBadConnRows struct{}

func (r *errBadConnRows) Columns() []string         { return []string{"key"} }
func (r *errBadConnRows) Close() error              { return nil }
func (r *errBadConnRows) Next([]driver.Value) error { return driver.ErrBadConn }

func TestPostgresQueryCancelPostStartupProbeAbortSSLAndRandomLoadBalance(t *testing.T) {
	// 1. Live connection's reused dialer must still send lib/pq query CancelRequest after Connect finishes.
	cancelHost := startFakePGHost(t, false, false)
	ch, cp, err := net.SplitHostPort(cancelHost.ln.Addr().String())
	if err != nil {
		t.Fatalf("SplitHostPort: %v", err)
	}
	cancelDSN := fmt.Sprintf("host=%s port=%s user=user password=pass dbname=gatus sslmode=disable", ch, cp)
	cancelDB, _, _, err := openPostgresDB(cancelDSN, time.Second, false)
	if err != nil {
		t.Fatalf("openPostgresDB: %v", err)
	}
	defer cancelDB.Close()

	qCtx, qCancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer qCancel()
	_, _ = cancelDB.ExecContext(qCtx, "SELECT pg_sleep(10)")
	deadline := time.Now().Add(time.Second)
	for cancelHost.cancelCount.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if cancelHost.cancelCount.Load() == 0 {
		t.Fatal("expected lib/pq out-of-band CancelRequest to reach server using post-connect dialer")
	}

	// 2. Post-startup writability probe stall on host1 (after TSA and Ping both succeed)
	// must abort socket cleanly and fail over to host2.
	stallHost := startFakePGHost(t, false, false)
	stallHost.mu.Lock()
	stallHost.stallWritability = true
	stallHost.mu.Unlock()
	goodHost := startFakePGHost(t, false, false)
	sh, sp, _ := net.SplitHostPort(stallHost.ln.Addr().String())
	gh, gp, _ := net.SplitHostPort(goodHost.ln.Addr().String())
	probeDSN := fmt.Sprintf("host=%s,%s port=%s,%s user=user password=pass dbname=gatus sslmode=disable", sh, gh, sp, gp)

	probeStore := &Store{
		driver:            "postgres",
		path:              probeDSN,
		reconnectCooldown: 0,
		reconnectTimeout:  250 * time.Millisecond,
	}
	probeStore.initPool(sql.OpenDB(&failoverMockConnector{state: &failoverMockState{}}))
	defer probeStore.Close()
	failedPool, release := probeStore.acquireDB()
	reconnected := probeStore.reconnectOnReadOnly(failedPool, nil, &pq.Error{Code: "25006", Message: "read-only"})
	release()
	if !reconnected {
		t.Fatal("expected reconnect to fail over to goodHost after stallHost hung on combined writability probe")
	}
	if stallHost.writabilityCalls.Load() == 0 {
		t.Fatal("expected stallHost to actually receive the post-startup combined writability query")
	}
	if goodHost.writabilityCalls.Load() == 0 {
		t.Fatal("expected goodHost to serve the fallback writability query")
	}
	deadline = time.Now().Add(time.Second)
	for stallHost.writabilityClosed.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if stallHost.writabilityClosed.Load() == 0 {
		t.Fatal("expected post-startup stalled writability query socket to close on timeout")
	}

	// 3. SSL fallback (sslmode=prefer) must close any abandoned pre-fallback socket.
	sslHost := startFakePGHost(t, false, false)
	sslHost.mu.Lock()
	sslHost.rejectSSL = true
	sslHost.mu.Unlock()
	sslh, sslp, _ := net.SplitHostPort(sslHost.ln.Addr().String())
	sslDSN := fmt.Sprintf("host=%s port=%s user=user password=pass dbname=gatus sslmode=prefer", sslh, sslp)
	sslDB, _, _, err := openPostgresDB(sslDSN, time.Second, false)
	if err != nil {
		t.Fatalf("openPostgresDB sslmode=prefer: %v", err)
	}
	defer sslDB.Close()
	if err := sslDB.Ping(); err != nil {
		t.Fatalf("expected sslmode=prefer plaintext fallback to succeed, got %v", err)
	}
	deadline = time.Now().Add(time.Second)
	for sslHost.closedCount.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if sslHost.closedCount.Load() == 0 {
		t.Fatal("expected abandoned pre-fallback SSL socket to be closed after fallback succeeded")
	}

	// 4. load_balance_hosts=random must distribute connections across multiple healthy hosts.
	lbHost1 := startFakePGHost(t, false, false)
	lbHost2 := startFakePGHost(t, false, false)
	lbh1, lbp1, _ := net.SplitHostPort(lbHost1.ln.Addr().String())
	lbh2, lbp2, _ := net.SplitHostPort(lbHost2.ln.Addr().String())
	lbDSN := fmt.Sprintf("host=%s,%s port=%s,%s user=user password=pass dbname=gatus sslmode=disable load_balance_hosts=random", lbh1, lbh2, lbp1, lbp2)
	lbDB, _, _, err := openPostgresDB(lbDSN, time.Second, false)
	if err != nil {
		t.Fatalf("openPostgresDB random lb: %v", err)
	}
	defer lbDB.Close()
	lbDB.SetMaxIdleConns(0)
	for i := 0; i < 24; i++ {
		c, cErr := lbDB.Conn(context.Background())
		if cErr != nil {
			t.Fatalf("random lb Conn %d failed: %v", i, cErr)
		}
		_ = c.Close()
	}
	if lbHost1.connectCount.Load() == 0 || lbHost2.connectCount.Load() == 0 {
		t.Fatalf("expected load_balance_hosts=random to distribute across both hosts, got host1=%d host2=%d",
			lbHost1.connectCount.Load(), lbHost2.connectCount.Load())
	}

	// 5. Disconnect during preview Rows.Next must not cause DELETE to fail with sql.ErrConnDone.
	var rowConnects, rowDeletes int32
	rowStore := &Store{driver: "postgres"}
	rowStore.initPool(sql.OpenDB(&badRowsNextConnector{
		connectCalls: &rowConnects,
		deleteCalls:  &rowDeletes,
	}))
	defer rowStore.Close()
	if deleted := rowStore.DeleteAllEndpointStatusesNotInKeys([]string{"core_api"}); deleted != 2 {
		t.Fatalf("expected DELETE to recover after Rows.Next ErrBadConn and delete 2 endpoint rows, got %d", deleted)
	}
	if got := atomic.LoadInt32(&rowDeletes); got != 1 {
		t.Fatalf("expected 1 DELETE after Rows.Next ErrBadConn, got %d", got)
	}
}

func TestPostgresHung0A000ClosesSocketPreferStandbyAndHostPriority(t *testing.T) {
	// 1. Hung 0A000 probe on a real TCP connection must force-close the socket on timeout
	// AND bound lib/pq's out-of-band cancel socket even if the peer holds it open without EOF.
	hungHost := startFakePGHost(t, false, false)
	hungHost.mu.Lock()
	hungHost.stallCancel = true
	hungHost.mu.Unlock()
	hh, hp, _ := net.SplitHostPort(hungHost.ln.Addr().String())
	hungDSN := fmt.Sprintf("host=%s port=%s user=user password=pass dbname=gatus sslmode=disable", hh, hp)
	hungDB, hungConnector, _, err := openPostgresDB(hungDSN, 120*time.Millisecond, false)
	if err != nil {
		t.Fatalf("openPostgresDB hungHost: %v", err)
	}
	hungStore := &Store{
		driver:           "postgres",
		path:             hungDSN,
		reconnectTimeout: 60 * time.Millisecond,
	}
	hungStore.initPoolWithConnector(hungDB, hungConnector)
	defer hungStore.Close()

	pool, release := hungStore.acquireDB()
	conn, err := pool.db.Conn(context.Background())
	if err != nil {
		release()
		t.Fatalf("Conn failed: %v", err)
	}
	hungHost.setStallProbe(true)
	start := time.Now()
	isRO, delegated := hungStore.probeErrorReadOnlyBounded(pool, conn, release, &pq.Error{Code: "0A000", Message: "localized"})
	if isRO || !delegated {
		t.Fatalf("expected timed-out 0A000 probe to return (false, true), got (%v, %v)", isRO, delegated)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("expected hung 0A000 probe to time out quickly, took %v", elapsed)
	}
	deadline := time.Now().Add(time.Second)
	for hungHost.closedCount.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if hungHost.closedCount.Load() == 0 {
		t.Fatal("expected timed-out 0A000 probe to force-close stalled TCP socket")
	}
	deadline = time.Now().Add(time.Second)
	for hungHost.cancelCount.Load() > 0 && hungHost.cancelClosed.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if hungHost.cancelCount.Load() > 0 && hungHost.cancelClosed.Load() == 0 {
		t.Fatal("expected stalled lib/pq cancel socket to close on deadline instead of leaking")
	}
	deadline = time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		pool.mu.Lock()
		refs := pool.refs
		pool.mu.Unlock()
		if refs == 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	pool.mu.Lock()
	refs := pool.refs
	pool.mu.Unlock()
	if refs != 0 {
		t.Fatalf("expected delegated 0A000 cleanup to release pool ref promptly, still refs=%d", refs)
	}

	// 2. target_session_attrs=prefer-standby with host1 stalling on pg_is_in_recovery() and
	// healthy primary host2 must fall back cleanly to host2 without hanging in lib/pq's restartAll loop.
	psHost1 := startFakePGHost(t, false, false)
	psHost1.setStallProbe(true)
	psHost2 := startFakePGHost(t, false, false)
	psh1, psp1, _ := net.SplitHostPort(psHost1.ln.Addr().String())
	psh2, psp2, _ := net.SplitHostPort(psHost2.ln.Addr().String())
	psDSN := fmt.Sprintf("host=%s,%s port=%s,%s user=user password=pass dbname=gatus sslmode=disable target_session_attrs=prefer-standby", psh1, psh2, psp1, psp2)
	psDB, _, _, err := openPostgresDB(psDSN, 200*time.Millisecond, false)
	if err != nil {
		t.Fatalf("openPostgresDB prefer-standby: %v", err)
	}
	defer psDB.Close()
	psStart := time.Now()
	if err := psDB.PingContext(context.Background()); err != nil {
		t.Fatalf("expected prefer-standby to fall back cleanly to primary host2, got %v", err)
	}
	if elapsed := time.Since(psStart); elapsed > 2*time.Second {
		t.Fatalf("expected prefer-standby fallback to complete promptly, took %v", elapsed)
	}
	if psHost2.pingCount.Load() == 0 || psHost1.pingCount.Load() != 0 {
		t.Fatalf("expected prefer-standby fallback ping to be served by host2 only (host1=%d, host2=%d)",
			psHost1.pingCount.Load(), psHost2.pingCount.Load())
	}
	deadline = time.Now().Add(time.Second)
	for psHost1.closedCount.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if psHost1.closedCount.Load() == 0 {
		t.Fatal("expected stalled prefer-standby host1 socket to be closed cleanly")
	}

	// 2b. CancelRequest socket deadline must remain clamped below a 5s lib/pq ConnectTimeout
	// even after lib/pq overwrites SetDeadline on the cancel connection.
	cancelHost := startFakePGHost(t, false, false)
	cancelHost.mu.Lock()
	cancelHost.stallCancel = true
	cancelHost.mu.Unlock()
	ch1, cp1, _ := net.SplitHostPort(cancelHost.ln.Addr().String())
	cancelDSN := fmt.Sprintf("host=%s port=%s user=user password=pass dbname=gatus sslmode=disable connect_timeout=5", ch1, cp1)
	cancelCfg, err := pq.NewConfig(cancelDSN)
	if err != nil {
		t.Fatalf("pq.NewConfig cancel clamp: %v", err)
	}
	cancelCfg.ConnectTimeout = 5 * time.Second
	cancelConnector, err := newPostgresFailoverConnector(cancelCfg, 80*time.Millisecond, -1, nil)
	if err != nil {
		t.Fatalf("newPostgresFailoverConnector cancel clamp: %v", err)
	}
	cancelDB := sql.OpenDB(cancelConnector)
	defer cancelDB.Close()
	qCtx, qCancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer qCancel()
	cancelStart := time.Now()
	_, _ = cancelDB.ExecContext(qCtx, "SELECT pg_sleep(10)")
	deadline = time.Now().Add(600 * time.Millisecond)
	for (cancelHost.cancelCount.Load() == 0 || cancelHost.cancelClosed.Load() == 0) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if cancelHost.cancelCount.Load() == 0 {
		t.Fatal("expected lib/pq to send CancelRequest to fake PG host")
	}
	if cancelHost.cancelClosed.Load() == 0 {
		t.Fatal("expected clamped CancelRequest deadline to close stalled cancel socket promptly")
	}
	if elapsed := time.Since(cancelStart); elapsed >= 700*time.Millisecond {
		t.Fatalf("expected CancelRequest socket to close within clamped 80ms timeout (well below 5s ConnectTimeout), took %v", elapsed)
	}

	// 2c. Checkout-time 0A000 with failedConn == nil must skip pool-level probing.
	isRO, delegated = hungStore.probeErrorReadOnlyBounded(pool, nil, nil, &pq.Error{Code: "0A000", Message: "localized"})
	if isRO || delegated {
		t.Fatalf("expected checkout-time 0A000 with nil failedConn to skip probe, got (%v, %v)", isRO, delegated)
	}

	// 2d. Stalled ordinary query on a retired pool must be aborted after bounded drain,
	// and Store.Close must immediately abort both active stalled sockets AND in-flight dials.
	retireHost := startFakePGHost(t, false, false)
	rh1, rp1, _ := net.SplitHostPort(retireHost.ln.Addr().String())
	retireDSN := fmt.Sprintf("host=%s port=%s user=user password=pass dbname=gatus sslmode=disable", rh1, rp1)
	retireDB, retireConnector, _, err := openPostgresDB(retireDSN, 80*time.Millisecond, false)
	if err != nil {
		t.Fatalf("openPostgresDB retire: %v", err)
	}
	retireStore := &Store{
		driver:           "postgres",
		path:             retireDSN,
		reconnectTimeout: 80 * time.Millisecond,
	}
	retireStore.initPoolWithConnector(retireDB, retireConnector)
	retirePool, retireRelease := retireStore.acquireDB()
	if err := retirePool.db.PingContext(context.Background()); err != nil {
		retireRelease()
		t.Fatalf("warm retirePool ping: %v", err)
	}
	retireHost.setStallProbe(true)
	stalledErrCh := make(chan error, 1)
	go func() {
		defer retireRelease()
		var dummy bool
		stalledErrCh <- retirePool.db.QueryRowContext(context.Background(), "SELECT pg_is_in_recovery()").Scan(&dummy)
	}()
	time.Sleep(25 * time.Millisecond)
	retireStart := time.Now()
	retirePool.retire(80 * time.Millisecond)
	select {
	case qErr := <-stalledErrCh:
		if qErr == nil {
			t.Fatal("expected stalled query on retired pool to fail after bounded drain abort")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stalled query on retired pool was not aborted after bounded drain")
	}
	if elapsed := time.Since(retireStart); elapsed > 2*time.Second {
		t.Fatalf("expected retired pool drain abort promptly, took %v", elapsed)
	}

	closeHost := startFakePGHost(t, false, false)
	clh, clp, _ := net.SplitHostPort(closeHost.ln.Addr().String())
	closeDSN := fmt.Sprintf("host=%s port=%s user=user password=pass dbname=gatus sslmode=disable", clh, clp)
	closeDB, closeConnector, _, err := openPostgresDB(closeDSN, 500*time.Millisecond, false)
	if err != nil {
		t.Fatalf("openPostgresDB close: %v", err)
	}
	closeStore := &Store{
		driver:           "postgres",
		path:             closeDSN,
		reconnectTimeout: 500 * time.Millisecond,
	}
	closeStore.initPoolWithConnector(closeDB, closeConnector)
	if err := closeDB.PingContext(context.Background()); err != nil {
		t.Fatalf("warm closeStore ping: %v", err)
	}
	closeHost.setStallProbe(true)
	closeErrCh := make(chan error, 1)
	go func() {
		var dummy bool
		closeErrCh <- closeDB.QueryRowContext(context.Background(), "SELECT pg_is_in_recovery()").Scan(&dummy)
	}()
	time.Sleep(25 * time.Millisecond)
	closeStore.Close()
	select {
	case qErr := <-closeErrCh:
		if qErr == nil {
			t.Fatal("expected stalled query to fail immediately on Store.Close")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Store.Close did not abort active stalled socket")
	}

	// 2e. Store.Close and retired drain must cancel a blocked dial BEFORE it returns a socket.
	dialCfg, err := pq.NewConfig(closeDSN)
	if err != nil {
		t.Fatalf("pq.NewConfig dial abort: %v", err)
	}
	dialConnector, err := newPostgresFailoverConnector(dialCfg, 10*time.Second, -1, nil)
	if err != nil {
		t.Fatalf("newPostgresFailoverConnector dial abort: %v", err)
	}
	dialStarted := make(chan struct{}, 1)
	dialConnector.dialHook = func(ctx context.Context, _, _ string) (net.Conn, error) {
		select {
		case dialStarted <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	dialDB := sql.OpenDB(dialConnector)
	dialStore := &Store{
		driver:           "postgres",
		path:             closeDSN,
		reconnectTimeout: 10 * time.Second,
	}
	dialStore.initPoolWithConnector(dialDB, dialConnector)
	dialErrCh := make(chan error, 1)
	go func() {
		_, err := dialDB.Conn(context.Background())
		dialErrCh <- err
	}()
	<-dialStarted
	dialCloseStart := time.Now()
	dialStore.Close()
	select {
	case dErr := <-dialErrCh:
		if dErr == nil {
			t.Fatal("expected blocked dial to fail immediately on Store.Close")
		}
	case <-time.After(time.Second):
		t.Fatal("Store.Close did not cancel blocked in-flight dial")
	}
	if elapsed := time.Since(dialCloseStart); elapsed >= time.Second {
		t.Fatalf("expected blocked dial to abort promptly on Store.Close, took %v", elapsed)
	}

	// 2f. PG14+ host A advertising default_transaction_read_only=off and in_hot_standby=off
	// in startup parameters before stalling on queries must be rejected by replacement-pool
	// fresh checkouts in favor of healthy host B.
	pg14Stalled := startFakePGHost(t, false, false)
	pg14Stalled.mu.Lock()
	pg14Stalled.advertiseReadWriteParams = true
	pg14Stalled.stallProbe = true
	pg14Stalled.mu.Unlock()
	pg14Healthy := startFakePGHost(t, false, false)
	pg14Healthy.mu.Lock()
	pg14Healthy.advertiseReadWriteParams = true
	pg14Healthy.mu.Unlock()
	a1, ap1, _ := net.SplitHostPort(pg14Stalled.ln.Addr().String())
	b1, bp1, _ := net.SplitHostPort(pg14Healthy.ln.Addr().String())
	pg14DSN := fmt.Sprintf("host=%s,%s port=%s,%s user=user password=pass dbname=gatus sslmode=disable", a1, b1, ap1, bp1)
	pg14Store := &Store{
		driver:            "postgres",
		path:              pg14DSN,
		reconnectCooldown: 0,
		reconnectTimeout:  120 * time.Millisecond,
	}
	pg14Store.initPool(sql.OpenDB(&failoverMockConnector{state: &failoverMockState{
		readOnlyErr: &pq.Error{Code: "25006", Message: "read-only"},
	}}))
	defer pg14Store.Close()
	oldP, oldRel := pg14Store.acquireDB()
	if !pg14Store.reconnectOnReadOnly(oldP, nil, &pq.Error{Code: "25006", Message: "read-only"}) {
		oldRel()
		t.Fatal("expected PG14 reconnect to fail over to healthy host B")
	}
	oldRel()
	newP, newRel := pg14Store.acquireDB()
	defer newRel()
	// Hold the initial verified connection and force a second fresh checkout on the unpinned pool.
	cHold, err := newP.db.Conn(context.Background())
	if err != nil {
		t.Fatalf("hold Conn failed: %v", err)
	}
	defer cHold.Close()
	bPingsBefore := pg14Healthy.pingCount.Load()
	freshStart := time.Now()
	cFresh, err := newP.db.Conn(context.Background())
	if err != nil {
		t.Fatalf("expected fresh replacement-pool checkout to skip stalled PG14 host A and use host B, got %v", err)
	}
	defer cFresh.Close()
	if err := cFresh.PingContext(context.Background()); err != nil {
		t.Fatalf("fresh checkout Ping failed: %v", err)
	}
	if elapsed := time.Since(freshStart); elapsed > 2*time.Second {
		t.Fatalf("fresh checkout took too long past stalled PG14 host A: %v", elapsed)
	}
	if pg14Healthy.pingCount.Load() <= bPingsBefore || pg14Stalled.pingCount.Load() != 0 {
		t.Fatalf("expected fresh checkout to land on healthy host B (A pings=%d, B pings=%d->%d)",
			pg14Stalled.pingCount.Load(), bPingsBefore, pg14Healthy.pingCount.Load())
	}

	// 2g. Store.Close() while a replacement candidate probe is in flight must immediately
	// abort the probe and avoid dialing subsequent hosts.
	closeProbeH1 := startFakePGHost(t, false, false)
	closeProbeH1.mu.Lock()
	closeProbeH1.stallWritability = true
	closeProbeH1.mu.Unlock()
	closeProbeH2 := startFakePGHost(t, false, false)
	cph1, cpp1, _ := net.SplitHostPort(closeProbeH1.ln.Addr().String())
	cph2, cpp2, _ := net.SplitHostPort(closeProbeH2.ln.Addr().String())
	closeProbeDSN := fmt.Sprintf("host=%s,%s port=%s,%s user=user password=pass dbname=gatus sslmode=disable", cph1, cph2, cpp1, cpp2)
	closeProbeStore := &Store{
		driver:            "postgres",
		path:              closeProbeDSN,
		reconnectCooldown: 0,
		reconnectTimeout:  10 * time.Second,
	}
	closeProbeStore.initPool(sql.OpenDB(&failoverMockConnector{state: &failoverMockState{}}))
	cpOldPool, cpOldRel := closeProbeStore.acquireDB()
	cpDone := make(chan bool, 1)
	go func() {
		defer cpOldRel()
		cpDone <- closeProbeStore.reconnectOnReadOnly(cpOldPool, nil, &pq.Error{Code: "25006", Message: "read-only"})
	}()
	deadline = time.Now().Add(2 * time.Second)
	for closeProbeH1.writabilityCalls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if closeProbeH1.writabilityCalls.Load() == 0 {
		t.Fatal("expected replacement probe to reach host1 writability query before Store.Close")
	}
	cpCloseStart := time.Now()
	closeProbeStore.Close()
	select {
	case ok := <-cpDone:
		if ok {
			t.Fatal("expected in-flight replacement probe to fail when Store.Close is called")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Store.Close did not abort in-flight replacement probe promptly")
	}
	if elapsed := time.Since(cpCloseStart); elapsed >= 2*time.Second {
		t.Fatalf("expected Store.Close to cancel replacement probe well before 10s timeout, took %v", elapsed)
	}
	if closeProbeH2.connectCount.Load() != 0 {
		t.Fatalf("expected Store.Close to stop reconnect before dialing host2, got %d connections", closeProbeH2.connectCount.Load())
	}
	deadline = time.Now().Add(time.Second)
	for closeProbeH1.writabilityClosed.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if closeProbeH1.writabilityClosed.Load() == 0 {
		t.Fatal("expected Store.Close to close the exact stalled writability query socket")
	}

	// 2h. Startup DSN with connect_timeout=0 (omitted) preserves lib/pq semantics without imposing a hidden 5s cap.
	zeroTimeoutDB, zeroTimeoutConnector, _, err := openPostgresDB(closeDSN, 0, false)
	if err != nil {
		t.Fatalf("openPostgresDB zero timeout: %v", err)
	}
	defer zeroTimeoutDB.Close()
	if zeroTimeoutConnector.perHostTimeout != 0 {
		t.Fatalf("expected startup connect_timeout=0 to keep perHostTimeout=0, got %v", zeroTimeoutConnector.perHostTimeout)
	}

	// 2i. Service-file updates (PGSERVICEFILE / service=...) must reload both hosts and connect_timeout on fresh physical connections.
	svcHostA := startFakePGHost(t, false, false)
	svcHostB := startFakePGHost(t, false, false)
	svcHostB.mu.Lock()
	svcHostB.startupDelay = 1200 * time.Millisecond
	svcHostB.mu.Unlock()
	saH, saP, _ := net.SplitHostPort(svcHostA.ln.Addr().String())
	sbH, sbP, _ := net.SplitHostPort(svcHostB.ln.Addr().String())
	svcFile := t.TempDir() + "/pg_service.conf"
	if err := os.WriteFile(svcFile, []byte(fmt.Sprintf("[gatus]\nhost=%s\nport=%s\nuser=user\npassword=pass\ndbname=gatus\nsslmode=disable\nconnect_timeout=1\n", saH, saP)), 0o600); err != nil {
		t.Fatalf("write initial pg_service.conf: %v", err)
	}
	t.Setenv("PGSERVICEFILE", svcFile)
	svcDB, _, _, err := openPostgresDB("service=gatus", 0, false)
	if err != nil {
		t.Fatalf("openPostgresDB service=gatus: %v", err)
	}
	defer svcDB.Close()
	svcDB.SetMaxIdleConns(0)
	if err := svcDB.PingContext(context.Background()); err != nil {
		t.Fatalf("initial service=gatus Ping failed: %v", err)
	}
	if svcHostA.connectCount.Load() == 0 {
		t.Fatal("expected initial service=gatus connection to hit host A")
	}
	if err := os.WriteFile(svcFile, []byte(fmt.Sprintf("[gatus]\nhost=%s\nport=%s\nuser=user\npassword=pass\ndbname=gatus\nsslmode=disable\nconnect_timeout=3\n", sbH, sbP)), 0o600); err != nil {
		t.Fatalf("update pg_service.conf: %v", err)
	}
	if err := svcDB.PingContext(context.Background()); err != nil {
		t.Fatalf("updated service=gatus Ping with raised connect_timeout=3 failed: %v", err)
	}
	if svcHostB.connectCount.Load() == 0 {
		t.Fatal("expected updated service=gatus file to route fresh connection to host B")
	}

	// 2j. A stalled preflight Ping timeout must normalize hostCtx expiration rather than returning driver.ErrBadConn,
	// so database/sql performs a single host sweep instead of retrying the entire sweep via maxBadConnRetries.
	sweepH1 := startFakePGHost(t, false, false)
	sweepH1.mu.Lock()
	sweepH1.advertiseReadWriteParams = true
	sweepH1.stallProbe = true
	sweepH1.mu.Unlock()
	sweepH2 := startFakePGHost(t, false, false)
	sweepH2.mu.Lock()
	sweepH2.advertiseReadWriteParams = true
	sweepH2.stallProbe = true
	sweepH2.mu.Unlock()
	sw1, swp1, _ := net.SplitHostPort(sweepH1.ln.Addr().String())
	sw2, swp2, _ := net.SplitHostPort(sweepH2.ln.Addr().String())
	sweepDSN := fmt.Sprintf("host=%s,%s port=%s,%s user=user password=pass dbname=gatus sslmode=disable", sw1, sw2, swp1, swp2)
	sweepDB, _, _, err := openPostgresDB(sweepDSN, 160*time.Millisecond, true)
	if err != nil {
		t.Fatalf("openPostgresDB sweep: %v", err)
	}
	defer sweepDB.Close()
	_, sweepErr := sweepDB.Conn(context.Background())
	if sweepErr == nil {
		t.Fatal("expected stalled two-host checkout to fail")
	}
	if !errors.Is(sweepErr, context.DeadlineExceeded) {
		t.Fatalf("expected timed-out preflight Ping to surface context.DeadlineExceeded, got %v", sweepErr)
	}
	if errors.Is(sweepErr, driver.ErrBadConn) {
		t.Fatalf("expected timed-out preflight Ping not to surface driver.ErrBadConn, got %v", sweepErr)
	}
	if sweepH1.connectCount.Load() != 1 || sweepH2.connectCount.Load() != 1 {
		t.Fatalf("expected single host sweep without ErrBadConn retries (host1=%d, host2=%d)",
			sweepH1.connectCount.Load(), sweepH2.connectCount.Load())
	}

	// 2k. Immediate dial failure while hostCtx is live must preserve the underlying error rather than masking it as context.Canceled.
	refusedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ephemeral refused port: %v", err)
	}
	rh, rp, _ := net.SplitHostPort(refusedLn.Addr().String())
	_ = refusedLn.Close()
	refusedDSN := fmt.Sprintf("host=%s port=%s user=user password=pass dbname=gatus sslmode=disable", rh, rp)
	refusedDB, _, _, err := openPostgresDB(refusedDSN, 2*time.Second, false)
	if err != nil {
		t.Fatalf("openPostgresDB refused: %v", err)
	}
	defer refusedDB.Close()
	_, refusedErr := refusedDB.Conn(context.Background())
	if refusedErr == nil {
		t.Fatal("expected connection to closed port to fail")
	}
	if errors.Is(refusedErr, context.Canceled) || errors.Is(refusedErr, context.DeadlineExceeded) {
		t.Fatalf("expected immediate dial failure to preserve original error, got %v", refusedErr)
	}

	// 2l. A host that drops the socket during preflight Ping (producing driver.ErrBadConn with live hostCtx)
	// alongside a stalling host must not trigger database/sql's maxBadConnRetries extra host sweeps.
	dropH1 := startFakePGHost(t, false, false)
	dropH1.mu.Lock()
	dropH1.advertiseReadWriteParams = true
	dropH1.dropProbe = true
	dropH1.mu.Unlock()
	stallH2 := startFakePGHost(t, false, false)
	stallH2.mu.Lock()
	stallH2.advertiseReadWriteParams = true
	stallH2.stallProbe = true
	stallH2.mu.Unlock()
	dh1, dp1, _ := net.SplitHostPort(dropH1.ln.Addr().String())
	sh2, sp2, _ := net.SplitHostPort(stallH2.ln.Addr().String())
	mixedDSN := fmt.Sprintf("host=%s,%s port=%s,%s user=user password=pass dbname=gatus sslmode=disable", dh1, sh2, dp1, sp2)
	mixedDB, _, _, err := openPostgresDB(mixedDSN, 160*time.Millisecond, true)
	if err != nil {
		t.Fatalf("openPostgresDB mixed drop/stall: %v", err)
	}
	defer mixedDB.Close()
	_, mixedErr := mixedDB.Conn(context.Background())
	if mixedErr == nil {
		t.Fatal("expected mixed drop/stall checkout to fail")
	}
	if errors.Is(mixedErr, driver.ErrBadConn) {
		t.Fatalf("expected dropped preflight Ping not to surface driver.ErrBadConn, got %v", mixedErr)
	}
	if dropH1.connectCount.Load() != 1 || stallH2.connectCount.Load() != 1 {
		t.Fatalf("expected single host sweep on dropped+stalled hosts (dropH1=%d, stallH2=%d)",
			dropH1.connectCount.Load(), stallH2.connectCount.Load())
	}

	// 3. Non-random multi-host pools must honor configured host priority: once host1 recovers,
	// fresh connections return to host1 instead of sticking permanently to host2.
	prioHost1 := startFakePGHost(t, false, true)  // initially read-only
	prioHost2 := startFakePGHost(t, false, false) // initially writable
	ph1, pp1, _ := net.SplitHostPort(prioHost1.ln.Addr().String())
	ph2, pp2, _ := net.SplitHostPort(prioHost2.ln.Addr().String())
	prioDSN := fmt.Sprintf("host=%s,%s port=%s,%s user=user password=pass dbname=gatus sslmode=disable", ph1, ph2, pp1, pp2)
	prioDB, _, _, err := openPostgresDB(prioDSN, 500*time.Millisecond, true)
	if err != nil {
		t.Fatalf("openPostgresDB prio: %v", err)
	}
	defer prioDB.Close()
	prioDB.SetMaxIdleConns(0)
	c1, err := prioDB.Conn(context.Background())
	if err != nil {
		t.Fatalf("initial prio Conn failed: %v", err)
	}
	_ = c1.Close()
	if prioHost2.connectCount.Load() == 0 {
		t.Fatal("expected initial connection to fall back to writable host2")
	}
	prioHost1.setMode(false, false) // host1 recovers as writable primary
	host1Before := prioHost1.connectCount.Load()
	host2Before := prioHost2.connectCount.Load()
	c2, err := prioDB.Conn(context.Background())
	if err != nil {
		t.Fatalf("post-recovery prio Conn failed: %v", err)
	}
	_ = c2.Close()
	if prioHost1.connectCount.Load() <= host1Before || prioHost2.connectCount.Load() != host2Before {
		t.Fatalf("expected fresh connection to prefer recovered host1 first (host1 %d->%d, host2 %d->%d)",
			host1Before, prioHost1.connectCount.Load(), host2Before, prioHost2.connectCount.Load())
	}
}
