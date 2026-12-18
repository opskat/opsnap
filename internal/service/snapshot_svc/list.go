package snapshot_svc

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/cago-frame/cago/pkg/i18n"

	"github.com/opskat/opsnap/internal/api/snapshot"
	"github.com/opskat/opsnap/internal/model/entity/job_entity"
	"github.com/opskat/opsnap/internal/model/entity/run_entity"
	"github.com/opskat/opsnap/internal/model/entity/setting_entity"
	"github.com/opskat/opsnap/internal/pkg/chain"
	"github.com/opskat/opsnap/internal/pkg/cmdbuild"
	"github.com/opskat/opsnap/internal/pkg/code"
	"github.com/opskat/opsnap/internal/pkg/retention"
	"github.com/opskat/opsnap/internal/repository/run_repo"
	"github.com/opskat/opsnap/internal/repository/setting_repo"
)

// maxRunsLookup 为取新增量与恢复点最多查看的最近运行记录条数
const maxRunsLookup = 500

// resticSnapshotSummary restic snapshots --json 的 summary 字段
type resticSnapshotSummary struct {
	DataAdded           int64  `json:"data_added"`
	TotalBytesProcessed *int64 `json:"total_bytes_processed"`
	BackupEnd           string `json:"backup_end"`
}

// resticSnapshot restic snapshots --json 的一项
type resticSnapshot struct {
	ID      string                 `json:"id"`
	ShortID string                 `json:"short_id"`
	Time    string                 `json:"time"`
	Paths   []string               `json:"paths"`
	Tags    []string               `json:"tags"`
	Summary *resticSnapshotSummary `json:"summary"`
}

func jobTag(jobID int64) string { return "job:" + strconv.FormatInt(jobID, 10) }

// runID 快照标签 run:<id> 里的运行 ID，没有时为 0
func (r *resticSnapshot) runID() int64 {
	for _, t := range r.Tags {
		if v, ok := strings.CutPrefix(t, "run:"); ok {
			if n, err := strconv.ParseInt(v, 10, 64); err == nil {
				return n
			}
		}
	}
	return 0
}

// short 短 ID；老版本 restic 不输出 short_id 时取完整 ID 的前 8 位
func (r *resticSnapshot) short() string {
	if r.ShortID == "" && len(r.ID) >= 8 {
		return r.ID[:8]
	}
	return r.ShortID
}

func (r *resticSnapshot) timestamp() time.Time {
	t, err := time.Parse(time.RFC3339Nano, r.Time)
	if err != nil {
		return time.Time{}
	}
	return t
}

func (r *resticSnapshot) unix() int64 {
	t := r.timestamp()
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

// restoreUnix 物理快照恢复时间点：优先取 summary.backup_end，缺失时回退运行完成时间或 snapshot.time
func (r *resticSnapshot) restoreUnix(run *run_entity.Run) int64 {
	if r.Summary != nil && r.Summary.BackupEnd != "" {
		if t, err := time.Parse(time.RFC3339Nano, r.Summary.BackupEnd); err == nil && !t.IsZero() {
			return t.Unix()
		}
	}
	if run != nil && run.FinishedAt > 0 {
		return run.FinishedAt
	}
	return r.unix()
}

// archiveSize 物理快照可下载归档大小（字节）：优先取 summary.total_bytes_processed，
// 缺失时回退单快照运行记录的 BytesProcessed，均未知时返回 -1。
func (r *resticSnapshot) archiveSize(run *run_entity.Run) int64 {
	if r.Summary != nil && r.Summary.TotalBytesProcessed != nil {
		return *r.Summary.TotalBytesProcessed
	}
	if run != nil && len(run.SnapshotIDs) == 1 && run.BytesProcessed > 0 {
		return run.BytesProcessed
	}
	return -1
}

// listSnapshots 列出任务的全部快照，按时间倒序（同一时刻下按物理链序号与 ID 倒序）
func (s *snapshotSvc) listSnapshots(ctx context.Context, a *access) ([]*resticSnapshot, error) {
	cmd, err := cmdbuild.ResticSnapshots(a.repo, []string{jobTag(a.job.ID)})
	out, cerr := s.capture(ctx, cmd, err)
	if cerr != nil {
		return nil, cerr
	}
	var list []*resticSnapshot
	if err := json.Unmarshal(out, &list); err != nil {
		return nil, i18n.NewError(ctx, code.SnapshotReadFailed, "无法解析 restic snapshots 的输出："+err.Error())
	}
	seqOf := make(map[string]int, len(list))
	for _, sn := range list {
		if node, isChain, _ := chain.ParseTags(sn.Tags); isChain {
			seqOf[sn.ID] = node.Seq
		}
	}
	slices.SortStableFunc(list, func(x, y *resticSnapshot) int {
		if c := y.timestamp().Compare(x.timestamp()); c != 0 {
			return c
		}
		if c := cmp.Compare(seqOf[y.ID], seqOf[x.ID]); c != 0 {
			return c
		}
		return cmp.Compare(y.ID, x.ID)
	})
	return list, nil
}

// resolve 按完整 ID 或前缀在任务的快照里找到快照；找不到（含不属于这个任务）返回 SnapshotNotFound
func (s *snapshotSvc) resolve(ctx context.Context, a *access, sid string) (*resticSnapshot, error) {
	if !snapshotIDPattern.MatchString(sid) {
		return nil, i18n.NewError(ctx, code.SnapshotNotFound)
	}
	list, err := s.listSnapshots(ctx, a)
	if err != nil {
		return nil, err
	}
	// 前缀对上多个快照时不猜（restic 自己也会报歧义），按找不到处理
	var found *resticSnapshot
	for _, sn := range list {
		if sn.ID == sid {
			return sn, nil
		}
		if strings.HasPrefix(sn.ID, sid) {
			if found != nil {
				return nil, i18n.NewError(ctx, code.SnapshotNotFound)
			}
			found = sn
		}
	}
	if found == nil {
		return nil, i18n.NewError(ctx, code.SnapshotNotFound)
	}
	return found, nil
}

// list 见 SnapshotSvc.List
func (s *snapshotSvc) list(ctx context.Context, jobID int64) (*snapshot.ListResponse, error) {
	a, err := s.open(ctx, jobID)
	if err != nil {
		return nil, err
	}
	defer a.close()
	list, err := s.listSnapshots(ctx, a)
	if err != nil {
		return nil, err
	}
	runs, _, err := run_repo.Run().List(ctx, run_repo.ListFilter{JobID: jobID, Limit: maxRunsLookup})
	if err != nil {
		return nil, err
	}
	runByID := make(map[int64]*run_entity.Run, len(runs))
	for _, r := range runs {
		runByID[r.ID] = r
	}
	// 对超出最近 500 条运行记录的快照按需补查运行状态，确保与清理路径 partitionJobSnapshots 一致
	for _, sn := range list {
		rid := sn.runID()
		if rid <= 0 {
			continue
		}
		if _, seen := runByID[rid]; seen {
			continue
		}
		r, ferr := run_repo.Run().Find(ctx, rid)
		if ferr != nil {
			return nil, ferr
		}
		runByID[rid] = r
	}

	validList := make([]*resticSnapshot, 0, len(list))
	snapByID := make(map[string]*resticSnapshot, len(list))
	allChainNodes := make(map[string]chain.Node)
	validChainNodes := make(map[string]chain.Node)
	invalidRunReason := make(map[string]string)
	for _, sn := range list {
		snapByID[sn.ID] = sn
		st := ""
		if r := runByID[sn.runID()]; r != nil {
			st = r.Status
		}
		invalid := false
		switch st {
		case run_entity.StatusFailed:
			invalid = true
			invalidRunReason[sn.ID] = "该快照所属运行失败，属于待清理的残余快照，不可作为恢复时间点"
		case run_entity.StatusRunning:
			invalid = true
			invalidRunReason[sn.ID] = "该快照所属运行尚未完成，暂不可作为恢复时间点"
		default:
			validList = append(validList, sn)
		}
		if node, isChain, _ := chain.ParseTags(sn.Tags); isChain {
			allChainNodes[sn.ID] = node
			if !invalid {
				validChainNodes[sn.ID] = node
			}
		}
	}
	reasons := s.reasons(ctx, a, validList)

	backupMode := a.job.BackupMode
	if backupMode == "" {
		backupMode = job_entity.BackupModeLogical
	}
	resp := &snapshot.ListResponse{
		JobName:           a.job.Name,
		SourceType:        a.job.SourceType,
		BackupMode:        backupMode,
		IncrementalEngine: a.job.IncrementalEngine(),
		FullIntervalDays:  a.job.FullIntervalDays,
		Snapshots:         make([]*snapshot.Item, 0, len(list)),
	}
	for _, sn := range list {
		run := runByID[sn.runID()]
		it := &snapshot.Item{
			ID: sn.ID, ShortID: sn.short(), Time: sn.unix(), Paths: sn.Paths, RunID: sn.runID(),
			BytesAdded: -1, Reasons: reasons[sn.ID],
		}
		if it.Paths == nil {
			it.Paths = []string{}
		}
		if it.Reasons == nil {
			it.Reasons = []string{}
		}
		// 一次运行产生多个快照（MySQL 每个库一个）时，运行记录里只有总量，无法拆分到各快照，不采用
		if sn.Summary != nil {
			it.BytesAdded = sn.Summary.DataAdded
		} else if run != nil && len(run.SnapshotIDs) == 1 {
			it.BytesAdded = run.BytesAdded
		}
		if node, isChain := allChainNodes[sn.ID]; isChain {
			if reason := invalidRunReason[sn.ID]; reason != "" {
				it.Chain = buildInvalidRunChainInfo(a.job.Name, sn, node, run, reason)
			} else {
				it.Chain = buildChainInfo(a.job.Name, sn, node, snapByID, validChainNodes, invalidRunReason, runByID)
			}
		}
		resp.Snapshots = append(resp.Snapshots, it)
	}
	return resp, nil
}

// buildInvalidRunChainInfo 为失败或运行中的增量残余快照构建不可恢复信息（不生成恢复步骤）。
func buildInvalidRunChainInfo(jobName string, sn *resticSnapshot, node chain.Node, run *run_entity.Run, reason string) *snapshot.ChainInfo {
	restoreTime := sn.restoreUnix(run)
	archiveSize := sn.archiveSize(run)
	archivePath := archivePathOf(sn, node.Engine)
	filename := archiveFilename(jobName, sn, node)
	return &snapshot.ChainInfo{
		Engine:       node.Engine,
		Kind:         node.Kind,
		ChainID:      node.ChainID,
		Seq:          node.Seq,
		ParentID:     node.ParentID,
		Identity:     node.Identity,
		RestoreTime:  restoreTime,
		ArchiveSize:  archiveSize,
		Path:         archivePath,
		Filename:     filename,
		Recoverable:  false,
		BrokenReason: reason,
		Chain: []*snapshot.ChainNode{{
			ID: sn.ID, ShortID: sn.short(), Kind: node.Kind, Seq: node.Seq, Time: sn.unix(),
			RestoreTime: restoreTime, ArchiveSize: archiveSize, Path: archivePath, Filename: filename,
		}},
	}
}

// buildChainInfo 为单个有效增量快照构建链元数据、可恢复状态、有序祖先链与恢复命令。
func buildChainInfo(
	jobName string,
	sn *resticSnapshot,
	node chain.Node,
	snapByID map[string]*resticSnapshot,
	chainNodes map[string]chain.Node,
	invalidRunReason map[string]string,
	runByID map[int64]*run_entity.Run,
) *snapshot.ChainInfo {
	res := chain.Resolve(sn.ID, chainNodes)
	nodes := make([]*snapshot.ChainNode, 0, len(res.Order))
	for _, id := range res.Order {
		nodeSnap := snapByID[id]
		nodeMeta := chainNodes[id]
		nodeRun := runByID[nodeSnap.runID()]
		nodes = append(nodes, &snapshot.ChainNode{
			ID:          nodeSnap.ID,
			ShortID:     nodeSnap.short(),
			Kind:        nodeMeta.Kind,
			Seq:         nodeMeta.Seq,
			Time:        nodeSnap.unix(),
			RestoreTime: nodeSnap.restoreUnix(nodeRun),
			ArchiveSize: nodeSnap.archiveSize(nodeRun),
			Path:        archivePathOf(nodeSnap, nodeMeta.Engine),
			Filename:    archiveFilename(jobName, nodeSnap, nodeMeta),
		})
	}

	run := runByID[sn.runID()]
	info := &snapshot.ChainInfo{
		Engine:      node.Engine,
		Kind:        node.Kind,
		ChainID:     node.ChainID,
		Seq:         node.Seq,
		ParentID:    node.ParentID,
		Identity:    node.Identity,
		RestoreTime: sn.restoreUnix(run),
		ArchiveSize: sn.archiveSize(run),
		Path:        archivePathOf(sn, node.Engine),
		Filename:    archiveFilename(jobName, sn, node),
		Recoverable: res.Complete,
		Chain:       nodes,
	}
	if res.Complete {
		info.RestoreCommand = restoreCommandForChain(node.Engine, node.Identity, nodes)
		return info
	}
	if res.MissingID != "" {
		if invalidRunReason[res.MissingID] != "" {
			info.BrokenReason = fmt.Sprintf("父快照 %s 所属运行未成功，不可用于恢复", res.MissingID)
			return info
		}
		if _, exists := snapByID[res.MissingID]; exists {
			info.BrokenReason = fmt.Sprintf("父快照 %s 不是增量快照", res.MissingID)
			return info
		}
	}
	if res.Err != nil {
		info.BrokenReason = res.Err.Error()
	} else {
		info.BrokenReason = "增量备份链不完整，无法恢复"
	}
	return info
}

// reasons 使用与真实清理相同的 retention.Evaluate 演算每个被保留快照的原因（含物理祖先依赖 dependency）。
// 演算失败只丢掉保留原因，不影响列表本身。
func (s *snapshotSvc) reasons(ctx context.Context, a *access, list []*resticSnapshot) map[string][]string {
	loc := setting_entity.Default().Location()
	if st, err := setting_repo.Setting().Get(ctx); err == nil && st != nil {
		loc = st.Location()
	}
	inputs := make([]retention.SnapshotInput, 0, len(list))
	for _, sn := range list {
		inputs = append(inputs, retention.SnapshotInput{
			ID:    sn.ID,
			Time:  sn.timestamp(),
			Paths: sn.Paths,
			Tags:  sn.Tags,
			RunID: sn.runID(),
		})
	}
	dec, err := retention.Evaluate(a.job.Retention(), inputs, loc)
	if err != nil {
		return nil
	}
	return dec.Keep
}
