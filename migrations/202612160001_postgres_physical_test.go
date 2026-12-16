package migrations

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPostgresPhysicalMigration 验证 jobs 新增物理备份配置列、job_pg_manifests 清单表，以及回滚行为
func TestPostgresPhysicalMigration(t *testing.T) {
	db := openTempDB(t)
	require.NoError(t, RunMigrations(db))

	// jobs 表新增 backup_mode（默认 logical）与 full_interval_days（默认 7）
	cols := columnsOf(t, db, "jobs")
	assert.Contains(t, cols, "backup_mode")
	assert.Contains(t, cols, "full_interval_days")

	// 老任务插入时不写这两列，应默认落成 logical 与 7
	require.NoError(t, db.Exec(`INSERT INTO jobs (name, source_type, repo_id, schedule_kind, retention_preset)
		VALUES ('老 PG 任务', 'postgres', 1, 'daily', '30d')`).Error)
	var row struct {
		BackupMode       string `gorm:"column:backup_mode"`
		FullIntervalDays int    `gorm:"column:full_interval_days"`
	}
	require.NoError(t, db.Raw(`SELECT backup_mode, full_interval_days FROM jobs WHERE name = '老 PG 任务'`).Scan(&row).Error)
	assert.Equal(t, "logical", row.BackupMode)
	assert.Equal(t, 7, row.FullIntervalDays)

	// job_pg_manifests 表与列齐全
	assert.True(t, db.Migrator().HasTable("job_pg_manifests"))
	mCols := columnsOf(t, db, "job_pg_manifests")
	for _, c := range []string{
		"id", "job_id", "snapshot_id", "chain_id", "seq",
		"system_id", "pg_major", "manifest_enc", "committed",
		"createtime", "updatetime",
	} {
		assert.Contains(t, mCols, c)
	}

	// (job_id, snapshot_id) 唯一索引防止同一任务重复写入同一快照清单
	var idxSQL string
	require.NoError(t, db.Raw(`SELECT sql FROM sqlite_master WHERE type = 'index' AND name = 'uk_job_pg_manifests_job_snapshot'`).Scan(&idxSQL).Error)
	assert.Contains(t, idxSQL, "UNIQUE")

	require.NoError(t, db.Exec(`INSERT INTO job_pg_manifests (job_id, snapshot_id, chain_id, seq, system_id, pg_major, manifest_enc, committed)
		VALUES (1, 'snap-1', 'chain-1', 1, 'sys-1', 18, 'cipher', 0)`).Error)
	assert.Error(t, db.Exec(`INSERT INTO job_pg_manifests (job_id, snapshot_id, chain_id, seq, system_id, pg_major, manifest_enc, committed)
		VALUES (1, 'snap-1', 'chain-1', 1, 'sys-1', 18, 'cipher2', 0)`).Error, "同一 (job_id, snapshot_id) 不能重复")

	// 可回滚：清单表删除，jobs 的两列移除
	require.NoError(t, rollbackOnly(t, db, T202612160001()))
	assert.False(t, db.Migrator().HasTable("job_pg_manifests"))
	assert.NotContains(t, columnsOf(t, db, "jobs"), "backup_mode")
	assert.NotContains(t, columnsOf(t, db, "jobs"), "full_interval_days")
}
