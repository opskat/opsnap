package run_svc

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/opskat/opsnap/internal/model/entity/job_entity"
	"github.com/opskat/opsnap/internal/pkg/cmdbuild"
	"github.com/opskat/opsnap/internal/pkg/pgphysical"
	"github.com/opskat/opsnap/internal/pkg/secret"
	"github.com/opskat/opsnap/internal/repository/job_repo"
)

const (
	// fullIntervalDriftMargin 全量间隔防漂移余量：满 N*24h - 5m 即触发全量，避免定时任务每次稍晚几秒而推迟一天
	fullIntervalDriftMargin = 5 * time.Minute
	// warnSummarizeWALOff 持久性配置失效（summarize_wal=off）降级全量时的运行警告文案
	warnSummarizeWALOff = "服务端未开启 summarize_wal，已改做全量，请重新开启以恢复增量"
	// walSummarizerWaitAttempts 真实 PG 刚完成前一次备份时等待 WAL summarizer 落盘的最大轮询次数
	walSummarizerWaitAttempts = 5
	// walSummarizerWaitInterval 等待 WAL summarizer 落盘的轮询间隔
	walSummarizerWaitInterval = 200 * time.Millisecond
)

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
	// PendingLSN pg_get_wal_summarizer_state() 返回的待汇总 LSN
	PendingLSN string
	// SummarizerPID pg_get_wal_summarizer_state() 返回的 WAL summarizer 后台进程 PID（0 表示未运行）
	SummarizerPID int
}

// inspectPGPhysical 通过 pgx 连接 PostgreSQL 采集集群标识、主版本、summarize_wal 与 WAL Summary 状态
func inspectPGPhysical(ctx context.Context, conn cmdbuild.DBConn) (PGPhysicalInfo, error) {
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
		COALESCE(pending_lsn::text, ''),
		COALESCE(summarizer_pid, 0)
	FROM pg_get_wal_summarizer_state()`).
		Scan(&tli, &info.SummarizedLSN, &info.PendingLSN, &info.SummarizerPID)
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

// pgPhysicalPlan 一次 PostgreSQL 物理备份的决策结果
type pgPhysicalPlan struct {
	meta             pgphysical.Meta
	rawPrevManifest  []byte
	prevManifestInfo *pgphysical.ManifestInfo
	// logMsg 决策日志（普通说明或降级原因）
	logMsg string
	// isDowngrade 本次从增量降级为全量（用于决定日志级别）
	isDowngrade bool
	// walSummaryInsufficient 因 WAL Summary 尚未覆盖而降级（用于判断是否值得短暂等待 WAL summarizer 落盘）
	walSummaryInsufficient bool
	// warning 持久性配置失效（summarize_wal=off）降级时产生的运行告警
	warning string
}

// committedPGManifest 在主密钥轮换读锁保护下原子读取并解密的已提交清单
type committedPGManifest struct {
	rec       *job_entity.JobPGManifest
	raw       []byte
	decodeErr error
}

// loadCommittedPGManifest 与主密钥轮换互斥地读取并解密任务最新一份已提交清单，
// 避免在读出密文与解密之间被主密钥轮换替换导致误判清单损坏。
func loadCommittedPGManifest(ctx context.Context, jobID int64) (*committedPGManifest, error) {
	endRead := secret.BeginWrite()
	defer endRead()
	rec, err := job_repo.Job().LatestCommittedPGManifest(ctx, jobID)
	if err != nil || rec == nil {
		return nil, err
	}
	raw, decErr := rec.DecodeManifest()
	return &committedPGManifest{rec: rec, raw: raw, decodeErr: decErr}, nil
}

// stagePGManifest 与主密钥轮换互斥地加密并暂存物理备份清单，避免写入已被轮换淘汰的旧主密钥密文。
func stagePGManifest(ctx context.Context, rec *job_entity.JobPGManifest, rawManifest []byte) error {
	endWrite := secret.BeginWrite()
	defer endWrite()
	if err := rec.SetManifest(rawManifest); err != nil {
		return fmt.Errorf("加密压缩备份清单失败：%w", err)
	}
	if err := job_repo.Job().StagePGManifest(ctx, rec); err != nil {
		return fmt.Errorf("暂存备份清单失败：%w", err)
	}
	return nil
}

// newChainID 生成新的物理备份链标识（满足 pgphysical 链标识格式要求）
func newChainID(now time.Time) (string, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("生成物理备份链标识失败：%w", err)
	}
	return fmt.Sprintf("ch-%s-%s", now.UTC().Format("20060102T150405Z"), hex.EncodeToString(b[:])), nil
}

// newFullPlan 构造开启新链的全量物理备份计划
func newFullPlan(now time.Time, info PGPhysicalInfo, logMsg string, isDowngrade bool, warning string) (pgPhysicalPlan, error) {
	chainID, err := newChainID(now)
	if err != nil {
		return pgPhysicalPlan{}, err
	}
	return pgPhysicalPlan{
		meta: pgphysical.Meta{
			Kind:     pgphysical.KindFull,
			ChainID:  chainID,
			Seq:      1,
			SystemID: info.SystemID,
			PGMajor:  info.PGMajor,
		},
		logMsg:      logMsg,
		isDowngrade: isDowngrade,
		warning:     warning,
	}, nil
}

// choosePGPhysicalPlan 按 spec 规定的 6 条顺序决定本次执行全量还是增量，并在应做增量时完成 SQL 预检。
// validSnaps 必须已排除失败运行的残余快照。
func choosePGPhysicalPlan(
	now time.Time,
	fullIntervalDays int,
	info PGPhysicalInfo,
	validSnaps []repoSnapshot,
	loaded *committedPGManifest,
) (pgPhysicalPlan, error) {
	physNodes := make(map[string]pgphysical.Meta)
	snapByID := make(map[string]repoSnapshot)
	for _, sn := range validSnaps {
		meta, isPhys, _ := pgphysical.ParseTags(sn.tags)
		if !isPhys {
			continue
		}
		physNodes[sn.id] = meta
		snapByID[sn.id] = sn
	}

	// 1. 目标存储位置里没有成功的物理快照 → 全量，开新链
	if len(physNodes) == 0 {
		return newFullPlan(now, info, "目标存储位置暂无成功的物理快照，执行全量备份", false, "")
	}

	// 3（前置检查）：本地没有已提交的上一份清单 → 全量，开新链
	if loaded == nil || loaded.rec == nil {
		return newFullPlan(now, info, "增量不可用，已改做全量：本地没有可用的上一份备份清单", true, "")
	}
	committed := loaded.rec

	// 2. 集群标识或 PostgreSQL 主版本与已有链不一致 → 全量，开新链
	if committed.SystemID != info.SystemID || committed.PGMajor != info.PGMajor {
		return newFullPlan(now, info,
			fmt.Sprintf("集群标识或 PostgreSQL 主版本发生变化（由 %s/PG%d 变为 %s/PG%d），开启新链执行全量备份",
				committed.SystemID, committed.PGMajor, info.SystemID, info.PGMajor),
			false, "")
	}

	// 3. 已提交清单对应的快照在当前目标存储位置中不存在，或祖先链不完整，或清单不可用 → 全量，开新链
	refMeta, exists := physNodes[committed.SnapshotID]
	if !exists {
		return newFullPlan(now, info,
			fmt.Sprintf("增量不可用，已改做全量：上一份物理快照 %s 在当前存储位置中不存在", committed.SnapshotID),
			true, "")
	}
	if !refMeta.Valid || refMeta.SystemID != info.SystemID || refMeta.PGMajor != info.PGMajor ||
		refMeta.ChainID != committed.ChainID || refMeta.Seq != committed.Seq {
		return newFullPlan(now, info,
			fmt.Sprintf("增量不可用，已改做全量：上一份物理快照 %s 的链元数据与当前集群或本地记录不一致", committed.SnapshotID),
			true, "")
	}
	chain := pgphysical.ResolveChain(committed.SnapshotID, physNodes)
	if !chain.Complete || len(chain.Order) == 0 {
		return newFullPlan(now, info,
			fmt.Sprintf("增量不可用，已改做全量：上一份物理快照 %s 的祖先链不完整（%v）", committed.SnapshotID, chain.Err),
			true, "")
	}
	if loaded.decodeErr != nil {
		return newFullPlan(now, info,
			fmt.Sprintf("增量不可用，已改做全量：解密解压上一份备份清单失败（%v）", loaded.decodeErr),
			true, "")
	}
	rawPrev := loaded.raw
	prevInfo, err := pgphysical.ParseManifest(rawPrev)
	if err != nil {
		return newFullPlan(now, info,
			fmt.Sprintf("增量不可用，已改做全量：上一份备份清单无效（%v）", err),
			true, "")
	}
	if prevInfo.SystemID != info.SystemID {
		return newFullPlan(now, info,
			fmt.Sprintf("增量不可用，已改做全量：上一份备份清单集群标识（%s）与当前集群（%s）不一致", prevInfo.SystemID, info.SystemID),
			true, "")
	}

	// 4 & 5. 全量间隔：0 表示不自动全量；N > 0 时距链起点全量开始时间已满 N*24h - 5m → 全量，开新链
	if fullIntervalDays > 0 {
		rootSnap := snapByID[chain.Order[0]]
		rootStart := rootSnap.startTime()
		threshold := time.Duration(fullIntervalDays)*24*time.Hour - fullIntervalDriftMargin
		if !rootStart.IsZero() && now.Sub(rootStart) >= threshold {
			return newFullPlan(now, info,
				fmt.Sprintf("距当前链全量备份开始时间已满全量间隔（%d 天），开启新链执行全量备份", fullIntervalDays),
				false, "")
		}
	}

	// 6. 本次按规则应做增量：执行 SQL 预检（summarize_wal 与 WAL Summary 覆盖）
	if !strings.EqualFold(info.SummarizeWAL, "on") {
		return newFullPlan(now, info, warnSummarizeWALOff, true, warnSummarizeWALOff)
	}
	if ok, reason := walSummaryCovers(info, prevInfo); !ok {
		plan, ferr := newFullPlan(now, info, fmt.Sprintf("增量不可用，已改做全量：%s", reason), true, "")
		if ferr != nil {
			return pgPhysicalPlan{}, ferr
		}
		plan.walSummaryInsufficient = true
		plan.prevManifestInfo = prevInfo
		return plan, nil
	}

	return pgPhysicalPlan{
		meta: pgphysical.Meta{
			Kind:     pgphysical.KindInc,
			ChainID:  refMeta.ChainID,
			Seq:      refMeta.Seq + 1,
			ParentID: committed.SnapshotID,
			SystemID: info.SystemID,
			PGMajor:  info.PGMajor,
		},
		rawPrevManifest:  rawPrev,
		prevManifestInfo: prevInfo,
		logMsg:           fmt.Sprintf("执行物理增量备份（链 %s，第 %d 节，参考快照 %s）", refMeta.ChainID, refMeta.Seq+1, committed.SnapshotID),
	}, nil
}

// exportPGPhysical 执行 PostgreSQL 物理全量/增量备份、SQL 预检、回滚核验降级与清单暂存。
func (e *execution) exportPGPhysical(ctx context.Context) (string, error) {
	if e.s.d.Self == "" {
		return "", errors.New("无法确定 opsnap 可执行文件路径，无法启动物理备份转发")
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
	info, err := e.s.d.InspectPGPhysical(ctx, dbConn)
	if err != nil {
		return "", err
	}
	if info.PGMajor < pgphysical.MinPGMajor {
		return "", fmt.Errorf("PostgreSQL 服务端主版本为 %d，物理增量备份需要 PostgreSQL %d 及以上", info.PGMajor, pgphysical.MinPGMajor)
	}
	if info.SystemID == "" {
		return "", errors.New("未能获取 PostgreSQL 集群系统标识（system_identifier）")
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

	committed, err := loadCommittedPGManifest(ctx, e.job.ID)
	if err != nil {
		return "", fmt.Errorf("读取本地备份清单失败：%w", err)
	}

	// 若真实 PG 的 WAL summarizer 正在追赶刚完成的参考备份，短暂等待它落盘以避免误判降级
	info, plan, err := e.selectPGPhysicalPlan(ctx, dbConn, info, part.valid, committed)
	if err != nil {
		return "", err
	}

	if plan.isDowngrade {
		e.log.warnf("%s", plan.logMsg)
	} else {
		e.log.infof("%s", plan.logMsg)
	}

	tmpDir, err := os.MkdirTemp("", "opsnap-pg-physical-*")
	if err != nil {
		return "", fmt.Errorf("创建物理备份临时目录失败：%w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	backupFailed, outTail, runErr := e.runPGPhysicalBackup(ctx, dbConn, info, plan, tmpDir, "out.manifest")
	if runErr == nil {
		return plan.warning, nil
	}

	// 只有增量备份命令本身失败且非超时/手动停止时，才检查是否满足降级为全量的前置条件；
	// 快照已生成后的清单读取/校验/暂存失败属于完整性故障，直接失败回滚
	if !backupFailed || plan.meta.Kind != pgphysical.KindInc || ctx.Err() != nil {
		return "", runErr
	}

	downgrade, reason, downgradeWarn, updatedInfo := e.classifyPGIncFailure(ctx, dbConn, info, plan.prevManifestInfo, outTail)
	if !downgrade {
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
	if downgradeWarn != "" {
		downgradeLog = downgradeWarn
	} else {
		downgradeLog = fmt.Sprintf("增量不可用，已改做全量：%s", reason)
	}
	e.log.warnf("%s", downgradeLog)

	fullPlan, err := newFullPlan(e.now(), updatedInfo, downgradeLog, true, downgradeWarn)
	if err != nil {
		return "", err
	}
	if _, _, fullErr := e.runPGPhysicalBackup(ctx, dbConn, updatedInfo, fullPlan, tmpDir, "out-full.manifest"); fullErr != nil {
		return "", fullErr
	}
	return fullPlan.warning, nil
}

// selectPGPhysicalPlan 执行全量/增量选择；若真实 PG 的 WAL summarizer 刚落后于参考备份，短暂等待后重查一次
func (e *execution) selectPGPhysicalPlan(
	ctx context.Context,
	dbConn cmdbuild.DBConn,
	info PGPhysicalInfo,
	validSnaps []repoSnapshot,
	committed *committedPGManifest,
) (PGPhysicalInfo, pgPhysicalPlan, error) {
	plan, err := choosePGPhysicalPlan(e.now(), e.job.FullIntervalDays, info, validSnaps, committed)
	if err != nil {
		return info, pgPhysicalPlan{}, err
	}
	if !plan.walSummaryInsufficient || plan.prevManifestInfo == nil {
		return info, plan, nil
	}
	prevInfo := plan.prevManifestInfo
	for range walSummarizerWaitAttempts {
		if !isSummarizerCatchingUp(info, prevInfo) {
			break
		}
		select {
		case <-ctx.Done():
			return info, pgPhysicalPlan{}, context.Cause(ctx)
		case <-time.After(walSummarizerWaitInterval):
		}
		refreshed, rerr := e.s.d.InspectPGPhysical(ctx, dbConn)
		if rerr != nil {
			return info, pgPhysicalPlan{}, rerr
		}
		info = refreshed
		plan, err = choosePGPhysicalPlan(e.now(), e.job.FullIntervalDays, info, validSnaps, committed)
		if err != nil {
			return info, pgPhysicalPlan{}, err
		}
		if plan.meta.Kind == pgphysical.KindInc {
			return info, plan, nil
		}
	}
	return info, plan, nil
}

// runPGPhysicalBackup 执行一次 pg_basebackup -> pg-basebackup-wrap -> restic backup --stdin-from-command，
// 成功后校验截获的 backup_manifest 并暂存（Committed=false）到本地数据库。
// backupFailed 为真表示备份命令本身执行失败（而非快照生成后的清单读取/校验/暂存失败）。
func (e *execution) runPGPhysicalBackup(
	ctx context.Context,
	dbConn cmdbuild.DBConn,
	info PGPhysicalInfo,
	plan pgPhysicalPlan,
	tmpDir string,
	outName string,
) (backupFailed bool, outTail string, err error) {
	if err := plan.meta.Validate(); err != nil {
		return false, "", fmt.Errorf("物理备份链元数据无效：%w", err)
	}

	var prevManifestPath string
	if plan.meta.Kind == pgphysical.KindInc {
		prevManifestPath = filepath.Join(tmpDir, "prev.manifest")
		if err := os.WriteFile(prevManifestPath, plan.rawPrevManifest, 0o600); err != nil {
			return false, "", fmt.Errorf("写入临时参考备份清单失败：%w", err)
		}
	}

	outManifestPath := filepath.Join(tmpDir, outName)
	_ = os.Remove(outManifestPath)

	bbCmd, err := cmdbuild.PgBasebackup(cmdbuild.PgBasebackupSpec{
		Conn:                dbConn,
		IncrementalManifest: prevManifestPath,
	})
	if err != nil {
		return false, "", fmt.Errorf("构造 pg_basebackup 命令失败：%w", err)
	}
	wrapCmd := pgphysical.WrapCommand(e.s.d.Self, outManifestPath, bbCmd)
	tags := append(e.tags(), pgphysical.FormatTags(plan.meta)...)
	cmd, err := cmdbuild.ResticBackupStdin(e.repo, cmdbuild.StdinBackup{
		Filename: pgphysical.SnapshotPath,
		Tags:     tags,
		Command:  wrapCmd,
	})
	if err != nil {
		return false, "", fmt.Errorf("构造 restic 物理备份命令失败：%w", err)
	}

	label := "物理全量备份"
	if plan.meta.Kind == pgphysical.KindInc {
		label = "物理增量备份"
	}
	snapID, outTail, err := e.backupWithOutput(ctx, cmd, label)
	if err != nil {
		return true, outTail, err
	}

	// 读取并校验包装子命令截获的 backup_manifest
	rawManifest, err := os.ReadFile(outManifestPath) // #nosec G304 -- 本次运行在私有临时目录生成的清单文件
	if err != nil {
		return false, outTail, fmt.Errorf("读取截获的 backup_manifest 失败：%w", err)
	}
	parsed, err := pgphysical.ParseManifest(rawManifest)
	if err != nil {
		return false, outTail, fmt.Errorf("校验截获的 backup_manifest 失败：%w", err)
	}
	if parsed.SystemID != info.SystemID {
		return false, outTail, fmt.Errorf("截获的 backup_manifest 集群标识（%s）与当前集群（%s）不一致", parsed.SystemID, info.SystemID)
	}

	nowUnix := e.now().Unix()
	rec := &job_entity.JobPGManifest{
		JobID:      e.job.ID,
		SnapshotID: snapID,
		ChainID:    plan.meta.ChainID,
		Seq:        plan.meta.Seq,
		SystemID:   plan.meta.SystemID,
		PGMajor:    plan.meta.PGMajor,
		Createtime: nowUnix,
		Updatetime: nowUnix,
	}
	if err := stagePGManifest(ctx, rec, rawManifest); err != nil {
		return false, outTail, err
	}
	e.stagedManifestSnapID = snapID
	return false, outTail, nil
}

// classifyPGIncFailure 判断增量 pg_basebackup 失败是否属于可降级的前置条件失败（而非网络/认证/超时/WAL 回收等运行期错误）。
// 优先通过 SQL 复检判定，不依赖服务端本地化错误文案；仅在复检正常连接后辅以客户端英文错误特征判断。
func (e *execution) classifyPGIncFailure(
	ctx context.Context,
	dbConn cmdbuild.DBConn,
	prevInfo PGPhysicalInfo,
	prevManifest *pgphysical.ManifestInfo,
	output string,
) (downgrade bool, reason, warn string, updated PGPhysicalInfo) {
	updated = prevInfo
	if ctx.Err() != nil {
		return false, "", "", updated
	}
	lower := strings.ToLower(output)
	// 网络断连、认证失败、wal_keep_size 不足导致 WAL 被回收等运行期错误绝不降级
	for _, runtimeMarker := range []string{
		"has already been removed",
		"could not connect",
		"connection to server",
		"authentication failed",
		"password authentication",
		"ssl error",
		"permission denied",
		"broken pipe",
		"timeout",
	} {
		if strings.Contains(lower, runtimeMarker) {
			return false, "", "", updated
		}
	}

	// 通过 SQL 复检确认数据库仍可达，并直接检查 summarize_wal / 集群标识 / WAL Summary 状态
	reInfo, err := e.s.d.InspectPGPhysical(ctx, dbConn)
	if err != nil {
		// 复检连不上数据库：说明是网络或认证等运行期故障，不降级
		return false, "", "", updated
	}
	updated = reInfo
	if reInfo.PGMajor < pgphysical.MinPGMajor || reInfo.SystemID == "" {
		return false, "", "", updated
	}
	if !strings.EqualFold(reInfo.SummarizeWAL, "on") {
		return true, warnSummarizeWALOff, warnSummarizeWALOff, updated
	}
	if reInfo.SystemID != prevInfo.SystemID || reInfo.PGMajor != prevInfo.PGMajor {
		return true, "集群标识或 PostgreSQL 主版本发生变化", "", updated
	}
	if ok, walReason := walSummaryCovers(reInfo, prevManifest); !ok {
		return true, walReason, "", updated
	}

	// pg_basebackup 客户端消息固定为 LC_ALL=C 英文；兜底识别参考清单/增量前置错误
	if strings.Contains(lower, "summarize_wal") || strings.Contains(lower, "unless wal summarization is enabled") {
		return true, warnSummarizeWALOff, warnSummarizeWALOff, updated
	}
	if strings.Contains(lower, "wal summar") ||
		strings.Contains(lower, "could not parse backup manifest") ||
		strings.Contains(lower, "not valid for incremental") ||
		(strings.Contains(lower, "manifest") && (strings.Contains(lower, "invalid") ||
			strings.Contains(lower, "corrupt") ||
			strings.Contains(lower, "checksum") ||
			strings.Contains(lower, "system identifier"))) {
		return true, "参考备份清单或 WAL Summary 不可用于增量备份", "", updated
	}
	return false, "", "", updated
}
