package agents

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

type systemReportRequest struct {
	done chan struct{}
	err  error
}

// CachedSystemInfo reads the last persisted report for one machine. Background
// observers must not synchronize the fleet, refresh inventory or send commands.
func (s *Service) CachedSystemInfo(ctx context.Context, id string) (Agent, error) {
	if !agentIDPattern.MatchString(id) {
		return Agent{}, ErrAgentNotFound
	}
	var a Agent
	var metrics string
	table := `"` + strings.ReplaceAll(s.store.agentsTable, `"`, `""`) + `"`
	err := s.store.db.DB().QueryRowContext(ctx,
		"SELECT id, status, last_report_at, metrics FROM "+table+" WHERE id = ?", id).
		Scan(&a.ID, &a.Status, &a.LastReportAt, &metrics)
	if errors.Is(err, sql.ErrNoRows) {
		return Agent{}, ErrAgentNotFound
	}
	if err != nil {
		return Agent{}, err
	}
	if err = json.Unmarshal([]byte(metrics), &a.Metrics); err != nil {
		return Agent{}, err
	}
	at := a.Metrics.ObservedAt
	if at == nil {
		at = a.LastReportAt
	}
	a.MetricsStale, a.StaleReason = observationStaleness(s.now().UTC(), a.Status, at, metricsFreshnessWindow)
	return a, nil
}

// RefreshSystemInfo reuses the read-only report protocol without creating a job.
func (s *Service) RefreshSystemInfo(ctx context.Context, agentID string) (Agent, error) {
	if err := ctx.Err(); err != nil {
		return Agent{}, err
	}
	agent, err := s.Agent(agentID)
	if err != nil {
		return Agent{}, err
	}
	if agent.Status != StatusOnline {
		return Agent{}, ErrAgentOffline
	}

	s.systemReportMu.Lock()
	if pending := s.systemReports[agentID]; pending != nil {
		s.systemReportMu.Unlock()
		select {
		case <-ctx.Done():
			return Agent{}, ctx.Err()
		case <-pending.done:
			if pending.err != nil {
				return Agent{}, pending.err
			}
			return s.Agent(agentID)
		}
	}
	pending := &systemReportRequest{done: make(chan struct{})}
	if s.systemReports == nil {
		s.systemReports = make(map[string]*systemReportRequest)
	}
	s.systemReports[agentID] = pending
	s.systemReportMu.Unlock()

	reportContext, cancel := context.WithTimeout(ctx, 8*time.Second)
	result, err := s.transport.Execute(reportContext, agentID, ActionSystemRefresh, 8)
	cancel()
	if err == nil && result.ExitCode != 0 {
		err = errors.New("Agent system report failed")
	}
	s.systemReportMu.Lock()
	pending.err = err
	delete(s.systemReports, agentID)
	close(pending.done)
	s.systemReportMu.Unlock()
	if err != nil {
		return Agent{}, err
	}
	return s.Agent(agentID)
}
