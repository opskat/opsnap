package run_svc

import (
	"context"
	"strings"
	"time"

	"github.com/cago-frame/cago/pkg/logger"

	"github.com/opskat/opsnap/internal/model/entity/job_entity"
	"github.com/opskat/opsnap/internal/model/entity/setting_entity"
	"github.com/opskat/opsnap/internal/pkg/cmdbuild"
	"github.com/opskat/opsnap/internal/pkg/redact"
	"github.com/opskat/opsnap/internal/pkg/repolock"
	"github.com/opskat/opsnap/internal/pkg/resticrepo"
	"github.com/opskat/opsnap/internal/repository/job_repo"
	"github.com/opskat/opsnap/internal/service/repo_svc"
	"github.com/opskat/opsnap/internal/service/setting_svc"
)

// cleanupRepo 补做一个存储位置上的全部待清理任务；拿不到独占锁就整组跳过，等下一轮
func (s *runSvc) cleanupRepo(ctx context.Context, repoID int64, jobs []*job_entity.Job) {
	release, ok := repolock.TryAcquire(repoID, repolock.Exclusive)
	if !ok {
		return
	}
	defer release()
	repo, releaseEnv, err := repo_svc.Env(ctx, repoID)
	if err != nil {
		// 位置没了或密钥坏了：不是这些任务的错，标记留着，等位置恢复
		for _, j := range jobs {
			s.forgetPendingFailed(ctx, j, err.Error())
		}
		return
	}
	defer releaseEnv()
	st, err := setting_svc.Get(ctx)
	if err != nil {
		st = setting_entity.Default()
	}
	loc := st.Location()
	for _, j := range jobs {
		s.cleanupJob(ctx, repo, j, loc)
	}
}

// cleanupJob 先删除失败运行留下的快照（回滚时撞锁没删成的），再用任务当前的保留规则与链保护补做清理，
// 两步都只针对带该任务标签的快照。
func (s *runSvc) cleanupJob(ctx context.Context, repo cmdbuild.Repo, j *job_entity.Job, loc *time.Location) {
	policy := j.Retention()
	if err := policy.Validate(); err != nil {
		s.forgetPendingFailed(ctx, j, err.Error())
		return
	}
	snaps, locked, _, err := listJobSnapshots(ctx, s.d.Runner.Run, repo, j.ID)
	switch {
	case err != nil:
		s.forgetPendingFailed(ctx, j, redact.New(repo.Password).String(err.Error()))
		return
	case locked:
		return
	}
	part, err := partitionJobSnapshots(ctx, snaps, 0)
	if err != nil {
		s.forgetPendingFailed(ctx, j, redact.New(repo.Password).String(err.Error()))
		return
	}
	if len(part.failedIDs) > 0 {
		discarded, floked, ferr := s.deleteFailedSnapshots(ctx, repo, part.failedIDs)
		switch {
		case ferr != nil:
			s.forgetPendingFailed(ctx, j, redact.New(repo.Password).String(ferr.Error()))
			return
		case floked:
			return
		}
		if discarded > 0 {
			logger.Ctx(ctx).Sugar().Infof("补做清理：任务「%s」（#%d）删除了 %d 个失败运行留下的快照", j.Name, j.ID, discarded)
		}
	}

	res, err := evaluateAndForget(ctx, s.d.Runner.Run, repo, policy, part.valid, loc, false)
	switch {
	case err != nil:
		// 失败原因要写进任务的标记里，先把凭据遮盖掉
		s.forgetPendingFailed(ctx, j, redact.New(repo.Password).String(err.Error()))
		return
	case res.locked:
		// 这一轮又被别的进程抢先了：什么都不改，等下一轮
		return
	}

	if len(res.warnings) > 0 || len(res.undecidable) > 0 {
		reason := strings.Join(res.warnings, "；")
		if reason == "" {
			reason = "存在物理链元数据不可判定的快照，已跳过对应删除"
		}
		if res.removed > 0 {
			logger.Ctx(ctx).Sugar().Infof("补做清理旧快照：任务「%s」（#%d）删除了 %d 个可确认过期的快照", j.Name, j.ID, res.removed)
		}
		s.forgetPendingFailed(ctx, j, redact.New(repo.Password).String(reason))
		return
	}

	if part.hasRunning {
		// 有快照所属的运行还没记下结果：现在不知道它该不该留，标记留着，下一轮再看
		return
	}
	if err := job_repo.Job().SetForgetPending(ctx, j.ID, 0, ""); err != nil {
		// 标记没清掉：下一轮会再补做一次，forget 是幂等的，不算错
		logger.Ctx(ctx).Sugar().Warnf("清除任务 %d 的待清理标记失败：%v", j.ID, err)
	}
	logger.Ctx(ctx).Sugar().Infof("补做清理旧快照：任务「%s」（#%d）删除了 %d 个过期快照", j.Name, j.ID, res.removed)
}

// deleteFailedSnapshots 按快照 ID 删除失败运行留下的快照（补做持有独占锁，不再等 restic 锁）
func (s *runSvc) deleteFailedSnapshots(ctx context.Context, repo cmdbuild.Repo, ids []string) (removed int, locked bool, err error) {
	fcmd, err := cmdbuild.ResticForgetIDs(repo, ids, 0)
	if err != nil {
		return 0, false, err
	}
	fout := newCapBuffer()
	code, err := s.d.Runner.Run(ctx, fcmd, fout)
	if err != nil {
		return 0, false, err
	}
	if code != 0 {
		if resticrepo.Locked(code, fout.tail()) {
			return 0, true, nil
		}
		return 0, false, forgetFailed(code, fout.tail())
	}
	return len(ids), false, nil
}

// forgetPendingFailed 记下补做失败的原因（保留标记），同一原因只记一条日志，避免每轮重复刷屏
func (s *runSvc) forgetPendingFailed(ctx context.Context, j *job_entity.Job, reason string) {
	sameAsBefore := j.ForgetPendingError == reason
	if err := job_repo.Job().SetForgetPending(ctx, j.ID, j.ForgetPendingAt, reason); err != nil {
		logger.Ctx(ctx).Sugar().Warnf("记录任务 %d 的待清理失败原因失败：%v", j.ID, err)
		return
	}
	if sameAsBefore {
		return
	}
	logger.Ctx(ctx).Sugar().Errorf("补做清理旧快照失败：任务「%s」（#%d）：%s", j.Name, j.ID, reason)
}
