// Package job_repo 备份任务的数据访问
package job_repo

import (
	"context"
	"fmt"

	"github.com/cago-frame/cago/database/db"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/opskat/opsnap/internal/model/entity/job_entity"
)

// JobRepo 备份任务仓储
//
//go:generate mockgen -source job.go -destination mock_job_repo/job.go -package mock_job_repo
type JobRepo interface {
	// Find 按 ID 查找，不存在返回 nil
	Find(ctx context.Context, id int64) (*job_entity.Job, error)
	// List 列出全部任务，按 ID 升序
	List(ctx context.Context) ([]*job_entity.Job, error)
	Create(ctx context.Context, j *job_entity.Job) error
	// Update 整体保存配置，不改 paused
	Update(ctx context.Context, j *job_entity.Job) error
	// SetPaused 只改暂停标记
	SetPaused(ctx context.Context, id int64, paused bool, updatetime int64) error
	// ListForgetPending 列出还欠着一次旧快照清理的任务（forget_pending_at > 0），按 ID 升序
	ListForgetPending(ctx context.Context) ([]*job_entity.Job, error)
	// SetForgetPending 只改待清理锚点与原因，不碰其他配置与 updatetime；at 为 0 表示清除
	SetForgetPending(ctx context.Context, id int64, at int64, reason string) error
	// MarkForgetPending 延后清理时打锚点：已经有锚点就不动（保留首次延后的时间），没有才写入 at。
	// 「有没有锚点」由数据库判断，不用调用方内存里的值——补做可能刚把标记清掉。
	MarkForgetPending(ctx context.Context, id int64, at int64) error
	// Delete 删除任务及其本地 PostgreSQL 备份清单，不触及存储位置里的快照
	Delete(ctx context.Context, id int64) error
	// StagePGManifest 暂存一份未提交的 PostgreSQL 物理备份清单（按 job_id + snapshot_id 覆盖）
	StagePGManifest(ctx context.Context, m *job_entity.JobPGManifest) error
	// CommitPGManifest 提交指定快照的暂存清单，并在同一事务中清理该任务的其他旧清单
	CommitPGManifest(ctx context.Context, jobID int64, snapshotID string, updatetime int64) error
	// DeletePGManifest 删除指定快照的清单（用于回滚暂存清单，不影响已提交清单）
	DeletePGManifest(ctx context.Context, jobID int64, snapshotID string) error
	// LatestCommittedPGManifest 读取任务当前链最新一份已提交清单，不存在返回 nil
	LatestCommittedPGManifest(ctx context.Context, jobID int64) (*job_entity.JobPGManifest, error)
	// DeletePGManifestsByJob 删除指定任务的全部清单
	DeletePGManifestsByJob(ctx context.Context, jobID int64) error
	// CountByServer 每台服务器被多少个任务使用；经 SSH 的数据库和文件任务才计入
	CountByServer(ctx context.Context) (map[int64]int, error)
	// CountByRepo 每个存储位置被多少个任务使用
	CountByRepo(ctx context.Context) (map[int64]int, error)
}

var defaultJob JobRepo

// Job 取得已注册的仓储
func Job() JobRepo { return defaultJob }

// RegisterJob 注册仓储实现
func RegisterJob(i JobRepo) { defaultJob = i }

type jobRepo struct{}

// NewJob 创建基于 GORM 的实现
func NewJob() JobRepo { return &jobRepo{} }

func (r *jobRepo) Find(ctx context.Context, id int64) (*job_entity.Job, error) {
	ret := &job_entity.Job{}
	if err := db.Ctx(ctx).Where("id = ?", id).First(ret).Error; err != nil {
		if db.RecordNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return ret, nil
}

func (r *jobRepo) List(ctx context.Context) ([]*job_entity.Job, error) {
	var list []*job_entity.Job
	if err := db.Ctx(ctx).Order("id ASC").Find(&list).Error; err != nil {
		return nil, err
	}
	return list, nil
}

func (r *jobRepo) Create(ctx context.Context, j *job_entity.Job) error {
	return db.Ctx(ctx).Create(j).Error
}

// Update 整体保存配置。待清理是运行状态，不归编辑管：一并跳过，避免「改个名字就把待清理弄丢」
func (r *jobRepo) Update(ctx context.Context, j *job_entity.Job) error {
	return db.Ctx(ctx).Select("*").
		Omit("id", "createtime", "paused", "forget_pending_at", "forget_pending_error").
		Where("id = ?", j.ID).Updates(j).Error
}

func (r *jobRepo) SetPaused(ctx context.Context, id int64, paused bool, updatetime int64) error {
	return db.Ctx(ctx).Model(&job_entity.Job{}).Where("id = ?", id).
		Updates(map[string]any{"paused": paused, "updatetime": updatetime}).Error
}

func (r *jobRepo) ListForgetPending(ctx context.Context) ([]*job_entity.Job, error) {
	var list []*job_entity.Job
	if err := db.Ctx(ctx).Where("forget_pending_at > 0").Order("id ASC").Find(&list).Error; err != nil {
		return nil, err
	}
	return list, nil
}

func (r *jobRepo) SetForgetPending(ctx context.Context, id int64, at int64, reason string) error {
	return db.Ctx(ctx).Model(&job_entity.Job{}).Where("id = ?", id).
		Updates(map[string]any{"forget_pending_at": at, "forget_pending_error": reason}).Error
}

func (r *jobRepo) MarkForgetPending(ctx context.Context, id int64, at int64) error {
	// 条件更新：只有还没有锚点时才写，避免读改写之间的竞争覆盖首次延后的时间
	return db.Ctx(ctx).Model(&job_entity.Job{}).
		Where("id = ? AND forget_pending_at = 0", id).
		Updates(map[string]any{"forget_pending_at": at, "forget_pending_error": ""}).Error
}

func (r *jobRepo) Delete(ctx context.Context, id int64) error {
	return db.Ctx(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("job_id = ?", id).Delete(&job_entity.JobPGManifest{}).Error; err != nil {
			return err
		}
		return tx.Where("id = ?", id).Delete(&job_entity.Job{}).Error
	})
}

func (r *jobRepo) StagePGManifest(ctx context.Context, m *job_entity.JobPGManifest) error {
	cp := *m
	cp.Committed = false
	err := db.Ctx(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "job_id"}, {Name: "snapshot_id"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"chain_id", "seq", "system_id", "pg_major", "manifest_enc", "committed", "updatetime",
		}),
	}).Create(&cp).Error
	if err != nil {
		return err
	}
	m.ID = cp.ID
	m.Committed = false
	return nil
}

func (r *jobRepo) CommitPGManifest(ctx context.Context, jobID int64, snapshotID string, updatetime int64) error {
	return db.Ctx(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Model(&job_entity.JobPGManifest{}).
			Where("job_id = ? AND snapshot_id = ?", jobID, snapshotID).
			Updates(map[string]any{"committed": true, "updatetime": updatetime})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return fmt.Errorf("未找到待提交的备份清单（job_id=%d, snapshot_id=%s）", jobID, snapshotID)
		}
		return tx.Where("job_id = ? AND snapshot_id <> ?", jobID, snapshotID).
			Delete(&job_entity.JobPGManifest{}).Error
	})
}

func (r *jobRepo) DeletePGManifest(ctx context.Context, jobID int64, snapshotID string) error {
	return db.Ctx(ctx).Where("job_id = ? AND snapshot_id = ?", jobID, snapshotID).
		Delete(&job_entity.JobPGManifest{}).Error
}

func (r *jobRepo) LatestCommittedPGManifest(ctx context.Context, jobID int64) (*job_entity.JobPGManifest, error) {
	ret := &job_entity.JobPGManifest{}
	err := db.Ctx(ctx).Where("job_id = ? AND committed = ?", jobID, true).
		Order("id DESC").First(ret).Error
	if err != nil {
		if db.RecordNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return ret, nil
}

func (r *jobRepo) DeletePGManifestsByJob(ctx context.Context, jobID int64) error {
	return db.Ctx(ctx).Where("job_id = ?", jobID).Delete(&job_entity.JobPGManifest{}).Error
}

func (r *jobRepo) CountByServer(ctx context.Context) (map[int64]int, error) {
	return r.countBy(ctx, "server_id")
}

func (r *jobRepo) CountByRepo(ctx context.Context) (map[int64]int, error) {
	return r.countBy(ctx, "repo_id")
}

// countBy column 只能是内部传入的固定列名
func (r *jobRepo) countBy(ctx context.Context, column string) (map[int64]int, error) {
	var rows []struct {
		ID    int64
		Count int
	}
	err := db.Ctx(ctx).Model(&job_entity.Job{}).
		Select(column + " AS id, COUNT(*) AS count").Where(column + " > 0").Group(column).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	out := make(map[int64]int, len(rows))
	for _, row := range rows {
		out[row.ID] = row.Count
	}
	return out, nil
}
