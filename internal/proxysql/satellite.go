package proxysql

import (
	"context"
	"database/sql"
	"encoding/csv"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"
)

//
// Satellite mode specific functions
//

// satelliteLoop is the main loop for satellite mode.
func (p *ProxySQL) Satellite(ctx context.Context) error {
	interval := p.settings.Satellite.Interval

	slog.Info("satellite mode initialized, looping", slog.Int("interval", interval))

	p.restoreDrainCheckLogged(ctx)

	ticker := time.NewTicker(time.Duration(interval) * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			slog.Info("context cancelled, stopping satellite")

			var shutdownErr error

			p.shutdownOnce.Do(func() { //nolint:contextcheck
				err := p.startDraining()
				if err != nil {
					shutdownErr = fmt.Errorf("failed to start draining: %w", err)

					return
				}

				err = p.gracefulShutdown(context.Background())
				if err != nil {
					shutdownErr = fmt.Errorf("graceful shutdown failed: %w", err)
				}
			})

			// Shut down the HTTP server outside gracefulShutdown to avoid the
			// preStop handler deadlock (see shutdownHTTPServer for details).
			p.shutdownHTTPServer() //nolint:contextcheck

			return shutdownErr

		case <-ticker.C:
			p.restoreDrainCheckLogged(ctx)

			if err := p.SatelliteResync(ctx); err != nil {
				slog.Error("satellite resync failed, will retry next interval", slog.Any("error", err))
			}
		}
	}
}

// GetMissingCorePods returns the number of core pods that are missing from the cluster.
func (p *ProxySQL) GetMissingCorePods(ctx context.Context) (int, error) {
	count := -1

	query := `SELECT COUNT(hostname)
			FROM stats_proxysql_servers_metrics
			WHERE last_check_ms > 30000
			AND hostname != 'proxysql-core'
			AND Uptime_s > 0`
	row := p.conn.QueryRowContext(ctx, query)

	err := row.Scan(&count)
	if err != nil {
		return count, fmt.Errorf("failed to scan count of missing core pods: %w", err)
	}

	return count, nil
}

// PreStopShutdown performs the complete graceful shutdown logic for HTTP handler.
func (p *ProxySQL) PreStopShutdown() error {
	var shutdownErr error

	p.shutdownOnce.Do(func() {
		err := p.startDraining()
		if err != nil {
			shutdownErr = fmt.Errorf("failed to start draining: %w", err)

			return
		}

		// Use a new context for graceful shutdown that's independent of the HTTP request
		shutdownCtx := context.Background()

		err = p.gracefulShutdown(shutdownCtx)
		if err != nil {
			shutdownErr = fmt.Errorf("graceful shutdown failed: %w", err)
		}
	})

	return shutdownErr
}

// It's possible we can just use the informer here as well, but maybe it's better to just have cores do that part.
func (p *ProxySQL) SatelliteResync(ctx context.Context) error {
	if p.IsShuttingDown() {
		slog.Debug("skipping satellite resync: shutting down")

		return nil
	}

	missing, err := p.GetMissingCorePods(ctx)
	if err != nil {
		return err
	}

	if missing > 0 {
		slog.Info("resyncing pod to cluster", slog.Int("missing_cores", missing))

		commands := []string{
			"DELETE FROM proxysql_servers",
			"LOAD PROXYSQL SERVERS FROM CONFIG",
			"LOAD PROXYSQL SERVERS TO RUNTIME",
		}

		for _, command := range commands {
			if p.IsShuttingDown() {
				slog.Debug("skipping command during shutdown", slog.String("command", command))

				return nil
			}

			_, err := p.conn.ExecContext(ctx, command)
			if err != nil {
				return fmt.Errorf("failed to execute command '%s': %w", command, err)
			}
		}
	}

	return nil
}

// DumpData dumps the data to the configured directory.
// Currently it's only dumping query digests, because that is really all we've ever needed.
func (p *ProxySQL) DumpData(ctx context.Context) {
	tmpdir, fileErr := os.MkdirTemp("/tmp", "")
	if fileErr != nil {
		slog.Error("error in DumpData()", slog.Any("error", fileErr))

		return
	}

	digestsFile, err := p.dumpQueryDigests(ctx, tmpdir)
	if err != nil {
		slog.Error("Error in DumpQueryDigests()", slog.Any("error", err))

		return
	} else if digestsFile != "" {
		slog.Info("Saved mysql query digests to file", slog.String("filename", digestsFile))
	}
}

// ProxySQL docs: https://proxysql.com/documentation/stats-statistics/#stats_mysql_query_digest
func (p *ProxySQL) dumpQueryDigests(ctx context.Context, tmpdir string) (string, error) {
	var rowCount int

	err := p.conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM stats_mysql_query_digest").Scan(&rowCount)
	if err != nil {
		return "", fmt.Errorf("failed to get query digest count: %w", err)
	}

	// Don't proceed with this function if there are no entries in the table
	if rowCount <= 0 {
		slog.Debug("no query digests found, not proceeding with DumpQueryDigests()")

		return "", nil
	}

	hostname, hostnameErr := os.Hostname()
	if hostnameErr != nil {
		// os.Hostname didn't work for some reason, so try to get the hostname from the ENV
		hostname = os.Getenv("HOSTNAME")
		if hostname == "" {
			// that didn't work either, so something is really wrong
			return "", fmt.Errorf("failed to get hostname: %w", hostnameErr)
		}
	}

	dumpFile := fmt.Sprintf("%s/%s-digests.csv", tmpdir, hostname)

	file, fileErr := os.Create(dumpFile)
	if fileErr != nil {
		return "", fmt.Errorf("failed to create digest file: %w", fileErr)
	}

	defer file.Close()

	writer := csv.NewWriter(file)
	defer writer.Flush()

	header := []string{
		"pod_name",
		"hostgroup",
		"schemaname",
		"username",
		"digest",
		"digest_text",
		"count_star",
		"first_seen",
		"last_seen",
		"sum_time_us",
		"min_time_us",
		"max_time",
		"sum_rows_affected",
		"sum_rows_sent",
	}

	writeErr := writer.Write(header)
	if writeErr != nil {
		return "", fmt.Errorf("failed to write header to digest file: %w", writeErr)
	}

	rows, queryErr := p.conn.QueryContext(ctx, "SELECT * FROM stats_mysql_query_digest")
	if queryErr != nil {
		return "", fmt.Errorf("failed to query digest data: %w", queryErr)
	}

	defer rows.Close()

	for rows.Next() {
		var schemaname, username, digest, digestText string

		var hostgroup, countStar, firstSeen, lastSeen, sumTime, minTime, maxTime, sumRowsAffected, sumRowsSent int

		err := rows.Scan(
			&hostgroup,
			&schemaname,
			&username,
			&digest,
			&digestText,
			&countStar,
			&firstSeen,
			&lastSeen,
			&sumTime,
			&minTime,
			&maxTime,
			&sumRowsAffected,
			&sumRowsSent,
		)
		if err != nil {
			return "", fmt.Errorf("failed to scan digest row: %w", err)
		}

		values := []string{
			hostname,
			strconv.Itoa(hostgroup),
			schemaname,
			username,
			digest,
			`"` + digestText + `"`, // Quote the digest_text field to handle commas
			strconv.Itoa(countStar),
			time.Unix(int64(firstSeen), 0).String(),
			time.Unix(int64(lastSeen), 0).String(),
			strconv.Itoa(sumTime),
			strconv.Itoa(minTime),
			strconv.Itoa(maxTime),
			strconv.Itoa(sumRowsAffected),
			strconv.Itoa(sumRowsSent),
		}

		err = writer.Write(values)
		if err != nil {
			return "", fmt.Errorf("failed to write digest values: %w", err)
		}
	}

	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("error iterating query digest rows: %w", err)
	}

	return dumpFile, nil
}

const (
	adminDiffsQuery = "SELECT variable_value FROM runtime_global_variables " +
		"WHERE variable_name='admin-cluster_admin_variables_diffs_before_sync'"
	queryRulesDiffsQuery = "SELECT variable_value FROM runtime_global_variables " +
		"WHERE variable_name='admin-cluster_mysql_query_rules_diffs_before_sync'"
	clusterSyncEnabled = "3"
)

// restoreDrainCheckLogged undoes a drain check copied off a shutting-down core.
// Peers persist the error rule and diffs_before_sync=0, and the zero counters
// stop the mounted config from syncing back. The rule is reloaded from that
// config before sync is turned on, so this pod publishes the healthy rule.
func (p *ProxySQL) restoreDrainCheckLogged(ctx context.Context) {
	if err := p.restoreDrainCheck(ctx); err != nil {
		slog.Error("drain check restore failed", slog.Any("error", err))
	}
}

func (p *ProxySQL) restoreDrainCheck(ctx context.Context) error {
	if p.IsShuttingDown() || p.conn == nil || p.settings.Shutdown.DrainCheckRuleID <= 0 {
		return nil
	}

	ruleID := p.settings.Shutdown.DrainCheckRuleID
	if p.drainCheckRuleActive(ctx, ruleID) {
		slog.Info("restoring drain check rule from config", slog.Int("rule_id", ruleID))

		commands := []string{
			"LOAD MYSQL QUERY RULES FROM CONFIG",
			"LOAD MYSQL QUERY RULES TO RUNTIME",
			"SAVE MYSQL QUERY RULES TO DISK",
		}

		if err := p.execUnlessShuttingDown(ctx, commands, "failed to restore drain check rule"); err != nil {
			return err
		}

		if p.IsShuttingDown() {
			return nil
		}

		if p.drainCheckRuleActive(ctx, ruleID) {
			return fmt.Errorf("%w: rule %d", ErrDrainCheckStuck, ruleID)
		}
	}

	// Shutdown may have started while the rule was reloading. Leave the counters at 0
	// so this pod's own drain flip is not pulled back to the OK reply.
	if p.IsShuttingDown() {
		return nil
	}

	disabled, err := p.clusterSyncDisabled(ctx)
	if err != nil || !disabled {
		return err
	}

	slog.Info("restoring cluster sync")

	commands := []string{
		"SET admin-cluster_admin_variables_diffs_before_sync=" + clusterSyncEnabled,
		"SET admin-cluster_mysql_query_rules_diffs_before_sync=" + clusterSyncEnabled,
		"LOAD ADMIN VARIABLES TO RUNTIME",
		"SAVE ADMIN VARIABLES TO DISK",
	}

	return p.execUnlessShuttingDown(ctx, commands, "failed to restore cluster sync")
}

func (p *ProxySQL) execUnlessShuttingDown(ctx context.Context, commands []string, errPrefix string) error {
	for _, command := range commands {
		if p.IsShuttingDown() {
			return nil
		}

		if _, err := p.conn.ExecContext(ctx, command); err != nil {
			return fmt.Errorf("%s: %w", errPrefix, err)
		}
	}

	return nil
}

func (p *ProxySQL) clusterSyncDisabled(ctx context.Context) (bool, error) {
	disabled := false

	for _, query := range []string{adminDiffsQuery, queryRulesDiffsQuery} {
		var value sql.NullString

		err := p.conn.QueryRowContext(ctx, query).Scan(&value)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}

		if err != nil {
			return false, fmt.Errorf("failed to read cluster sync setting: %w", err)
		}

		if value.Valid && value.String == "0" {
			disabled = true
		}
	}

	return disabled, nil
}

// markDraining makes this satellite's drain check rule answer with an error so
// clients reconnect to another pod. It runs only in satellite mode. Cores are in
// proxysql_servers, and a flip there is pulled by every peer together with
// diffs_before_sync=0, which then stops the cluster from syncing the healthy rule
// back. Satellites are not cluster peers, so the flip stays on this pod. Sync is
// disabled first so a pull already in flight cannot put the OK reply back before
// shutdown finishes. Best-effort: failures are logged and the shutdown continues.
func (p *ProxySQL) markDraining(ctx context.Context) {
	ruleID := p.settings.Shutdown.DrainCheckRuleID
	if p.conn == nil || ruleID <= 0 || p.settings.RunMode != "satellite" {
		return
	}

	slog.Info("marking satellite as draining", slog.Int("rule_id", ruleID))

	syncCommands := []string{
		"SET admin-cluster_admin_variables_diffs_before_sync=0",
		"SET admin-cluster_mysql_query_rules_diffs_before_sync=0",
		"LOAD ADMIN VARIABLES TO RUNTIME",
	}

	for _, command := range syncCommands {
		if _, err := p.conn.ExecContext(ctx, command); err != nil {
			slog.Error("failed to disable cluster sync", slog.String("command", command), slog.Any("error", err))
		}
	}

	// A pull that started before sync was disabled can still land after the first
	// attempt, so the runtime rule is read back and applied once more if it was replaced.
	for attempt := range 2 {
		found, err := p.setDrainCheckRule(ctx, ruleID)
		if err != nil {
			slog.Error("failed to update drain check rule", slog.Any("error", err))

			return
		}

		if !found {
			slog.Warn("drain check rule not found", slog.Int("rule_id", ruleID))

			return
		}

		if p.drainCheckRuleActive(ctx, ruleID) {
			slog.Info("drain check rule active", slog.Int("rule_id", ruleID), slog.Int("attempt", attempt+1))

			return
		}
	}

	slog.Error("drain check rule was not active in runtime after retry", slog.Int("rule_id", ruleID))
}

// setDrainCheckRule swaps the rule's OK reply for the drain error and loads it to
// runtime. It reports false when no rule has the given id.
func (p *ProxySQL) setDrainCheckRule(ctx context.Context, ruleID int) (bool, error) {
	update := fmt.Sprintf( //nolint:gosec
		"UPDATE mysql_query_rules SET OK_msg=NULL, error_msg='%s' WHERE rule_id=%d",
		strings.ReplaceAll(p.settings.Shutdown.DrainCheckErrorMsg, "'", "''"),
		ruleID,
	)

	result, err := p.conn.ExecContext(ctx, update)
	if err != nil {
		return false, fmt.Errorf("failed to update mysql_query_rules: %w", err)
	}

	if affected, affectedErr := result.RowsAffected(); affectedErr == nil && affected == 0 {
		return false, nil
	}

	if _, err := p.conn.ExecContext(ctx, "LOAD MYSQL QUERY RULES TO RUNTIME"); err != nil {
		return false, fmt.Errorf("failed to load mysql query rules to runtime: %w", err)
	}

	return true, nil
}

func (p *ProxySQL) drainCheckRuleActive(ctx context.Context, ruleID int) bool {
	var errorMsg sql.NullString

	query := fmt.Sprintf("SELECT error_msg FROM runtime_mysql_query_rules WHERE rule_id=%d", ruleID)

	err := p.conn.QueryRowContext(ctx, query).Scan(&errorMsg)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			slog.Error("failed to read drain check rule from runtime", slog.Any("error", err))
		}

		return false
	}

	return errorMsg.Valid && errorMsg.String == p.settings.Shutdown.DrainCheckErrorMsg
}

// pauseProxySQL stops the MySQL frontend listener so new connections land on a
// healthy satellite while this pod drains. PROXYSQL PAUSE does not close or time
// out existing client connections; they stay open until ProxySQL exits.
func (p *ProxySQL) pauseProxySQL(ctx context.Context) {
	if p.conn == nil {
		return
	}

	slog.Info("pausing ProxySQL frontend listener")

	_, err := p.conn.ExecContext(ctx, "PROXYSQL PAUSE")
	if err != nil {
		slog.Error("failed to pause ProxySQL", slog.Any("error", err))

		return
	}

	slog.Info("ProxySQL pause completed")
}

const (
	authReasonNoActiveFrontendUsers   = "no_active_frontend_users"
	authReasonAdminQueryFailed        = "admin_query_failed"
	authReasonAdminConnectionUnavail  = "admin_connection_unavailable"
	satelliteActiveFrontendUsersQuery = "SELECT COUNT(*) FROM runtime_mysql_users WHERE active = 1 AND frontend = 1"
)

// shouldCheckSatelliteAuth reports whether /healthz/ready should verify that
// runtime_mysql_users has at least one active frontend user. Only satellites
// enforce this check; core pods and satellites with satellite.readiness_auth_check
// disabled skip the query entirely.
func (p *ProxySQL) shouldCheckSatelliteAuth() bool {
	return p.settings != nil &&
		p.settings.RunMode == "satellite" &&
		p.settings.Satellite.ReadinessAuthCheck
}

// probeSatelliteAuth verifies that ProxySQL has at least one active frontend
// user loaded in runtime_mysql_users.
//
// We intentionally do not gate on runtime_checksums_values.version <= 1: when
// cluster_mysql_users_save_to_disk is enabled and the proxysql container
// restarts with a persisted proxysql.db, ProxySQL loads the saved users at
// version 1 with a non-zero checksum that already matches core. Because there
// is no checksum diff, cluster sync does not run and version stays 1
// indefinitely even though the satellite has valid runtime users. The zero
// checksum sentinel (0x0000000000000000) and empty checksum only occur when
// mysql_users is empty or inactive, which this count check already catches
// while also excluding inactive and backend-only rows.
//
// Limitations: this probe checks only that at least one active frontend user
// exists locally; it does not verify specific application credentials or detect
// every stale non-empty user set.
func (p *ProxySQL) probeSatelliteAuth(ctx context.Context) *AuthProbeResult {
	if p.conn == nil {
		slog.Error("failed to probe satellite auth readiness: admin connection is nil")

		return &AuthProbeResult{
			Ready:               false,
			ActiveFrontendUsers: 0,
			Reason:              authReasonAdminConnectionUnavail,
		}
	}

	var activeFrontendUsers int

	err := p.conn.QueryRowContext(ctx, satelliteActiveFrontendUsersQuery).Scan(&activeFrontendUsers)
	if err != nil {
		slog.Error("failed to probe satellite auth readiness", slog.Any("error", err))

		return &AuthProbeResult{
			Ready:               false,
			ActiveFrontendUsers: 0,
			Reason:              authReasonAdminQueryFailed,
		}
	}

	if activeFrontendUsers <= 0 {
		return &AuthProbeResult{
			Ready:               false,
			ActiveFrontendUsers: 0,
			Reason:              authReasonNoActiveFrontendUsers,
		}
	}

	return &AuthProbeResult{
		Ready:               true,
		ActiveFrontendUsers: activeFrontendUsers,
	}
}

// pauseDelay returns how long to keep accepting new client connections after readiness
// turns 503 and before PROXYSQL PAUSE. Only satellites honour shutdown.pause_delay; cores
// share gracefulShutdown and keep pausing immediately.
func (p *ProxySQL) pauseDelay() time.Duration {
	if p.settings == nil || p.settings.RunMode != "satellite" || p.settings.Shutdown.PauseDelay <= 0 {
		return 0
	}

	return time.Duration(p.settings.Shutdown.PauseDelay) * time.Second
}

// waitBeforePause blocks for pauseDelay, or until ctx is done, whichever is first. Readiness
// is already 503 at this point, but the kubelet only marks the endpoint not ready after
// failureThreshold failed probes, and kube-proxy / the load balancer follow after that. Until
// then the pod still receives new connections, which PROXYSQL PAUSE would refuse.
func (p *ProxySQL) waitBeforePause(ctx context.Context) {
	delay := p.pauseDelay()
	if delay <= 0 {
		return
	}

	slog.Info("delaying ProxySQL pause so the readiness change can propagate", slog.Duration("pause_delay", delay))

	start := time.Now()

	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		slog.Warn("shutdown timeout reached during pause delay, pausing now", slog.Duration("waited", time.Since(start)))
	case <-timer.C:
		slog.Info("pause delay elapsed", slog.Duration("waited", time.Since(start)))
	}
}

// gracefulShutdown performs the graceful shutdown logic for satellite mode.
func (p *ProxySQL) gracefulShutdown(ctx context.Context) error {
	slog.Info("starting graceful shutdown process")

	drainTime := time.Duration(p.settings.Shutdown.DrainTimeout) * time.Second
	shutdownTimeout := time.Duration(p.settings.Shutdown.ShutdownTimeout) * time.Second

	shutdownCtx, cancel := context.WithTimeout(ctx, shutdownTimeout)
	defer cancel()

	// Step 0: On satellites, keep the MySQL listener open for shutdown.pause_delay while
	// the readiness 503 (set by startDraining) reaches the kubelet, the EndpointSlice,
	// kube-proxy and the load balancer. Pausing first refuses new connections that are
	// still being routed here. The delay counts against shutdownTimeout.
	p.waitBeforePause(shutdownCtx)

	// Flip the client drain check before pausing so clients that check out a
	// connection from here on reconnect to a healthy satellite.
	p.markDraining(context.WithoutCancel(shutdownCtx))

	// Pause the frontend listener before draining. Best-effort: if
	// PAUSE fails we still drain and shut down. WithoutCancel preserves values
	// while ensuring PAUSE still fires if the caller's context is already done.
	p.pauseProxySQL(context.WithoutCancel(shutdownCtx))

	// Step 1: Monitor connection draining
	slog.Info("monitoring connection drain", slog.Duration("max_wait", drainTime))

	drainStart := time.Now()

	tickInterval := p.drainTickInterval
	if tickInterval == 0 {
		tickInterval = 2 * time.Second //nolint:mnd
	}

	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()

	for {
		select {
		case <-shutdownCtx.Done():
			slog.Warn("shutdown timeout reached during connection drain")

			goto shutdown_proxysql
		case <-ticker.C:
			if time.Since(drainStart) >= drainTime {
				slog.Info("drain timeout reached, proceeding with shutdown")

				goto shutdown_proxysql
			}

			clients, err := p.ProbeClients(shutdownCtx)
			if err != nil {
				slog.Debug("failed to check client connections during drain", slog.Any("error", err))

				continue
			}

			slog.Debug("monitoring client connections", slog.Int("clients", clients))
		}
	}

shutdown_proxysql:
	// Step 2: Enter stopping phase
	p.setShutdownPhase(PhaseStopping)

	// Step 3: Close the admin connection. The kubelet SIGTERMs the proxysql container
	// directly once this handler returns, and ProxySQL's own signal handler stops it from
	// there. Issuing PROXYSQL SHUTDOWN here instead would kill proxysql while the preStop
	// exec hook (wget, running inside that same container) is still waiting on this HTTP
	// response, turning a successful drain into a FailedPreStopHook.
	if p.conn != nil {
		slog.Info("closing database connection")

		err := p.conn.Close()
		if err != nil {
			slog.Error("failed to close database connection", slog.Any("error", err))
		} else {
			slog.Info("database connection closed")
		}
	}

	// Step 4: Mark as fully stopped
	p.setShutdownPhase(PhaseStopped)
	slog.Info("graceful shutdown completed successfully")

	return nil
}
