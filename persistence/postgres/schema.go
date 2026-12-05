package postgres

import "github.com/flandersrin/workflow-go/persistence/internal/sqlstore"

// Schema 是 PostgreSQL 默认表结构，覆盖实例、任务、历史、幂等和 Outbox。
var Schema = sqlstore.Schema(sqlstore.Postgres)
