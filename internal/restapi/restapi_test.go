package restapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/persona-id/proxysql-agent/internal/configuration"
	"github.com/persona-id/proxysql-agent/internal/proxysql"

	"gopkg.in/DATA-DOG/go-sqlmock.v2"
)

// Since we can't easily mock the concrete ProxySQL type, we'll test what we can
// by testing the server creation and basic handler setup.
func TestStartAPIServerConfiguration(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		port     int
		wantAddr string
	}{
		{
			name:     "default port 8080",
			port:     8080,
			wantAddr: ":8080",
		},
		{
			name:     "custom port 9090",
			port:     9090,
			wantAddr: ":9090",
		},
		{
			name:     "port 3000",
			port:     3000,
			wantAddr: ":3000",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			config := &configuration.Config{
				API: struct {
					Port            int    `mapstructure:"port"`
					ShutdownAddress string `mapstructure:"shutdown_address"`
				}{
					Port: tt.port,
				},
				Shutdown: struct {
					DrainCheckErrorMsg string `mapstructure:"drain_check_error_msg"`
					DrainCheckRuleID   int    `mapstructure:"drain_check_rule_id"`
					DrainingFile       string `mapstructure:"draining_file"`
					DrainTimeout       int    `mapstructure:"drain_timeout"`
					PauseDelay         int    `mapstructure:"pause_delay"`
					ShutdownTimeout    int    `mapstructure:"shutdown_timeout"`
				}{
					DrainingFile:    "/tmp/draining",
					DrainTimeout:    30,
					ShutdownTimeout: 60,
				},
			}

			// Create a minimal ProxySQL instance for testing
			// Note: This won't actually connect to a database, but will test server setup
			psql := &proxysql.ProxySQL{}
			server := StartAPI(psql, config)

			t.Cleanup(func() {
				server.Close()
			})

			// Test server configuration
			if server.Addr != tt.wantAddr {
				t.Errorf("StartAPI() server.Addr = %v, want %v", server.Addr, tt.wantAddr)
			}

			if server.Handler == nil {
				t.Errorf("StartAPI() server.Handler is nil")
			}

			// Verify timeout configurations
			expectedReadTimeout := 10 * time.Second
			if server.ReadTimeout != expectedReadTimeout {
				t.Errorf("StartAPI() ReadTimeout = %v, want %v", server.ReadTimeout, expectedReadTimeout)
			}

			// WriteTimeout is ShutdownTimeout + 15s buffer so the preStop handler
			// can complete before the server drops the connection.
			expectedWriteTimeout := time.Duration(config.Shutdown.ShutdownTimeout+15) * time.Second
			if server.WriteTimeout != expectedWriteTimeout {
				t.Errorf("StartAPI() WriteTimeout = %v, want %v", server.WriteTimeout, expectedWriteTimeout)
			}

			expectedIdleTimeout := 30 * time.Second
			if server.IdleTimeout != expectedIdleTimeout {
				t.Errorf("StartAPI() IdleTimeout = %v, want %v", server.IdleTimeout, expectedIdleTimeout)
			}

			expectedReadHeaderTimeout := 5 * time.Second
			if server.ReadHeaderTimeout != expectedReadHeaderTimeout {
				t.Errorf("StartAPI() ReadHeaderTimeout = %v, want %v", server.ReadHeaderTimeout, expectedReadHeaderTimeout)
			}
		})
	}
}

func TestRouteRegistration(t *testing.T) {
	t.Parallel()

	config := &configuration.Config{
		API: struct {
			Port            int    `mapstructure:"port"`
			ShutdownAddress string `mapstructure:"shutdown_address"`
		}{
			Port: 0, // Use port 0 to avoid conflicts
		},
		Shutdown: struct {
			DrainCheckErrorMsg string `mapstructure:"drain_check_error_msg"`
			DrainCheckRuleID   int    `mapstructure:"drain_check_rule_id"`
			DrainingFile       string `mapstructure:"draining_file"`
			DrainTimeout       int    `mapstructure:"drain_timeout"`
			PauseDelay         int    `mapstructure:"pause_delay"`
			ShutdownTimeout    int    `mapstructure:"shutdown_timeout"`
		}{
			DrainingFile:    "/tmp/draining",
			DrainTimeout:    30,
			ShutdownTimeout: 60,
		},
	}

	psql := &proxysql.ProxySQL{}
	server := StartAPI(psql, config)

	t.Cleanup(func() {
		server.Close()
	})

	// Verify that the handler is a ServeMux
	mux, ok := server.Handler.(*http.ServeMux)
	if !ok {
		t.Fatal("StartAPI() handler is not *http.ServeMux")
	}

	// Test that routes are registered by making requests
	// Note: These will likely fail due to nil ProxySQL methods, but we can test route registration
	testRoutes := []struct {
		path   string
		method string
	}{
		{"/healthz/started", "GET"},
		{"/healthz/ready", "GET"},
		{"/healthz/live", "GET"},
	}

	for _, route := range testRoutes {
		t.Run(route.path, func(t *testing.T) {
			t.Parallel()

			req := httptest.NewRequestWithContext(t.Context(), route.method, route.path, nil)
			w := httptest.NewRecorder()

			// This will likely panic or error due to nil ProxySQL, but it proves routes are registered
			defer func() {
				if r := recover(); r != nil {
					t.Logf("Route %s %s registered with nil ProxySQL", route.method, route.path)
				}
			}()

			mux.ServeHTTP(w, req)

			// If we get here without panic, check that we didn't get 404 (route not found)
			if w.Code == 404 {
				t.Errorf("Route %s %s not registered (got 404)", route.method, route.path)
			}
		})
	}
}

func TestStartAPIPortFormatting(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		port     int
		expected string
	}{
		{"single digit", 8, ":8"},
		{"double digit", 80, ":80"},
		{"common port", 8080, ":8080"},
		{"high port", 65535, ":65535"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			config := &configuration.Config{
				API: struct {
					Port            int    `mapstructure:"port"`
					ShutdownAddress string `mapstructure:"shutdown_address"`
				}{
					Port: tc.port,
				},
				Shutdown: struct {
					DrainCheckErrorMsg string `mapstructure:"drain_check_error_msg"`
					DrainCheckRuleID   int    `mapstructure:"drain_check_rule_id"`
					DrainingFile       string `mapstructure:"draining_file"`
					DrainTimeout       int    `mapstructure:"drain_timeout"`
					PauseDelay         int    `mapstructure:"pause_delay"`
					ShutdownTimeout    int    `mapstructure:"shutdown_timeout"`
				}{
					DrainingFile:    "/tmp/draining",
					DrainTimeout:    30,
					ShutdownTimeout: 60,
				},
			}

			psql := &proxysql.ProxySQL{}
			server := StartAPI(psql, config)

			t.Cleanup(func() {
				server.Close()
			})

			if server.Addr != tc.expected {
				t.Errorf("Expected address %s, got %s", tc.expected, server.Addr)
			}
		})
	}
}

func TestServerTimeoutConfiguration(t *testing.T) {
	t.Parallel()

	config := &configuration.Config{
		API: struct {
			Port            int    `mapstructure:"port"`
			ShutdownAddress string `mapstructure:"shutdown_address"`
		}{
			Port: 0, // Use port 0 to avoid conflicts
		},
		Shutdown: struct {
			DrainCheckErrorMsg string `mapstructure:"drain_check_error_msg"`
			DrainCheckRuleID   int    `mapstructure:"drain_check_rule_id"`
			DrainingFile       string `mapstructure:"draining_file"`
			DrainTimeout       int    `mapstructure:"drain_timeout"`
			PauseDelay         int    `mapstructure:"pause_delay"`
			ShutdownTimeout    int    `mapstructure:"shutdown_timeout"`
		}{
			DrainingFile:    "/tmp/draining",
			DrainTimeout:    30,
			ShutdownTimeout: 60,
		},
	}

	psql := &proxysql.ProxySQL{}
	server := StartAPI(psql, config)

	t.Cleanup(func() {
		server.Close()
	})

	timeoutTests := []struct {
		name     string
		actual   time.Duration
		expected time.Duration
	}{
		{"ReadTimeout", server.ReadTimeout, 10 * time.Second},
		{"WriteTimeout", server.WriteTimeout, time.Duration(config.Shutdown.ShutdownTimeout+15) * time.Second},
		{"IdleTimeout", server.IdleTimeout, 30 * time.Second},
		{"ReadHeaderTimeout", server.ReadHeaderTimeout, 5 * time.Second},
	}

	for _, tt := range timeoutTests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if tt.actual != tt.expected {
				t.Errorf("%s = %v, want %v", tt.name, tt.actual, tt.expected)
			}
		})
	}
}

// Test that server starts goroutine (we can't test the actual ListenAndServe without binding a port).
func TestStartAPIGoroutineStarted(t *testing.T) {
	t.Parallel()

	config := &configuration.Config{
		API: struct {
			Port            int    `mapstructure:"port"`
			ShutdownAddress string `mapstructure:"shutdown_address"`
		}{
			Port: 0, // Use port 0 to let OS choose available port
		},
		Shutdown: struct {
			DrainCheckErrorMsg string `mapstructure:"drain_check_error_msg"`
			DrainCheckRuleID   int    `mapstructure:"drain_check_rule_id"`
			DrainingFile       string `mapstructure:"draining_file"`
			DrainTimeout       int    `mapstructure:"drain_timeout"`
			PauseDelay         int    `mapstructure:"pause_delay"`
			ShutdownTimeout    int    `mapstructure:"shutdown_timeout"`
		}{
			DrainingFile:    "/tmp/draining",
			DrainTimeout:    30,
			ShutdownTimeout: 60,
		},
	}

	psql := &proxysql.ProxySQL{}
	server := StartAPI(psql, config)

	// Server should be created and ready
	if server == nil {
		t.Fatal("StartAPI() returned nil server")
	}

	// Clean up
	server.Close()

	// The fact that we can close it without error indicates the goroutine was started
	// and the server was properly initialized
}

func TestStartAPIReturnsHTTPServer(t *testing.T) {
	t.Parallel()

	config := &configuration.Config{
		API: struct {
			Port            int    `mapstructure:"port"`
			ShutdownAddress string `mapstructure:"shutdown_address"`
		}{
			Port: 0, // Use port 0 to avoid conflicts
		},
		Shutdown: struct {
			DrainCheckErrorMsg string `mapstructure:"drain_check_error_msg"`
			DrainCheckRuleID   int    `mapstructure:"drain_check_rule_id"`
			DrainingFile       string `mapstructure:"draining_file"`
			DrainTimeout       int    `mapstructure:"drain_timeout"`
			PauseDelay         int    `mapstructure:"pause_delay"`
			ShutdownTimeout    int    `mapstructure:"shutdown_timeout"`
		}{
			DrainingFile:    "/tmp/draining",
			DrainTimeout:    30,
			ShutdownTimeout: 60,
		},
	}

	psql := &proxysql.ProxySQL{}
	server := StartAPI(psql, config)

	t.Cleanup(func() {
		server.Close()
	})

	// Verify it returns an HTTP server
	if server == nil {
		t.Fatal("StartAPI() returned nil")
	}

	// Verify it's the correct type (server is already *http.Server, so just verify it's not nil)
	// No need for type assertion since StartAPI already returns *http.Server
}

func newShutdownTestConfig() *configuration.Config {
	config := &configuration.Config{}
	config.API.Port = 0
	config.API.ShutdownAddress = "127.0.0.1:0"
	config.Shutdown.DrainingFile = "/tmp/draining"
	config.Shutdown.DrainTimeout = 30
	config.Shutdown.ShutdownTimeout = 60

	return config
}

func TestProbeServerDoesNotServeShutdown(t *testing.T) {
	t.Parallel()

	server := StartAPI(&proxysql.ProxySQL{}, newShutdownTestConfig())

	t.Cleanup(func() {
		server.Close()
	})

	for _, method := range []string{http.MethodGet, http.MethodPost} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()

			req := httptest.NewRequestWithContext(t.Context(), method, "/shutdown", nil)
			w := httptest.NewRecorder()

			server.Handler.ServeHTTP(w, req)

			if w.Code != http.StatusNotFound {
				t.Errorf("%s /shutdown on probe server = %d, want %d", method, w.Code, http.StatusNotFound)
			}
		})
	}
}

func TestStartShutdownAPI(t *testing.T) {
	t.Parallel()

	config := newShutdownTestConfig()
	config.API.ShutdownAddress = "127.0.0.1:18081"

	server := StartShutdownAPI(&proxysql.ProxySQL{}, config)

	t.Cleanup(func() {
		server.Close()
	})

	if server.Addr != "127.0.0.1:18081" {
		t.Errorf("StartShutdownAPI() Addr = %v, want 127.0.0.1:18081", server.Addr)
	}

	expectedWriteTimeout := time.Duration(config.Shutdown.ShutdownTimeout+15) * time.Second
	if server.WriteTimeout != expectedWriteTimeout {
		t.Errorf("StartShutdownAPI() WriteTimeout = %v, want %v", server.WriteTimeout, expectedWriteTimeout)
	}
}

func TestShutdownServerRoutes(t *testing.T) {
	t.Parallel()

	server := StartShutdownAPI(&proxysql.ProxySQL{}, newShutdownTestConfig())

	t.Cleanup(func() {
		server.Close()
	})

	tests := []struct {
		name     string
		method   string
		path     string
		wantCode int
	}{
		{"healthz not served", http.MethodGet, "/healthz/ready", http.StatusNotFound},
		{"unknown path", http.MethodGet, "/", http.StatusNotFound},
		{"delete not allowed", http.MethodDelete, "/shutdown", http.StatusMethodNotAllowed},
		{"put not allowed", http.MethodPut, "/shutdown", http.StatusMethodNotAllowed},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			req := httptest.NewRequestWithContext(t.Context(), tt.method, tt.path, nil)
			w := httptest.NewRecorder()

			server.Handler.ServeHTTP(w, req)

			if w.Code != tt.wantCode {
				t.Errorf("%s %s = %d, want %d", tt.method, tt.path, w.Code, tt.wantCode)
			}
		})
	}
}

func TestReadinessAndLivenessAuthGuard(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name               string
		path               string
		runMode            string
		readinessAuthCheck bool
		draining           bool
		setupMock          func(mock sqlmock.Sqlmock)
		wantCode           int
		wantProbe          string
		wantStatus         string
		wantMessage        string
		wantAuth           *proxysql.AuthProbeResult
		forbidInBody       string
	}{
		{
			name:               "satellite readiness passes with active frontend users",
			path:               "/healthz/ready",
			runMode:            "satellite",
			readinessAuthCheck: true,
			setupMock: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery("FROM runtime_mysql_servers").
					WillReturnRows(sqlmock.NewRows([]string{"total", "online", "shunned"}).AddRow(2, 2, 0))
				mock.ExpectQuery("FROM mysql_connections").
					WillReturnRows(sqlmock.NewRows([]string{"Client_Connections_connected"}).AddRow(5))
				mock.ExpectQuery("FROM runtime_mysql_users WHERE active = 1 AND frontend = 1").
					WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(3))
			},
			wantCode:    http.StatusOK,
			wantProbe:   "readiness",
			wantStatus:  "ok",
			wantMessage: "all backends online",
			wantAuth: &proxysql.AuthProbeResult{
				Ready:               true,
				ActiveFrontendUsers: 3,
			},
		},
		{
			name:               "satellite readiness returns 503 with zero active frontend users",
			path:               "/healthz/ready",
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
			wantCode:    http.StatusServiceUnavailable,
			wantProbe:   "readiness",
			wantStatus:  "not_ready",
			wantMessage: "no active frontend mysql users",
			wantAuth: &proxysql.AuthProbeResult{
				Ready:               false,
				ActiveFrontendUsers: 0,
				Reason:              "no_active_frontend_users",
			},
		},
		{
			name:               "satellite readiness fails closed without raw error on admin query error",
			path:               "/healthz/ready",
			runMode:            "satellite",
			readinessAuthCheck: true,
			setupMock: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery("FROM runtime_mysql_servers").
					WillReturnRows(sqlmock.NewRows([]string{"total", "online", "shunned"}).AddRow(2, 2, 0))
				mock.ExpectQuery("FROM mysql_connections").
					WillReturnRows(sqlmock.NewRows([]string{"Client_Connections_connected"}).AddRow(1))
				mock.ExpectQuery("FROM runtime_mysql_users WHERE active = 1 AND frontend = 1").
					WillReturnError(proxysql.ErrDatabase)
			},
			wantCode:    http.StatusServiceUnavailable,
			wantProbe:   "readiness",
			wantStatus:  "not_ready",
			wantMessage: "unable to verify frontend mysql users",
			wantAuth: &proxysql.AuthProbeResult{
				Ready:               false,
				ActiveFrontendUsers: 0,
				Reason:              "admin_query_failed",
			},
			forbidInBody: proxysql.ErrDatabase.Error(),
		},
		{
			name:               "satellite readiness skips auth check when disabled",
			path:               "/healthz/ready",
			runMode:            "satellite",
			readinessAuthCheck: false,
			setupMock: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery("FROM runtime_mysql_servers").
					WillReturnRows(sqlmock.NewRows([]string{"total", "online", "shunned"}).AddRow(2, 2, 0))
				mock.ExpectQuery("FROM mysql_connections").
					WillReturnRows(sqlmock.NewRows([]string{"Client_Connections_connected"}).AddRow(1))
			},
			wantCode:    http.StatusOK,
			wantProbe:   "readiness",
			wantStatus:  "ok",
			wantMessage: "all backends online",
			wantAuth:    nil,
		},
		{
			name:               "core readiness skips auth check even when enabled",
			path:               "/healthz/ready",
			runMode:            "core",
			readinessAuthCheck: true,
			setupMock: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery("FROM runtime_mysql_servers").
					WillReturnRows(sqlmock.NewRows([]string{"total", "online", "shunned"}).AddRow(2, 2, 0))
				mock.ExpectQuery("FROM mysql_connections").
					WillReturnRows(sqlmock.NewRows([]string{"Client_Connections_connected"}).AddRow(1))
			},
			wantCode:    http.StatusOK,
			wantProbe:   "readiness",
			wantStatus:  "ok",
			wantMessage: "all backends online",
			wantAuth:    nil,
		},
		{
			name:               "satellite readiness preserves draining precedence",
			path:               "/healthz/ready",
			runMode:            "satellite",
			readinessAuthCheck: true,
			draining:           true,
			setupMock: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery("FROM runtime_mysql_servers").
					WillReturnRows(sqlmock.NewRows([]string{"total", "online", "shunned"}).AddRow(2, 2, 0))
				mock.ExpectQuery("FROM mysql_connections").
					WillReturnRows(sqlmock.NewRows([]string{"Client_Connections_connected"}).AddRow(1))
				mock.ExpectQuery("FROM runtime_mysql_users WHERE active = 1 AND frontend = 1").
					WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
			},
			wantCode:    http.StatusServiceUnavailable,
			wantProbe:   "readiness",
			wantStatus:  "draining",
			wantMessage: "draining traffic",
			wantAuth: &proxysql.AuthProbeResult{
				Ready:               false,
				ActiveFrontendUsers: 0,
				Reason:              "no_active_frontend_users",
			},
		},
		{
			name:               "satellite liveness skips auth check and stays 200",
			path:               "/healthz/live",
			runMode:            "satellite",
			readinessAuthCheck: true,
			setupMock: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery("FROM runtime_mysql_servers").
					WillReturnRows(sqlmock.NewRows([]string{"total", "online", "shunned"}).AddRow(2, 2, 0))
				mock.ExpectQuery("FROM mysql_connections").
					WillReturnRows(sqlmock.NewRows([]string{"Client_Connections_connected"}).AddRow(1))
			},
			wantCode:    http.StatusOK,
			wantProbe:   "liveness",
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

			cfg := newShutdownTestConfig()
			cfg.RunMode = tt.runMode
			cfg.Satellite.ReadinessAuthCheck = tt.readinessAuthCheck
			cfg.Shutdown.DrainingFile = filepath.Join(t.TempDir(), "draining")

			if tt.draining {
				if writeErr := os.WriteFile(cfg.Shutdown.DrainingFile, nil, 0o600); writeErr != nil {
					t.Fatalf("Failed to create draining file: %v", writeErr)
				}
			}

			tt.setupMock(mock)

			psql := proxysql.NewWithDB(db, cfg)
			server := StartAPI(psql, cfg)

			t.Cleanup(func() {
				server.Close()
			})

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tt.path, nil)
			w := httptest.NewRecorder()

			server.Handler.ServeHTTP(w, req)

			if w.Code != tt.wantCode {
				t.Fatalf("GET %s status = %d, want %d (body: %s)", tt.path, w.Code, tt.wantCode, w.Body.String())
			}

			if tt.forbidInBody != "" && strings.Contains(w.Body.String(), tt.forbidInBody) {
				t.Errorf("GET %s body leaked raw error %q: %s", tt.path, tt.forbidInBody, w.Body.String())
			}

			assertProbeHTTPBody(t, w.Body.Bytes(), tt.wantProbe, tt.wantStatus, tt.wantMessage, tt.wantAuth)

			if mockErr := mock.ExpectationsWereMet(); mockErr != nil {
				t.Errorf("SQL expectations not met: %v", mockErr)
			}
		})
	}
}

func assertProbeHTTPBody(
	t *testing.T,
	body []byte,
	wantProbe, wantStatus, wantMessage string,
	wantAuth *proxysql.AuthProbeResult,
) {
	t.Helper()

	var got proxysql.ProbeResult
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("failed to unmarshal response JSON %q: %v", string(body), err)
	}

	if got.Probe != wantProbe {
		t.Errorf("probe = %q, want %q", got.Probe, wantProbe)
	}

	if got.Status != wantStatus {
		t.Errorf("status = %q, want %q", got.Status, wantStatus)
	}

	if got.Message != wantMessage {
		t.Errorf("message = %q, want %q", got.Message, wantMessage)
	}

	if wantAuth == nil {
		if got.Auth != nil {
			t.Errorf("auth = %+v, want nil", got.Auth)
		}

		return
	}

	if got.Auth == nil {
		t.Fatalf("auth = nil, want %+v", wantAuth)
	}

	if *got.Auth != *wantAuth {
		t.Errorf("auth = %+v, want %+v", *got.Auth, *wantAuth)
	}
}
