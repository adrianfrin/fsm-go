package workflowtest

import (
	"context"
	"fmt"
	"maps"
	"sort"
	"sync"
	"time"

	"github.com/flandersrin/workflow-go/workflow"
)

type idemKey struct {
	scope string
	key   string
}

// MemoryStore 是测试和示例使用的内存持久化实现。
// 它用互斥锁模拟事务边界，便于验证并发推进、重试和历史时间线。
type MemoryStore struct {
	mu          sync.Mutex
	instances   map[string]workflow.WorkflowInstance
	tasks       map[string]workflow.TaskExecution
	activeTasks map[string]workflow.TaskExecution
	history     map[string][]workflow.ExecutionHistory
	idempotency map[idemKey]string
	outbox      map[string]workflow.OutboxMessage
}

// NewMemoryStore 创建空内存存储。
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		instances:   map[string]workflow.WorkflowInstance{},
		tasks:       map[string]workflow.TaskExecution{},
		activeTasks: map[string]workflow.TaskExecution{},
		history:     map[string][]workflow.ExecutionHistory{},
		idempotency: map[idemKey]string{},
		outbox:      map[string]workflow.OutboxMessage{},
	}
}

func (s *MemoryStore) CreateInstance(_ context.Context, req workflow.CreateInstanceRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if req.Idempotency != nil {
		ik := idemKey{scope: req.Idempotency.Scope, key: req.Idempotency.Key}
		if existing, ok := s.idempotency[ik]; ok && existing != req.Idempotency.ResultID {
			return workflow.ErrIdempotentConflict{Key: req.Idempotency.Key}
		}
	}
	if _, exists := s.instances[req.Instance.ID]; exists {
		return fmt.Errorf("instance already exists: %s", req.Instance.ID)
	}
	if req.Idempotency != nil {
		s.idempotency[idemKey{scope: req.Idempotency.Scope, key: req.Idempotency.Key}] = req.Idempotency.ResultID
	}
	s.instances[req.Instance.ID] = cloneInstance(req.Instance)
	s.appendHistoryLocked(req.History)
	s.putTasksLocked(req.Tasks)
	s.putOutboxLocked(req.Outbox)
	return nil
}

func (s *MemoryStore) GetInstance(_ context.Context, id string) (*workflow.WorkflowInstance, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	instance, ok := s.instances[id]
	if !ok {
		return nil, workflow.ErrNotFound{Resource: "workflow_instance", ID: id}
	}
	copied := cloneInstance(instance)
	return &copied, nil
}

func (s *MemoryStore) UpdateInstance(_ context.Context, req workflow.UpdateInstanceRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	current, ok := s.instances[req.Instance.ID]
	if !ok {
		return workflow.ErrNotFound{Resource: "workflow_instance", ID: req.Instance.ID}
	}
	if current.Revision != req.ExpectedRevision {
		return workflow.ErrConcurrentUpdate{InstanceID: req.Instance.ID}
	}
	if req.Idempotency != nil {
		ik := idemKey{scope: req.Idempotency.Scope, key: req.Idempotency.Key}
		if existing, exists := s.idempotency[ik]; exists && existing != req.Idempotency.ResultID {
			return workflow.ErrIdempotentConflict{Key: req.Idempotency.Key}
		}
	}
	if req.CompletedTask != nil {
		if err := s.completeTaskLocked(*req.CompletedTask); err != nil {
			return err
		}
	}
	if req.Idempotency != nil {
		s.idempotency[idemKey{scope: req.Idempotency.Scope, key: req.Idempotency.Key}] = req.Idempotency.ResultID
	}
	s.instances[req.Instance.ID] = cloneInstance(req.Instance)
	s.appendHistoryLocked(req.History)
	s.putTasksLocked(req.Tasks)
	s.putOutboxLocked(req.Outbox)
	return nil
}

func (s *MemoryStore) ListHistory(_ context.Context, instanceID string) ([]workflow.ExecutionHistory, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	items := s.history[instanceID]
	if len(items) == 0 {
		return nil, nil
	}
	out := make([]workflow.ExecutionHistory, len(items))
	for i, item := range items {
		item.Payload = maps.Clone(item.Payload)
		out[i] = item
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out, nil
}

func (s *MemoryStore) ListDueTasks(_ context.Context, limit int, now time.Time) ([]workflow.TaskExecution, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []workflow.TaskExecution
	for _, task := range s.activeTasks {
		if (task.Status == workflow.TaskPending || task.Status == workflow.TaskRetrying) && !task.NextRunAt.After(now) {
			out = append(out, cloneTask(task))
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].NextRunAt.Equal(out[j].NextRunAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].NextRunAt.Before(out[j].NextRunAt)
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *MemoryStore) MarkTaskRunning(_ context.Context, id string, attempt int) (*workflow.TaskExecution, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	task, ok := s.tasks[id]
	if !ok {
		return nil, workflow.ErrNotFound{Resource: "task_execution", ID: id}
	}
	if task.Attempt != attempt || (task.Status != workflow.TaskPending && task.Status != workflow.TaskRetrying) {
		return nil, workflow.ErrConcurrentUpdate{InstanceID: task.InstanceID}
	}
	task.Status = workflow.TaskRunning
	task.UpdatedAt = time.Now().UTC()
	stored := cloneTask(task)
	s.tasks[id] = stored
	s.activeTasks[id] = stored
	copied := cloneTask(task)
	return &copied, nil
}

func (s *MemoryStore) CompleteTask(_ context.Context, req workflow.CompleteTaskRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.completeTaskLocked(req.Task); err != nil {
		return err
	}
	s.appendHistoryLocked(req.History)
	s.putTasksLocked(req.Tasks)
	s.putOutboxLocked(req.Outbox)
	return nil
}

func (s *MemoryStore) completeTaskLocked(task workflow.TaskExecution) error {
	cur, ok := s.tasks[task.ID]
	if !ok {
		return workflow.ErrNotFound{Resource: "task_execution", ID: task.ID}
	}
	expectedAttempt := task.Attempt
	if task.Status == workflow.TaskRetrying {
		expectedAttempt = task.Attempt - 1
	}
	if cur.Status != workflow.TaskRunning || cur.Attempt != expectedAttempt {
		return workflow.ErrConcurrentUpdate{InstanceID: cur.InstanceID}
	}
	cloned := cloneTask(task)
	s.tasks[task.ID] = cloned
	if task.Status == workflow.TaskRetrying {
		s.activeTasks[task.ID] = cloned
	} else {
		delete(s.activeTasks, task.ID)
	}
	return nil
}

func (s *MemoryStore) RecordIdempotency(_ context.Context, scope string, key string, resultID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ik := idemKey{scope: scope, key: key}
	if existing, ok := s.idempotency[ik]; ok {
		return existing == resultID, nil
	}
	s.idempotency[ik] = resultID
	return true, nil
}

func (s *MemoryStore) GetIdempotency(_ context.Context, scope string, key string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, ok := s.idempotency[idemKey{scope: scope, key: key}]
	return id, ok, nil
}

func (s *MemoryStore) appendHistoryLocked(items []workflow.ExecutionHistory) {
	for _, item := range items {
		item.Payload = maps.Clone(item.Payload)
		s.history[item.InstanceID] = append(s.history[item.InstanceID], item)
	}
}

func (s *MemoryStore) putTasksLocked(tasks []workflow.TaskExecution) {
	for _, task := range tasks {
		cloned := cloneTask(task)
		s.tasks[task.ID] = cloned
		if task.Status == workflow.TaskPending || task.Status == workflow.TaskRetrying || task.Status == workflow.TaskRunning {
			s.activeTasks[task.ID] = cloned
		} else {
			delete(s.activeTasks, task.ID)
		}
	}
}

func (s *MemoryStore) putOutboxLocked(outbox []workflow.OutboxMessage) {
	now := time.Now().UTC()
	for _, msg := range outbox {
		if msg.ID == "" {
			msg.ID = workflow.NewID("msg")
		}
		if msg.Status == "" {
			msg.Status = "pending"
		}
		if msg.CreatedAt.IsZero() {
			msg.CreatedAt = now
		}
		if msg.UpdatedAt.IsZero() {
			msg.UpdatedAt = msg.CreatedAt
		}
		if msg.NextRunAt.IsZero() {
			msg.NextRunAt = msg.CreatedAt
		}
		msg.Payload = maps.Clone(msg.Payload)
		s.outbox[msg.ID] = msg
	}
}

func cloneInstance(in workflow.WorkflowInstance) workflow.WorkflowInstance {
	in.Data = maps.Clone(in.Data)
	return in
}

func cloneTask(in workflow.TaskExecution) workflow.TaskExecution {
	in.Input = maps.Clone(in.Input)
	in.Output = maps.Clone(in.Output)
	return in
}
