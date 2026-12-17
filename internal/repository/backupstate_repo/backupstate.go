// Package backupstate_repo 增量引擎状态的数据访问：每个任务只保留一行
package backupstate_repo

import (
	"context"

	"github.com/cago-frame/cago/database/db"
	"gorm.io/gorm/clause"

	"github.com/opskat/opsnap/internal/model/entity/job_entity"
)

// BackupStateRepo 增量引擎状态仓储
//
//go:generate mockgen -source backupstate.go -destination mock_backupstate_repo/backupstate.go -package mock_backupstate_repo
type BackupStateRepo interface {
	// Save 写入（upsert）任务的引擎状态，覆盖之前的任何状态
	Save(ctx context.Context, s *job_entity.JobBackupState) error
	// Latest 返回任务最近一次保存的状态；没有时返回 (nil, nil)
	Latest(ctx context.Context, jobID int64) (*job_entity.JobBackupState, error)
	// DeleteByJob 删除任务的全部状态
	DeleteByJob(ctx context.Context, jobID int64) error
	// ReencryptAll 用 fn 把每个状态的密文重新加密（主密钥轮换）
	ReencryptAll(ctx context.Context, fn func(string) (string, error)) error
}

var defaultBackupState BackupStateRepo

// BackupState 取得已注册的仓储
func BackupState() BackupStateRepo { return defaultBackupState }

// RegisterBackupState 注册仓储实现
func RegisterBackupState(i BackupStateRepo) { defaultBackupState = i }

type backupStateRepo struct{}

// NewBackupState 创建基于 GORM 的实现
func NewBackupState() BackupStateRepo { return &backupStateRepo{} }

func (r *backupStateRepo) Save(ctx context.Context, s *job_entity.JobBackupState) error {
	cp := *s
	return db.Ctx(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "job_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"engine", "run_id", "state_enc", "updatetime"}),
	}).Create(&cp).Error
}

func (r *backupStateRepo) Latest(ctx context.Context, jobID int64) (*job_entity.JobBackupState, error) {
	ret := &job_entity.JobBackupState{}
	err := db.Ctx(ctx).Where("job_id = ?", jobID).Order("id DESC").First(ret).Error
	if err != nil {
		if db.RecordNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return ret, nil
}

func (r *backupStateRepo) DeleteByJob(ctx context.Context, jobID int64) error {
	return db.Ctx(ctx).Where("job_id = ?", jobID).Delete(&job_entity.JobBackupState{}).Error
}

func (r *backupStateRepo) ReencryptAll(ctx context.Context, fn func(string) (string, error)) error {
	var all []*job_entity.JobBackupState
	if err := db.Ctx(ctx).Find(&all).Error; err != nil {
		return err
	}
	for _, s := range all {
		if s.StateEnc == "" {
			continue
		}
		v, err := fn(s.StateEnc)
		if err != nil {
			return err
		}
		if err := db.Ctx(ctx).Model(s).Select("state_enc").Updates(&job_entity.JobBackupState{StateEnc: v}).Error; err != nil {
			return err
		}
	}
	return nil
}
