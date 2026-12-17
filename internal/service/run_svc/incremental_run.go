package run_svc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"time"

	"github.com/opskat/opsnap/internal/model/entity/job_entity"
	"github.com/opskat/opsnap/internal/pkg/chain"
	"github.com/opskat/opsnap/internal/pkg/cmdbuild"
)

// exportIncremental 执行一次增量引擎备份：预检 → 选链 → 建命令 → 备份 → 抽取状态 → 暂存，
// 增量失败时按引擎归类决定是否回滚核验后降级为全量。状态只在整次运行通过所有可回滚步骤后由 commitStagedState 保存。
func (e *execution) exportIncremental(ctx context.Context, eng IncrementalEngine) (string, error) {
	if e.s.d.Self == "" {
		return "", errors.New("无法确定 opsnap 可执行文件路径，无法启动增量备份转发")
	}
	addr := e.job.DBAddr()
	if e.job.ConnMode == job_entity.ConnSSH {
		local, fwd, err := e.conn.Forward(addr)
		if err != nil {
			return "", fmt.Errorf("经服务器转发到数据库 %s 失败：%w", addr, err)
		}
		e.closers = append(e.closers, func() { _ = fwd.Close() })
		e.log.infof("已建立到数据库 %s 的转发（本机 %s）", addr, local)
		addr = local
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return "", err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return "", err
	}
	password, err := decrypt(e.job.DBPassword)
	if err != nil {
		return "", fmt.Errorf("解密数据库密码失败：%w", err)
	}
	e.log.secret(password)
	dbConn := cmdbuild.DBConn{Host: host, Port: port, User: e.job.DBUser, Password: password}

	ins, err := eng.Inspect(ctx, dbConn)
	if err != nil {
		return "", err
	}

	// 列出当前目标存储位置中本任务的有效快照（已获取共享锁，排除失败运行的残余快照）
	snaps, locked, lockOut, err := listJobSnapshots(ctx, e.exec, e.repo, e.job.ID)
	if err != nil {
		return "", err
	}
	if locked {
		return "", fmt.Errorf("查询存储位置现有快照时仓库被占用：%s", lockOut)
	}
	part, err := partitionJobSnapshots(ctx, snaps, e.run.ID)
	if err != nil {
		return "", fmt.Errorf("校验现有快照状态失败：%w", err)
	}
	prev, err := loadSavedState(ctx, eng, e.job.ID)
	if err != nil {
		return "", fmt.Errorf("读取本地增量备份状态失败：%w", err)
	}

	tmpDir, err := makeTmpDir(eng.Name())
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	plan, ins, err := e.planIncremental(ctx, eng, dbConn, ins, part.valid, prev)
	if err != nil {
		return "", err
	}
	if plan.IsDowngrade {
		e.log.warnf("%s", plan.LogMsg)
	} else {
		e.log.infof("%s", plan.LogMsg)
	}

	st, backupFailed, outTail, runErr := e.runIncrementalOnce(ctx, eng, dbConn, ins, plan, prev, tmpDir)
	if runErr == nil {
		e.stagedState = st
		return plan.Warning, nil
	}

	// 只有增量备份命令本身失败且非超时/手动停止时，才检查是否满足降级为全量的前置条件；
	// 快照已生成后的状态读取/校验失败属于完整性故障，直接失败回滚
	if !backupFailed || plan.Node.Kind != chain.KindInc || ctx.Err() != nil {
		return "", runErr
	}
	reason, warn, refreshed := eng.ClassifyFailure(ctx, dbConn, plan, prev, outTail)
	if reason == "" {
		return "", runErr
	}

	// 降级前必须确认本次未留下任何半成品快照；回滚撞锁或删除失败时绝不得降级
	if rbErr := e.rollbackWithStatus(); rbErr != nil {
		e.skipRollback = true
		return "", fmt.Errorf("增量备份失败且回滚半成品快照未确认完成，已中止降级：%w", rbErr)
	}
	if ctx.Err() != nil {
		return "", context.Cause(ctx)
	}
	e.committed = 0
	e.run.BytesProcessed = 0
	e.run.BytesAdded = 0
	e.save()

	var downgradeLog string
	if warn != "" {
		downgradeLog = warn
	} else {
		downgradeLog = fmt.Sprintf("增量不可用，已改做全量：%s", reason)
	}
	e.log.warnf("%s", downgradeLog)

	fullPlan, err := eng.Plan(e.now(), 0, refreshed, part.valid, nil)
	if err != nil {
		return "", err
	}
	fullPlan.IsDowngrade = true
	fullPlan.LogMsg = downgradeLog
	fullPlan.Warning = warn
	st, _, _, fullErr := e.runIncrementalOnce(ctx, eng, dbConn, refreshed, fullPlan, nil, tmpDir)
	if fullErr != nil {
		return "", fullErr
	}
	e.stagedState = st
	return fullPlan.Warning, nil
}

// planIncremental 执行全量/增量选择；引擎可要求「稍等再查一次」（例如真实 PG 的 WAL summarizer 正在追赶）
func (e *execution) planIncremental(
	ctx context.Context,
	eng IncrementalEngine,
	dbConn cmdbuild.DBConn,
	ins Inspection,
	validSnaps []repoSnapshot,
	prev *SavedState,
) (Plan, Inspection, error) {
	plan, err := eng.Plan(e.now(), e.job.FullIntervalDays, ins, validSnaps, prev)
	if err != nil {
		return Plan{}, ins, err
	}
	for range incrementalRetryAttempts {
		retry, ok := plan.Engine.(retryHint)
		if !ok || !retry.WaitAndReinspect(ins) {
			break
		}
		select {
		case <-ctx.Done():
			return Plan{}, ins, context.Cause(ctx)
		case <-time.After(incrementalRetryInterval):
		}
		refreshed, rerr := eng.Inspect(ctx, dbConn)
		if rerr != nil {
			return Plan{}, ins, rerr
		}
		ins = refreshed
		plan, err = eng.Plan(e.now(), e.job.FullIntervalDays, ins, validSnaps, prev)
		if err != nil {
			return Plan{}, ins, err
		}
		if plan.Node.Kind == chain.KindInc {
			break
		}
	}
	return plan, ins, nil
}

// retryHint 引擎在 Plan.Engine 上实现时，表示决策依赖的预检结果可能只是「还没落盘」，值得稍等重查；
// ins 是当前的预检结果，引擎据此判断是真的在追赶、值得等，还是直接接受决策
type retryHint interface {
	WaitAndReinspect(ins Inspection) bool
}

const (
	// incrementalRetryAttempts 预检结果可能滞后时最多重查次数
	incrementalRetryAttempts = 5
	// incrementalRetryInterval 重查间隔
	incrementalRetryInterval = 200 * time.Millisecond
)

// runIncrementalOnce 执行一次备份命令；成功后抽出状态（不保存，由 commitStagedState 在确认不回滚后保存）。
// backupFailed 为真表示备份命令本身执行失败（而非快照生成后的状态读取/校验失败）。
func (e *execution) runIncrementalOnce(
	ctx context.Context,
	eng IncrementalEngine,
	dbConn cmdbuild.DBConn,
	ins Inspection,
	plan Plan,
	prev *SavedState,
	tmpDir string,
) (st *SavedState, backupFailed bool, outTail string, err error) {
	if err := plan.Node.Validate(); err != nil {
		return nil, false, "", fmt.Errorf("增量备份链元数据无效：%w", err)
	}
	cmd, label, err := eng.Build(plan, dbConn, prev, tmpDir, BuildEnv{Self: e.s.d.Self, Repo: e.repo, Tags: e.tags()})
	if err != nil {
		return nil, false, "", fmt.Errorf("构造增量备份命令失败：%w", err)
	}
	snapID, outTail, err := e.backupWithOutput(ctx, cmd, label)
	if err != nil {
		return nil, true, outTail, err
	}
	payload, err := eng.StateAfter(ctx, plan, ins, tmpDir)
	if err != nil {
		return nil, false, outTail, err
	}
	if payload == nil {
		return nil, false, outTail, nil
	}
	return &SavedState{Node: plan.Node, SnapshotID: snapID, RunID: e.run.ID, Payload: payload}, false, outTail, nil
}

// commitStagedState 已通过所有可回滚步骤（含 StepForget）后保存本次暂存的引擎状态
func (e *execution) commitStagedState(ctx context.Context, eng IncrementalEngine) error {
	if e.stagedState == nil {
		return nil
	}
	if err := saveState(ctx, eng, e.job.ID, e.run.ID, e.stagedState); err != nil {
		return err
	}
	e.stagedState = nil
	return nil
}
