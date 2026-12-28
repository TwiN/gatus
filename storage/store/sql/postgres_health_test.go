package sql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TwiN/gatus/v5/alerting/alert"
	"github.com/TwiN/gatus/v5/config/endpoint"
	"github.com/TwiN/gatus/v5/storage/store/common/paging"
	"github.com/TwiN/health"
	"github.com/lib/pq"
)

type fakePostgresBehavior struct {
	mu           sync.Mutex
	beginErr     error
	eventExecErr error
	execErr      error
	resultErr    error
	commitErr    error
}

func (b *fakePostgresBehavior) setErrors(beginErr, eventExecErr, execErr, resultErr, commitErr error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.beginErr = beginErr
	b.eventExecErr = eventExecErr
	b.execErr = execErr
	b.resultErr = resultErr
	b.commitErr = commitErr
}

func (b *fakePostgresBehavior) snapshot() (error, error, error, error, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.beginErr, b.eventExecErr, b.execErr, b.resultErr, b.commitErr
}

type fakePostgresDriver struct {
	behavior *fakePostgresBehavior
}

func (d *fakePostgresDriver) Open(string) (driver.Conn, error) {
	return &fakePostgresConn{behavior: d.behavior}, nil
}

type fakePostgresConn struct {
	behavior *fakePostgresBehavior
}

func (c *fakePostgresConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *fakePostgresConn) Close() error                        { return nil }
func (c *fakePostgresConn) Begin() (driver.Tx, error) {
	beginErr, _, _, _, _ := c.behavior.snapshot()
	if beginErr != nil {
		return nil, beginErr
	}
	return &fakePostgresTx{behavior: c.behavior}, nil
}

func (c *fakePostgresConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	_, eventExecErr, execErr, _, _ := c.behavior.snapshot()
	if strings.Contains(query, "INSERT INTO endpoint_events") && eventExecErr != nil {
		return nil, eventExecErr
	}
	if execErr != nil {
		return nil, execErr
	}
	return driver.RowsAffected(1), nil
}

func (c *fakePostgresConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	_, _, _, resultErr, _ := c.behavior.snapshot()
	switch {
	case strings.Contains(query, "SELECT endpoint_id FROM endpoints"):
		return &fakeValRows{val: int64(1)}, nil
	case strings.Contains(query, "SELECT COUNT(*) FROM endpoint_events"):
		return &fakeValRows{val: int64(0)}, nil
	case strings.Contains(query, "INSERT INTO endpoint_results"):
		if resultErr != nil {
			return nil, resultErr
		}
		return &fakeValRows{val: int64(10)}, nil
	case strings.Contains(query, "SELECT COUNT(*) FROM endpoint_results"),
		strings.Contains(query, "SELECT COUNT(*) FROM endpoint_uptimes"):
		return &fakeValRows{val: int64(1)}, nil
	case strings.Contains(query, "SELECT timestamp FROM endpoint_uptimes"):
		return &fakeValRows{val: time.Now().Unix()}, nil
	default:
		return &fakeValRows{done: true}, nil
	}
}

type fakePostgresTx struct {
	behavior *fakePostgresBehavior
}

func (t *fakePostgresTx) Commit() error {
	_, _, _, _, commitErr := t.behavior.snapshot()
	return commitErr
}
func (t *fakePostgresTx) Rollback() error { return nil }

type fakeValRows struct {
	val  driver.Value
	done bool
}

func (r *fakeValRows) Columns() []string { return []string{"v"} }
func (r *fakeValRows) Close() error      { return nil }
func (r *fakeValRows) Next(dest []driver.Value) error {
	if r.done {
		return errors.New("EOF")
	}
	r.done = true
	dest[0] = r.val
	return nil
}

var fakeDriverCounter atomic.Int64

func newFakeStore(t *testing.T, driverKind string, behavior *fakePostgresBehavior) *Store {
	t.Helper()
	driverName := fmt.Sprintf("fake_postgres_health_%d", fakeDriverCounter.Add(1))
	sql.Register(driverName, &fakePostgresDriver{behavior: behavior})
	db, err := sql.Open(driverName, "")
	if err != nil {
		t.Fatalf("failed to open fake db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return &Store{
		driver:                 driverKind,
		db:                     db,
		maximumNumberOfResults: 100,
		maximumNumberOfEvents:  50,
	}
}

func TestIsPostgresReadOnlyError(t *testing.T) {
	cases := []struct {
		name    string
		err     error
		onBegin bool
		want    bool
	}{
		{"nil", nil, true, false},
		{"non-pq error", errors.New("read-only"), true, false},
		{"25006 on statement", &pq.Error{Code: "25006", Message: "Transaktion ist nur lesbar"}, false, true},
		{"0A000 localized recovery on begin", &pq.Error{Code: "0A000", Message: "kann Transaktionsmodus während der Wiederherstellung nicht auf Lesen-Schreiben setzen"}, true, true},
		{"wrapped 0A000 on begin", fmt.Errorf("tx begin: %w", &pq.Error{Code: "0A000", Message: "cannot set transaction read-write mode during recovery"}), true, true},
		{"0A000 on statement is not read-only", &pq.Error{Code: "0A000", Message: "INSERT with ON CONFLICT DO UPDATE cannot be used with rules"}, false, false},
		{"23505 unique_violation", &pq.Error{Code: "23505", Message: "duplicate key value violates unique constraint"}, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isPostgresReadOnlyError(tc.err, tc.onBegin); got != tc.want {
				t.Fatalf("isPostgresReadOnlyError(%v, %v) = %v, want %v", tc.err, tc.onBegin, got, tc.want)
			}
		})
	}
}

func TestStore_PostgresReadOnlyMarksApplicationUnhealthy(t *testing.T) {
	health.SetHealthy()
	t.Cleanup(health.SetHealthy)

	behavior := &fakePostgresBehavior{}
	s := newFakeStore(t, "postgres", behavior)
	ep := &endpoint.Endpoint{Name: "api", Group: "core"}
	res := &endpoint.Result{Success: true, Timestamp: time.Now()}

	// Unrelated postgres error must not flip health status.
	behavior.setErrors(&pq.Error{Code: "23505", Message: "duplicate key"}, nil, nil, nil, nil)
	if err := s.InsertEndpointResult(ep, res); err == nil {
		t.Fatal("expected error from InsertEndpointResult")
	}
	if status := health.GetStatus(); status != health.Up {
		t.Fatalf("expected health status UP on unrelated error, got %s", status)
	}

	// Dashboard read path hitting localized 0A000 on BEGIN READ WRITE marks app unhealthy.
	behavior.setErrors(&pq.Error{Code: "0A000", Message: "kann Transaktionsmodus während der Wiederherstellung nicht auf Lesen-Schreiben setzen"}, nil, nil, nil, nil)
	if _, err := s.GetEndpointStatusByKey("core_api", paging.NewEndpointStatusParams()); err == nil {
		t.Fatal("expected error from GetEndpointStatusByKey on recovery replica")
	}
	if status := health.GetStatus(); status != health.Down {
		t.Fatalf("expected health status DOWN on dashboard read BEGIN recovery error, got %s", status)
	}
	if code, _ := health.Handler().WithJSON(true).GetResponseStatusCodeAndBody(); code < 500 {
		t.Fatalf("expected unhealthy /health status code >= 500, got %d", code)
	}

	// Health stays DOWN even if another pooled connection succeeds so liveness probes reliably restart the pod.
	behavior.setErrors(nil, nil, nil, nil, nil)
	if err := s.InsertEndpointResult(ep, res); err != nil {
		t.Fatalf("expected write to succeed, got %v", err)
	}
	if status := health.GetStatus(); status != health.Down {
		t.Fatalf("expected health status to remain DOWN until restart or Close(), got %s", status)
	}

	// Closing the store (e.g. during config reload) clears its unhealthy status.
	s.Close()
	if status := health.GetStatus(); status != health.Up {
		t.Fatalf("expected health status UP after Close() resets store health, got %s", status)
	}

	// Read-only 25006 on inner event insert followed by 25P02 aborted transaction must still mark unhealthy.
	s2 := newFakeStore(t, "postgres", behavior)
	behavior.setErrors(
		nil,
		&pq.Error{Code: "25006", Message: "cannot execute INSERT in a read-only transaction"},
		nil,
		&pq.Error{Code: "25P02", Message: "current transaction is aborted, commands ignored until end of transaction block"},
		nil,
	)
	if err := s2.InsertEndpointResult(ep, res); err == nil {
		t.Fatal("expected error when inner event insert aborts transaction")
	}
	if status := health.GetStatus(); status != health.Down {
		t.Fatalf("expected health status DOWN when inner event insert fails with 25006, got %s", status)
	}
	s2.Close()
}

func TestStore_Statement0A000UpsertCommitAndSQLiteIsolation(t *testing.T) {
	health.SetHealthy()
	t.Cleanup(health.SetHealthy)

	ep := &endpoint.Endpoint{Name: "api", Group: "core"}
	triggered := &alert.Alert{Type: alert.TypeSlack, Enabled: new(bool)}

	// SQLite stores must ignore postgres read-only errors and never touch app health.
	sqliteBehavior := &fakePostgresBehavior{}
	sqliteStore := newFakeStore(t, "sqlite", sqliteBehavior)
	sqliteBehavior.setErrors(&pq.Error{Code: "25006", Message: "read-only"}, nil, nil, nil, nil)
	_ = sqliteStore.InsertEndpointResult(ep, &endpoint.Result{Success: true, Timestamp: time.Now()})
	if status := health.GetStatus(); status != health.Up {
		t.Fatalf("expected sqlite store to leave health UP, got %s", status)
	}

	// Statement-level 0A000 (e.g. table rule on alert upsert) must NOT mark a writable primary unhealthy.
	pgBehavior := &fakePostgresBehavior{}
	pgStore := newFakeStore(t, "postgres", pgBehavior)
	pgBehavior.setErrors(nil, nil, &pq.Error{Code: "0A000", Message: "INSERT with ON CONFLICT DO UPDATE cannot be used with rules"}, nil, nil)
	if err := pgStore.UpsertTriggeredEndpointAlert(ep, triggered); err == nil {
		t.Fatal("expected error from UpsertTriggeredEndpointAlert")
	}
	if status := health.GetStatus(); status != health.Up {
		t.Fatalf("expected statement-level 0A000 to leave health UP, got %s", status)
	}

	// UpsertTriggeredEndpointAlert commit failure with 25006 marks unhealthy.
	pgBehavior.setErrors(nil, nil, nil, nil, &pq.Error{Code: "25006", Message: "cannot execute COMMIT in a read-only transaction"})
	_ = pgStore.UpsertTriggeredEndpointAlert(ep, triggered)
	if status := health.GetStatus(); status != health.Down {
		t.Fatalf("expected health status DOWN on UpsertTriggeredEndpointAlert commit read-only error, got %s", status)
	}
	pgStore.Close()
	if status := health.GetStatus(); status != health.Up {
		t.Fatalf("expected health status UP after pgStore.Close(), got %s", status)
	}
}

func TestPostgresCleanupDeletesMarkHealthDownOnReadOnlyError(t *testing.T) {
	health.SetHealthy()
	defer health.SetHealthy()

	ep := &endpoint.Endpoint{Name: "api", Group: "core"}
	cases := []struct {
		name string
		call func(s *Store)
	}{
		{
			name: "DeleteAllEndpointStatusesNotInKeys",
			call: func(s *Store) { s.DeleteAllEndpointStatusesNotInKeys(nil) },
		},
		{
			name: "DeleteAllTriggeredAlertsNotInChecksumsByEndpoint",
			call: func(s *Store) { s.DeleteAllTriggeredAlertsNotInChecksumsByEndpoint(ep, nil) },
		},
		{
			name: "DeleteAllSuiteStatusesNotInKeys_empty",
			call: func(s *Store) { s.DeleteAllSuiteStatusesNotInKeys(nil) },
		},
		{
			name: "DeleteAllSuiteStatusesNotInKeys_subset",
			call: func(s *Store) { s.DeleteAllSuiteStatusesNotInKeys([]string{"suite_a"}) },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			health.SetHealthy()
			behavior := &fakePostgresBehavior{}
			store := newFakeStore(t, "postgres", behavior)
			behavior.setErrors(nil, nil, &pq.Error{Code: "25006", Message: "cannot execute DELETE in a read-only transaction"}, nil, nil)
			tc.call(store)
			if status := health.GetStatus(); status != health.Down {
				t.Fatalf("expected health status DOWN on %s read-only error, got %s", tc.name, status)
			}
			store.Close()
			if status := health.GetStatus(); status != health.Up {
				t.Fatalf("expected health status UP after Close(), got %s", status)
			}
		})
	}
}
