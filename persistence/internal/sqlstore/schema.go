package sqlstore

import "fmt"

// Schema 生成对应数据库方言的建表 SQL。
func Schema(dialect Dialect) string {
	if dialect == Postgres {
		return postgresSchema
	}
	return mysqlSchema
}

var (
	mysqlSchema = buildSchema("VARCHAR(128)", "VARCHAR(64)", "VARCHAR(32)", "VARCHAR(256)", "VARCHAR(512)", "JSON", "DATETIME(3)", " ENGINE=InnoDB DEFAULT CHARSET=utf8mb4", true)
	postgresSchema = buildSchema("TEXT", "TEXT", "TEXT", "TEXT", "TEXT", "JSONB", "TIMESTAMPTZ", "", false)
)

func buildSchema(idType, verType, statusType, keyType, msgType, jsonType, timeType, suffix string, inlineIdx bool) string {
	idx := func(name, table, cols string) string {
		if inlineIdx {
			return ""
		}
		return fmt.Sprintf("CREATE INDEX IF NOT EXISTS %s ON %s (%s);\n", name, table, cols)
	}
	inline := func(defs string) string {
		if !inlineIdx {
			return ""
		}
		return defs
	}
	return fmt.Sprintf(`CREATE TABLE IF NOT EXISTS workflow_instance (
    id %s NOT NULL PRIMARY KEY,
    workflow %s NOT NULL,
    version %s NOT NULL,
    state %s NOT NULL,
    status %s NOT NULL,
    revision BIGINT NOT NULL,
    data %s,
    started_at %s NOT NULL,
    updated_at %s NOT NULL,
    finished_at %s%s
)%s;
%s%s
CREATE TABLE IF NOT EXISTS workflow_task (
    id %s NOT NULL PRIMARY KEY,
    instance_id %s NOT NULL,
    task %s NOT NULL,
    handler %s NOT NULL,
    status %s NOT NULL,
    attempt INT NOT NULL,
    max_attempts INT NOT NULL,
    next_run_at %s NOT NULL,
    timeout_at %s,
    last_error TEXT,
    input %s,
    output %s,
    created_at %s NOT NULL,
    updated_at %s NOT NULL%s
)%s;
%s%s
CREATE TABLE IF NOT EXISTS workflow_history (
    id %s NOT NULL PRIMARY KEY,
    instance_id %s NOT NULL,
    type %s NOT NULL,
    message %s NOT NULL,
    state %s NOT NULL,
    task_id %s,
    task %s,
    event %s,
    payload %s,
    created_at %s NOT NULL%s
)%s;
%s
CREATE TABLE IF NOT EXISTS workflow_idempotency (
    scope %s NOT NULL,
    idem_key %s NOT NULL,
    result_id %s NOT NULL,
    created_at %s NOT NULL,
    PRIMARY KEY (scope, idem_key)
)%s;

CREATE TABLE IF NOT EXISTS workflow_outbox (
    id %s NOT NULL PRIMARY KEY,
    topic %s NOT NULL,
    msg_key %s NOT NULL,
    payload %s NOT NULL,
    status %s NOT NULL,
    attempt INT NOT NULL,
    next_run_at %s NOT NULL,
    created_at %s NOT NULL,
    updated_at %s NOT NULL%s
)%s;
%s`,
		idType, idType, verType, idType, statusType, jsonType, timeType, timeType, timeType,
		inline(",\n    KEY idx_workflow_instance_workflow_state (workflow, state),\n    KEY idx_workflow_instance_status (status)"), suffix,
		idx("idx_workflow_instance_workflow_state", "workflow_instance", "workflow, state"),
		idx("idx_workflow_instance_status", "workflow_instance", "status"),
		idType, idType, idType, idType, statusType, timeType, timeType, jsonType, jsonType, timeType, timeType,
		inline(",\n    KEY idx_workflow_task_due (status, next_run_at),\n    KEY idx_workflow_task_instance (instance_id)"), suffix,
		idx("idx_workflow_task_due", "workflow_task", "status, next_run_at"),
		idx("idx_workflow_task_instance", "workflow_task", "instance_id"),
		idType, idType, verType, msgType, idType, idType, idType, idType, jsonType, timeType,
		inline(",\n    KEY idx_workflow_history_instance (instance_id, created_at)"), suffix,
		idx("idx_workflow_history_instance", "workflow_history", "instance_id, created_at"),
		idType, keyType, idType, timeType, suffix,
		idType, idType, keyType, jsonType, statusType, timeType, timeType, timeType,
		inline(",\n    KEY idx_workflow_outbox_due (status, next_run_at)"), suffix,
		idx("idx_workflow_outbox_due", "workflow_outbox", "status, next_run_at"),
	)
}
