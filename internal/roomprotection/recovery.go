package roomprotection

import (
	"context"
	"errors"
	"log"
	"time"

	"dont/internal/jobs"
	"dont/internal/roomops"
	"dont/internal/runtimeaudit"
	"dont/internal/shards"
	"dont/shared"
)

const recoverySource runtimeaudit.Source = "runtime_protection"

var errChanged = errors.New("世界状态或运行保护设置已变化，已取消本次自动启动")

// Use the normal start plan, which handles dependencies, the current Runtime
// preference, maintenance exclusions, placement, leases and concurrent starts.
func (s *Service) schedule(parent context.Context, id string, ids []string, rev uint64) {
	s.mu.Lock()
	if s.inflight[id] || len(s.inflight) >= 2 || s.entries[id] == nil || s.entries[id].revision != rev || parent.Err() != nil {
		s.mu.Unlock()
		return
	}
	s.inflight[id] = true
	s.mu.Unlock()
	done := func() {
		s.mu.Lock()
		delete(s.inflight, id)
		s.mu.Unlock()
	}
	targets, run, err := s.ops.Plan(shards.ActionStart, id, ids)
	if err != nil {
		s.block(id, ids, rev, "dependency", "无法确认世界依赖或房间配置，请检查运行位置。")
		done()
		return
	}
	_, err = s.jobs.SubmitFactory("room.recover", id, "", targets, func(job jobs.Job) jobs.Runner {
		return func(ctx context.Context, report func(jobs.TargetResult)) error {
			defer done()
			ctx, cancel := context.WithTimeout(ctx, 6*time.Minute)
			defer cancel()
			stop := context.AfterFunc(parent, cancel)
			defer stop()
			locked, release, err := roomops.TryAcquire(ctx, id)
			if err != nil {
				s.block(id, ids, rev, "interrupted", "房间正在进行其他操作，本次未自动启动。")
				return err
			}
			defer release()
			if err := s.ops.RequireCapacityConfirmation(locked, shards.ActionStart, id, ids, false); err != nil {
				s.block(id, ids, rev, "capacity", "无法确认机器资源足够，请检查可用内存和运行机器。")
				return err
			}
			token, err := s.claim(locked, id, ids, rev)
			if err != nil {
				s.block(id, ids, rev, "uncertain", "无法确认世界仍处于停止状态，已取消本次自动启动。")
				return err
			}
			claimed := s.claimed(id, ids, token)
			if claimed == nil {
				s.finish(locked, id, ids, token, nil, errChanged)
				return errChanged
			}
			fallback := make(map[string]shared.RuntimePerformanceMode, len(ids))
			for _, world := range ids {
				fallback[world] = claimed.Worlds[world].LastMode
			}
			locked = shards.WithRecoveryModes(locked, fallback)
			if err = s.audit.RecordAction(runtimeaudit.ActionRequest{Action: "start", Source: recoverySource, RoomID: id, WorldIDs: ids, JobID: job.ID}); err != nil {
				s.finish(locked, id, ids, token, nil, err)
				return err
			}
			locked = shards.WithOperationAudit(locked, shards.OperationAuditMetadata{Source: string(recoverySource), JobID: job.ID})
			locked = shards.WithStartCheck(locked, func(ctx context.Context) error { return s.revalidate(ctx, id, ids, token) })
			// The driver may only know that a start was dispatched. Delay the
			// terminal job report until a fresh status confirms a loaded world.
			verified := func(ctx context.Context, emit func(jobs.TargetResult)) error {
				results := map[string]jobs.TargetResult{}
				runErr := run(ctx, func(result jobs.TargetResult) { results[result.TargetID] = result })
				s.finish(ctx, id, ids, token, results, runErr)
				for _, world := range ids {
					if result, ok := results[world]; ok {
						emit(result)
					}
				}
				return runErr
			}
			return shards.RunActionJob(locked, s.jobs, job.ID, shards.ActionStart, targets, verified, report)
		}
	})
	if err != nil {
		done()
		log.Printf("[RoomProtection] submit recovery: %v", err)
		s.block(id, ids, rev, "interrupted", "暂时无法创建恢复任务，请检查面板运行状态。")
	}
}

func (s *Service) current(id string, rev uint64) *entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.entries[id]; e != nil && e.revision == rev {
		return s.copyLocked(id)
	}
	return nil
}

func (s *Service) block(id string, ids []string, rev uint64, reason, msg string) {
	e := s.current(id, rev)
	if e == nil {
		return
	}
	var notes []Notice
	for _, world := range ids {
		w := e.Worlds[world]
		w.Armed = false
		w.Claim = 0
		w.set("blocked", reason, msg)
		e.Worlds[world] = w
		notes = append(notes, w.notice(id, s.now().UTC(), "自动恢复已暂停", "warning"))
	}
	if s.write(id, e, rev, notes...) {
		s.flushNotices(id)
	}
}

func (s *Service) claim(ctx context.Context, id string, ids []string, rev uint64) (uint64, error) {
	e := s.current(id, rev)
	if e == nil {
		return 0, errChanged
	}
	for _, world := range ids {
		w := e.Worlds[world]
		if !permitted(e.Settings, w) || w.State != "pending" || w.Attempts >= len(retryDelays) || w.NextAttemptAt == nil || s.now().Before(*w.NextAttemptAt) {
			return 0, errChanged
		}
		w.Attempts++
		w.Claim = rev
		w.set("recovering", w.Reason, "正在启动世界，等待确认加载结果。")
		e.Worlds[world] = w
	}
	if ctx.Err() != nil || !s.write(id, e, rev) {
		return 0, errChanged
	}
	return rev, nil
}

// A settings change unrelated to this launch or a sibling's new sample
// must not invalidate its receipt. A stop, removal, or revoked permission must.
func (s *Service) claimed(id string, ids []string, token uint64) *entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entries[id]
	if token == 0 || e == nil {
		return nil
	}
	for _, world := range ids {
		w := e.Worlds[world]
		if w.Claim != token || w.State != "recovering" || !permitted(e.Settings, w) {
			return nil
		}
	}
	return s.copyLocked(id)
}

// Invoked inside the normal operation lease, immediately before the group
// launch. Do not let a queued request resurrect an operator-stopped world.
func (s *Service) revalidate(ctx context.Context, id string, ids []string, token uint64) error {
	e := s.claimed(id, ids, token)
	if e == nil {
		return errChanged
	}
	read, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for _, world := range ids {
		w := e.Worlds[world]
		st, err := s.ops.StatusFor(read, id, world)
		if err != nil || !eligibleStop(w, st) || w.Placement != st.PlacementKey || w.Boot != st.HostBoot {
			return errChanged
		}
	}
	if read.Err() != nil || s.claimed(id, ids, token) == nil {
		return errChanged
	}
	return nil
}

func (s *Service) finish(ctx context.Context, id string, ids []string, token uint64, results map[string]jobs.TargetResult, runErr error) {
	read, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	observed := make(map[string]shards.RuntimeStatus, len(ids))
	if results != nil {
		for _, world := range ids {
			if status, err := s.ops.StatusFor(read, id, world); err == nil && read.Err() == nil {
				observed[world] = status
			}
		}
	}
	now := s.now().UTC()
	var notes []Notice
	// Merge into the newest state under lock, never rolling back a sibling's
	// newer observation, alarm or an operator action while reading status.
	s.mu.Lock()
	e := s.copyLocked(id)
	for _, world := range ids {
		w := e.Worlds[world]
		if token == 0 || w.Claim != token || w.State != "recovering" || !permitted(e.Settings, w) {
			if results[world].Status == jobs.StatusSucceeded {
				results[world] = unconfirmed(world)
			}
			continue
		}
		w.Claim = 0
		status, ok := observed[world]
		result := results[world]
		e.lastSeen[world] = now
		known := ok && w.Placement == status.PlacementKey && w.Boot == status.HostBoot
		switch {
		case results == nil:
			// Pre-dispatch cancellation of one target invalidates the batch.
			// Release only the other claims still belonging to this attempt.
			w.Armed = false
			w.set("blocked", "interrupted", "未能完成启动前检查，已取消本次自动启动。")
			notes = append(notes, w.notice(id, now, "自动恢复已暂停", "warning"))
		case known && running(status) && runErr == nil && result.Status == jobs.StatusSucceeded:
			w.Armed, w.Paused = true, paused(status)
			w.HealthySince = now
			w.set("recovered", "recovered", "已确认世界加载完成。")
			notes = append(notes, w.notice(id, now, "世界已恢复", "info"))
		case known && eligibleStop(w, status) && runErr == nil && result.Status == jobs.StatusFailed && result.Error != nil && result.Error.Code == "START_FAILED":
			if w.Attempts >= len(retryDelays) {
				notes = append(notes, *w.exhausted(id, now))
			} else {
				w.queue(now)
				notes = append(notes, w.notice(id, now, "自动恢复未完成", "warning"))
			}
		default:
			if result.Status == jobs.StatusSucceeded {
				results[world] = unconfirmed(world)
			}
			w.Armed = false
			w.set("blocked", "uncertain", "未确认世界成功启动，已停止自动尝试。请查看任务记录。")
			notes = append(notes, w.notice(id, now, "请检查世界状态", "warning"))
		}
		e.Worlds[world] = w
	}
	if len(notes) > 0 {
		if err := s.saveLocked(id, e, notes...); err != nil {
			log.Printf("[RoomProtection] save recovery result: %v", err)
		}
	}
	s.mu.Unlock()
	s.flushNotices(id)
}

func unconfirmed(world string) jobs.TargetResult {
	return jobs.TargetResult{TargetID: world, Status: jobs.StatusFailed, Error: &jobs.Error{Code: "RECOVERY_UNCONFIRMED", Message: "本次启动结果未确认，请检查世界状态。"}}
}
