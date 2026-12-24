package crawler

import (
	"context"
	"sort"
	"sync"
	"time"
)

// TaskType identifies the kind of long-running KB operation.
type TaskType string

const (
	TaskTypeIndexRebuild TaskType = "index_rebuild"
	TaskTypeURLCrawl     TaskType = "url_crawl"
	TaskTypeURLFetch     TaskType = "url_fetch"
	TaskTypeURLRefetch   TaskType = "url_refetch"
	TaskTypeURLDelete    TaskType = "url_delete"
	TaskTypeKBReset      TaskType = "kb_reset"
)

// Convenience aliases matching the short enum member names in Python.
const (
	IndexRebuild = TaskTypeIndexRebuild
	URLCrawl     = TaskTypeURLCrawl
	URLFetch     = TaskTypeURLFetch
	URLRefetch   = TaskTypeURLRefetch
	URLDelete    = TaskTypeURLDelete
	KBReset      = TaskTypeKBReset
)

// Additional CamelCase aliases for callers that spell the task type first.
const (
	TaskIndexRebuild = TaskTypeIndexRebuild
	TaskURLCrawl     = TaskTypeURLCrawl
	TaskURLFetch     = TaskTypeURLFetch
	TaskURLRefetch   = TaskTypeURLRefetch
	TaskURLDelete    = TaskTypeURLDelete
	TaskKBReset      = TaskTypeKBReset
)

// ActiveTask is the snapshot of one acquired task.
type ActiveTask struct {
	Type      TaskType  `json:"type"`
	StartedAt time.Time `json:"started_at"`
}

// TaskLock is a thread-safe port of backend/services/task_lock.py.
type TaskLock struct {
	mu             sync.Mutex
	activeTasks    map[string]map[string]ActiveTask
	pendingRebuild map[string]bool
	cancelled      map[string]map[string]bool
	cancels        map[string]map[string]context.CancelFunc
}

// NewTaskLock creates an empty TaskLock. The zero value is also usable.
func NewTaskLock() *TaskLock {
	return &TaskLock{
		activeTasks:    make(map[string]map[string]ActiveTask),
		pendingRebuild: make(map[string]bool),
		cancelled:      make(map[string]map[string]bool),
		cancels:        make(map[string]map[string]context.CancelFunc),
	}
}

// DefaultTaskLock is a process-wide lock mirroring the Python task_lock global.
var DefaultTaskLock = NewTaskLock()

// GlobalTaskLock is an alias for DefaultTaskLock.
var GlobalTaskLock = DefaultTaskLock

func (l *TaskLock) ensureLocked() {
	if l.activeTasks == nil {
		l.activeTasks = make(map[string]map[string]ActiveTask)
	}
	if l.pendingRebuild == nil {
		l.pendingRebuild = make(map[string]bool)
	}
	if l.cancelled == nil {
		l.cancelled = make(map[string]map[string]bool)
	}
	if l.cancels == nil {
		l.cancels = make(map[string]map[string]context.CancelFunc)
	}
}

func taskPrefixFor(taskType TaskType) string {
	switch taskType {
	case TaskTypeIndexRebuild:
		return "rebuild_"
	case TaskTypeURLCrawl:
		return "crawl_"
	case TaskTypeURLFetch:
		return "fetch_"
	case TaskTypeURLRefetch:
		return "refetch_"
	case TaskTypeURLDelete:
		return "delete_"
	case TaskTypeKBReset:
		return "reset_"
	default:
		return ""
	}
}

func hasAnyPrefix(taskID string, prefixes ...string) bool {
	for _, prefix := range prefixes {
		if prefix == "" {
			continue
		}
		if len(taskID) >= len(prefix) && taskID[:len(prefix)] == prefix {
			return true
		}
	}
	return false
}

// AcquireTask tries to acquire the task mutex for scopeID. It returns false
// with a human-readable reason when a conflicting task is active.
func (l *TaskLock) AcquireTask(scopeID string, taskType TaskType, taskID string) (bool, string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ensureLocked()

	active := l.activeTasks[scopeID]
	if active == nil {
		active = make(map[string]ActiveTask)
		l.activeTasks[scopeID] = active
	}

	switch taskType {
	case TaskTypeIndexRebuild:
		var crawlTasks []string
		var rebuildTasks []string
		for id := range active {
			if hasAnyPrefix(id, "crawl_", "fetch_", "refetch_", "delete_") {
				crawlTasks = append(crawlTasks, id)
			}
			if hasAnyPrefix(id, "rebuild_") {
				rebuildTasks = append(rebuildTasks, id)
			}
		}
		sort.Strings(crawlTasks)
		sort.Strings(rebuildTasks)
		if len(crawlTasks) > 0 {
			return false, "有正在进行的抓取任务: " + crawlTasks[0] + "，请等待完成后再重建索引"
		}
		if len(rebuildTasks) > 0 {
			return false, "索引重建任务已在进行中: " + rebuildTasks[0]
		}

	case TaskTypeURLCrawl, TaskTypeURLFetch, TaskTypeURLRefetch:
		var blocking []string
		for id := range active {
			if hasAnyPrefix(id, "rebuild_", "delete_") {
				blocking = append(blocking, id)
			}
		}
		sort.Strings(blocking)
		if len(blocking) > 0 {
			return false, "任务正在进行中: " + blocking[0] + "，请等待完成后再开始抓取"
		}

	case TaskTypeURLDelete:
		var blocking []string
		for id := range active {
			if hasAnyPrefix(id, "rebuild_", "delete_") {
				blocking = append(blocking, id)
			}
		}
		sort.Strings(blocking)
		if len(blocking) > 0 {
			return false, "任务正在进行中: " + blocking[0] + "，请等待完成后再删除"
		}
	}

	active[taskID] = ActiveTask{Type: taskType, StartedAt: time.Now().UTC()}
	return true, ""
}

// RegisterCancel associates a context.CancelFunc with a task ID so CancelTasks
// can stop it.
func (l *TaskLock) RegisterCancel(scopeID, taskID string, cancel context.CancelFunc) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ensureLocked()
	if cancel == nil {
		return
	}
	tasks := l.cancels[scopeID]
	if tasks == nil {
		tasks = make(map[string]context.CancelFunc)
		l.cancels[scopeID] = tasks
	}
	tasks[taskID] = cancel
}

// ReleaseTask removes a task, clears its cancellation registration and
// reports whether a previously scheduled rebuild should now run.
func (l *TaskLock) ReleaseTask(scopeID, taskID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ensureLocked()

	if active := l.activeTasks[scopeID]; active != nil {
		delete(active, taskID)
		if len(active) == 0 {
			delete(l.activeTasks, scopeID)
		}
	}
	if cancelled := l.cancelled[scopeID]; cancelled != nil {
		delete(cancelled, taskID)
		if len(cancelled) == 0 {
			delete(l.cancelled, scopeID)
		}
	}
	if cancels := l.cancels[scopeID]; cancels != nil {
		delete(cancels, taskID)
		if len(cancels) == 0 {
			delete(l.cancels, scopeID)
		}
	}

	if l.pendingRebuild[scopeID] && len(l.activeTasks[scopeID]) == 0 {
		delete(l.pendingRebuild, scopeID)
		return true
	}
	return false
}

// ScheduleRebuildAfterTasks marks a rebuild to run once active tasks drain.
func (l *TaskLock) ScheduleRebuildAfterTasks(scopeID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ensureLocked()
	l.pendingRebuild[scopeID] = true
}

// HasPendingRebuild reports whether a rebuild is scheduled for scopeID.
func (l *TaskLock) HasPendingRebuild(scopeID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.pendingRebuild[scopeID]
}

// GetActiveTasks returns a copy of the active task snapshot for scopeID.
func (l *TaskLock) GetActiveTasks(scopeID string) map[string]ActiveTask {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make(map[string]ActiveTask)
	for id, task := range l.activeTasks[scopeID] {
		out[id] = task
	}
	return out
}

// GetRegisteredTaskIDs returns task IDs that have a registered cancel func.
func (l *TaskLock) GetRegisteredTaskIDs(scopeID string) map[string]bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make(map[string]bool)
	for id := range l.cancels[scopeID] {
		out[id] = true
	}
	return out
}

// IsTaskRunning reports whether any active task of taskType matches its
// conventional task-ID prefix.
func (l *TaskLock) IsTaskRunning(scopeID string, taskType TaskType) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	prefix := taskPrefixFor(taskType)
	if prefix == "" {
		return false
	}
	for id := range l.activeTasks[scopeID] {
		if hasAnyPrefix(id, prefix) {
			return true
		}
	}
	return false
}

// HasAnyActiveTask reports whether scopeID has any active tasks.
func (l *TaskLock) HasAnyActiveTask(scopeID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.activeTasks[scopeID]) > 0
}

// CancelTasks marks matching tasks cancelled and invokes their registered
// cancel funcs. With no taskTypes argument it cancels all known task types.
func (l *TaskLock) CancelTasks(scopeID string, taskTypes ...TaskType) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ensureLocked()

	allTypes := []TaskType{
		TaskTypeIndexRebuild,
		TaskTypeURLCrawl,
		TaskTypeURLFetch,
		TaskTypeURLRefetch,
		TaskTypeURLDelete,
		TaskTypeKBReset,
	}
	if len(taskTypes) == 0 {
		taskTypes = allTypes
	}
	prefixes := make([]string, 0, len(taskTypes))
	for _, taskType := range taskTypes {
		if prefix := taskPrefixFor(taskType); prefix != "" {
			prefixes = append(prefixes, prefix)
		}
	}
	if len(prefixes) == 0 {
		return nil
	}

	candidates := make(map[string]struct{})
	for id := range l.activeTasks[scopeID] {
		candidates[id] = struct{}{}
	}
	for id := range l.cancels[scopeID] {
		candidates[id] = struct{}{}
	}
	if len(candidates) == 0 {
		return nil
	}

	var cancelled []string
	for id := range candidates {
		if hasAnyPrefix(id, prefixes...) {
			cancelled = append(cancelled, id)
		}
	}
	if len(cancelled) == 0 {
		return nil
	}
	sort.Strings(cancelled)

	marked := l.cancelled[scopeID]
	if marked == nil {
		marked = make(map[string]bool)
		l.cancelled[scopeID] = marked
	}
	for _, id := range cancelled {
		marked[id] = true
		if cancel := l.cancels[scopeID][id]; cancel != nil {
			cancel()
		}
	}
	return cancelled
}

// IsCancelled reports whether taskID was marked cancelled.
func (l *TaskLock) IsCancelled(scopeID, taskID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.cancelled[scopeID][taskID]
}
