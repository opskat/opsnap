package migrations

import (
	"github.com/go-gormigrate/gormigrate/v2"
	"gorm.io/gorm"
)

// T202612160001 为 PostgreSQL 任务增加可选的物理增量备份配置与本地备份清单存储表：
//   - jobs.backup_mode：备份方式（logical | physical），老任务默认 logical
//   - jobs.full_interval_days：全量间隔天数（0–365），老任务默认 7（0 表示仅首次全量）
//   - job_pg_manifests：保存每个任务当前链最新一份加密压缩的 backup_manifest，
//     按 (job_id, snapshot_id) 暂存并在运行全部可回滚步骤完成后提交
func T202612160001() *gormigrate.Migration {
	return &gormigrate.Migration{
		ID: "202612160001",
		Migrate: func(tx *gorm.DB) error {
			stmts := []string{
				`ALTER TABLE jobs ADD COLUMN backup_mode TEXT NOT NULL DEFAULT 'logical'`,
				`ALTER TABLE jobs ADD COLUMN full_interval_days INTEGER NOT NULL DEFAULT 7`,
				`CREATE TABLE IF NOT EXISTS job_pg_manifests (
					id           INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
					job_id       INTEGER NOT NULL,
					snapshot_id  TEXT    NOT NULL,
					chain_id     TEXT    NOT NULL DEFAULT '',
					seq          INTEGER NOT NULL DEFAULT 0,
					system_id    TEXT    NOT NULL DEFAULT '',
					pg_major     INTEGER NOT NULL DEFAULT 0,
					manifest_enc TEXT    NOT NULL DEFAULT '',
					committed    INTEGER NOT NULL DEFAULT 0,
					createtime   INTEGER NOT NULL DEFAULT 0,
					updatetime   INTEGER NOT NULL DEFAULT 0
				)`,
				`CREATE UNIQUE INDEX IF NOT EXISTS uk_job_pg_manifests_job_snapshot ON job_pg_manifests (job_id, snapshot_id)`,
				`CREATE INDEX IF NOT EXISTS idx_job_pg_manifests_job_committed ON job_pg_manifests (job_id, committed, id)`,
			}
			for _, stmt := range stmts {
				if err := tx.Exec(stmt).Error; err != nil {
					return err
				}
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error {
			stmts := []string{
				`DROP TABLE IF EXISTS job_pg_manifests`,
				`ALTER TABLE jobs DROP COLUMN full_interval_days`,
				`ALTER TABLE jobs DROP COLUMN backup_mode`,
			}
			for _, stmt := range stmts {
				if err := tx.Exec(stmt).Error; err != nil {
					return err
				}
			}
			return nil
		},
	}
}
