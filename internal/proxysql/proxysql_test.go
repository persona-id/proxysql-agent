package proxysql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/persona-id/proxysql-agent/internal/configuration"

	"gopkg.in/DATA-DOG/go-sqlmock.v2"
)

func TestPing(t *testing.T) {
	t.Parallel()

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("Error creating mock database: %v", err)
	}
	defer db.Close()

	proxy := &ProxySQL{
		clientset:     nil,
		conn:          db,
		settings:      newTestConfig(),
		shutdownOnce:  sync.Once{},
		shutdownPhase: PhaseRunning,
		shutdownMu:    sync.RWMutex{},
		httpServers:   nil,
	}

	err = proxy.Ping(context.Background())
	if err != nil {
		t.Errorf("Ping() returned an error: %v", err)
	}

	if proxy.conn == nil {
		t.Error("Conn should not be nil")
	}

	err = mock.ExpectationsWereMet()
	if err != nil {
		t.Errorf("SQL expectations were not met: %v", err)
	}
}

func TestProcessResults(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		input          ProbeResult
		expectedStatus string
		expectedMsg    string
	}{
		{
			name: "all backends online",
			input: ProbeResult{
				Backends: &struct {
					Online  int `json:"online,omitempty"`
					Shunned int `json:"shunned,omitempty"`
					Total   int `json:"total,omitempty"`
				}{Online: 3, Shunned: 0, Total: 3},
			},
			expectedStatus: "ok",
			expectedMsg:    "all backends online",
		},
		{
			name: "some backends offline",
			input: ProbeResult{
				Backends: &struct {
					Online  int `json:"online,omitempty"`
					Shunned int `json:"shunned,omitempty"`
					Total   int `json:"total,omitempty"`
				}{Online: 2, Shunned: 0, Total: 3},
			},
			expectedStatus: "ok",
			expectedMsg:    "some backends offline",
		},
		{
			name: "all backends offline",
			input: ProbeResult{
				Backends: &struct {
					Online  int `json:"online,omitempty"`
					Shunned int `json:"shunned,omitempty"`
					Total   int `json:"total,omitempty"`
				}{Online: 0, Shunned: 0, Total: 3},
			},
			expectedStatus: "ok",
			expectedMsg:    "all backends offline",
		},
		{
			name: "draining",
			input: ProbeResult{
				Draining: true,
				Backends: &struct {
					Online  int `json:"online,omitempty"`
					Shunned int `json:"shunned,omitempty"`
					Total   int `json:"total,omitempty"`
				}{Online: 3, Shunned: 0, Total: 3},
			},
			expectedStatus: "draining",
			expectedMsg:    "draining traffic",
		},
		{
			name: "draining with all backends offline",
			input: ProbeResult{
				Draining: true,
				Backends: &struct {
					Online  int `json:"online,omitempty"`
					Shunned int `json:"shunned,omitempty"`
					Total   int `json:"total,omitempty"`
				}{Online: 0, Shunned: 0, Total: 3},
			},
			expectedStatus: "draining",
			expectedMsg:    "draining traffic",
		},
		{
			name: "auth ready with backends online",
			input: ProbeResult{
				Auth: &AuthProbeResult{
					Ready:               true,
					ActiveFrontendUsers: 2,
				},
				Backends: &struct {
					Online  int `json:"online,omitempty"`
					Shunned int `json:"shunned,omitempty"`
					Total   int `json:"total,omitempty"`
				}{Online: 3, Shunned: 0, Total: 3},
			},
			expectedStatus: "ok",
			expectedMsg:    "all backends online",
		},
		{
			name: "auth not ready with zero active frontend users",
			input: ProbeResult{
				Auth: &AuthProbeResult{
					Ready:               false,
					ActiveFrontendUsers: 0,
					Reason:              authReasonNoActiveFrontendUsers,
				},
				Backends: &struct {
					Online  int `json:"online,omitempty"`
					Shunned int `json:"shunned,omitempty"`
					Total   int `json:"total,omitempty"`
				}{Online: 3, Shunned: 0, Total: 3},
			},
			expectedStatus: "not_ready",
			expectedMsg:    "no active frontend mysql users",
		},
		{
			name: "auth not ready on admin query failure",
			input: ProbeResult{
				Auth: &AuthProbeResult{
					Ready:               false,
					ActiveFrontendUsers: 0,
					Reason:              authReasonAdminQueryFailed,
				},
				Backends: &struct {
					Online  int `json:"online,omitempty"`
					Shunned int `json:"shunned,omitempty"`
					Total   int `json:"total,omitempty"`
				}{Online: 3, Shunned: 0, Total: 3},
			},
			expectedStatus: "not_ready",
			expectedMsg:    "unable to verify frontend mysql users",
		},
		{
			name: "draining takes precedence over auth not ready",
			input: ProbeResult{
				Draining: true,
				Auth: &AuthProbeResult{
					Ready:               false,
					ActiveFrontendUsers: 0,
					Reason:              authReasonNoActiveFrontendUsers,
				},
				Backends: &struct {
					Online  int `json:"online,omitempty"`
					Shunned int `json:"shunned,omitempty"`
					Total   int `json:"total,omitempty"`
				}{Online: 3, Shunned: 0, Total: 3},
			},
			expectedStatus: "draining",
			expectedMsg:    "draining traffic",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			result := processResults(tt.input)

			if result.Status != tt.expectedStatus {
				t.Errorf("processResults() status = %q, want %q", result.Status, tt.expectedStatus)
			}

			if result.Message != tt.expectedMsg {
				t.Errorf("processResults() message = %q, want %q", result.Message, tt.expectedMsg)
			}
		})
	}
}

func TestProbeBackends(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		setupMock       func(mock sqlmock.Sqlmock)
		shutdownPhase   ShutdownPhase
		expectedTotal   int
		expectedOnline  int
		expectedShunned int
		expectedErr     bool
	}{
		{
			name: "successful query",
			setupMock: func(mock sqlmock.Sqlmock) {
				rows := sqlmock.NewRows([]string{"total", "online", "shunned"}).
					AddRow(5, 4, 1)
				mock.ExpectQuery("SELECT").WillReturnRows(rows)
			},
			shutdownPhase:   PhaseRunning,
			expectedTotal:   5,
			expectedOnline:  4,
			expectedShunned: 1,
			expectedErr:     false,
		},
		{
			name: "query error",
			setupMock: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery("SELECT").WillReturnError(ErrDatabase)
			},
			shutdownPhase:   PhaseRunning,
			expectedTotal:   -1,
			expectedOnline:  -1,
			expectedShunned: -1,
			expectedErr:     true,
		},
		{
			name:            "shutting down returns zeros",
			setupMock:       func(_ sqlmock.Sqlmock) {},
			shutdownPhase:   PhaseDraining,
			expectedTotal:   0,
			expectedOnline:  0,
			expectedShunned: 0,
			expectedErr:     false,
		},
		{
			name: "empty table returns zeros not scan error",
			setupMock: func(mock sqlmock.Sqlmock) {
				rows := sqlmock.NewRows([]string{"total", "online", "shunned"}).
					AddRow(0, nil, nil)
				mock.ExpectQuery("SELECT").WillReturnRows(rows)
			},
			shutdownPhase:   PhaseRunning,
			expectedTotal:   0,
			expectedOnline:  0,
			expectedShunned: 0,
			expectedErr:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("Error creating mock database: %v", err)
			}
			defer db.Close()

			proxy := &ProxySQL{
				conn:          db,
				settings:      newTestConfig(),
				shutdownPhase: tt.shutdownPhase,
			}

			tt.setupMock(mock)

			total, online, shunned, err := proxy.probeBackends(context.Background())

			if (err != nil) != tt.expectedErr {
				t.Errorf("probeBackends() error = %v, wantErr %v", err, tt.expectedErr)
			}

			if total != tt.expectedTotal {
				t.Errorf("probeBackends() total = %d, want %d", total, tt.expectedTotal)
			}

			if online != tt.expectedOnline {
				t.Errorf("probeBackends() online = %d, want %d", online, tt.expectedOnline)
			}

			if shunned != tt.expectedShunned {
				t.Errorf("probeBackends() shunned = %d, want %d", shunned, tt.expectedShunned)
			}

			mockErr := mock.ExpectationsWereMet()
			if mockErr != nil {
				t.Errorf("SQL expectations not met: %v", mockErr)
			}
		})
	}
}

func TestProbeClients(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		setupMock     func(mock sqlmock.Sqlmock)
		shutdownPhase ShutdownPhase
		expectedCount int
		expectedErr   bool
	}{
		{
			name: "returns connected client count",
			setupMock: func(mock sqlmock.Sqlmock) {
				rows := sqlmock.NewRows([]string{"Client_Connections_connected"}).AddRow(5)
				mock.ExpectQuery("SELECT").WillReturnRows(rows)
			},
			shutdownPhase: PhaseRunning,
			expectedCount: 5,
			expectedErr:   false,
		},
		{
			name: "null result returns zero not minus one",
			setupMock: func(mock sqlmock.Sqlmock) {
				rows := sqlmock.NewRows([]string{"Client_Connections_connected"}).AddRow(nil)
				mock.ExpectQuery("SELECT").WillReturnRows(rows)
			},
			shutdownPhase: PhaseRunning,
			expectedCount: 0,
			expectedErr:   false,
		},
		{
			name: "returns actual count while draining",
			setupMock: func(mock sqlmock.Sqlmock) {
				rows := sqlmock.NewRows([]string{"Client_Connections_connected"}).AddRow(15)
				mock.ExpectQuery("SELECT").WillReturnRows(rows)
			},
			shutdownPhase: PhaseDraining,
			expectedCount: 15,
			expectedErr:   false,
		},
		{
			name: "query error returns error",
			setupMock: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery("SELECT").WillReturnError(ErrDatabase)
			},
			shutdownPhase: PhaseRunning,
			expectedCount: -1,
			expectedErr:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("Error creating mock database: %v", err)
			}
			defer db.Close()

			proxy := &ProxySQL{
				conn:          db,
				settings:      newTestConfig(),
				shutdownPhase: tt.shutdownPhase,
			}

			tt.setupMock(mock)

			count, err := proxy.ProbeClients(context.Background())

			if (err != nil) != tt.expectedErr {
				t.Errorf("ProbeClients() error = %v, wantErr %v", err, tt.expectedErr)
			}

			if count != tt.expectedCount {
				t.Errorf("ProbeClients() count = %d, want %d", count, tt.expectedCount)
			}

			mockErr := mock.ExpectationsWereMet()
			if mockErr != nil {
				t.Errorf("SQL expectations not met: %v", mockErr)
			}
		})
	}
}

// Return a config for testing purposes.
// This method is used in all the test files in this directory.
func newTestConfig() *configuration.Config {
	return &configuration.Config{
		StartDelay: 0,
		Log: struct {
			Level  string `mapstructure:"level"`
			Format string `mapstructure:"format"`
			Source bool   `mapstructure:"source"`
			Probes bool   `mapstructure:"probes"`
		}{
			Level:  "INFO",
			Format: "text",
			Source: false,
			Probes: false,
		},
		ProxySQL: struct {
			Address        string `mapstructure:"address"`
			Username       string `mapstructure:"username"`
			Password       string `mapstructure:"password"`
			ConnectTimeout int    `mapstructure:"connect_timeout"`
		}{
			Address:  "127.0.0.1:6032",
			Username: "radmin",
			Password: "",
		},
		RunMode: "",
		Core: struct {
			PodSelector struct {
				Namespace string `mapstructure:"namespace"`
				App       string `mapstructure:"app"`
				Component string `mapstructure:"component"`
			} `mapstructure:"podselector"`
			Interval int `mapstructure:"interval"`
		}{
			PodSelector: struct {
				Namespace string `mapstructure:"namespace"`
				App       string `mapstructure:"app"`
				Component string `mapstructure:"component"`
			}{
				Namespace: "proxysql",
				App:       "proxysql",
				Component: "core",
			},
			Interval: 10,
		},
		Satellite: struct {
			Interval           int  `mapstructure:"interval"`
			ReadinessAuthCheck bool `mapstructure:"readiness_auth_check"`
		}{
			Interval:           10,
			ReadinessAuthCheck: true,
		},
		Interfaces: []string{},
	}
}

// pingSequenceDriver hands out connections whose Ping fails a fixed number of times
// before succeeding. The vendored sqlmock cannot mock pings, and a refused ping is the
// exact condition waitForProxySQL exists to ride out.
type pingSequenceDriver struct {
	remainingFailures *atomic.Int32
}

func (d pingSequenceDriver) Open(_ string) (driver.Conn, error) {
	return pingSequenceConn(d), nil
}

type pingSequenceConn struct {
	remainingFailures *atomic.Int32
}

func (c pingSequenceConn) Ping(_ context.Context) error {
	if c.remainingFailures.Add(-1) >= 0 {
		return errConnectionRefused
	}

	return nil
}

func (c pingSequenceConn) Prepare(_ string) (driver.Stmt, error) { return nil, errNotImplemented }
func (c pingSequenceConn) Close() error                          { return nil }
func (c pingSequenceConn) Begin() (driver.Tx, error)             { return nil, errNotImplemented }

var (
	errConnectionRefused = errors.New("connect: connection refused")
	errNotImplemented    = errors.New("not implemented")
)

// openPingSequenceDB registers a uniquely named driver whose first `failures` pings fail.
func openPingSequenceDB(t *testing.T, failures int32) *sql.DB {
	t.Helper()

	remaining := &atomic.Int32{}
	remaining.Store(failures)

	name := "ping-sequence-" + t.Name()
	sql.Register(name, pingSequenceDriver{remainingFailures: remaining})

	db, err := sql.Open(name, "")
	if err != nil {
		t.Fatalf("sql.Open() returned an error: %v", err)
	}

	t.Cleanup(func() { db.Close() })

	return db
}

func TestWaitForProxySQLSucceedsImmediately(t *testing.T) {
	t.Parallel()

	db := openPingSequenceDB(t, 0)

	err := waitForProxySQL(context.Background(), db, time.Second, time.Millisecond, "127.0.0.1:6032")
	if err != nil {
		t.Errorf("waitForProxySQL() returned an error: %v", err)
	}
}

func TestWaitForProxySQLRetriesUntilReady(t *testing.T) {
	t.Parallel()

	db := openPingSequenceDB(t, 3)

	err := waitForProxySQL(context.Background(), db, time.Second, time.Millisecond, "127.0.0.1:6032")
	if err != nil {
		t.Errorf("waitForProxySQL() returned an error after retrying: %v", err)
	}
}

func TestWaitForProxySQLGivesUpAfterTimeout(t *testing.T) {
	t.Parallel()

	// Never succeeds, so the loop has to be bounded by the timeout.
	db := openPingSequenceDB(t, math.MaxInt32)

	start := time.Now()

	err := waitForProxySQL(context.Background(), db, 50*time.Millisecond, time.Millisecond, "127.0.0.1:6032")
	if err == nil {
		t.Fatal("waitForProxySQL() should have returned an error when ProxySQL never came up")
	}

	if !errors.Is(err, ErrProxySQLUnreachable) {
		t.Errorf("error should wrap ErrProxySQLUnreachable, got: %v", err)
	}

	// The underlying ping failure should survive in the chain for debugging.
	if !errors.Is(err, errConnectionRefused) {
		t.Errorf("error should wrap the ping failure, got: %v", err)
	}

	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("waitForProxySQL() overran its timeout, took %s", elapsed)
	}
}

// A zero timeout preserves the original single-attempt behavior, so callers that want to
// fail fast still can.
func TestWaitForProxySQLZeroTimeoutMakesOneAttempt(t *testing.T) {
	t.Parallel()

	db := openPingSequenceDB(t, math.MaxInt32)

	err := waitForProxySQL(context.Background(), db, 0, time.Millisecond, "127.0.0.1:6032")
	if err == nil {
		t.Fatal("waitForProxySQL() should have returned an error with a zero timeout")
	}

	if !errors.Is(err, ErrProxySQLUnreachable) {
		t.Errorf("error should wrap ErrProxySQLUnreachable, got: %v", err)
	}

	if !strings.Contains(err.Error(), "after 1 attempts") {
		t.Errorf("a zero timeout should make exactly one attempt, got: %v", err)
	}
}

func TestWaitForProxySQLStopsOnContextCancel(t *testing.T) {
	t.Parallel()

	db := openPingSequenceDB(t, math.MaxInt32)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := waitForProxySQL(ctx, db, time.Hour, time.Millisecond, "127.0.0.1:6032")
	if err == nil {
		t.Fatal("waitForProxySQL() should have returned an error on a cancelled context")
	}

	if !errors.Is(err, ErrProxySQLUnreachable) {
		t.Errorf("error should wrap ErrProxySQLUnreachable, got: %v", err)
	}
}

func TestClearShutdownDrainFile(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		contents  *string // nil means no file
		wantExist bool
	}{
		{name: "agent shutdown marker is removed", contents: new(shutdownDrainMarker), wantExist: false},
		{name: "operator-created empty file is kept", contents: new(""), wantExist: true},
		{name: "file with other contents is kept", contents: new("maintenance\n"), wantExist: true},
		{name: "missing file is a no-op", contents: nil, wantExist: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "draining")

			if tt.contents != nil {
				if err := os.WriteFile(path, []byte(*tt.contents), 0o600); err != nil {
					t.Fatalf("failed to write drain file: %v", err)
				}
			}

			clearShutdownDrainFile(path)

			_, err := os.Stat(path)
			if exists := err == nil; exists != tt.wantExist {
				t.Errorf("drain file exists = %v, want %v", exists, tt.wantExist)
			}
		})
	}
}

func TestStartDrainingFileIsClearedOnRestart(t *testing.T) {
	t.Parallel()

	cfg := newTestConfig()
	cfg.Shutdown.DrainingFile = filepath.Join(t.TempDir(), "draining")

	proxy := &ProxySQL{settings: cfg, shutdownPhase: PhaseRunning}

	if err := proxy.startDraining(); err != nil {
		t.Fatalf("startDraining() returned error: %v", err)
	}

	if !proxy.probeDraining() {
		t.Fatal("probeDraining() = false after startDraining(), want true")
	}

	clearShutdownDrainFile(cfg.Shutdown.DrainingFile)

	if proxy.probeDraining() {
		t.Error("probeDraining() = true after a restart cleared the drain file, want false")
	}
}

func TestStoppedChannel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		phases     []ShutdownPhase
		wantClosed bool
	}{
		{name: "open while running", phases: nil, wantClosed: false},
		{name: "open while draining", phases: []ShutdownPhase{PhaseDraining}, wantClosed: false},
		{name: "open while stopping", phases: []ShutdownPhase{PhaseDraining, PhaseStopping}, wantClosed: false},
		{name: "closed once stopped", phases: []ShutdownPhase{PhaseDraining, PhaseStopping, PhaseStopped}, wantClosed: true},
		{name: "repeated stopped does not panic", phases: []ShutdownPhase{PhaseStopped, PhaseStopped}, wantClosed: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			proxy := &ProxySQL{settings: newTestConfig(), shutdownPhase: PhaseRunning}
			stopped := proxy.Stopped()

			for _, phase := range tt.phases {
				proxy.setShutdownPhase(phase)
			}

			select {
			case <-stopped:
				if !tt.wantClosed {
					t.Error("Stopped() closed, want open")
				}
			default:
				if tt.wantClosed {
					t.Error("Stopped() open, want closed")
				}
			}
		})
	}
}

func TestRunReadinessProbes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name               string
		runMode            string
		readinessAuthCheck bool
		livenessOnly       bool
		setupMock          func(mock sqlmock.Sqlmock)
		wantStatus         string
		wantMessage        string
		wantAuth           *AuthProbeResult
	}{
		{
			name:               "satellite with active frontend users is ready",
			runMode:            "satellite",
			readinessAuthCheck: true,
			setupMock: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery("FROM runtime_mysql_servers").
					WillReturnRows(sqlmock.NewRows([]string{"total", "online", "shunned"}).AddRow(2, 2, 0))
				mock.ExpectQuery("FROM mysql_connections").
					WillReturnRows(sqlmock.NewRows([]string{"Client_Connections_connected"}).AddRow(4))
				mock.ExpectQuery("FROM runtime_mysql_users WHERE active = 1 AND frontend = 1").
					WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(3))
			},
			wantStatus:  "ok",
			wantMessage: "all backends online",
			wantAuth: &AuthProbeResult{
				Ready:               true,
				ActiveFrontendUsers: 3,
			},
		},
		{
			name:               "satellite with zero active frontend users is not ready",
			runMode:            "satellite",
			readinessAuthCheck: true,
			setupMock: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery("FROM runtime_mysql_servers").
					WillReturnRows(sqlmock.NewRows([]string{"total", "online", "shunned"}).AddRow(2, 2, 0))
				mock.ExpectQuery("FROM mysql_connections").
					WillReturnRows(sqlmock.NewRows([]string{"Client_Connections_connected"}).AddRow(0))
				mock.ExpectQuery("FROM runtime_mysql_users WHERE active = 1 AND frontend = 1").
					WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
			},
			wantStatus:  "not_ready",
			wantMessage: "no active frontend mysql users",
			wantAuth: &AuthProbeResult{
				Ready:               false,
				ActiveFrontendUsers: 0,
				Reason:              authReasonNoActiveFrontendUsers,
			},
		},
		{
			name:               "satellite admin auth query error fails closed",
			runMode:            "satellite",
			readinessAuthCheck: true,
			setupMock: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery("FROM runtime_mysql_servers").
					WillReturnRows(sqlmock.NewRows([]string{"total", "online", "shunned"}).AddRow(2, 2, 0))
				mock.ExpectQuery("FROM mysql_connections").
					WillReturnRows(sqlmock.NewRows([]string{"Client_Connections_connected"}).AddRow(1))
				mock.ExpectQuery("FROM runtime_mysql_users WHERE active = 1 AND frontend = 1").
					WillReturnError(ErrDatabase)
			},
			wantStatus:  "not_ready",
			wantMessage: "unable to verify frontend mysql users",
			wantAuth: &AuthProbeResult{
				Ready:               false,
				ActiveFrontendUsers: 0,
				Reason:              authReasonAdminQueryFailed,
			},
		},
		{
			name:               "satellite with readiness auth check disabled skips user query",
			runMode:            "satellite",
			readinessAuthCheck: false,
			setupMock: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery("FROM runtime_mysql_servers").
					WillReturnRows(sqlmock.NewRows([]string{"total", "online", "shunned"}).AddRow(2, 2, 0))
				mock.ExpectQuery("FROM mysql_connections").
					WillReturnRows(sqlmock.NewRows([]string{"Client_Connections_connected"}).AddRow(1))
			},
			wantStatus:  "ok",
			wantMessage: "all backends online",
			wantAuth:    nil,
		},
		{
			name:               "core mode skips user query even when enabled",
			runMode:            "core",
			readinessAuthCheck: true,
			setupMock: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery("FROM runtime_mysql_servers").
					WillReturnRows(sqlmock.NewRows([]string{"total", "online", "shunned"}).AddRow(2, 2, 0))
				mock.ExpectQuery("FROM mysql_connections").
					WillReturnRows(sqlmock.NewRows([]string{"Client_Connections_connected"}).AddRow(1))
			},
			wantStatus:  "ok",
			wantMessage: "all backends online",
			wantAuth:    nil,
		},
		{
			name:               "liveness RunProbes skips user query on satellites",
			runMode:            "satellite",
			readinessAuthCheck: true,
			livenessOnly:       true,
			setupMock: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery("FROM runtime_mysql_servers").
					WillReturnRows(sqlmock.NewRows([]string{"total", "online", "shunned"}).AddRow(2, 2, 0))
				mock.ExpectQuery("FROM mysql_connections").
					WillReturnRows(sqlmock.NewRows([]string{"Client_Connections_connected"}).AddRow(1))
			},
			wantStatus:  "ok",
			wantMessage: "all backends online",
			wantAuth:    nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("Error creating mock database: %v", err)
			}
			defer db.Close()

			cfg := newTestConfig()
			cfg.RunMode = tt.runMode
			cfg.Satellite.ReadinessAuthCheck = tt.readinessAuthCheck
			cfg.Shutdown.DrainingFile = t.TempDir() + "/draining"

			tt.setupMock(mock)

			proxy := NewWithDB(db, cfg)

			var got ProbeResult
			if tt.livenessOnly {
				got, err = proxy.RunProbes(t.Context())
			} else {
				got, err = proxy.RunReadinessProbes(t.Context())
			}

			if err != nil {
				t.Fatalf("probe returned unexpected error: %v", err)
			}

			if got.Status != tt.wantStatus {
				t.Errorf("status = %q, want %q", got.Status, tt.wantStatus)
			}

			if got.Message != tt.wantMessage {
				t.Errorf("message = %q, want %q", got.Message, tt.wantMessage)
			}

			assertAuthProbeResult(t, got.Auth, tt.wantAuth)

			if mockErr := mock.ExpectationsWereMet(); mockErr != nil {
				t.Errorf("SQL expectations not met: %v", mockErr)
			}
		})
	}
}

func assertAuthProbeResult(t *testing.T, got, want *AuthProbeResult) {
	t.Helper()

	if want == nil {
		if got != nil {
			t.Errorf("auth = %+v, want nil", got)
		}

		return
	}

	if got == nil {
		t.Fatalf("auth = nil, want %+v", want)
	}

	if *got != *want {
		t.Errorf("auth = %+v, want %+v", *got, *want)
	}
}

func TestProbeSatelliteAuthNilConn(t *testing.T) {
	t.Parallel()

	cfg := newTestConfig()
	cfg.RunMode = "satellite"
	cfg.Satellite.ReadinessAuthCheck = true

	proxy := NewWithDB(nil, cfg)

	got := proxy.probeSatelliteAuth(t.Context())
	want := &AuthProbeResult{
		Ready:               false,
		ActiveFrontendUsers: 0,
		Reason:              authReasonAdminConnectionUnavail,
	}

	assertAuthProbeResult(t, got, want)
}
