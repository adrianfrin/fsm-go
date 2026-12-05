package workflow

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type machineKey struct {
	name    string
	version string
}

type runtimeRegistry struct {
	machines map[machineKey]*Machine
	handlers map[string]TaskHandler
}

// Runtime 是 workflow-go 的统一入口，负责状态推进、任务调度、历史记录和恢复执行。
type Runtime struct {
	store    Store
	clock    Clock
	regMu    sync.Mutex
	registry atomic.Pointer[runtimeRegistry]
}

// Clock 让测试可以稳定控制时间，生产默认使用系统时间。
type Clock interface {
	Now() time.Time
}

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now().UTC() }

// NewRuntime 创建运行时。store 是唯一必需依赖，数据库和消息队列都通过接口进入。
func NewRuntime(store Store, opts ...RuntimeOption) *Runtime {
	r := &Runtime{
		store: store,
		clock: systemClock{},
	}
	r.registry.Store(&runtimeRegistry{
		machines: map[machineKey]*Machine{},
		handlers: map[string]TaskHandler{},
	})
	for _, opt := range opts {
		opt(r)
	}
	return r
}

// RuntimeOption 修改运行时配置。
type RuntimeOption func(*Runtime)

// WithClock 替换运行时时钟，主要用于测试重试和超时。
func WithClock(clock Clock) RuntimeOption {
	return func(r *Runtime) {
		if clock != nil {
			r.clock = clock
		}
	}
}

// RegisterMachine 注册编译后的流程定义。
func (r *Runtime) RegisterMachine(machine *Machine) {
	r.regMu.Lock()
	defer r.regMu.Unlock()
	cur := r.registry.Load()
	nextMachines := maps.Clone(cur.machines)
	nextMachines[machineKey{name: machine.Name, version: machine.Version}] = machine
	r.registry.Store(&runtimeRegistry{
		machines: nextMachines,
		handlers: cur.handlers,
	})
}

// RegisterTask 注册任务处理器。任务定义中的 handler 必须能在这里找到。
func (r *Runtime) RegisterTask(name string, handler TaskHandler) {
	r.regMu.Lock()
	defer r.regMu.Unlock()
	cur := r.registry.Load()
	nextHandlers := maps.Clone(cur.handlers)
	nextHandlers[name] = handler
	r.registry.Store(&runtimeRegistry{
		machines: cur.machines,
		handlers: nextHandlers,
	})
}

func encodeIdempotencyValue(op, event, instanceID string) string {
	return op + "\x00" + event + "\x00" + instanceID
}

func decodeIdempotencyValue(raw string) (op, event, instanceID string, structured bool) {
	parts := strings.SplitN(raw, "\x00", 3)
	if len(parts) != 3 {
		return "", "", raw, false
	}
	return parts[0], parts[1], parts[2], true
}

// StartWorkflow 创建流程实例并调度初始状态的入口任务。
func (r *Runtime) StartWorkflow(ctx context.Context, opts StartOptions) (*WorkflowInstance, error) {
	machine, err := r.machine(opts.Workflow, opts.Version)
	if err != nil {
		return nil, err
	}
	if opts.InstanceID == "" {
		opts.InstanceID = NewID("wf")
	}
	if opts.IdempotencyKey != "" {
		if raw, ok, err := r.store.GetIdempotency(ctx, opts.Workflow, opts.IdempotencyKey); err != nil {
			return nil, err
		} else if ok {
			op, _, id, structured := decodeIdempotencyValue(raw)
			if structured && op != "start" {
				return nil, ErrIdempotentConflict{Key: opts.IdempotencyKey}
			}
			return r.store.GetInstance(ctx, id)
		}
	}
	now := r.clock.Now()
	initialState := machine.States[machine.Initial]
	status := InstanceRunning
	var finishedAt time.Time
	if initialState.Terminal {
		status = InstanceCompleted
		finishedAt = now
	}
	instance := WorkflowInstance{
		ID: opts.InstanceID, Workflow: opts.Workflow, Version: opts.Version,
		State: machine.Initial, Status: status, Data: cloneMap(opts.Data),
		StartedAt: now, UpdatedAt: now, FinishedAt: finishedAt,
	}
	histories := make([]ExecutionHistory, 0, 1+len(initialState.OnEnter))
	histories = append(histories, history(HistoryInput{
		InstanceID: instance.ID, Type: HistoryWorkflowStarted, Message: "流程已启动",
		State: machine.Initial, Payload: opts.Data, CreatedAt: now,
	}))
	var tasks []TaskExecution
	if status == InstanceCompleted {
		histories = append(histories, history(HistoryInput{
			InstanceID: instance.ID, Type: HistoryWorkflowCompleted, Message: "流程已完成",
			State: machine.Initial, CreatedAt: now,
		}))
	} else {
		var h []ExecutionHistory
		tasks, h = r.scheduleStateTasks(machine, instance, now)
		histories = append(histories, h...)
	}
	var idem *IdempotencyRecord
	if opts.IdempotencyKey != "" {
		idem = &IdempotencyRecord{
			Scope:    opts.Workflow,
			Key:      opts.IdempotencyKey,
			ResultID: encodeIdempotencyValue("start", "", instance.ID),
		}
	}
	if err := r.store.CreateInstance(ctx, CreateInstanceRequest{
		Instance: instance, History: histories, Tasks: tasks, Idempotency: idem,
	}); err != nil {
		if errors.As(err, &ErrIdempotentConflict{}) && opts.IdempotencyKey != "" {
			if raw, ok, getErr := r.store.GetIdempotency(ctx, opts.Workflow, opts.IdempotencyKey); getErr == nil && ok {
				op, _, id, structured := decodeIdempotencyValue(raw)
				if !structured || op == "start" {
					return r.store.GetInstance(ctx, id)
				}
			}
		}
		return nil, err
	}
	return &instance, nil
}

// SignalWorkflow 向流程发送事件并尝试推进状态。
func (r *Runtime) SignalWorkflow(ctx context.Context, opts SignalOptions) (*WorkflowInstance, error) {
	instance, err := r.store.GetInstance(ctx, opts.InstanceID)
	if err != nil {
		return nil, err
	}
	if opts.IdempotencyKey != "" {
		if raw, ok, err := r.store.GetIdempotency(ctx, instance.Workflow, opts.IdempotencyKey); err != nil {
			return nil, err
		} else if ok {
			op, event, id, structured := decodeIdempotencyValue(raw)
			if id != opts.InstanceID || (structured && (op != "signal" || event != opts.Event)) {
				return nil, ErrIdempotentConflict{Key: opts.IdempotencyKey}
			}
			return instance, nil
		}
	}
	machine, err := r.machine(instance.Workflow, instance.Version)
	if err != nil {
		return nil, err
	}
	next, histories, tasks, err := r.applyEvent(machine, *instance, opts.Event, opts.Payload)
	if err != nil {
		return nil, err
	}
	var idem *IdempotencyRecord
	if opts.IdempotencyKey != "" {
		idem = &IdempotencyRecord{
			Scope:    instance.Workflow,
			Key:      opts.IdempotencyKey,
			ResultID: encodeIdempotencyValue("signal", opts.Event, instance.ID),
		}
	}
	if err := r.store.UpdateInstance(ctx, UpdateInstanceRequest{
		Instance: next, ExpectedRevision: instance.Revision, History: histories, Tasks: tasks, Idempotency: idem,
	}); err != nil {
		return nil, err
	}
	return &next, nil
}

// RunDueTasks 执行到期任务。它可以被 HTTP、cron、worker 或测试脚本反复调用。
func (r *Runtime) RunDueTasks(ctx context.Context, opts RunOptions) (RunReport, error) {
	if opts.Limit <= 0 {
		opts.Limit = 100
	}
	now := opts.Now
	if now.IsZero() {
		now = r.clock.Now()
	}
	due, err := r.store.ListDueTasks(ctx, opts.Limit, now)
	if err != nil {
		return RunReport{}, err
	}
	report := RunReport{Scanned: len(due)}
	for _, task := range due {
		locked, err := r.store.MarkTaskRunning(ctx, task.ID, task.Attempt)
		if err != nil {
			if errors.As(err, &ErrConcurrentUpdate{}) {
				continue
			}
			return report, err
		}
		kind, err := r.runTask(ctx, *locked, now)
		if err != nil {
			return report, err
		}
		switch kind {
		case TaskSucceeded:
			report.Succeeded++
		case TaskRetrying:
			report.Retried++
		case TaskFailed:
			report.Failed++
		case TaskTimedOut:
			report.TimedOut++
		}
	}
	return report, nil
}

// GetWorkflow 读取实例当前快照。
func (r *Runtime) GetWorkflow(ctx context.Context, instanceID string) (*WorkflowInstance, error) {
	return r.store.GetInstance(ctx, instanceID)
}

// ListHistory 读取实例完整时间线。
func (r *Runtime) ListHistory(ctx context.Context, instanceID string) ([]ExecutionHistory, error) {
	return r.store.ListHistory(ctx, instanceID)
}

func isCompensationTask(task TaskExecution) bool {
	if task.Input == nil {
		return false
	}
	v, ok := task.Input["__compensation"].(bool)
	return ok && v
}

func (r *Runtime) runTask(ctx context.Context, task TaskExecution, now time.Time) (TaskStatus, error) {
	instance, err := r.store.GetInstance(ctx, task.InstanceID)
	if err != nil {
		return "", err
	}
	machine, err := r.machine(instance.Workflow, instance.Version)
	if err != nil {
		return "", err
	}
	def, ok := machine.Tasks[task.Task]
	if !ok {
		return "", ErrNotFound{Resource: "task", ID: task.Task}
	}
	if instance.Status == InstanceCompleted && !isCompensationTask(task) {
		task.Status = TaskFailed
		task.LastError = "instance already completed"
		task.UpdatedAt = now
		h := []ExecutionHistory{history(HistoryInput{
			InstanceID: instance.ID, Type: HistoryTaskFailed, Message: "实例已结束，取消执行任务",
			State: instance.State, TaskID: task.ID, Task: task.Task, CreatedAt: now,
		})}
		return TaskFailed, r.store.CompleteTask(ctx, CompleteTaskRequest{Task: task, History: h})
	}
	handler, err := r.handler(def.Handler)
	if err != nil {
		return "", err
	}
	start := history(HistoryInput{InstanceID: instance.ID, Type: HistoryTaskStarted, Message: "任务开始执行", State: instance.State, TaskID: task.ID, Task: task.Task, CreatedAt: now})
	runCtx := ctx
	cancel := func() {}
	if !task.TimeoutAt.IsZero() {
		timeout := task.TimeoutAt.Sub(now)
		if timeout <= 0 {
			return r.finishTask(ctx, machine, task, *instance, def, TaskTimedOut, nil, fmt.Errorf("task timed out"), []ExecutionHistory{start}, now)
		}
		runCtx, cancel = context.WithTimeout(ctx, timeout)
	}
	defer cancel()
	result, handleErr := handler.HandleTask(runCtx, TaskContext{Instance: *instance, Task: task, Data: cloneMap(instance.Data)})
	status := TaskSucceeded
	if handleErr != nil {
		status = TaskFailed
	}
	return r.finishTask(ctx, machine, task, *instance, def, status, &result, handleErr, []ExecutionHistory{start}, now)
}

func (r *Runtime) finishTask(ctx context.Context, machine *Machine, task TaskExecution, instance WorkflowInstance, def TaskDefinition, status TaskStatus, result *TaskResult, taskErr error, histories []ExecutionHistory, now time.Time) (TaskStatus, error) {
	task.UpdatedAt = now
	task.Output = nil
	var outbox []OutboxMessage
	var nextTasks []TaskExecution
	if result != nil {
		task.Output = cloneMap(result.Output)
		outbox = result.Outbox
	}
	if status == TaskSucceeded {
		task.Status = TaskSucceeded
		histories = append(histories, history(HistoryInput{InstanceID: instance.ID, Type: HistoryTaskSucceeded, Message: "任务执行成功", State: instance.State, TaskID: task.ID, Task: task.Task, Payload: task.Output, CreatedAt: now}))
		successEvent := def.OnSuccess
		if result != nil && result.Event != "" {
			successEvent = result.Event
		}
		if successEvent != "" {
			var payload map[string]any
			if result != nil {
				payload = result.Output
			}
			next, h, scheduled, err := r.applyEvent(machine, instance, successEvent, payload)
			if err != nil {
				return "", err
			}
			histories = append(histories, h...)
			nextTasks = append(nextTasks, scheduled...)
			if err := r.store.UpdateInstance(ctx, UpdateInstanceRequest{
				Instance: next, ExpectedRevision: instance.Revision, History: histories,
				Tasks: nextTasks, Outbox: outbox, CompletedTask: &task,
			}); err != nil {
				return "", err
			}
			return TaskSucceeded, nil
		}
		return TaskSucceeded, r.store.CompleteTask(ctx, CompleteTaskRequest{Task: task, History: histories, Tasks: nextTasks, Outbox: outbox})
	}
	if status == TaskTimedOut {
		task.Status = TaskTimedOut
		task.LastError = "task timed out"
		histories = append(histories, history(HistoryInput{InstanceID: instance.ID, Type: HistoryTaskTimedOut, Message: "任务执行超时", State: instance.State, TaskID: task.ID, Task: task.Task, CreatedAt: now}))
		return TaskTimedOut, r.store.CompleteTask(ctx, CompleteTaskRequest{Task: task, History: histories})
	}
	if taskErr != nil {
		task.LastError = taskErr.Error()
	}
	if task.Attempt < task.MaxAttempts {
		task.Status = TaskRetrying
		task.Attempt++
		task.NextRunAt = now.Add(def.Retry.Backoff)
		histories = append(histories, history(HistoryInput{InstanceID: instance.ID, Type: HistoryTaskRetrying, Message: "任务失败，等待重试", State: instance.State, TaskID: task.ID, Task: task.Task, Payload: map[string]any{"error": task.LastError}, CreatedAt: now}))
		return TaskRetrying, r.store.CompleteTask(ctx, CompleteTaskRequest{Task: task, History: histories})
	}
	task.Status = TaskFailed
	histories = append(histories, history(HistoryInput{InstanceID: instance.ID, Type: HistoryTaskFailed, Message: "任务最终失败", State: instance.State, TaskID: task.ID, Task: task.Task, Payload: map[string]any{"error": task.LastError}, CreatedAt: now}))
	if def.Compensation != "" {
		comp, scheduledHistory := r.scheduleTask(machine, instance, def.Compensation, now)
		comp.Input = map[string]any{"__compensation": true}
		nextTasks = append(nextTasks, comp)
		histories = append(histories, history(HistoryInput{InstanceID: instance.ID, Type: HistoryCompensation, Message: "已调度补偿任务", State: instance.State, TaskID: comp.ID, Task: comp.Task, CreatedAt: now}))
		histories = append(histories, scheduledHistory)
	}
	if def.OnFailure != "" {
		next, h, scheduled, err := r.applyEvent(machine, instance, def.OnFailure, map[string]any{"error": task.LastError})
		if err != nil {
			return "", err
		}
		histories = append(histories, h...)
		nextTasks = append(nextTasks, scheduled...)
		if err := r.store.UpdateInstance(ctx, UpdateInstanceRequest{
			Instance: next, ExpectedRevision: instance.Revision, History: histories,
			Tasks: nextTasks, Outbox: outbox, CompletedTask: &task,
		}); err != nil {
			return "", err
		}
		return TaskFailed, nil
	}
	return TaskFailed, r.store.CompleteTask(ctx, CompleteTaskRequest{Task: task, History: histories, Tasks: nextTasks, Outbox: outbox})
}

func (r *Runtime) applyEvent(machine *Machine, instance WorkflowInstance, event string, payload map[string]any) (WorkflowInstance, []ExecutionHistory, []TaskExecution, error) {
	if instance.Status == InstanceCompleted || machine.States[instance.State].Terminal {
		return WorkflowInstance{}, nil, nil, ErrInvalidTransition{State: instance.State, Event: event}
	}
	now := r.clock.Now()
	transition, ok := machine.transitions[transitionKey{state: instance.State, event: event}]
	if !ok {
		return WorkflowInstance{}, nil, nil, ErrInvalidTransition{State: instance.State, Event: event}
	}
	histories := make([]ExecutionHistory, 0, 4)
	histories = append(histories, history(HistoryInput{InstanceID: instance.ID, Type: HistorySignalReceived, Message: "收到流程事件", State: instance.State, Event: event, Payload: payload, CreatedAt: now}))
	from := instance.State
	instance.State = transition.To
	instance.Revision++
	instance.UpdatedAt = now
	if machine.States[transition.To].Terminal {
		instance.Status = InstanceCompleted
		instance.FinishedAt = now
	}
	histories = append(histories, history(HistoryInput{InstanceID: instance.ID, Type: HistoryStateChanged, Message: "流程状态已推进", State: instance.State, Event: event, Payload: map[string]any{"from": from, "to": transition.To}, CreatedAt: now}))
	if instance.Status == InstanceCompleted {
		histories = append(histories, history(HistoryInput{InstanceID: instance.ID, Type: HistoryWorkflowCompleted, Message: "流程已完成", State: instance.State, CreatedAt: now}))
		return instance, histories, nil, nil
	}
	tasks, h := r.scheduleStateTasks(machine, instance, now)
	histories = append(histories, h...)
	return instance, histories, tasks, nil
}

func (r *Runtime) scheduleStateTasks(machine *Machine, instance WorkflowInstance, now time.Time) ([]TaskExecution, []ExecutionHistory) {
	state := machine.States[instance.State]
	if len(state.OnEnter) == 0 {
		return nil, nil
	}
	tasks := make([]TaskExecution, 0, len(state.OnEnter))
	histories := make([]ExecutionHistory, 0, len(state.OnEnter))
	for _, taskName := range state.OnEnter {
		task, h := r.scheduleTask(machine, instance, taskName, now)
		tasks = append(tasks, task)
		histories = append(histories, h)
	}
	return tasks, histories
}

func (r *Runtime) scheduleTask(machine *Machine, instance WorkflowInstance, taskName string, now time.Time) (TaskExecution, ExecutionHistory) {
	def := machine.Tasks[taskName]
	var timeoutAt time.Time
	if def.Timeout > 0 {
		timeoutAt = now.Add(def.Timeout)
	}
	task := TaskExecution{
		ID: NewID("task"), InstanceID: instance.ID, Task: def.Name, Handler: def.Handler,
		Status: TaskPending, Attempt: 1, MaxAttempts: def.Retry.MaxAttempts,
		NextRunAt: now, TimeoutAt: timeoutAt, CreatedAt: now, UpdatedAt: now,
	}
	return task, history(HistoryInput{InstanceID: instance.ID, Type: HistoryTaskScheduled, Message: "任务已调度", State: instance.State, TaskID: task.ID, Task: task.Task, CreatedAt: now})
}

func (r *Runtime) machine(name string, version string) (*Machine, error) {
	reg := r.registry.Load()
	machine, ok := reg.machines[machineKey{name: name, version: version}]
	if !ok {
		return nil, ErrNotFound{Resource: "workflow", ID: name + ":" + version}
	}
	return machine, nil
}

func (r *Runtime) handler(name string) (TaskHandler, error) {
	reg := r.registry.Load()
	handler, ok := reg.handlers[name]
	if !ok {
		return nil, ErrNotFound{Resource: "handler", ID: name}
	}
	return handler, nil
}
