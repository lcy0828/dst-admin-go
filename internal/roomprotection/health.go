package roomprotection

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"dont/internal/shards"
	"dont/internal/systemstatus"
	"dont/shared"

	"github.com/jinzhu/gorm"
)

type healthResources interface {
	ObservedResources(context.Context, string) (systemstatus.NodeResource, error)
}

// HealthChecker reads existing observations. Its caller owns scheduling, room
// selection, notification deduplication and persistence of active alerts.
type HealthChecker struct {
	db        *sql.DB
	prefix    string
	resources healthResources
	now       func() time.Time

	mu       sync.Mutex
	previous map[string]map[string]healthSample
}

func NewHealthChecker(db *gorm.DB, tablePrefix string, resources healthResources) *HealthChecker {
	return &HealthChecker{
		db: db.DB(), prefix: strings.TrimSpace(tablePrefix), resources: resources,
		now: time.Now, previous: make(map[string]map[string]healthSample),
	}
}

type healthSample struct {
	key   string
	at    time.Time
	alert Alert
}

// Unknown observations are deliberately absent from both lists. Recovery is
// affirmative evidence for an individual code/world, never "no errors overall".
type healthReport struct {
	alerts  []Alert
	healthy map[string]bool
	// A colocated world may lose its status while its sibling still
	// identifies the machine. Keep one active incident per machine.
	resourceWorld map[string]string
}

func (r healthReport) reconcileResourceWorlds(e *entry) {
	for key, a := range e.Active {
		if a.Code != "memory_low" && a.Code != "disk_low" {
			continue
		}
		target, _, _ := strings.Cut(e.Worlds[a.WorldID].Placement, "\x00")
		world := r.resourceWorld[target]
		if world == "" || world == a.WorldID {
			continue
		}
		delete(e.Active, key)
		a.WorldID = world
		if old, ok := e.Active[alertKey(a)]; !ok || a.Since.Before(old.Since) {
			e.Active[alertKey(a)] = a
		}
	}
}

type healthResult struct {
	healthReport
	samples []healthSample
	waiting bool
}

func (r *healthResult) confirmHealthy(code, world string) {
	r.healthy[alertKey(Alert{Code: code, WorldID: world})] = true
}

var errHealthPending = errors.New("waiting for another independent health sample")

// A partial report is useful even when another source failed or timed out.
func (h *HealthChecker) Check(ctx context.Context, roomID string, statuses map[string]shards.RuntimeStatus) (healthReport, error) {
	if err := ctx.Err(); err != nil {
		return healthReport{}, err
	}
	if strings.TrimSpace(roomID) == "" {
		return healthReport{}, errors.New("missing room for health check")
	}
	now := h.now().UTC()
	var result healthResult
	result.healthy = make(map[string]bool)
	active, activityErr := h.roomActive(ctx, roomID, statuses, now)
	taskErr := h.checkTasks(ctx, roomID, now, active, &result)
	modErr := h.checkMods(ctx, roomID, &result)
	nodeErr := h.checkResources(ctx, statuses, now, &result)
	sampleErr := h.evaluateSamples(roomID, now, &result)
	if err := errors.Join(activityErr, nodeErr, taskErr, modErr, ctx.Err()); err != nil {
		return result.healthReport, err
	}
	return result.healthReport, sampleErr
}

// Require two independent observations over separate check periods. A cached
// response or an unchanged last failure is never a new data point.
func (h *HealthChecker) evaluateSamples(roomID string, now time.Time, result *healthResult) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, entries := range h.previous {
		for key, sample := range entries {
			if now.Sub(sample.at) > 15*time.Minute {
				delete(entries, key)
			}
		}
		if len(entries) == 0 {
			delete(h.previous, id)
		}
	}
	next := make(map[string]healthSample)
	emitted := make(map[string]bool)
	for _, sample := range result.samples {
		old, ok := h.previous[roomID][sample.key]
		sample.alert.Since = sample.at
		if ok && !sample.at.Before(old.at) {
			sample.alert.Since = old.alert.Since
		}
		next[sample.key] = sample
		if sample.at.Sub(sample.alert.Since) < 3*time.Minute {
			result.waiting = true
			continue
		}
		id := sample.alert.Code + "/" + sample.alert.WorldID
		if !emitted[id] {
			emitted[id] = true
			result.alerts = append(result.alerts, sample.alert)
		}
	}
	if len(next) == 0 {
		delete(h.previous, roomID)
	} else {
		h.previous[roomID] = next
	}
	if result.waiting {
		return errHealthPending
	}
	return nil
}

func (h *HealthChecker) checkResources(ctx context.Context, statuses map[string]shards.RuntimeStatus, now time.Time, result *healthResult) error {
	if len(statuses) == 0 {
		return errors.New("no applied world placement")
	}

	// Sample each known machine once, even when a different placement is
	// unavailable. Use a deterministic world for the room notification.
	worlds := make(map[string]string)
	var incomplete error
	for world, st := range statuses {
		target, _, _ := strings.Cut(st.PlacementKey, "\x00")
		if target == "" || world == "" || strings.TrimSpace(target) != target {
			incomplete = errors.New("incomplete applied world placement")
			continue
		}
		if worlds[target] == "" || world < worlds[target] {
			worlds[target] = world
		}
	}
	if len(worlds) > 32 {
		return errors.New("too many targets for a single health check")
	}
	result.resourceWorld = worlds
	targets := make([]string, 0, len(worlds))
	for target := range worlds {
		targets = append(targets, target)
	}
	sort.Strings(targets)
	for _, target := range targets {
		if err := ctx.Err(); err != nil {
			return err
		}
		read, cancel := context.WithTimeout(ctx, time.Second)
		node, err := h.resources.ObservedResources(read, target)
		if err == nil {
			err = read.Err()
		}
		cancel()
		if err != nil {
			incomplete = errors.Join(incomplete, err)
			continue
		}
		at := node.ObservedAt
		if node.TargetID != target || !node.Online || node.Stale || at == nil ||
			now.Sub(*at) > shared.SystemReportFreshnessWindow || at.After(now.Add(time.Minute)) {
			incomplete = errors.Join(incomplete, errors.New("unconfirmed node resource snapshot"))
			continue
		}
		// Public room notices must not disclose hostnames, Agent IDs or
		// operator-defined machine names. World attribution is already explicit.
		check := func(code, label string, known bool, total, used, free, limit uint64) {
			// Older reports can omit free bytes. Zero is credible only with
			// independent evidence that the volume or memory is full.
			if !known || total == 0 || free > total || (free == 0 && used < total) {
				incomplete = errors.Join(incomplete, errors.New("missing capacity reading"))
				return
			}
			if free < limit {
				result.samples = append(result.samples, healthSample{
					key: code + "/" + target, at: *at,
					alert: Alert{Code: code, WorldID: worlds[target], Message: fmt.Sprintf("运行机器的%s持续偏低，当前可用 %d MiB。", label, free>>20)},
				})
				return
			}
			result.confirmHealthy(code, worlds[target])
		}
		d, m := node.Disk, node.Memory
		check("disk_low", "磁盘空间", d.Available, d.TotalBytes, d.UsedBytes, d.AvailableBytes, 2<<30)
		check("memory_low", "可用内存", m.Available, m.TotalBytes, m.UsedBytes, m.AvailableBytes, 384<<20)
	}
	return incomplete
}
