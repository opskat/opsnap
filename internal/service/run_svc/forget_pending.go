package run_svc

import (
	"context"
	"fmt"

	"github.com/cago-frame/cago/pkg/logger"

	"github.com/opskat/opsnap/internal/model/entity/job_entity"
	"github.com/opskat/opsnap/internal/model/entity/run_entity"
	"github.com/opskat/opsnap/internal/pkg/cmdbuild"
	"github.com/opskat/opsnap/internal/pkg/redact"
	"github.com/opskat/opsnap/internal/pkg/repolock"
	"github.com/opskat/opsnap/internal/pkg/resticrepo"
	"github.com/opskat/opsnap/internal/repository/job_repo"
	"github.com/opskat/opsnap/internal/repository/run_repo"
	"github.com/opskat/opsnap/internal/service/repo_svc"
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
	for _, j := range jobs {
		s.cleanupJob(ctx, repo, j)
	}
}

// cleanupJob 先删除失败运行留下的快照（回滚时撞锁没删成的），再用任务当前的保留规则补做一次 forget，
// 两步都只针对带该任务标签的快照
func (s *runSvc) cleanupJob(ctx context.Context, repo cmdbuild.Repo, j *job_entity.Job) {
	policy, err := j.Retention().ForgetArgs()
	if err != nil {
		s.forgetPendingFailed(ctx, j, err.Error())
		return
	}
	discarded, undecided, locked, err := s.discardFailedRuns(ctx, repo, j.ID)
	switch {
	case err != nil:
		s.forgetPendingFailed(ctx, j, redact.New(repo.Password).String(err.Error()))
		return
	case locked:
		return
	}
	if discarded > 0 {
		logger.Ctx(ctx).Sugar().Infof("补做清理：任务「%s」（#%d）删除了 %d 个失败运行留下的快照", j.Name, j.ID, discarded)
	}
	res, err := runForget(ctx, s.d.Runner.Run, repo, j.ID, policy, false)
	switch {
	case err != nil:
		// 失败原因要写进任务的标记里，先把凭据遮盖掉
		s.forgetPendingFailed(ctx, j, redact.New(repo.Password).String(err.Error()))
		return
	case res.locked:
		// 这一轮又被别的进程抢先了：什么都不改，等下一轮
		return
	}

	if undecided {
		// 有快照所属的运行还没记下结果：现在不知道它该不该留，标记留着，下一轮再看
		return
	}
	if err := job_repo.Job().SetForgetPending(ctx, j.ID, 0, ""); err != nil {
		// 标记没清掉：下一轮会再补做一次，forget 是幂等的，不算错
		logger.Ctx(ctx).Sugar().Warnf("清除任务 %d 的待清理标记失败：%v", j.ID, err)
	}
	logger.Ctx(ctx).Sugar().Infof("补做清理旧快照：任务「%s」（#%d）删除了 %d 个过期快照", j.Name, j.ID, res.removed)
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

// discardFailedRuns 删除该任务下属于失败运行的快照。失败的运行不能留下快照，回滚时撞锁没删成的就在这里补删。
//
// 只删运行记录明确为失败的：没有运行标签、运行记录已过期的快照不知道来历，一律不动。
// undecided 表示有快照所属的运行还在进行中（结果尚未落库），这一轮不能判断它的去留。
func (s *runSvc) discardFailedRuns(ctx context.Context, repo cmdbuild.Repo, jobID int64) (removed int, undecided, locked bool, err error) {
	cmd, err := cmdbuild.ResticSnapshots(repo, []string{jobTag(jobID)})
	if err != nil {
		return 0, false, false, err
	}
	out := newCapBuffer()
	code, err := s.d.Runner.Run(ctx, cmd, out)
	if err != nil {
		return 0, false, false, err
	}
	if code != 0 {
		if resticrepo.Locked(code, out.tail()) {
			return 0, false, true, nil
		}
		return 0, false, false, fmt.Errorf("查询快照失败，restic 退出码 %d：%s", code, out.tail())
	}
	snaps, err := parseTaggedSnapshots(out.buf.Bytes())
	if err != nil {
		return 0, false, false, err
	}
	status := map[int64]string{}
	var ids []string
	for _, sn := range snaps {
		if sn.runID == 0 {
			continue
		}
		st, ok := status[sn.runID]
		if !ok {
			r, err := run_repo.Run().Find(ctx, sn.runID)
			if err != nil {
				return 0, false, false, err
			}
			if r != nil {
				st = r.Status
			}
			status[sn.runID] = st
		}
		switch st {
		case run_entity.StatusFailed:
			ids = append(ids, sn.id)
		case run_entity.StatusRunning:
			undecided = true
		}
	}
	if len(ids) == 0 {
		return 0, undecided, false, nil
	}
	ids = uniqueIDs(ids)
	// 补做已持有存储位置的独占锁，不再等 restic 的锁
	fcmd, err := forgetIDs(repo, ids, 0)
	if err != nil {
		return 0, false, false, err
	}
	fout := newCapBuffer()
	code, err = s.d.Runner.Run(ctx, fcmd, fout)
	if err != nil {
		return 0, false, false, err
	}
	if code != 0 {
		if resticrepo.Locked(code, fout.tail()) {
			return 0, false, true, nil
		}
		return 0, false, false, forgetFailed(code, fout.tail())
	}
	return len(ids), undecided, false, nil
}
