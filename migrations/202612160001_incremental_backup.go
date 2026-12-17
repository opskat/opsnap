package migrations

import (
	"github.com/go-gormigrate/gormigrate/v2"
	"gorm.io/gorm"
)

// T202612160001 为任务增加可选的增量备份配置与通用的引擎状态表：
//   - jobs.backup_mode：备份方式（logical | incremental），老任务默认 logical
//   - jobs.full_interval_days：全量间隔天数（0–365），老任务默认 7（0 表示仅首次全量）
//   - job_backup_states：每个任务一行，保存增量引擎上一次成功备份后需要记住的不透明状态
//     （PostgreSQL 为加密压缩的 backup_manifest，其他引擎由其自定义），主密钥轮换时重加密
func T202612160001() *gormigrate.Migration {
	return &gormigrate.Migration{
		ID: "202612160001",
		Migrate: func(tx *gorm.DB) error {
			stmts := []string{
				`ALTER TABLE jobs ADD COLUMN backup_mode TEXT NOT NULL DEFAULT 'logical'`,
				`ALTER TABLE jobs ADD COLUMN full_interval_days INTEGER NOT NULL DEFAULT 7`,
				`CREATE TABLE IF NOT EXISTS job_backup_states (
					id         INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
					job_id     INTEGER NOT NULL,
					engine     TEXT    NOT NULL,
					run_id     INTEGER NOT NULL,
					state_enc  TEXT    NOT NULL,
					createtime INTEGER NOT NULL DEFAULT 0,
					updatetime INTEGER NOT NULL DEFAULT 0
				)`,
				`CREATE UNIQUE INDEX IF NOT EXISTS uk_job_backup_state_job ON job_backup_states (job_id)`,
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
				`DROP TABLE IF EXISTS job_backup_states`,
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
