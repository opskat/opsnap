package run_svc

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/opskat/opsnap/internal/model/entity/run_entity"
	"github.com/opskat/opsnap/internal/pkg/cmdbuild"
	"github.com/opskat/opsnap/internal/pkg/resticrepo"
	"github.com/opskat/opsnap/internal/pkg/retention"
	"github.com/opskat/opsnap/internal/repository/run_repo"
)

// jobTag 快照上的任务标签，只带它的快照会被这个任务的保留规则处理
func jobTag(jobID int64) string { return "job:" + strconv.FormatInt(jobID, 10) }

// forgetResult 一次链感知保留清理的结果
type forgetResult struct {
	// removed 删除了几个过期快照
	removed int
	// locked 仓库被其他进程锁住：不是失败，而是这次没做成，稍后补做
	locked bool
	// lockOutput restic 在撞锁时报告的原始输出，只用于写日志排查
	lockOutput string
	// warnings 演算过程中发现的物理链元数据不可判定等告警原因
	warnings []string
	// undecidable 因物理链元数据不可判定而被保守保护的快照 ID
	undecidable []string
}

// forgetFailed forget 因为撞锁以外的原因失败
func forgetFailed(code int, output string) error {
	return fmt.Errorf("restic 退出码 %d：%s", code, output)
}

// snapshotPartition 将同一任务的快照按运行记录状态分类
type snapshotPartition struct {
	// valid 属于成功/有警告运行、或无运行标签/运行记录已过期的有效快照（含 currentRunID）
	valid []repoSnapshot
	// failedIDs 明确属于失败运行的残余快照 ID
	failedIDs []string
	// hasRunning 存在所属运行仍处于运行中的快照（排除 currentRunID）
	hasRunning bool
}

// listJobSnapshots 查询某任务在目标存储位置中的全部快照。
// 若仓库被其他进程锁住，返回 locked=true 与原始输出。
func listJobSnapshots(
	ctx context.Context,
	run func(context.Context, cmdbuild.Cmd, io.Writer) (int, error),
	repo cmdbuild.Repo,
	jobID int64,
) (snaps []repoSnapshot, locked bool, lockOutput string, err error) {
	cmd, err := cmdbuild.ResticSnapshots(repo, []string{jobTag(jobID)})
	if err != nil {
		return nil, false, "", err
	}
	out := newCapBuffer()
	code, err := run(ctx, cmd, out)
	if ctx.Err() != nil {
		return nil, false, "", context.Cause(ctx)
	}
	if err != nil {
		return nil, false, "", err
	}
	if code != 0 {
		if resticrepo.Locked(code, out.tail()) {
			return nil, true, out.tail(), nil
		}
		return nil, false, "", fmt.Errorf("查询快照失败，restic 退出码 %d：%s", code, out.tail())
	}
	snaps, err = parseRepoSnapshots(out.buf.Bytes())
	if err != nil {
		return nil, false, "", err
	}
	return snaps, false, "", nil
}

// partitionJobSnapshots 按运行记录状态拆分有效快照、失败运行的残余快照与运行中快照。
// currentRunID > 0 时表示当前正在收尾的本次运行，其快照视为有效快照。
func partitionJobSnapshots(ctx context.Context, snaps []repoSnapshot, currentRunID int64) (snapshotPartition, error) {
	var part snapshotPartition
	statusCache := make(map[int64]string)
	for _, sn := range snaps {
		if sn.runID == 0 || (currentRunID > 0 && sn.runID == currentRunID) {
			part.valid = append(part.valid, sn)
			continue
		}
		st, ok := statusCache[sn.runID]
		if !ok {
			r, err := run_repo.Run().Find(ctx, sn.runID)
			if err != nil {
				return snapshotPartition{}, err
			}
			if r != nil {
				st = r.Status
			}
			statusCache[sn.runID] = st
		}
		switch st {
		case run_entity.StatusFailed:
			part.failedIDs = append(part.failedIDs, sn.id)
		case run_entity.StatusRunning:
			part.hasRunning = true
		default:
			part.valid = append(part.valid, sn)
		}
	}
	part.failedIDs = uniqueIDs(part.failedIDs)
	return part, nil
}

// evaluateAndForget 使用 retention.Evaluate 演算保留/删除集合（含物理祖先保护与旧逻辑淘汰），
// 再通过 cmdbuild.ResticForgetIDs 只删除确认可删除的快照 ID。
func evaluateAndForget(
	ctx context.Context,
	run func(context.Context, cmdbuild.Cmd, io.Writer) (int, error),
	repo cmdbuild.Repo,
	policy retention.Policy,
	snaps []repoSnapshot,
	loc *time.Location,
	retry bool,
) (forgetResult, error) {
	inputs := make([]retention.SnapshotInput, 0, len(snaps))
	for _, sn := range snaps {
		inputs = append(inputs, retention.SnapshotInput{
			ID:    sn.id,
			Time:  sn.snapTime,
			Paths: sn.paths,
			Tags:  sn.tags,
			RunID: sn.runID,
		})
	}
	dec, err := retention.Evaluate(policy, inputs, loc)
	if err != nil {
		return forgetResult{}, err
	}
	res := forgetResult{
		warnings:    dec.Warnings,
		undecidable: dec.Undecidable,
	}
	if len(dec.Remove) == 0 {
		return res, nil
	}
	var retryLock time.Duration
	if retry {
		retryLock = forgetRetryLock
	}
	cmd, err := cmdbuild.ResticForgetIDs(repo, dec.Remove, retryLock)
	if err != nil {
		return forgetResult{}, err
	}
	out := newCapBuffer()
	code, err := run(ctx, cmd, out)
	if ctx.Err() != nil {
		return forgetResult{}, context.Cause(ctx)
	}
	if err != nil {
		return forgetResult{}, err
	}
	if code != 0 {
		if resticrepo.Locked(code, out.tail()) {
			res.locked = true
			res.lockOutput = out.tail()
			return res, nil
		}
		return forgetResult{}, forgetFailed(code, out.tail())
	}
	removed := countRemoved(out.buf.Bytes())
	if removed < 0 {
		removed = len(dec.Remove)
	}
	res.removed = removed
	return res, nil
}
