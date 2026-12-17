package run_svc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/opskat/opsnap/internal/model/entity/job_entity"
	"github.com/opskat/opsnap/internal/pkg/chain"
	"github.com/opskat/opsnap/internal/pkg/cmdbuild"
	"github.com/opskat/opsnap/internal/pkg/secret"
	"github.com/opskat/opsnap/internal/repository/backupstate_repo"
)

// IncrementalEngine 一种增量备份引擎。运行引擎只依赖这个接口，不认识任何具体数据库；
// PostgreSQL 物理增量是第一个实现（见 engine_pgphysical.go），将来的其他增量照此实现即可。
type IncrementalEngine interface {
	// Name 引擎名，与 chain.Node.Engine、快照 mode: 标签和 job_entity 登记的数据源映射一致
	Name() string
	// Inspect 运行期预检：采集引擎自己的「集群身份」与前置条件
	Inspect(ctx context.Context, conn cmdbuild.DBConn) (Inspection, error)
	// Plan 按引擎规则决定本次做全量还是增量。validSnaps 已排除失败运行的残余快照；
	// prev 是上一次成功后保存的状态（nil 表示没有）；fullIntervalDays 为 0 表示不自动全量
	Plan(now time.Time, fullIntervalDays int, ins Inspection, validSnaps []repoSnapshot, prev *SavedState) (Plan, error)
	// Build 构造本次备份命令与日志标签。prev 在增量时非空；env 提供运行引擎的仓库与本次运行标签
	Build(p Plan, conn cmdbuild.DBConn, prev *SavedState, tmpDir string, env BuildEnv) (cmd cmdbuild.Cmd, label string, err error)
	// StateAfter 备份成功后抽出下一次增量需要的状态；返回 nil 表示不需要保存
	StateAfter(ctx context.Context, p Plan, ins Inspection, tmpDir string) ([]byte, error)
	// ClassifyFailure 增量备份命令失败后归类：返回可降级为全量的原因（空表示运行期错误、不降级）、
	// 持久性配置失效时的运行警告，以及复检后的最新 Inspection
	ClassifyFailure(ctx context.Context, conn cmdbuild.DBConn, p Plan, prev *SavedState, output string) (downgradeReason, warning string, refreshed Inspection)
	// EncodeState 把链节点、快照 ID 与引擎 payload 打包成要保存的状态
	EncodeState(node chain.Node, snapshotID string, payload []byte) ([]byte, error)
	// ParseState 从已保存的状态里解出链节点、快照 ID 与引擎 payload
	ParseState(raw []byte) (node chain.Node, snapshotID string, payload []byte, err error)
}

// Inspection 引擎运行期预检结果，由引擎自己解释；通用层只原样透传
type Inspection any

// BuildEnv 构造备份命令时需要的运行引擎上下文
type BuildEnv struct {
	// Self opsnap 可执行文件路径，供引擎的包装子命令启动
	Self string
	// Repo 目标存储位置
	Repo cmdbuild.Repo
	// Tags 本次运行的任务与运行标签
	Tags []string
}

// SavedState 上一次成功备份后保存的状态
type SavedState struct {
	// Node 上一次成功快照的链节点
	Node chain.Node
	// SnapshotID 上一次成功快照的完整 ID
	SnapshotID string
	// RunID 产生它的运行
	RunID int64
	// Payload 引擎私有的状态内容（已解密），例如 PostgreSQL 的 backup_manifest
	Payload []byte
	// Err 已保存状态不可用（解密解压失败或格式损坏）时的原因；此时 Node/Payload 不可信，
	// 由引擎的 Plan 决定如何处理（通常当作没有上一次状态，降级为全量）
	Err error
}

// Plan 一次增量备份的决策结果
type Plan struct {
	// Node 本次快照的链节点
	Node chain.Node
	// IsDowngrade 本次从增量降级为全量（决定日志级别）
	IsDowngrade bool
	// LogMsg 决策日志（普通说明或降级原因）
	LogMsg string
	// Warning 持久性配置失效降级时产生的运行警告；空表示无
	Warning string
	// Engine 引擎私有字段，供 Build/StateAfter/ClassifyFailure 使用
	Engine any
}

// loadSavedState 与主密钥轮换互斥地读取、解密并解析任务最近一次的引擎状态；没有时返回 (nil, nil)。
// 存下来的状态只是选链的提示，仓库里的快照链才是事实来源，所以解密或解析失败不报错，
// 而是带回 SavedState.Err 交给引擎的 Plan 决定降级
func loadSavedState(ctx context.Context, eng IncrementalEngine, jobID int64) (*SavedState, error) {
	endRead := secret.BeginWrite()
	defer endRead()
	rec, err := backupstate_repo.BackupState().Latest(ctx, jobID)
	if err != nil || rec == nil {
		return nil, err
	}
	if rec.Engine != eng.Name() {
		// 存的是别的引擎的状态（任务换了引擎）：当作没有可用状态
		return nil, nil
	}
	raw, decErr := rec.DecodeState()
	if decErr != nil {
		return &SavedState{RunID: rec.RunID, Err: decErr}, nil
	}
	node, snapID, payload, perr := eng.ParseState(raw)
	if perr != nil {
		return &SavedState{RunID: rec.RunID, Err: perr}, nil
	}
	return &SavedState{Node: node, SnapshotID: snapID, RunID: rec.RunID, Payload: payload}, nil
}

// saveState 与主密钥轮换互斥地加密并保存任务的引擎状态（一任务一行，覆盖旧状态）。
// 运行引擎只在整次运行通过所有可回滚步骤后才调用，因此表里的行天然都是已确认的。
func saveState(ctx context.Context, eng IncrementalEngine, jobID, runID int64, st *SavedState) error {
	endWrite := secret.BeginWrite()
	defer endWrite()
	raw, err := eng.EncodeState(st.Node, st.SnapshotID, st.Payload)
	if err != nil {
		return err
	}
	now := time.Now().Unix()
	rec := &job_entity.JobBackupState{JobID: jobID, Engine: eng.Name(), RunID: runID, Createtime: now, Updatetime: now}
	if err := rec.SetState(raw); err != nil {
		return fmt.Errorf("加密压缩增量备份状态失败：%w", err)
	}
	return backupstate_repo.BackupState().Save(ctx, rec)
}

// incrementalEngines 已注册的增量引擎实现
var incrementalEngines []IncrementalEngine

// registerIncrementalEngine 注册引擎实现（引擎包 init 时调用）
func registerIncrementalEngine(e IncrementalEngine) {
	incrementalEngines = append(incrementalEngines, e)
}

// ErrNoIncrementalEngine 任务的数据源没有对应的增量引擎实现
var ErrNoIncrementalEngine = errors.New("没有找到任务所需的增量引擎实现")

// engineFor 返回任务使用的增量引擎；不是增量任务时返回 nil
func engineFor(job *job_entity.Job) (IncrementalEngine, error) {
	name := job.IncrementalEngine()
	if name == "" {
		return nil, nil
	}
	for _, e := range incrementalEngines {
		if e.Name() == name {
			return e, nil
		}
	}
	return nil, fmt.Errorf("%w：%s", ErrNoIncrementalEngine, name)
}

// makeTmpDir 为一次运行创建引擎私有临时目录；运行结束由调用方删除
func makeTmpDir(engine string) (string, error) {
	dir, err := os.MkdirTemp("", "opsnap-"+engine+"-*")
	if err != nil {
		return "", fmt.Errorf("创建增量备份临时目录失败：%w", err)
	}
	return dir, nil
}
