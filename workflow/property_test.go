package workflow_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/flandersrin/workflow-go/workflow"
	"github.com/flandersrin/workflow-go/workflowtest"
	"pgregory.net/rapid"
)

type atomicClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *atomicClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *atomicClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func TestPropCompilerDelimiterAndTerminalSoundness(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// Include colon-containing names that previously collided in state+":"+event keys.
		def := &workflow.WorkflowDefinition{
			Name:    "colon-test",
			Version: "v1",
			Initial: "a",
			States: []workflow.StateDefinition{
				{Name: "a"},
				{Name: "a:b"},
				{Name: "done", Terminal: true},
			},
			Events: []workflow.EventDefinition{
				{Name: "c"},
				{Name: "b:c"},
			},
			Transitions: []workflow.Transition{
				{Name: "t1", From: "a:b", Event: "c", To: "done"},
			},
		}
		m, err := workflow.Compile(def)
		if err != nil {
			rt.Fatalf("expected valid colon definition to compile: %v", err)
		}

		store := workflowtest.NewMemoryStore()
		r := workflow.NewRuntime(store)
		r.RegisterMachine(m)

		inst, err := r.StartWorkflow(context.Background(), workflow.StartOptions{
			Workflow: "colon-test", Version: "v1", InstanceID: "wf-1",
		})
		if err != nil {
			rt.Fatal(err)
		}
		// Firing event "b:c" from state "a" MUST NOT match transition ("a:b", "c").
		if _, err := r.SignalWorkflow(context.Background(), workflow.SignalOptions{
			InstanceID: inst.ID, Event: "b:c",
		}); !errors.As(err, &workflow.ErrInvalidTransition{}) {
			rt.Fatalf("expected ErrInvalidTransition for (a, b:c), got %v", err)
		}

		// Terminal states with outgoing transitions or OnEnter tasks MUST be rejected.
		terminalOutgoing := rapid.Bool().Draw(rt, "terminalOutgoing")
		badDef := &workflow.WorkflowDefinition{
			Name:    "bad-terminal",
			Version: "v1",
			Initial: "START",
			States: []workflow.StateDefinition{
				{Name: "START"},
				{Name: "END", Terminal: true},
			},
			Events: []workflow.EventDefinition{{Name: "GO"}},
			Tasks:  []workflow.TaskDefinition{{Name: "t", Handler: "h"}},
		}
		if terminalOutgoing {
			badDef.Transitions = []workflow.Transition{{Name: "reopen", From: "END", Event: "GO", To: "START"}}
		} else {
			badDef.States[1].OnEnter = []string{"t"}
		}
		if _, err := workflow.Compile(badDef); !errors.As(err, &workflow.ErrInvalidDefinition{}) {
			rt.Fatalf("expected ErrInvalidDefinition for terminal state misuse, got %v", err)
		}
	})
}

func TestPropRuntimeStateMachine(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		clock := &atomicClock{now: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)}
		store := workflowtest.NewMemoryStore()
		r := workflow.NewRuntime(store, workflow.WithClock(clock))

		def := workflow.NewDefinition("prop_order", "v1").
			Initial("PENDING").
			State("PENDING", workflow.OnEnter("charge")).
			State("PROCESSING").
			State("PAID", workflow.Terminal()).
			State("CANCELLED", workflow.Terminal()).
			Event("OK").
			Event("FAIL").
			Event("CANCEL").
			Task("charge", "h.charge", workflow.Retry(2, time.Second), workflow.OnSuccess("OK"), workflow.OnFailure("FAIL")).
			Transition("t1", "PENDING", "OK", "PAID").
			Transition("t2", "PENDING", "FAIL", "CANCELLED").
			Transition("t3", "PENDING", "CANCEL", "CANCELLED").
			Transition("t4", "PROCESSING", "OK", "PAID").
			Build()
		m, err := workflow.Compile(def)
		if err != nil {
			rt.Fatal(err)
		}
		r.RegisterMachine(m)

		var shouldFail atomic.Bool
		var invocations atomic.Int64
		r.RegisterTask("h.charge", workflow.TaskHandlerFunc(func(context.Context, workflow.TaskContext) (workflow.TaskResult, error) {
			invocations.Add(1)
			if shouldFail.Load() {
				return workflow.TaskResult{}, errors.New("boom")
			}
			return workflow.TaskResult{Event: "OK"}, nil
		}))

		type modelInst struct {
			id       string
			terminal bool
		}
		var created []*modelInst
		nextID := 0

		rt.Repeat(map[string]func(*rapid.T){
			"start": func(rt *rapid.T) {
				nextID++
				id := workflow.NewID("prop")
				inst, err := r.StartWorkflow(context.Background(), workflow.StartOptions{
					Workflow: "prop_order", Version: "v1", InstanceID: id,
				})
				if err != nil {
					rt.Fatalf("StartWorkflow failed: %v", err)
				}
				created = append(created, &modelInst{id: inst.ID, terminal: false})
			},
			"signal_concurrent": func(rt *rapid.T) {
				if len(created) == 0 {
					return
				}
				mi := created[rapid.IntRange(0, len(created)-1).Draw(rt, "idx")]
				evA := rapid.SampledFrom([]string{"OK", "CANCEL", "FAIL"}).Draw(rt, "evA")
				evB := rapid.SampledFrom([]string{"OK", "CANCEL", "FAIL"}).Draw(rt, "evB")

				var wg sync.WaitGroup
				var errA, errB error
				wg.Add(2)
				go func() {
					defer wg.Done()
					_, errA = r.SignalWorkflow(context.Background(), workflow.SignalOptions{InstanceID: mi.id, Event: evA})
				}()
				go func() {
					defer wg.Done()
					_, errB = r.SignalWorkflow(context.Background(), workflow.SignalOptions{InstanceID: mi.id, Event: evB})
				}()
				wg.Wait()

				// At most one concurrent signal can succeed from PENDING -> Terminal.
				if errA == nil && errB == nil {
					rt.Fatalf("both concurrent signals succeeded on %s", mi.id)
				}
				if mi.terminal && (errA == nil || errB == nil) {
					rt.Fatalf("terminal instance %s accepted signal", mi.id)
				}
			},
			"run_due_concurrent": func(rt *rapid.T) {
				shouldFail.Store(rapid.Bool().Draw(rt, "fail"))
				clock.Advance(time.Second)
				var wg sync.WaitGroup
				wg.Add(2)
				for range 2 {
					go func() {
						defer wg.Done()
						_, _ = r.RunDueTasks(context.Background(), workflow.RunOptions{Limit: 10, Now: clock.Now()})
					}()
				}
				wg.Wait()
			},
		})

		// Universal invariants over all created instances.
		for _, mi := range created {
			inst, err := r.GetWorkflow(context.Background(), mi.id)
			if err != nil {
				rt.Fatal(err)
			}
			hist, err := r.ListHistory(context.Background(), mi.id)
			if err != nil {
				rt.Fatal(err)
			}
			var stateChanges int64
			for _, h := range hist {
				if h.Type == workflow.HistoryStateChanged {
					stateChanges++
				}
			}
			if inst.Revision != stateChanges {
				rt.Fatalf("revision %d != stateChanges %d for %s", inst.Revision, stateChanges, mi.id)
			}
			if inst.Status == workflow.InstanceCompleted {
				if _, err := r.SignalWorkflow(context.Background(), workflow.SignalOptions{InstanceID: mi.id, Event: "OK"}); !errors.As(err, &workflow.ErrInvalidTransition{}) {
					rt.Fatalf("completed instance %s accepted transition: %v", mi.id, err)
				}
			}
		}
	})
}

type faultStore struct {
	workflow.Store
	mu         sync.Mutex
	failUpdate bool
	failCreate bool
}

func (f *faultStore) CreateInstance(ctx context.Context, req workflow.CreateInstanceRequest) error {
	f.mu.Lock()
	fail := f.failCreate
	f.failCreate = false
	f.mu.Unlock()
	if fail {
		return errors.New("injected create failure")
	}
	return f.Store.CreateInstance(ctx, req)
}

func (f *faultStore) UpdateInstance(ctx context.Context, req workflow.UpdateInstanceRequest) error {
	f.mu.Lock()
	fail := f.failUpdate
	f.failUpdate = false
	f.mu.Unlock()
	if fail {
		return errors.New("injected update failure")
	}
	return f.Store.UpdateInstance(ctx, req)
}

func TestPropIdempotencyAndFaultAtomicity(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		clock := &atomicClock{now: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)}
		mem := workflowtest.NewMemoryStore()
		fs := &faultStore{Store: mem}
		r := workflow.NewRuntime(fs, workflow.WithClock(clock))

		def := workflow.NewDefinition("idem", "v1").
			Initial("A").
			State("A", workflow.OnEnter("t1")).
			State("B", workflow.Terminal()).
			Event("GO").
			Event("ALT").
			Task("t1", "h1", workflow.OnSuccess("GO")).
			Transition("ab", "A", "GO", "B").
			Transition("ab2", "A", "ALT", "B").
			Build()
		m, err := workflow.Compile(def)
		if err != nil {
			rt.Fatal(err)
		}
		r.RegisterMachine(m)
		r.RegisterTask("h1", workflow.TaskHandlerFunc(func(context.Context, workflow.TaskContext) (workflow.TaskResult, error) {
			return workflow.TaskResult{Event: "GO"}, nil
		}))

		// 1. Injected CreateInstance failure must NOT poison the idempotency key.
		fs.failCreate = true
		if _, err := r.StartWorkflow(context.Background(), workflow.StartOptions{
			Workflow: "idem", Version: "v1", InstanceID: "wf-1", IdempotencyKey: "k-start",
		}); err == nil {
			rt.Fatal("expected injected create failure")
		}
		inst, err := r.StartWorkflow(context.Background(), workflow.StartOptions{
			Workflow: "idem", Version: "v1", InstanceID: "wf-1", IdempotencyKey: "k-start",
		})
		if err != nil {
			rt.Fatalf("retry after failed create should succeed, got %v", err)
		}

		// 2. Reusing start idempotency key for SignalWorkflow MUST return ErrIdempotentConflict.
		if _, err := r.SignalWorkflow(context.Background(), workflow.SignalOptions{
			InstanceID: inst.ID, Event: "GO", IdempotencyKey: "k-start",
		}); !errors.As(err, &workflow.ErrIdempotentConflict{}) {
			rt.Fatalf("expected ErrIdempotentConflict when reusing start key for signal, got %v", err)
		}

		// 3. Injected UpdateInstance failure during RunDueTasks must NOT strand the task in running or advance instance.
		fs.failUpdate = true
		if _, err := r.RunDueTasks(context.Background(), workflow.RunOptions{Limit: 10, Now: clock.Now()}); err == nil {
			rt.Fatal("expected injected update failure")
		}
		got, err := r.GetWorkflow(context.Background(), inst.ID)
		if err != nil {
			rt.Fatal(err)
		}
		if got.State != "A" || got.Revision != 0 {
			rt.Fatalf("instance mutated despite UpdateInstance failure: %+v", got)
		}

		// 4. Injected UpdateInstance failure on SignalWorkflow must NOT poison signal idempotency key.
		fs.failUpdate = true
		if _, err := r.SignalWorkflow(context.Background(), workflow.SignalOptions{
			InstanceID: inst.ID, Event: "GO", IdempotencyKey: "k-sig",
		}); err == nil {
			rt.Fatal("expected injected signal update failure")
		}
		// Reusing k-sig for a DIFFERENT event still fails or succeeds? Since previous failed, k-sig is unbound, so retrying GO succeeds.
		got, err = r.SignalWorkflow(context.Background(), workflow.SignalOptions{
			InstanceID: inst.ID, Event: "GO", IdempotencyKey: "k-sig",
		})
		if err != nil || got.State != "B" {
			rt.Fatalf("retry signal after failed update should succeed and reach B, got %+v err=%v", got, err)
		}
		// Reusing k-sig for ALT MUST fail with ErrIdempotentConflict.
		if _, err := r.SignalWorkflow(context.Background(), workflow.SignalOptions{
			InstanceID: inst.ID, Event: "ALT", IdempotencyKey: "k-sig",
		}); !errors.As(err, &workflow.ErrIdempotentConflict{}) {
			rt.Fatalf("expected ErrIdempotentConflict for different event on same key, got %v", err)
		}
	})
}
