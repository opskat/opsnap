package run_svc

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/opskat/opsnap/internal/pkg/chain"
	"github.com/opskat/opsnap/internal/pkg/cmdbuild"
	"github.com/opskat/opsnap/internal/pkg/pgphysical"
)

const (
	// fullIntervalDriftMargin 全量间隔防漂移余量：满 N*24h - 5m 即触发全量，避免定时任务每次稍晚几秒而推迟一天
	fullIntervalDriftMargin = 5 * time.Minute
	// warnSummarizeWALOff 持久性配置失效（summarize_wal=off）降级全量时的运行警告文案
	warnSummarizeWALOff = "服务端未开启 summarize_wal，已改做全量，请重新开启以恢复增量"
)

func init() { registerIncrementalEngine(pgPhysicalEngine{}) }

// pgPhysicalEngine PostgreSQL 物理增量引擎（pg_basebackup --incremental + pg_combinebackup）
type pgPhysicalEngine struct{}

func (pgPhysicalEngine) Name() string { return pgphysical.Engine }

// ---- 预检 ----

// PGWALSummary 表示 PostgreSQL pg_available_wal_summaries() 返回的一条 WAL Summary 区间
type PGWALSummary struct {
	Timeline uint32
	StartLSN string
	EndLSN   string
}

// PGPhysicalInfo 是运行期通过 SQL 查询到的 PostgreSQL 物理备份状态
type PGPhysicalInfo struct {
	// SystemID 集群系统标识（pg_control_system().system_identifier）
	SystemID string
	// PGMajor 服务端 PostgreSQL 主版本号（如 17、18）
	PGMajor int
	// SummarizeWAL summarize_wal 参数值（"on" / "off"）
	SummarizeWAL string
	// WALSummaries pg_available_wal_summaries() 返回的可用摘要区间
	WALSummaries []PGWALSummary
	// SummarizedTLI pg_get_wal_summarizer_state() 返回的已汇总时间线
	SummarizedTLI uint32
	// SummarizedLSN pg_get_wal_summarizer_state() 返回的已汇总到的 LSN
	SummarizedLSN string
	// SummarizerPID pg_get_wal_summarizer_state() 返回的 WAL summarizer 后台进程 PID（0 表示未运行）
	SummarizerPID int
}

// inspectPG 通过 pgx 连接 PostgreSQL 采集集群标识、主版本、summarize_wal 与 WAL Summary 状态；
// 测试里替换为替身，避免真实连接
var inspectPG = inspectPGReal

func inspectPGReal(ctx context.Context, conn cmdbuild.DBConn) (PGPhysicalInfo, error) {
	if conn.Port < 1 || conn.Port > 65535 {
		return PGPhysicalInfo{}, fmt.Errorf("数据库端口无效：%d", conn.Port)
	}
	cfg, err := pgx.ParseConfig("sslmode=prefer connect_timeout=10")
	if err != nil {
		return PGPhysicalInfo{}, fmt.Errorf("构造 PostgreSQL 连接配置失败：%w", err)
	}
	cfg.Host = conn.Host
	cfg.Port = uint16(conn.Port)
	cfg.User = conn.User
	cfg.Password = conn.Password
	cfg.Database = "postgres"

	db := stdlib.OpenDB(*cfg)
	defer func() { _ = db.Close() }()

	var info PGPhysicalInfo
	var versionNum int
	err = db.QueryRowContext(ctx, `SELECT
		(SELECT system_identifier::text FROM pg_control_system()),
		current_setting('server_version_num')::int,
		COALESCE(current_setting('summarize_wal', true), '')`).
		Scan(&info.SystemID, &versionNum, &info.SummarizeWAL)
	if err != nil {
		return PGPhysicalInfo{}, fmt.Errorf("查询 PostgreSQL 集群信息失败：%w", err)
	}
	info.PGMajor = versionNum / 10000
	if info.PGMajor < pgphysical.MinPGMajor {
		return info, nil
	}

	var tli int64
	err = db.QueryRowContext(ctx, `SELECT
		COALESCE(summarized_tli, 0)::bigint,
		COALESCE(summarized_lsn::text, ''),
		COALESCE(summarizer_pid, 0)
	FROM pg_get_wal_summarizer_state()`).
		Scan(&tli, &info.SummarizedLSN, &info.SummarizerPID)
	if err != nil {
		return PGPhysicalInfo{}, fmt.Errorf("查询 PostgreSQL WAL Summarizer 状态失败：%w", err)
	}
	if tli > 0 && tli <= math.MaxUint32 {
		info.SummarizedTLI = uint32(tli)
	}

	rows, err := db.QueryContext(ctx, `SELECT tli::bigint, start_lsn::text, end_lsn::text
		FROM pg_available_wal_summaries()
		ORDER BY tli, start_lsn`)
	if err != nil {
		return PGPhysicalInfo{}, fmt.Errorf("查询 PostgreSQL 可用 WAL Summary 失败：%w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var rowTLI int64
		var startLSN, endLSN string
		if err := rows.Scan(&rowTLI, &startLSN, &endLSN); err != nil {
			return PGPhysicalInfo{}, fmt.Errorf("读取 WAL Summary 失败：%w", err)
		}
		if rowTLI <= 0 || rowTLI > math.MaxUint32 {
			continue
		}
		info.WALSummaries = append(info.WALSummaries, PGWALSummary{
			Timeline: uint32(rowTLI),
			StartLSN: startLSN,
			EndLSN:   endLSN,
		})
	}
	if err := rows.Err(); err != nil {
		return PGPhysicalInfo{}, fmt.Errorf("读取 WAL Summary 列表失败：%w", err)
	}
	return info, nil
}

// Inspect 见 IncrementalEngine；返回的 Inspection 即 PGPhysicalInfo。
// 不受支持的服务端在这里就失败，运行引擎不会再去访问仓库
func (pgPhysicalEngine) Inspect(ctx context.Context, conn cmdbuild.DBConn) (Inspection, error) {
	info, err := inspectPG(ctx, conn)
	if err != nil {
		return nil, err
	}
	if err := checkPGSupported(info); err != nil {
		return nil, err
	}
	return info, nil
}

// checkPGSupported 物理增量对服务端的硬性门槛：主版本足够新且能取到集群系统标识
func checkPGSupported(ins PGPhysicalInfo) error {
	if ins.PGMajor < pgphysical.MinPGMajor {
		return fmt.Errorf("PostgreSQL 服务端主版本为 %d，物理增量备份需要 PostgreSQL %d 及以上", ins.PGMajor, pgphysical.MinPGMajor)
	}
	if ins.SystemID == "" {
		return errors.New("未能获取 PostgreSQL 集群系统标识（system_identifier）")
	}
	return nil
}

// ---- 选链 ----

// pgPlanExtra Plan.Engine 的 PostgreSQL 私有部分
type pgPlanExtra struct {
	// prevManifest 增量时参考的上一份 backup_manifest
	prevManifest []byte
	// prevManifestInfo 解析后的上一份清单（供 WAL Summary 复检）
	prevManifestInfo *pgphysical.ManifestInfo
	// walSummaryInsufficient 因 WAL Summary 尚未覆盖而降级（值得短暂等待 WAL summarizer 落盘后重查）
	walSummaryInsufficient bool
}

// WaitAndReinspect 见 retryHint：只有 WAL Summary 不足、且服务端 WAL summarizer 确实在追赶参考备份时才值得等一会儿再查
func (p *pgPlanExtra) WaitAndReinspect(rawIns Inspection) bool {
	if !p.walSummaryInsufficient || p.prevManifestInfo == nil {
		return false
	}
	ins, ok := rawIns.(PGPhysicalInfo)
	if !ok {
		return false
	}
	return isSummarizerCatchingUp(ins, p.prevManifestInfo)
}

// newChainID 生成新的备份链标识（满足 chain 链标识格式要求）
func newChainID(now time.Time) (string, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("生成增量备份链标识失败：%w", err)
	}
	return fmt.Sprintf("ch-%s-%s", now.UTC().Format("20060102T150405Z"), hex.EncodeToString(b[:])), nil
}

func fullPlan(now time.Time, ins PGPhysicalInfo, logMsg string, isDowngrade bool, warning string) (Plan, error) {
	chainID, err := newChainID(now)
	if err != nil {
		return Plan{}, err
	}
	return Plan{
		Node:        pgphysical.NewNode(chain.KindFull, chainID, 1, "", ins.SystemID, ins.PGMajor),
		IsDowngrade: isDowngrade,
		LogMsg:      logMsg,
		Warning:     warning,
		Engine:      &pgPlanExtra{},
	}, nil
}

func (pgPhysicalEngine) Plan(now time.Time, fullIntervalDays int, rawIns Inspection, validSnaps []repoSnapshot, prev *SavedState) (Plan, error) {
	ins := rawIns.(PGPhysicalInfo)
	// 版本门槛在选链入口再判一次：无论检查结果来自真实连接还是替身，都不允许给不受支持的版本排计划
	if err := checkPGSupported(ins); err != nil {
		return Plan{}, err
	}
	nodes := make(map[string]chain.Node)
	snapByID := make(map[string]repoSnapshot)
	for _, sn := range validSnaps {
		node, isChain, _ := chain.ParseTags(sn.tags)
		if !isChain || node.Engine != pgphysical.Engine {
			continue
		}
		nodes[sn.id] = node
		snapByID[sn.id] = sn
	}

	// 1. 目标存储位置里没有成功的增量快照 → 全量，开新链
	if len(nodes) == 0 {
		return fullPlan(now, ins, "目标存储位置暂无成功的增量快照，执行全量备份", false, "")
	}
	// 3（前置检查）：本地没有上一次保存的状态，或它已损坏不可用 → 全量，开新链
	if prev == nil {
		return fullPlan(now, ins, "增量不可用，已改做全量：本地没有可用的上一次备份状态", true, "")
	}
	if prev.Err != nil {
		return fullPlan(now, ins,
			fmt.Sprintf("增量不可用，已改做全量：解密解压上一份备份状态失败（%v）", prev.Err), true, "")
	}

	// 2. 集群标识或 PostgreSQL 主版本与已有链不一致 → 全量，开新链
	if prev.Node.Identity != pgphysical.Identity(ins.SystemID, ins.PGMajor) {
		return fullPlan(now, ins,
			fmt.Sprintf("集群标识或 PostgreSQL 主版本发生变化（由 %s 变为 %s），开启新链执行全量备份",
				prev.Node.Identity, pgphysical.Identity(ins.SystemID, ins.PGMajor)),
			false, "")
	}

	// 3. 上一次状态对应的快照在当前目标存储位置中不存在，或祖先链不完整，或状态不可用 → 全量，开新链
	refMeta, exists := nodes[prev.SnapshotID]
	if !exists {
		return fullPlan(now, ins,
			fmt.Sprintf("增量不可用，已改做全量：上一次增量快照 %s 在当前存储位置中不存在", prev.SnapshotID),
			true, "")
	}
	if !refMeta.Valid || refMeta.Identity != prev.Node.Identity ||
		refMeta.ChainID != prev.Node.ChainID || refMeta.Seq != prev.Node.Seq {
		return fullPlan(now, ins,
			fmt.Sprintf("增量不可用，已改做全量：上一次增量快照 %s 的链元数据与当前集群或本地记录不一致", prev.SnapshotID),
			true, "")
	}
	res := chain.Resolve(prev.SnapshotID, nodes)
	if !res.Complete || len(res.Order) == 0 {
		return fullPlan(now, ins,
			fmt.Sprintf("增量不可用，已改做全量：上一次增量快照 %s 的祖先链不完整（%v）", prev.SnapshotID, res.Err),
			true, "")
	}
	prevInfo, err := pgphysical.ParseManifest(prev.Payload)
	if err != nil {
		return fullPlan(now, ins,
			fmt.Sprintf("增量不可用，已改做全量：上一次备份清单无效（%v）", err),
			true, "")
	}
	if prevInfo.SystemID != ins.SystemID {
		return fullPlan(now, ins,
			fmt.Sprintf("增量不可用，已改做全量：上一次备份清单集群标识（%s）与当前集群（%s）不一致", prevInfo.SystemID, ins.SystemID),
			true, "")
	}

	// 4 & 5. 全量间隔：0 表示不自动全量；N > 0 时距链起点全量开始时间已满 N*24h - 5m → 全量，开新链
	if fullIntervalDays > 0 {
		rootSnap := snapByID[res.Order[0]]
		rootStart := rootSnap.startTime()
		threshold := time.Duration(fullIntervalDays)*24*time.Hour - fullIntervalDriftMargin
		if !rootStart.IsZero() && now.Sub(rootStart) >= threshold {
			return fullPlan(now, ins,
				fmt.Sprintf("距当前链全量备份开始时间已满全量间隔（%d 天），开启新链执行全量备份", fullIntervalDays),
				false, "")
		}
	}

	// 6. 本次按规则应做增量：执行 SQL 预检（summarize_wal 与 WAL Summary 覆盖）
	if !strings.EqualFold(ins.SummarizeWAL, "on") {
		return fullPlan(now, ins, warnSummarizeWALOff, true, warnSummarizeWALOff)
	}
	if ok, reason := walSummaryCovers(ins, prevInfo); !ok {
		plan, ferr := fullPlan(now, ins, fmt.Sprintf("增量不可用，已改做全量：%s", reason), true, "")
		if ferr != nil {
			return Plan{}, ferr
		}
		plan.Engine.(*pgPlanExtra).walSummaryInsufficient = true
		plan.Engine.(*pgPlanExtra).prevManifestInfo = prevInfo
		return plan, nil
	}

	return Plan{
		Node:   pgphysical.NewNode(chain.KindInc, refMeta.ChainID, refMeta.Seq+1, prev.SnapshotID, ins.SystemID, ins.PGMajor),
		LogMsg: fmt.Sprintf("执行物理增量备份（链 %s，第 %d 节，参考快照 %s）", refMeta.ChainID, refMeta.Seq+1, prev.SnapshotID),
		Engine: &pgPlanExtra{prevManifest: prev.Payload, prevManifestInfo: prevInfo},
	}, nil
}

// ---- 建命令 ----

// Build 见 IncrementalEngine：pg_basebackup → opsnap pg-basebackup-wrap（流式转发并截获 backup_manifest）
// → restic backup --stdin-from-command。env.Self 是 opsnap 可执行文件路径，供包装子命令启动。

// Build 见 IncrementalEngine
func (pgPhysicalEngine) Build(p Plan, conn cmdbuild.DBConn, tmpDir string, env BuildEnv) (cmdbuild.Cmd, string, error) {
	extra, _ := p.Engine.(*pgPlanExtra)
	var prevManifestPath string
	if p.Node.Kind == chain.KindInc {
		if extra == nil || len(extra.prevManifest) == 0 {
			return cmdbuild.Cmd{}, "", fmt.Errorf("增量计划缺少上一次备份的清单")
		}
		prevManifestPath = filepath.Join(tmpDir, "prev.manifest")
		if err := os.WriteFile(prevManifestPath, extra.prevManifest, 0o600); err != nil {
			return cmdbuild.Cmd{}, "", fmt.Errorf("写入临时参考备份清单失败：%w", err)
		}
	}
	// 包装子命令把截获的 backup_manifest 写到固定文件名；StateAfter 再读取
	outManifestPath := filepath.Join(tmpDir, "out.manifest")
	_ = os.Remove(outManifestPath)

	bbCmd, err := cmdbuild.PgBasebackup(cmdbuild.PgBasebackupSpec{Conn: conn, IncrementalManifest: prevManifestPath})
	if err != nil {
		return cmdbuild.Cmd{}, "", fmt.Errorf("构造 pg_basebackup 命令失败：%w", err)
	}
	cmd, err := cmdbuild.ResticBackupStdin(env.Repo, cmdbuild.StdinBackup{
		Filename: pgphysical.SnapshotPath,
		Tags:     append(env.Tags, chain.FormatTags(p.Node)...),
		Command:  pgphysical.WrapCommand(env.Self, outManifestPath, bbCmd),
	})
	if err != nil {
		return cmdbuild.Cmd{}, "", fmt.Errorf("构造 restic 物理备份命令失败：%w", err)
	}
	label := "物理全量备份"
	if p.Node.Kind == chain.KindInc {
		label = "物理增量备份"
	}
	return cmd, label, nil
}

// StateAfter 见 IncrementalEngine：读取并校验包装子命令截获的 backup_manifest，作为下一次增量的状态 payload
func (pgPhysicalEngine) StateAfter(ctx context.Context, p Plan, rawIns Inspection, tmpDir string) ([]byte, error) {
	ins := rawIns.(PGPhysicalInfo)
	raw, err := os.ReadFile(filepath.Join(tmpDir, "out.manifest")) // #nosec G304 -- 本次运行在私有临时目录生成的清单文件
	if err != nil {
		return nil, fmt.Errorf("读取截获的 backup_manifest 失败：%w", err)
	}
	parsed, err := pgphysical.ParseManifest(raw)
	if err != nil {
		return nil, fmt.Errorf("校验截获的 backup_manifest 失败：%w", err)
	}
	if parsed.SystemID != ins.SystemID {
		return nil, fmt.Errorf("截获的 backup_manifest 集群标识（%s）与当前集群（%s）不一致", parsed.SystemID, ins.SystemID)
	}
	return raw, nil
}

// ---- 失败归类 ----

// ClassifyFailure 见 IncrementalEngine。优先通过 SQL 复检判定，不依赖服务端本地化错误文案；
// 仅在复检正常连接后辅以客户端英文错误特征判断。
func (pgPhysicalEngine) ClassifyFailure(ctx context.Context, conn cmdbuild.DBConn, p Plan, output string) (string, string, Inspection) {
	extra, _ := p.Engine.(*pgPlanExtra)
	if ctx.Err() != nil || extra == nil || extra.prevManifestInfo == nil {
		return "", "", nil
	}
	lower := strings.ToLower(output)
	// 网络断连、认证失败、wal_keep_size 不足导致 WAL 被回收等运行期错误绝不降级
	for _, runtimeMarker := range []string{
		"has already been removed", "could not connect", "connection to server", "authentication failed",
		"password authentication", "ssl error", "permission denied", "broken pipe", "timeout",
	} {
		if strings.Contains(lower, runtimeMarker) {
			return "", "", nil
		}
	}

	reInfo, err := inspectPG(ctx, conn)
	if err != nil {
		// 复检连不上数据库：说明是网络或认证等运行期故障，不降级
		return "", "", nil
	}
	if reInfo.PGMajor < pgphysical.MinPGMajor || reInfo.SystemID == "" {
		return "", "", reInfo
	}
	if !strings.EqualFold(reInfo.SummarizeWAL, "on") {
		return warnSummarizeWALOff, warnSummarizeWALOff, reInfo
	}
	// p.Node.Identity 是本次运行开始时预检得到的集群标识与主版本（增量计划已确认与参考快照一致）
	if pgphysical.Identity(reInfo.SystemID, reInfo.PGMajor) != p.Node.Identity {
		return "集群标识或 PostgreSQL 主版本发生变化", "", reInfo
	}
	if ok, walReason := walSummaryCovers(reInfo, extra.prevManifestInfo); !ok {
		return walReason, "", reInfo
	}

	// pg_basebackup 客户端消息固定为 LC_ALL=C 英文；兜底识别参考清单/增量前置错误
	if strings.Contains(lower, "summarize_wal") || strings.Contains(lower, "unless wal summarization is enabled") {
		return warnSummarizeWALOff, warnSummarizeWALOff, reInfo
	}
	if strings.Contains(lower, "wal summar") ||
		strings.Contains(lower, "could not parse backup manifest") ||
		strings.Contains(lower, "not valid for incremental") ||
		(strings.Contains(lower, "manifest") && (strings.Contains(lower, "invalid") ||
			strings.Contains(lower, "corrupt") ||
			strings.Contains(lower, "checksum") ||
			strings.Contains(lower, "system identifier"))) {
		return "参考备份清单或 WAL Summary 不可用于增量备份", "", reInfo
	}
	return "", "", reInfo
}

// ---- 状态编解码 ----

// pgState 引擎状态的 JSON 结构：链节点、快照 ID 与 backup_manifest
// pgState PostgreSQL 引擎保存的状态格式。Manifest 用 base64 存原文：backup_manifest 的
// Manifest-Checksum 按原始字节计算，json.RawMessage 会在 Marshal 时被压缩空白，任何重新序列化
// 都会让 pg_basebackup --incremental 因校验不符拒绝这份清单
type pgState struct {
	Engine   string `json:"engine"`
	Kind     string `json:"kind"`
	ChainID  string `json:"chain_id"`
	Seq      int    `json:"seq"`
	ParentID string `json:"parent_id,omitempty"`
	Identity string `json:"identity"`
	Snapshot string `json:"snapshot"`
	Manifest string `json:"manifest"`
}

func (pgPhysicalEngine) EncodeState(node chain.Node, snapshotID string, payload []byte) ([]byte, error) {
	return json.Marshal(pgState{
		Engine: node.Engine, Kind: node.Kind, ChainID: node.ChainID, Seq: node.Seq, ParentID: node.ParentID,
		Identity: node.Identity, Snapshot: snapshotID, Manifest: base64.StdEncoding.EncodeToString(payload),
	})
}

func (pgPhysicalEngine) ParseState(raw []byte) (chain.Node, string, []byte, error) {
	var st pgState
	if err := json.Unmarshal(raw, &st); err != nil {
		return chain.Node{}, "", nil, fmt.Errorf("解析增量备份状态失败：%w", err)
	}
	if st.Engine != pgphysical.Engine {
		return chain.Node{}, "", nil, fmt.Errorf("增量备份状态属于其他引擎：%s", st.Engine)
	}
	node := chain.Node{Engine: st.Engine, Kind: st.Kind, ChainID: st.ChainID, Seq: st.Seq, ParentID: st.ParentID, Identity: st.Identity}
	if err := node.Validate(); err != nil {
		return chain.Node{}, "", nil, fmt.Errorf("增量备份状态里的链节点无效：%w", err)
	}
	manifest, err := base64.StdEncoding.DecodeString(st.Manifest)
	if err != nil {
		return chain.Node{}, "", nil, fmt.Errorf("增量备份状态里的 backup_manifest 不是合法 base64：%w", err)
	}
	return node, st.Snapshot, manifest, nil
}

// ---- WAL Summary 覆盖判断（PostgreSQL 17/18 增量备份的前置条件） ----

type lsnInterval struct {
	start uint64
	end   uint64
}

// mergeLSNIntervals 按时间线分组并合并相邻或重叠的 WAL Summary 区间
func mergeLSNIntervals(summaries []PGWALSummary) map[uint32][]lsnInterval {
	byTLI := make(map[uint32][]lsnInterval)
	for _, s := range summaries {
		if s.Timeline == 0 {
			continue
		}
		start, err1 := pgphysical.ParseLSN(s.StartLSN)
		end, err2 := pgphysical.ParseLSN(s.EndLSN)
		if err1 != nil || err2 != nil || end < start {
			continue
		}
		byTLI[s.Timeline] = append(byTLI[s.Timeline], lsnInterval{start: start, end: end})
	}
	for tli, list := range byTLI {
		slices.SortFunc(list, func(a, b lsnInterval) int {
			if a.start != b.start {
				if a.start < b.start {
					return -1
				}
				return 1
			}
			if a.end < b.end {
				return -1
			}
			if a.end > b.end {
				return 1
			}
			return 0
		})
		merged := list[:0]
		for _, iv := range list {
			if len(merged) == 0 || iv.start > merged[len(merged)-1].end {
				merged = append(merged, iv)
			} else if iv.end > merged[len(merged)-1].end {
				merged[len(merged)-1].end = iv.end
			}
		}
		byTLI[tli] = merged
	}
	return byTLI
}

// walSummaryCovers 校验服务端 pg_available_wal_summaries() 与 pg_get_wal_summarizer_state()
// 是否连续覆盖上一份 backup_manifest 的全部 WAL-Ranges（并延续至当前已汇总 LSN，避免中间存在空洞）。
func walSummaryCovers(info PGPhysicalInfo, manifest *pgphysical.ManifestInfo) (bool, string) {
	if manifest == nil || len(manifest.WALRanges) == 0 {
		return false, "参考备份清单缺少 WAL-Ranges"
	}
	byTLI := mergeLSNIntervals(info.WALSummaries)
	var summarizedLSN uint64
	if info.SummarizedLSN != "" && info.SummarizedLSN != "0/0" {
		if v, err := pgphysical.ParseLSN(info.SummarizedLSN); err == nil {
			summarizedLSN = v
		}
	}

	lastIdx := len(manifest.WALRanges) - 1
	var lastCoveredEnd uint64
	for i, r := range manifest.WALRanges {
		rStart, err := pgphysical.ParseLSN(r.StartLSN)
		if err != nil {
			return false, fmt.Sprintf("参考备份清单 Start-LSN 无效（%s）", r.StartLSN)
		}
		rEnd, err := pgphysical.ParseLSN(r.EndLSN)
		if err != nil {
			return false, fmt.Sprintf("参考备份清单 End-LSN 无效（%s）", r.EndLSN)
		}
		merged := byTLI[r.Timeline]
		if i == lastIdx {
			var latestEnd uint64
			if len(merged) > 0 {
				latestEnd = merged[len(merged)-1].end
			}
			// PG 17/18 在参考备份刚结束且尚未发生后续检查点时，summarized_lsn 会停留在 Start-LSN（严格小于 End-LSN）；
			// 此时只要 WAL summarizer 正在运行且同时间线不存在晚于 Start-LSN 的摘要（含新建集群尚无摘要），
			// pg_basebackup --incremental 会自行触发检查点并连续汇总 [Start-LSN, new_redo_lsn)，可直接增量。
			if info.SummarizerPID > 0 && info.SummarizedTLI == r.Timeline &&
				summarizedLSN > 0 && summarizedLSN == rStart && latestEnd <= rStart {
				lastCoveredEnd = rStart
				continue
			}
		}
		if len(info.WALSummaries) == 0 {
			return false, "服务端当前没有可用的 WAL Summary"
		}
		if len(merged) == 0 {
			return false, fmt.Sprintf("服务端缺少时间线 %d 的 WAL Summary", r.Timeline)
		}
		needEnd := rEnd
		if i == lastIdx {
			if info.SummarizerPID > 0 && info.SummarizedTLI == r.Timeline && summarizedLSN > rStart {
				needEnd = summarizedLSN
			} else if info.SummarizedTLI == r.Timeline && summarizedLSN > needEnd {
				needEnd = summarizedLSN
			}
			// 同时间线上若已有更靠后的摘要，必须从 rStart 连续覆盖到最新摘要末尾，不能存在中间空洞
			if latestEnd := merged[len(merged)-1].end; latestEnd > needEnd {
				needEnd = latestEnd
			}
		}
		covered := false
		for _, iv := range merged {
			if iv.start <= rStart && iv.end >= needEnd {
				covered = true
				if i == lastIdx {
					lastCoveredEnd = iv.end
				}
				break
			}
		}
		if !covered {
			return false, fmt.Sprintf("服务端 WAL Summary 未连续覆盖时间线 %d 上自 %s 起的 WAL 区间", r.Timeline, r.StartLSN)
		}
	}

	// 若已切换至新时间线，验证新时间线的 WAL Summary 从旧时间线覆盖末尾起连续覆盖到当前已汇总 LSN（不允许空洞）
	lastTLI := manifest.WALRanges[lastIdx].Timeline
	if info.SummarizedTLI > 0 && info.SummarizedTLI != lastTLI && summarizedLSN > 0 {
		merged := byTLI[info.SummarizedTLI]
		if len(merged) == 0 {
			return false, fmt.Sprintf("服务端新时间线 %d 缺少 WAL Summary", info.SummarizedTLI)
		}
		needNewEnd := summarizedLSN
		if latestEnd := merged[len(merged)-1].end; latestEnd > needNewEnd {
			needNewEnd = latestEnd
		}
		covered := false
		for _, iv := range merged {
			if iv.start <= lastCoveredEnd && iv.end >= needNewEnd {
				covered = true
				break
			}
		}
		if !covered {
			return false, fmt.Sprintf("服务端新时间线 %d 的 WAL Summary 未连续覆盖至 %s", info.SummarizedTLI, info.SummarizedLSN)
		}
	}
	return true, ""
}

// isSummarizerCatchingUp 判断真实 PG 实例的 WAL summarizer 进程是否正在追赶刚结束的参考备份 LSN
func isSummarizerCatchingUp(info PGPhysicalInfo, manifest *pgphysical.ManifestInfo) bool {
	if !strings.EqualFold(info.SummarizeWAL, "on") || info.SummarizerPID <= 0 || manifest == nil || len(manifest.WALRanges) == 0 {
		return false
	}
	last := manifest.WALRanges[len(manifest.WALRanges)-1]
	lastEnd, err := pgphysical.ParseLSN(last.EndLSN)
	if err != nil {
		return false
	}
	if info.SummarizedTLI == 0 {
		return true
	}
	if info.SummarizedTLI != last.Timeline {
		return false
	}
	var summarizedLSN uint64
	if info.SummarizedLSN != "" && info.SummarizedLSN != "0/0" {
		if v, err := pgphysical.ParseLSN(info.SummarizedLSN); err == nil {
			summarizedLSN = v
		}
	}
	return summarizedLSN < lastEnd
}
