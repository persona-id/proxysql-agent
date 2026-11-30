package proxysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/persona-id/proxysql-agent/internal/configuration"

	// Import the mysql driver functionality.
	_ "github.com/go-sql-driver/mysql"
	"k8s.io/client-go/kubernetes"
)

// ShutdownPhase represents the current shutdown state.
type ShutdownPhase int

const (
	PhaseRunning ShutdownPhase = iota
	PhaseDraining
	PhaseStopping
	PhaseStopped
)

func (p ShutdownPhase) String() string {
	switch p {
	case PhaseRunning:
		return "running"
	case PhaseDraining:
		return "draining"
	case PhaseStopping:
		return "stopping"
	case PhaseStopped:
		return "stopped"
	default:
		return "unknown"
	}
}

type ProxySQL struct {
	clientset         kubernetes.Interface
	conn              *sql.DB
	settings          *configuration.Config
	shutdownOnce      sync.Once
	shutdownPhase     ShutdownPhase
	shutdownMu        sync.RWMutex
	stopped           chan struct{} // closed on PhaseStopped; guarded by shutdownMu
	httpServers       []*http.Server
	retryDelay        time.Duration  // delay between podAdded retries; defaults to podAddedRetryDelay
	drainTickInterval time.Duration  // interval for drain polling; 0 means use 2s default
	podWg             sync.WaitGroup // tracks in-flight podAdded goroutines for clean shutdown
}

func (p *ProxySQL) New(configs *configuration.Config) (*ProxySQL, error) {
	settings := configs
	address := settings.ProxySQL.Address
	username := settings.ProxySQL.Username
	password := settings.ProxySQL.Password

	dsn := fmt.Sprintf("%s:%s@tcp(%s)/", username, password, address)

	conn, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, fmt.Errorf("failed to open MySQL connection: %w", err)
	}

	connectTimeout := time.Duration(settings.ProxySQL.ConnectTimeout) * time.Second

	err = waitForProxySQL(context.Background(), conn, connectTimeout, connectRetryInterval, address)
	if err != nil {
		return nil, err
	}

	slog.Info("Connected to ProxySQL admin", slog.String("Host", address))

	clearShutdownDrainFile(settings.Shutdown.DrainingFile)

	return NewWithDB(conn, settings), nil
}

// NewWithDB constructs a ProxySQL instance backed by an existing database connection.
func NewWithDB(conn *sql.DB, settings *configuration.Config) *ProxySQL {
	return &ProxySQL{
		clientset:     nil,
		conn:          conn,
		settings:      settings,
		shutdownOnce:  sync.Once{},
		shutdownPhase: PhaseRunning,
		shutdownMu:    sync.RWMutex{},
		httpServers:   nil,
		retryDelay:    podAddedRetryDelay,
		podWg:         sync.WaitGroup{},
	}
}

// connectRetryInterval is the delay between attempts at the initial admin connection.
// ProxySQL opens its admin listener a few seconds into boot, so polling at this rate
// hands the agent a connection promptly once it is up.
const connectRetryInterval = time.Second

// waitForProxySQL blocks until ProxySQL's admin interface accepts a connection, giving
// up once timeout has elapsed. The agent shares a pod with ProxySQL, and when it
// runs as a native sidecar it starts first: the kubelet holds ProxySQL until the agent
// container is running, so the opening attempts are refused on every pod start. Treating
// the first refusal as fatal therefore costs a container restart every time.
//
// A timeout of 0 keeps the single-attempt behavior, failing on the first refusal.
func waitForProxySQL(ctx context.Context, conn *sql.DB, timeout, interval time.Duration, address string) error {
	deadline := time.Now().Add(timeout)

	for attempt := 1; ; attempt++ {
		err := conn.PingContext(ctx)
		if err == nil {
			if attempt > 1 {
				slog.Info("ProxySQL admin interface accepted a connection",
					slog.String("address", address),
					slog.Int("attempts", attempt),
				)
			}

			return nil
		}

		// Stop when another wait would carry us past the deadline, so the total time
		// spent here stays within timeout.
		if !time.Now().Add(interval).Before(deadline) {
			return fmt.Errorf("%w at %s after %d attempts: %w", ErrProxySQLUnreachable, address, attempt, err)
		}

		slog.Debug("ProxySQL admin interface not ready, retrying",
			slog.String("address", address),
			slog.Int("attempt", attempt),
			slog.Any("error", err),
		)

		select {
		case <-ctx.Done():
			return fmt.Errorf("%w at %s: %w", ErrProxySQLUnreachable, address, ctx.Err())
		case <-time.After(interval):
		}
	}
}

func (p *ProxySQL) Ping(ctx context.Context) error {
	err := p.conn.PingContext(ctx)
	if err != nil {
		return fmt.Errorf("failed to ping ProxySQL: %w", err)
	}

	return nil
}

// k8s probes

// AuthProbeResult reports the satellite frontend-user readiness check.
type AuthProbeResult struct {
	Ready               bool   `json:"ready"`
	ActiveFrontendUsers int    `json:"active_frontend_users"`
	Reason              string `json:"reason,omitempty"`
}

type ProbeResult struct {
	Backends *struct {
		Online  int `json:"online,omitempty"`
		Shunned int `json:"shunned,omitempty"`
		Total   int `json:"total,omitempty"`
	} `json:"backends,omitempty"`
	Auth     *AuthProbeResult `json:"auth,omitempty"`
	Status   string           `json:"status,omitempty"`
	Message  string           `json:"message,omitempty"`
	Probe    string           `json:"probe,omitempty"`
	Clients  int              `json:"clients,omitempty"`
	Draining bool             `json:"draining,omitempty"`
}

func (p *ProxySQL) RunProbes(ctx context.Context) (ProbeResult, error) {
	return p.runProbes(ctx, false)
}

// RunReadinessProbes runs the standard health probes plus, on satellites with
// satellite.readiness_auth_check enabled, the local active frontend-user check.
func (p *ProxySQL) RunReadinessProbes(ctx context.Context) (ProbeResult, error) {
	return p.runProbes(ctx, p.shouldCheckSatelliteAuth())
}

func (p *ProxySQL) runProbes(ctx context.Context, checkAuth bool) (ProbeResult, error) {
	total, online, shunned, err := p.probeBackends(ctx)
	if err != nil {
		return ProbeResult{}, fmt.Errorf("failed to probe backends: %w", err)
	}

	clients, err := p.ProbeClients(ctx)
	if err != nil {
		return ProbeResult{}, fmt.Errorf("failed to probe clients: %w", err)
	}

	results := ProbeResult{
		Clients:  clients,
		Draining: p.probeDraining(),
		Probe:    "",
		Status:   "",
		Message:  "",
		Backends: &struct {
			Online  int `json:"online,omitempty"`
			Shunned int `json:"shunned,omitempty"`
			Total   int `json:"total,omitempty"`
		}{
			Online:  online,
			Shunned: shunned,
			Total:   total,
		},
	}

	if checkAuth {
		results.Auth = p.probeSatelliteAuth(ctx)
	}

	return processResults(results), nil
}

// Process the ProbeResult and set values for use in the json message the API returns.
func processResults(results ProbeResult) ProbeResult {
	switch {
	case results.Draining:
		results.Status = "draining"
		results.Message = "draining traffic"

	case results.Auth != nil && !results.Auth.Ready:
		results.Status = "not_ready"
		if results.Auth.Reason == authReasonNoActiveFrontendUsers {
			results.Message = "no active frontend mysql users"
		} else {
			results.Message = "unable to verify frontend mysql users"
		}

	case results.Backends.Online == 0:
		results.Status = "ok"
		results.Message = "all backends offline"

	case results.Backends.Online < results.Backends.Total:
		results.Status = "ok"
		results.Message = "some backends offline"

	default:
		results.Status = "ok"
		results.Message = "all backends online"
	}

	return results
}

func (p *ProxySQL) ProbeClients(ctx context.Context) (int /* clients connected */, error) {
	// If connection is nil, return 0 clients
	if p.conn == nil {
		return 0, nil
	}

	var online sql.NullInt32

	query := "SELECT Client_Connections_connected FROM mysql_connections ORDER BY timestamp DESC LIMIT 1"

	err := p.conn.QueryRowContext(ctx, query).Scan(&online)
	if err != nil {
		return -1, fmt.Errorf("failed to query connection pool stats: %w", err)
	}

	if online.Valid {
		return int(online.Int32), nil
	}

	return 0, nil
}

// IsShuttingDown returns true if the ProxySQL instance is in shutdown process.
func (p *ProxySQL) IsShuttingDown() bool {
	p.shutdownMu.RLock()
	defer p.shutdownMu.RUnlock()

	return p.shutdownPhase != PhaseRunning
}

// Stopped returns a channel that is closed once graceful shutdown has finished and the
// admin connection is closed. The agent cannot serve probes after that point, so the
// caller should exit and let the kubelet start a fresh agent.
func (p *ProxySQL) Stopped() <-chan struct{} {
	p.shutdownMu.Lock()
	defer p.shutdownMu.Unlock()

	return p.stoppedChanLocked()
}

// SetHTTPServers sets the HTTP server references for graceful shutdown.
func (p *ProxySQL) SetHTTPServers(servers ...*http.Server) {
	p.shutdownMu.Lock()
	defer p.shutdownMu.Unlock()

	p.httpServers = servers
}

// shutdownHTTPServer gracefully stops the HTTP servers, if any are set.
// It must be called from outside any active HTTP handler to avoid deadlocking:
// httpServer.Shutdown waits for in-flight requests to complete, so calling it
// from within an HTTP handler would wait forever for itself.
func (p *ProxySQL) shutdownHTTPServer() {
	p.shutdownMu.RLock()
	httpServers := p.httpServers
	p.shutdownMu.RUnlock()

	for _, httpServer := range httpServers {
		if httpServer == nil {
			continue
		}

		slog.Info("shutting down HTTP server", slog.String("address", httpServer.Addr))

		httpCtx, httpCancel := context.WithTimeout(context.Background(), 10*time.Second) //nolint:mnd

		if err := httpServer.Shutdown(httpCtx); err != nil {
			slog.Error("failed to shutdown HTTP server", slog.String("address", httpServer.Addr), slog.Any("error", err))
		} else {
			slog.Info("HTTP server shutdown completed", slog.String("address", httpServer.Addr))
		}

		httpCancel()
	}
}

func (p *ProxySQL) stoppedChanLocked() chan struct{} {
	if p.stopped == nil {
		p.stopped = make(chan struct{})
	}

	return p.stopped
}

// setShutdownPhase updates the shutdown phase with logging.
func (p *ProxySQL) setShutdownPhase(phase ShutdownPhase) {
	p.shutdownMu.Lock()
	defer p.shutdownMu.Unlock()

	oldPhase := p.shutdownPhase
	p.shutdownPhase = phase

	if phase == PhaseStopped && oldPhase != PhaseStopped {
		close(p.stoppedChanLocked())
	}

	if oldPhase != phase {
		slog.Info("shutdown phase changed",
			slog.String("from", oldPhase.String()),
			slog.String("to", phase.String()),
		)
	}
}

// probeDraining checks if the draining file exists, indicating that the pod is in maintenance mode
// or draining traffic for a shutdown, and should return unhealthy.
func (p *ProxySQL) probeDraining() bool {
	if p.settings == nil {
		return false
	}

	filename := p.settings.Shutdown.DrainingFile

	_, err := os.Stat(filename)

	switch {
	case errors.Is(err, os.ErrNotExist):
		return false

	case err != nil:
		return false

	default:
		return true
	}
}

// shutdownDrainMarker is written into the drain file by startDraining. It tells a drain
// file left by the agent's own shutdown apart from an empty one an operator created to
// hold the pod out of rotation.
const shutdownDrainMarker = "proxysql-agent graceful shutdown\n"

const drainFileMode = 0o600

// startDraining creates the drain file to signal that the pod is draining.
func (p *ProxySQL) startDraining() error {
	p.setShutdownPhase(PhaseDraining)

	drainFile := p.settings.Shutdown.DrainingFile

	err := os.WriteFile(drainFile, []byte(shutdownDrainMarker), drainFileMode)
	if err != nil {
		return fmt.Errorf("failed to create drain file %s: %w", drainFile, err)
	}

	slog.Info("created drain file", slog.String("path", drainFile))

	return nil
}

// clearShutdownDrainFile removes a drain file left by an earlier agent's shutdown. The
// drain file lives on a volume that outlives container restarts, and a preStop hook run
// for a liveness-triggered restart drains the agent without the pod going away; keeping
// that file would hold readiness at 503 for the life of the pod.
func clearShutdownDrainFile(path string) {
	contents, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Error("failed to read drain file", slog.String("path", path), slog.Any("error", err))
		}

		return
	}

	if string(contents) != shutdownDrainMarker {
		return
	}

	if err := os.Remove(path); err != nil {
		slog.Error("failed to remove drain file left by a previous shutdown", slog.String("path", path), slog.Any("error", err))

		return
	}

	slog.Info("removed drain file left by a previous shutdown", slog.String("path", path))
}

func (p *ProxySQL) probeBackends(ctx context.Context) (int /* backends total */, int /* backends online */, int /* backends shunned */, error) {
	// If connection is closed or we're shutting down, return default values
	if p.conn == nil || p.IsShuttingDown() {
		return 0, 0, 0, nil
	}

	var total int
	var online, shunned sql.NullInt64

	// COALESCE guards against NULL when the table is empty, but we also scan into
	// NullInt64 as a defensive measure in case the database returns NULL anyway.
	query := `SELECT COUNT(*) AS total,
		COALESCE(SUM(CASE WHEN status = 'ONLINE' THEN 1 ELSE 0 END), 0) AS online,
		COALESCE(SUM(CASE WHEN status = 'SHUNNED' THEN 1 ELSE 0 END), 0) AS shunned
		FROM runtime_mysql_servers`

	err := p.conn.QueryRowContext(ctx, query).Scan(&total, &online, &shunned)
	if err != nil {
		return -1, -1, -1, fmt.Errorf("failed to query backend status: %w", err)
	}

	return total, int(online.Int64), int(shunned.Int64), nil
}
