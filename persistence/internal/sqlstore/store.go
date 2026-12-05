package sqlstore

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/flandersrin/workflow-go/workflow"
)

// Dialect 描述 SQL 占位符风格。MySQL 使用 ?，PostgreSQL 使用 $1。
type Dialect string

const (
	MySQL    Dialect = "mysql"
	Postgres Dialect = "postgres"
)

var emptyJSON = []byte("{}")

type queries struct {
	insertInstance string
	getInstance    string
	updateInstance string
	listHistory    string
	listDueTasks   string
	markRunning    string
	getTask        string
	completeTask   string
	insertIdem     string
	getIdem        string
}

func compileQueries(dialect Dialect) queries {
	q := func(s string) string { return bindPlaceholders(dialect, s) }
	return queries{
		insertInstance: q(`INSERT INTO workflow_instance (id, workflow, version, state, status, revision, data, started_at, updated_at, finished_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`),
		getInstance:    q(`SELECT id, workflow, version, state, status, revision, data, started_at, updated_at, finished_at FROM workflow_instance WHERE id = ?`),
		updateInstance: q(`UPDATE workflow_instance SET state = ?, status = ?, revision = ?, data = ?, updated_at = ?, finished_at = ? WHERE id = ? AND revision = ?`),
		listHistory:    q(`SELECT id, instance_id, type, message, state, task_id, task, event, payload, created_at FROM workflow_history WHERE instance_id = ? ORDER BY created_at, id`),
		listDueTasks:   q(`SELECT id, instance_id, task, handler, status, attempt, max_attempts, next_run_at, timeout_at, last_error, input, output, created_at, updated_at FROM workflow_task WHERE status IN ('pending','retrying') AND next_run_at <= ? ORDER BY next_run_at, id LIMIT ?`),
		markRunning:    q(`UPDATE workflow_task SET status = 'running', updated_at = ? WHERE id = ? AND attempt = ? AND status IN ('pending','retrying')`),
		getTask:        q(`SELECT id, instance_id, task, handler, status, attempt, max_attempts, next_run_at, timeout_at, last_error, input, output, created_at, updated_at FROM workflow_task WHERE id = ?`),
		completeTask:   q(`UPDATE workflow_task SET status = ?, attempt = ?, next_run_at = ?, timeout_at = ?, last_error = ?, input = ?, output = ?, updated_at = ? WHERE id = ? AND status = 'running' AND attempt = ?`),
		insertIdem:     q(`INSERT INTO workflow_idempotency (scope, idem_key, result_id, created_at) VALUES (?, ?, ?, ?)`),
		getIdem:        q(`SELECT result_id FROM workflow_idempotency WHERE scope = ? AND idem_key = ?`),
	}
}

// Store 是基于 database/sql 的默认持久化实现，供 MySQL 和 PostgreSQL 包复用。
type Store struct {
	db      *sql.DB
	dialect Dialect
	q       queries
}

// New 创建 SQL Store。
func New(db *sql.DB, dialect Dialect) *Store {
	return &Store{db: db, dialect: dialect, q: compileQueries(dialect)}
}

// InitSchema 执行传入的建表 SQL。生产环境也可以把 SQL 交给迁移工具管理。
func (s *Store) InitSchema(ctx context.Context, schema string) error {
	for _, statement := range strings.Split(schema, ";") {
		if statement = strings.TrimSpace(statement); statement != "" {
			if _, err := s.db.ExecContext(ctx, statement); err != nil {
				return fmt.Errorf("init schema: %w", err)
			}
		}
	}
	return nil
}

func (s *Store) CreateInstance(ctx context.Context, req workflow.CreateInstanceRequest) error {
	return s.withTx(ctx, func(tx *sql.Tx) error {
		if req.Idempotency != nil {
			ok, err := s.recordIdemTx(ctx, tx, req.Idempotency.Scope, req.Idempotency.Key, req.Idempotency.ResultID)
			if err != nil {
				return err
			}
			if !ok {
				return workflow.ErrIdempotentConflict{Key: req.Idempotency.Key}
			}
		}
		data, err := marshal(req.Instance.Data)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, s.q.insertInstance,
			req.Instance.ID, req.Instance.Workflow, req.Instance.Version, req.Instance.State, req.Instance.Status,
			req.Instance.Revision, data, req.Instance.StartedAt, req.Instance.UpdatedAt, sqlNullTime(req.Instance.FinishedAt))
		if err != nil {
			return fmt.Errorf("insert workflow instance: %w", err)
		}
		return s.appendAll(ctx, tx, req.History, req.Tasks, req.Outbox)
	})
}

func (s *Store) GetInstance(ctx context.Context, id string) (*workflow.WorkflowInstance, error) {
	return scanInstance(s.db.QueryRowContext(ctx, s.q.getInstance, id), id)
}

func (s *Store) UpdateInstance(ctx context.Context, req workflow.UpdateInstanceRequest) error {
	return s.withTx(ctx, func(tx *sql.Tx) error {
		if req.Idempotency != nil {
			ok, err := s.recordIdemTx(ctx, tx, req.Idempotency.Scope, req.Idempotency.Key, req.Idempotency.ResultID)
			if err != nil {
				return err
			}
			if !ok {
				return workflow.ErrIdempotentConflict{Key: req.Idempotency.Key}
			}
		}
		data, err := marshal(req.Instance.Data)
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, s.q.updateInstance,
			req.Instance.State, req.Instance.Status, req.Instance.Revision, data, req.Instance.UpdatedAt,
			sqlNullTime(req.Instance.FinishedAt), req.Instance.ID, req.ExpectedRevision)
		if err != nil {
			return fmt.Errorf("update workflow instance: %w", err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if affected != 1 {
			return workflow.ErrConcurrentUpdate{InstanceID: req.Instance.ID}
		}
		if req.CompletedTask != nil {
			if err := s.completeTaskTx(ctx, tx, *req.CompletedTask); err != nil {
				return err
			}
		}
		return s.appendAll(ctx, tx, req.History, req.Tasks, req.Outbox)
	})
}

func (s *Store) ListHistory(ctx context.Context, instanceID string) ([]workflow.ExecutionHistory, error) {
	rows, err := s.db.QueryContext(ctx, s.q.listHistory, instanceID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []workflow.ExecutionHistory
	for rows.Next() {
		item, err := scanHistory(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *Store) ListDueTasks(ctx context.Context, limit int, now time.Time) ([]workflow.TaskExecution, error) {
	rows, err := s.db.QueryContext(ctx, s.q.listDueTasks, now, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []workflow.TaskExecution
	for rows.Next() {
		task, err := scanTask(rows, "")
		if err != nil {
			return nil, err
		}
		out = append(out, *task)
	}
	return out, rows.Err()
}

func (s *Store) MarkTaskRunning(ctx context.Context, id string, attempt int) (*workflow.TaskExecution, error) {
	res, err := s.db.ExecContext(ctx, s.q.markRunning, time.Now().UTC(), id, attempt)
	if err != nil {
		return nil, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if affected != 1 {
		return nil, workflow.ErrConcurrentUpdate{InstanceID: id}
	}
	return scanTask(s.db.QueryRowContext(ctx, s.q.getTask, id), id)
}

func (s *Store) CompleteTask(ctx context.Context, req workflow.CompleteTaskRequest) error {
	return s.withTx(ctx, func(tx *sql.Tx) error {
		if err := s.completeTaskTx(ctx, tx, req.Task); err != nil {
			return err
		}
		return s.appendAll(ctx, tx, req.History, req.Tasks, req.Outbox)
	})
}

func (s *Store) completeTaskTx(ctx context.Context, tx *sql.Tx, task workflow.TaskExecution) error {
	input, err := marshal(task.Input)
	if err != nil {
		return err
	}
	output, err := marshal(task.Output)
	if err != nil {
		return err
	}
	expectedAttempt := task.Attempt
	if task.Status == workflow.TaskRetrying {
		expectedAttempt = task.Attempt - 1
	}
	res, err := tx.ExecContext(ctx, s.q.completeTask,
		task.Status, task.Attempt, task.NextRunAt, sqlNullTime(task.TimeoutAt), sqlNullString(task.LastError),
		input, output, task.UpdatedAt, task.ID, expectedAttempt)
	if err != nil {
		return fmt.Errorf("complete task: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected != 1 {
		return workflow.ErrConcurrentUpdate{InstanceID: task.InstanceID}
	}
	return nil
}

func (s *Store) RecordIdempotency(ctx context.Context, scope string, key string, resultID string) (bool, error) {
	_, err := s.db.ExecContext(ctx, s.q.insertIdem, scope, key, resultID, time.Now().UTC())
	if err == nil {
		return true, nil
	}
	existing, ok, getErr := s.GetIdempotency(ctx, scope, key)
	if getErr != nil {
		return false, err
	}
	return ok && existing == resultID, nil
}

func (s *Store) recordIdemTx(ctx context.Context, tx *sql.Tx, scope string, key string, resultID string) (bool, error) {
	var existing string
	err := tx.QueryRowContext(ctx, s.q.getIdem, scope, key).Scan(&existing)
	if err == nil {
		return existing == resultID, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	_, err = tx.ExecContext(ctx, s.q.insertIdem, scope, key, resultID, time.Now().UTC())
	return err == nil, err
}

func (s *Store) GetIdempotency(ctx context.Context, scope string, key string) (string, bool, error) {
	var resultID string
	err := s.db.QueryRowContext(ctx, s.q.getIdem, scope, key).Scan(&resultID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return resultID, err == nil, err
}

func (s *Store) appendAll(ctx context.Context, tx *sql.Tx, history []workflow.ExecutionHistory, tasks []workflow.TaskExecution, outbox []workflow.OutboxMessage) error {
	if err := s.insertHistory(ctx, tx, history); err != nil {
		return err
	}
	if err := s.insertTasks(ctx, tx, tasks); err != nil {
		return err
	}
	return s.insertOutbox(ctx, tx, outbox)
}

func (s *Store) insertHistory(ctx context.Context, tx *sql.Tx, items []workflow.ExecutionHistory) error {
	if len(items) == 0 {
		return nil
	}
	args := make([]any, 0, len(items)*10)
	for _, item := range items {
		payload, err := marshal(item.Payload)
		if err != nil {
			return err
		}
		args = append(args, item.ID, item.InstanceID, item.Type, item.Message, item.State,
			sqlNullString(item.TaskID), sqlNullString(item.Task), sqlNullString(item.Event), payload, item.CreatedAt)
	}
	query := s.multiInsertSQL("workflow_history", "id, instance_id, type, message, state, task_id, task, event, payload, created_at", 10, len(items))
	if _, err := tx.ExecContext(ctx, query, args...); err != nil {
		return fmt.Errorf("insert history: %w", err)
	}
	return nil
}

func (s *Store) insertTasks(ctx context.Context, tx *sql.Tx, tasks []workflow.TaskExecution) error {
	if len(tasks) == 0 {
		return nil
	}
	args := make([]any, 0, len(tasks)*14)
	for _, task := range tasks {
		input, err := marshal(task.Input)
		if err != nil {
			return err
		}
		output, err := marshal(task.Output)
		if err != nil {
			return err
		}
		args = append(args, task.ID, task.InstanceID, task.Task, task.Handler, task.Status, task.Attempt, task.MaxAttempts,
			task.NextRunAt, sqlNullTime(task.TimeoutAt), sqlNullString(task.LastError), input, output, task.CreatedAt, task.UpdatedAt)
	}
	query := s.multiInsertSQL("workflow_task", "id, instance_id, task, handler, status, attempt, max_attempts, next_run_at, timeout_at, last_error, input, output, created_at, updated_at", 14, len(tasks))
	if _, err := tx.ExecContext(ctx, query, args...); err != nil {
		return fmt.Errorf("insert task: %w", err)
	}
	return nil
}

func (s *Store) insertOutbox(ctx context.Context, tx *sql.Tx, outbox []workflow.OutboxMessage) error {
	if len(outbox) == 0 {
		return nil
	}
	now := time.Now().UTC()
	args := make([]any, 0, len(outbox)*9)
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
		payload, err := marshal(msg.Payload)
		if err != nil {
			return err
		}
		args = append(args, msg.ID, msg.Topic, msg.Key, payload, msg.Status, msg.Attempt, msg.NextRunAt, msg.CreatedAt, msg.UpdatedAt)
	}
	query := s.multiInsertSQL("workflow_outbox", "id, topic, msg_key, payload, status, attempt, next_run_at, created_at, updated_at", 9, len(outbox))
	if _, err := tx.ExecContext(ctx, query, args...); err != nil {
		return fmt.Errorf("insert outbox: %w", err)
	}
	return nil
}

func (s *Store) multiInsertSQL(table, cols string, numCols, rows int) string {
	var b strings.Builder
	b.WriteString("INSERT INTO ")
	b.WriteString(table)
	b.WriteString(" (")
	b.WriteString(cols)
	b.WriteString(") VALUES ")
	param := 1
	for r := 0; r < rows; r++ {
		if r > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('(')
		for c := 0; c < numCols; c++ {
			if c > 0 {
				b.WriteByte(',')
			}
			if s.dialect == Postgres {
				b.WriteByte('$')
				b.WriteString(strconv.Itoa(param))
				param++
			} else {
				b.WriteByte('?')
			}
		}
		b.WriteByte(')')
	}
	return b.String()
}

func (s *Store) withTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func bindPlaceholders(dialect Dialect, query string) string {
	if dialect != Postgres {
		return query
	}
	var b strings.Builder
	b.Grow(len(query) + 16)
	n := 1
	for i := 0; i < len(query); i++ {
		if query[i] == '?' {
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(n))
			n++
			continue
		}
		b.WriteByte(query[i])
	}
	return b.String()
}

type scanner interface {
	Scan(dest ...any) error
}

func scanInstance(row scanner, requestedID string) (*workflow.WorkflowInstance, error) {
	var item workflow.WorkflowInstance
	var data []byte
	var finished sql.Null[time.Time]
	err := row.Scan(&item.ID, &item.Workflow, &item.Version, &item.State, &item.Status, &item.Revision, &data, &item.StartedAt, &item.UpdatedAt, &finished)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, workflow.ErrNotFound{Resource: "workflow_instance", ID: requestedID}
	}
	if err != nil {
		return nil, err
	}
	item.FinishedAt = finished.V
	return &item, unmarshal(data, &item.Data)
}

func scanTask(row scanner, requestedID string) (*workflow.TaskExecution, error) {
	var item workflow.TaskExecution
	var input, output []byte
	var timeout sql.Null[time.Time]
	var lastError sql.Null[string]
	err := row.Scan(&item.ID, &item.InstanceID, &item.Task, &item.Handler, &item.Status, &item.Attempt, &item.MaxAttempts,
		&item.NextRunAt, &timeout, &lastError, &input, &output, &item.CreatedAt, &item.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, workflow.ErrNotFound{Resource: "task_execution", ID: requestedID}
	}
	if err != nil {
		return nil, err
	}
	item.TimeoutAt = timeout.V
	item.LastError = lastError.V
	if err := unmarshal(input, &item.Input); err != nil {
		return nil, err
	}
	return &item, unmarshal(output, &item.Output)
}

func scanHistory(row scanner) (workflow.ExecutionHistory, error) {
	var item workflow.ExecutionHistory
	var payload []byte
	var taskID, task, event sql.Null[string]
	err := row.Scan(&item.ID, &item.InstanceID, &item.Type, &item.Message, &item.State, &taskID, &task, &event, &payload, &item.CreatedAt)
	if err != nil {
		return workflow.ExecutionHistory{}, err
	}
	item.TaskID = taskID.V
	item.Task = task.V
	item.Event = event.V
	return item, unmarshal(payload, &item.Payload)
}

func marshal(value map[string]any) ([]byte, error) {
	if len(value) == 0 {
		return emptyJSON, nil
	}
	return json.Marshal(value)
}

func unmarshal(raw []byte, target *map[string]any) error {
	if len(raw) == 0 || bytes.Equal(raw, emptyJSON) {
		*target = nil
		return nil
	}
	return json.Unmarshal(raw, target)
}

func sqlNullString(v string) sql.Null[string] {
	return sql.Null[string]{V: v, Valid: v != ""}
}

func sqlNullTime(v time.Time) sql.Null[time.Time] {
	return sql.Null[time.Time]{V: v, Valid: !v.IsZero()}
}
