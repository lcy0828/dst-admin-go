package roomops

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"dont/internal/operationprogress"
)

type jobContextKey struct{}
type jobOwner struct{ id, kind string }

// WithJob identifies the task holding a room lease in waiting progress.
func WithJob(ctx context.Context, id, kind string) context.Context {
	return context.WithValue(ctx, jobContextKey{}, jobOwner{id: id, kind: kind})
}

const roomWaitLimit = 90 * time.Second

type leaseContextKey struct{}

type leaseMarker map[string]struct{}

type lockEntry struct {
	token chan struct{}
	refs  int
	owner jobOwner
}

type coordinator struct {
	mu    sync.Mutex
	locks map[string]*lockEntry
}

var shared = coordinator{locks: make(map[string]*lockEntry)}

var ErrBusy = errors.New("有其他操作占用资源")

type operationLocker struct {
	roomID  string
	mu      sync.Mutex
	release func()
}

func NewLocker(roomID string) sync.Locker {
	return &operationLocker{roomID: strings.TrimSpace(roomID)}
}

func (l *operationLocker) Lock() {
	l.mu.Lock()
	_, release, err := acquire(context.Background(), l.roomID, -1)
	if err != nil {
		l.mu.Unlock()
		panic(err)
	}
	l.release = release
}

func (l *operationLocker) Unlock() {
	l.release()
	l.release = nil
	l.mu.Unlock()
}

// Acquire serializes filesystem and runtime mutations for one local room.
// The returned context makes acquisition reentrant for nested operations such
// as an import creating its protection backup while holding the room lease.
func Acquire(ctx context.Context, roomID string) (context.Context, func(), error) {
	return acquire(ctx, roomID, roomWaitLimit)
}

// TryAcquire has the same reentrant lease contract as Acquire, but returns
// ErrBusy immediately so background maintenance cannot delay unrelated rooms.
func TryAcquire(ctx context.Context, roomID string) (context.Context, func(), error) {
	return acquire(ctx, roomID, 0)
}

func acquire(ctx context.Context, roomID string, wait time.Duration) (context.Context, func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ctx, nil, err
	}
	roomID = strings.TrimSpace(roomID)
	marker, _ := ctx.Value(leaseContextKey{}).(leaseMarker)
	if _, ok := marker[roomID]; ok {
		return ctx, func() {}, nil
	}

	shared.mu.Lock()
	entry := shared.locks[roomID]
	if entry == nil {
		entry = &lockEntry{token: make(chan struct{}, 1)}
		entry.token <- struct{}{}
		shared.locks[roomID] = entry
	}
	entry.refs++
	owner := entry.owner
	shared.mu.Unlock()

	select {
	case <-entry.token:
	default:
		if wait == 0 {
			shared.releaseReference(roomID, entry)
			return ctx, nil, ErrBusy
		}
		var deadline <-chan time.Time
		if wait > 0 {
			timer := time.NewTimer(wait)
			defer timer.Stop()
			deadline = timer.C
		}
		message := "正在等待同一房间的操作结束"
		if strings.HasPrefix(roomID, "workshop:") {
			message = "正在等待其他模组文件操作结束"
		}
		if owner.id != "" {
			message = fmt.Sprintf("正在等待任务 %s 结束", owner.id)
			if owner.kind == "mod.update.check" || owner.kind == "mod.update.activate" {
				message = fmt.Sprintf("正在等待模组更新任务 %s 结束", owner.id)
			}
		}
		operationprogress.Report(ctx, operationprogress.Update{Stage: operationprogress.StageRoomWaiting, Message: message})
		select {
		case <-ctx.Done():
			shared.releaseReference(roomID, entry)
			return ctx, nil, ctx.Err()
		case <-deadline:
			shared.releaseReference(roomID, entry)
			return ctx, nil, fmt.Errorf("等待超过 %s。%s，请在任务列表查看进度后重试：%w", wait, message, ErrBusy)
		case <-entry.token:
		}
	}
	if err := ctx.Err(); err != nil {
		entry.token <- struct{}{}
		shared.releaseReference(roomID, entry)
		return ctx, nil, err
	}

	shared.mu.Lock()
	entry.owner, _ = ctx.Value(jobContextKey{}).(jobOwner)
	shared.mu.Unlock()
	var once sync.Once
	release := func() {
		once.Do(func() {
			shared.mu.Lock()
			entry.owner = jobOwner{}
			shared.mu.Unlock()
			entry.token <- struct{}{}
			shared.releaseReference(roomID, entry)
		})
	}
	nextMarker := make(leaseMarker, len(marker)+1)
	for leasedRoomID := range marker {
		nextMarker[leasedRoomID] = struct{}{}
	}
	nextMarker[roomID] = struct{}{}
	return context.WithValue(ctx, leaseContextKey{}, nextMarker), release, nil
}

// AcquireMany takes room leases in stable order so multi-room operations do
// not deadlock with another multi-room operation requesting the same rooms.
func AcquireMany(ctx context.Context, roomIDs []string) (context.Context, func(), error) {
	unique := make(map[string]struct{}, len(roomIDs))
	ordered := make([]string, 0, len(roomIDs))
	for _, roomID := range roomIDs {
		roomID = strings.TrimSpace(roomID)
		if _, exists := unique[roomID]; exists {
			continue
		}
		unique[roomID] = struct{}{}
		ordered = append(ordered, roomID)
	}
	sort.Strings(ordered)
	releases := make([]func(), 0, len(ordered))
	for _, roomID := range ordered {
		var release func()
		var err error
		ctx, release, err = Acquire(ctx, roomID)
		if err != nil {
			for index := len(releases) - 1; index >= 0; index-- {
				releases[index]()
			}
			return ctx, nil, err
		}
		releases = append(releases, release)
	}
	var once sync.Once
	return ctx, func() {
		once.Do(func() {
			for index := len(releases) - 1; index >= 0; index-- {
				releases[index]()
			}
		})
	}, nil
}

func (c *coordinator) releaseReference(roomID string, entry *lockEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry.refs--
	if entry.refs == 0 && c.locks[roomID] == entry {
		delete(c.locks, roomID)
	}
}
