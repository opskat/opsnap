//go:build integration

package integration

import (
	"context"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	// pgServerBinDir runner 镜像内安装的 PGDG PostgreSQL 18 服务端二进制目录
	pgServerBinDir = "/usr/lib/postgresql/18/bin"
)

// ---- 物理增量相关 API 请求与响应结构（不依赖 internal 包，与 runner.Dockerfile 构建上下文匹配） ----

type pgPhysRetentionInput struct {
	Preset string `json:"preset"`
	Days   int    `json:"days,omitempty"`
	Weeks  int    `json:"weeks,omitempty"`
	Months int    `json:"months,omitempty"`
}

type pgPhysAdvancedInput struct {
	TimeoutSec       int      `json:"timeout_sec,omitempty"`
	BandwidthKbps    int      `json:"bandwidth_kbps,omitempty"`
	Compression      string   `json:"compression,omitempty"`
	ExtraArgs        []string `json:"extra_args,omitempty"`
	FullIntervalDays *int     `json:"full_interval_days,omitempty"`
}

type pgPhysJobInput struct {
	ID         int64                `json:"id,omitempty"`
	Name       string               `json:"name"`
	SourceType string               `json:"source_type"`
	BackupMode string               `json:"backup_mode,omitempty"`
	ServerID   int64                `json:"server_id,omitempty"`
	ConnMode   string               `json:"conn_mode,omitempty"`
	DBHost     string               `json:"db_host,omitempty"`
	DBPort     int                  `json:"db_port,omitempty"`
	DBUser     string               `json:"db_user,omitempty"`
	DBPassword string               `json:"db_password,omitempty"`
	Databases  []string             `json:"databases,omitempty"`
	RepoID     int64                `json:"repo_id"`
	Schedule   scheduleInput        `json:"schedule"`
	Retention  pgPhysRetentionInput `json:"retention"`
	Advanced   pgPhysAdvancedInput  `json:"advanced"`
	Paused     bool                 `json:"paused"`
}

type pgPhysChainNode struct {
	ID          string `json:"id"`
	ShortID     string `json:"short_id"`
	Kind        string `json:"kind"`
	Seq         int    `json:"seq"`
	Time        int64  `json:"time"`
	RestoreTime int64  `json:"restore_time"`
	ArchiveSize int64  `json:"archive_size"`
	Path        string `json:"path"`
	Filename    string `json:"filename"`
}

type pgPhysInfo struct {
	Engine         string             `json:"engine"`
	Kind           string             `json:"kind"`
	ChainID        string             `json:"chain_id"`
	Seq            int                `json:"seq"`
	ParentID       string             `json:"parent_id"`
	Identity       string             `json:"identity"`
	RestoreTime    int64              `json:"restore_time"`
	ArchiveSize    int64              `json:"archive_size"`
	Path           string             `json:"path"`
	Filename       string             `json:"filename"`
	Recoverable    bool               `json:"recoverable"`
	BrokenReason   string             `json:"broken_reason"`
	Chain          []*pgPhysChainNode `json:"chain"`
	RestoreCommand string             `json:"restore_command"`
}

type pgPhysSnapshotItem struct {
	ID         string      `json:"id"`
	ShortID    string      `json:"short_id"`
	Time       int64       `json:"time"`
	Paths      []string    `json:"paths"`
	RunID      int64       `json:"run_id"`
	BytesAdded int64       `json:"bytes_added"`
	Reasons    []string    `json:"reasons"`
	Chain      *pgPhysInfo `json:"chain,omitempty"`
}

type pgPhysSnapshotList struct {
	JobName          string                `json:"job_name"`
	SourceType       string                `json:"source_type"`
	BackupMode       string                `json:"backup_mode"`
	FullIntervalDays int                   `json:"full_interval_days"`
	Snapshots        []*pgPhysSnapshotItem `json:"snapshots"`
}

func intPtr(v int) *int { return &v }

// testPostgresPhysical PostgreSQL 18 物理增量端到端集成测试入口：只验证替身覆盖不了的真实环境行为
// （真实 pg_basebackup 增量链与 pg_combinebackup 恢复、流式中断不留快照、真实 WAL Summary 空洞触发降级），
// 前置检查、清单原子性、保留与降级分支等由 internal 下的单测覆盖。
func (s *suite) testPostgresPhysical(t *testing.T) {
	s.verifyPGPhysicalTools(t)

	t.Run("chain_restore_and_point_in_time", s.testPGPhysicalChainRestore)
	t.Run("killed_midway_no_snapshot", s.testPGPhysicalKilledMidway)
	t.Run("wal_summary_gap_auto_full", s.testPGPhysicalWALSummaryGap)
}

// verifyPGPhysicalTools 校验 runner 内的 pg_basebackup / pg_combinebackup / pg_ctl / postgres 主版本与源库一致（PG 18）。
func (s *suite) verifyPGPhysicalTools(t *testing.T) {
	t.Helper()
	c := pgConnect(t, hostPostgres, "postgres")
	var serverMajor int
	check(t, c.QueryRow(context.Background(), "SELECT current_setting('server_version_num')::int / 10000").Scan(&serverMajor), "读取 PG 主版本")
	s.pgMajor = serverMajor
	if serverMajor < 17 {
		t.Fatalf("集成测试 PG 主版本为 %d，物理增量要求 >= 17", serverMajor)
	}
	majorRe := regexp.MustCompile(`\(PostgreSQL\)\s+(\d+)`)
	for _, bin := range []string{"pg_basebackup", "pg_combinebackup", "pg_ctl", "postgres"} {
		path := pgBin(t, bin)
		//nolint:gosec // 仅执行固定白名单的 PostgreSQL 二进制做版本检查
		out, err := exec.Command(path, "--version").CombinedOutput()
		check(t, err, "执行 %s --version：%s", bin, out)
		m := majorRe.FindStringSubmatch(string(out))
		if m == nil {
			t.Fatalf("无法解析 %s --version 输出：%s", bin, out)
		}
		gotMajor, _ := strconv.Atoi(m[1])
		if gotMajor != serverMajor {
			t.Fatalf("%s 主版本（%d）与源库主版本（%d）不一致，无法保证物理恢复兼容性", bin, gotMajor, serverMajor)
		}
	}
	// 确认内置 pg_basebackup 支持 --incremental
	//nolint:gosec // 固定命令参数
	helpOut, err := exec.Command(pgBin(t, "pg_basebackup"), "--help").CombinedOutput()
	check(t, err, "执行 pg_basebackup --help：%s", helpOut)
	if !strings.Contains(string(helpOut), "--incremental") {
		t.Fatalf("pg_basebackup --help 缺少 --incremental 参数")
	}
}

func pgBin(t testing.TB, name string) string {
	t.Helper()
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	candidate := filepath.Join(pgServerBinDir, name)
	if _, err := os.Stat(candidate); err == nil {
		return candidate
	}
	t.Fatalf("找不到 PostgreSQL 工具 %s（已检查 PATH 与 %s）", name, pgServerBinDir)
	return ""
}

// ---- 任务与快照 API 辅助 ----

func (s *suite) newPGPhysicalInput(t testing.TB, name string, repoID int64) pgPhysJobInput {
	t.Helper()
	return pgPhysJobInput{
		Name:       name,
		SourceType: "postgres",
		BackupMode: "incremental",
		ServerID:   s.target.ID,
		ConnMode:   "ssh",
		DBHost:     hostPostgres,
		DBPort:     5432,
		DBUser:     "postgres",
		DBPassword: env(t, "IT_PG_PASSWORD"),
		RepoID:     repoID,
		Schedule:   scheduleInput{Kind: "daily", Time: "03:00"},
		Retention:  pgPhysRetentionInput{Preset: "7d"},
		Advanced:   pgPhysAdvancedInput{FullIntervalDays: intPtr(7)},
		Paused:     true,
	}
}

func (s *suite) createPGPhysJob(t testing.TB, in pgPhysJobInput) *jobItem {
	t.Helper()
	var job jobItem
	s.api.mustCall(t, http.MethodPost, "/jobs", in, &job)
	return &job
}

func (s *suite) pgPhysSnapshots(t testing.TB, jobID int64) *pgPhysSnapshotList {
	t.Helper()
	var out pgPhysSnapshotList
	s.api.mustCall(t, http.MethodGet, fmt.Sprintf("/jobs/%d/snapshots", jobID), nil, &out)
	return &out
}

func (s *suite) pgPhysSnapshotOfRun(t testing.TB, jobID, runID int64) *pgPhysSnapshotItem {
	t.Helper()
	list := s.pgPhysSnapshots(t, jobID)
	var found []*pgPhysSnapshotItem
	for _, sn := range list.Snapshots {
		if sn.RunID == runID {
			found = append(found, sn)
		}
	}
	if len(found) != 1 {
		t.Fatalf("运行 %d 应恰好生成 1 个快照，实际 %d 个", runID, len(found))
	}
	return found[0]
}

// backupPGPhysicalOne 触发一次运行并等待完成，允许指定期望状态（"success" 或 "warning"），返回运行记录与对应快照。
func (s *suite) backupPGPhysicalOne(t *testing.T, jobID int64, wantStatus string) (*runItem, *pgPhysSnapshotItem) {
	t.Helper()
	run := s.api.runJob(t, jobID)
	if run.Status != wantStatus {
		t.Fatalf("运行 %d 期望状态 %s，实际 %s，原因 %q；日志：\n%s",
			run.ID, wantStatus, run.Status, run.Reason, s.api.runLog(t, run.ID))
	}
	return run, s.pgPhysSnapshotOfRun(t, jobID, run.ID)
}

// ---- 场景 1：全量 → 改数据 → 增量 → 再改数据 → 增量 → 逐节点下载 → pg_combinebackup 合并与全量直启 → 校验各节点时间点数据 ----

func (s *suite) testPGPhysicalChainRestore(t *testing.T) {
	repo, _, _ := s.newLocalRepo(t, "it-pg-phys-chain", "pg-phys-chain")
	job := s.createPGPhysJob(t, s.newPGPhysicalInput(t, "it-pg-phys-chain", repo.ID))

	// 准备时间点标记表，便于区分不同备份节点各自的数据视图
	c := pgConnect(t, hostPostgres, pgDB)
	pgExec(t, c,
		`DROP TABLE IF EXISTS physical_timeline`,
		`CREATE TABLE physical_timeline (stage text PRIMARY KEY, note text NOT NULL)`,
		`INSERT INTO physical_timeline(stage, note) VALUES ('full', 'at-full-backup')`,
		`CHECKPOINT`,
	)
	wantT0 := pgContent(t, hostPostgres)

	// 1. 全量备份 T0
	_, snapFull := s.backupPGPhysicalOne(t, job.ID, "success")
	if snapFull.Chain == nil || snapFull.Chain.Kind != "full" || snapFull.Chain.Seq != 1 || snapFull.Chain.ParentID != "" {
		t.Fatalf("首次物理备份应为全量 seq=1，实际 %+v", snapFull.Chain)
	}
	if !snapFull.Chain.Recoverable || len(snapFull.Chain.Chain) != 1 || snapFull.Chain.Engine != "pg-physical" ||
		!strings.HasSuffix(snapFull.Chain.Identity, "/"+strconv.Itoa(s.pgMajor)) {
		t.Fatalf("全量快照链状态异常：%+v", snapFull.Chain)
	}
	if strings.Contains(snapFull.Chain.RestoreCommand, "pg_combinebackup") {
		t.Fatalf("全量节点恢复步骤不应包含 pg_combinebackup：\n%s", snapFull.Chain.RestoreCommand)
	}
	if strings.Contains(snapFull.Chain.RestoreCommand, env(t, "IT_PG_PASSWORD")) {
		t.Fatal("恢复步骤中不得泄露数据库密码")
	}
	// 物理快照调用逻辑导出列表接口应返回明确错误
	var dummyExports any
	if err := s.api.call(http.MethodGet, fmt.Sprintf("/jobs/%d/snapshots/%s/exports", job.ID, snapFull.ID), nil, &dummyExports); err == nil {
		t.Fatal("物理快照调用 /exports 接口应返回不支持错误，实际成功")
	}

	// 2. 修改数据进入 T1，等待 WAL Summary 就绪后执行第 1 次增量
	pgExec(t, c,
		`INSERT INTO physical_timeline(stage, note) VALUES ('inc1', 'after-full')`,
		`INSERT INTO products(sku, name, price, created_at) VALUES ('SKU-PHYS-INC1', '增量1新增商品', 199.90, '2026-12-01T00:00:00Z')`,
		`DELETE FROM archive.old_products WHERE sku = 'OLD-001'`,
		`CHECKPOINT`,
	)
	pgWaitWALSummaryReady(t, hostPostgres)
	wantT1 := pgContent(t, hostPostgres)

	runInc1, snapInc1 := s.backupPGPhysicalOne(t, job.ID, "success")
	if snapInc1.Chain == nil || snapInc1.Chain.Kind != "inc" || snapInc1.Chain.Seq != 2 ||
		snapInc1.Chain.ParentID != snapFull.ID || snapInc1.Chain.ChainID != snapFull.Chain.ChainID {
		t.Fatalf("第二次物理备份应为同链增量 seq=2，实际 %+v；日志：\n%s", snapInc1.Chain, s.api.runLog(t, runInc1.ID))
	}
	if !snapInc1.Chain.Recoverable || len(snapInc1.Chain.Chain) != 2 {
		t.Fatalf("增量 1 链应完整且含 2 个节点：%+v", snapInc1.Chain)
	}
	if !strings.Contains(snapInc1.Chain.RestoreCommand, "pg_combinebackup") {
		t.Fatalf("增量节点恢复步骤应包含 pg_combinebackup：\n%s", snapInc1.Chain.RestoreCommand)
	}

	// 3. 再次修改数据进入 T2，执行第 2 次增量
	pgExec(t, c,
		`INSERT INTO physical_timeline(stage, note) VALUES ('inc2', 'after-inc1')`,
		`INSERT INTO products(sku, name, price, created_at) VALUES ('SKU-PHYS-INC2', '增量2新增商品', 299.90, '2026-12-02T00:00:00Z')`,
		`UPDATE products SET name = '增量2修改后的商品' WHERE sku = 'SKU-PHYS-INC1'`,
		`CHECKPOINT`,
	)
	pgWaitWALSummaryReady(t, hostPostgres)
	wantT2 := pgContent(t, hostPostgres)

	_, snapInc2 := s.backupPGPhysicalOne(t, job.ID, "success")
	if snapInc2.Chain == nil || snapInc2.Chain.Kind != "inc" || snapInc2.Chain.Seq != 3 ||
		snapInc2.Chain.ParentID != snapInc1.ID || snapInc2.Chain.ChainID != snapFull.Chain.ChainID {
		t.Fatalf("第三次物理备份应为同链增量 seq=3，实际 %+v", snapInc2.Chain)
	}
	if !snapInc2.Chain.Recoverable || len(snapInc2.Chain.Chain) != 3 {
		t.Fatalf("增量 2 链应完整且含 3 个节点：%+v", snapInc2.Chain)
	}

	// 4. 逐节点恢复并对比各时间点数据
	// 4a. 全量节点 T0：无需 pg_combinebackup，直接解压启动临时 PG 18
	t.Run("restore_full_standalone", func(t *testing.T) {
		got := s.restorePhysicalChainAndRead(t, job.ID, snapFull.Chain.Chain)
		sameContent(t, wantT0, got, map[string]int{"rows:public.products": 400, "rows:public.physical_timeline": 1})
		assertTimelineStages(t, got["rows:public.physical_timeline"], []string{"full"}, []string{"inc1", "inc2"})
	})

	// 4b. 增量 1 节点 T1：下载 [Full, Inc1] 并用 pg_combinebackup 合并，只包含到 T1 的数据（不含 T2）
	t.Run("restore_inc1_point_in_time", func(t *testing.T) {
		got := s.restorePhysicalChainAndRead(t, job.ID, snapInc1.Chain.Chain)
		sameContent(t, wantT1, got, map[string]int{"rows:public.products": 401, "rows:public.physical_timeline": 2})
		assertTimelineStages(t, got["rows:public.physical_timeline"], []string{"full", "inc1"}, []string{"inc2"})
	})

	// 4c. 增量 2 节点 T2：下载 [Full, Inc1, Inc2] 并用 pg_combinebackup 合并，包含到 T2 的全部数据
	t.Run("restore_inc2_point_in_time", func(t *testing.T) {
		got := s.restorePhysicalChainAndRead(t, job.ID, snapInc2.Chain.Chain)
		sameContent(t, wantT2, got, map[string]int{"rows:public.products": 402, "rows:public.physical_timeline": 3})
		assertTimelineStages(t, got["rows:public.physical_timeline"], []string{"full", "inc1", "inc2"}, nil)
	})
}

func assertTimelineStages(t *testing.T, rows, wantPresent, wantAbsent []string) {
	t.Helper()
	joined := strings.Join(rows, "\n")
	for _, w := range wantPresent {
		if !strings.Contains(joined, "("+w+",") {
			t.Fatalf("恢复节点应包含阶段 %q，实际行：%v", w, rows)
		}
	}
	for _, a := range wantAbsent {
		if strings.Contains(joined, "("+a+",") {
			t.Fatalf("恢复节点不应包含更晚阶段 %q，实际行：%v", a, rows)
		}
	}
}

// ---- 场景 2：中途杀掉 pg_basebackup 不留快照 ----

func (s *suite) testPGPhysicalKilledMidway(t *testing.T) {
	// 使用独立仓库 + 上传限速，确保 pg_basebackup 流式传输阶段有充足时间被精确观测并中途终止
	repo, repoDir, repoKey := s.newLocalRepo(t, "it-pg-phys-kill", "pg-phys-kill")
	in := s.newPGPhysicalInput(t, "it-pg-phys-kill", repo.ID)
	in.Advanced.BandwidthKbps = 128
	job := s.createPGPhysJob(t, in)

	// 异步触发运行
	var started struct {
		RunID int64 `json:"run_id"`
	}
	s.api.mustCall(t, http.MethodPost, fmt.Sprintf("/jobs/%d/run", job.ID), struct{}{}, &started)

	// 以 100ms 间隔轮询 pg_stat_progress_basebackup，确认已进入流式传输后再终止对应的 walsender 进程
	admin := pgConnect(t, hostPostgres, "postgres")
	var killedPID int32
	deadline := time.Now().Add(90 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		var pid int32
		var phase string
		var streamed int64
		err := admin.QueryRow(ctx, `SELECT pid, phase, backup_streamed FROM pg_stat_progress_basebackup WHERE backup_streamed > 0 LIMIT 1`).
			Scan(&pid, &phase, &streamed)
		if err != nil {
			cancel()
			lastErr = err
			time.Sleep(100 * time.Millisecond)
			continue
		}
		var ok bool
		err = admin.QueryRow(ctx, "SELECT pg_terminate_backend($1)", pid).Scan(&ok)
		cancel()
		if err != nil || !ok {
			lastErr = fmt.Errorf("pg_terminate_backend(%d) 失败：ok=%v err=%v", pid, ok, err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		killedPID = pid
		t.Logf("已在阶段 %q（已流式传输 %d 字节）终止 pg_basebackup 后端 pid=%d", phase, streamed, pid)
		break
	}
	if killedPID == 0 {
		t.Fatalf("未能中途终止 pg_basebackup：%v", lastErr)
	}

	// 等待运行结束并确认失败且不留任何快照
	run := s.waitRunDone(t, started.RunID)
	log := s.api.runLog(t, run.ID)
	if run.Status != "failed" {
		t.Fatalf("中途杀掉 pg_basebackup 后运行应为 failed，实际 %s；日志：\n%s", run.Status, log)
	}
	if n := len(s.pgPhysSnapshots(t, job.ID).Snapshots); n != 0 {
		t.Fatalf("失败运行不应在 opsnap 中留下快照，实际 %d 个；日志：\n%s", n, log)
	}
	for _, tag := range []string{fmt.Sprintf("run:%d", run.ID), fmt.Sprintf("job:%d", job.ID)} {
		if snaps := resticSnapshots(t, repoDir, repoKey, tag); len(snaps) != 0 {
			t.Fatalf("直接打开 restic 仓库仍看到带 %s 标签的残余快照：%v", tag, snaps)
		}
	}
}

// ---- 场景 3：真实 WAL Summary 覆盖空洞触发自动全量（缺清单与 summarize_wal=off 由单测用替身覆盖） ----

func (s *suite) testPGPhysicalWALSummaryGap(t *testing.T) {
	repo, _, _ := s.newLocalRepo(t, "it-pg-phys-fallback", "pg-phys-fallback")
	job := s.createPGPhysJob(t, s.newPGPhysicalInput(t, "it-pg-phys-fallback", repo.ID))

	_, fullBeforeGap := s.backupPGPhysicalOne(t, job.ID, "success")
	pgWaitWALSummaryReady(t, hostPostgres)
	admin := pgConnect(t, hostPostgres, "postgres")

	// 关闭 summarize_wal 期间临时把 wal_keep_size 设为 0 并连续两次切 WAL + CHECKPOINT 回收旧 WAL 段，
	// 随后还原 wal_keep_size 并重新开启 summarize_wal 切 WAL + CHECKPOINT，
	// 确定性构造真实 WAL Summary 覆盖空洞（避免 PG 18 从 wal_keep_size 保留的旧 WAL 自动追平）
	t.Cleanup(func() { pgResetSystemParam(t, hostPostgres, "wal_keep_size") })
	pgSetSystemParam(t, hostPostgres, "summarize_wal", "off")
	pgSetSystemParam(t, hostPostgres, "wal_keep_size", "0")
	waitFor(t, "PostgreSQL WAL Summarizer 退出", 30*time.Second, func(ctx context.Context) error {
		var pid int
		if err := admin.QueryRow(ctx, "SELECT COALESCE(summarizer_pid, 0) FROM pg_get_wal_summarizer_state()").Scan(&pid); err != nil {
			return err
		}
		if pid != 0 {
			return fmt.Errorf("WAL Summarizer 仍在运行（pid=%d）", pid)
		}
		return nil
	})
	for range 2 {
		pgExec(t, admin, "SELECT pg_current_xact_id()", "SELECT pg_switch_wal()", "CHECKPOINT")
	}

	pgResetSystemParam(t, hostPostgres, "wal_keep_size")
	pgSetSystemParam(t, hostPostgres, "summarize_wal", "on")
	waitFor(t, "PostgreSQL WAL Summarizer 启动", 30*time.Second, func(ctx context.Context) error {
		var pid int
		if err := admin.QueryRow(ctx, "SELECT COALESCE(summarizer_pid, 0) FROM pg_get_wal_summarizer_state()").Scan(&pid); err != nil {
			return err
		}
		if pid == 0 {
			return errors.New("WAL Summarizer 尚未启动")
		}
		return nil
	})
	pgExec(t, admin, "SELECT pg_current_xact_id()", "SELECT pg_switch_wal()", "CHECKPOINT")
	pgWaitWALSummaryReady(t, hostPostgres)

	runGap, fullAfterGap := s.backupPGPhysicalOne(t, job.ID, "success")
	if fullAfterGap.Chain == nil || fullAfterGap.Chain.Kind != "full" ||
		fullAfterGap.Chain.Seq != 1 || fullAfterGap.Chain.ChainID == fullBeforeGap.Chain.ChainID {
		t.Fatalf("WAL Summary 覆盖空洞时应自动开新链全量，实际 %+v", fullAfterGap.Chain)
	}
	if log := s.api.runLog(t, runGap.ID); !strings.Contains(log, "WAL Summary") {
		t.Fatalf("WAL Summary 缺失降级日志应说明 WAL Summary 原因：\n%s", log)
	}

	pgWaitWALSummaryReady(t, hostPostgres)
	_, incRecovered := s.backupPGPhysicalOne(t, job.ID, "success")
	if incRecovered.Chain == nil || incRecovered.Chain.Kind != "inc" || incRecovered.Chain.ParentID != fullAfterGap.ID {
		t.Fatalf("自动全量重建新链后下一次应恢复增量，实际 %+v", incRecovered.Chain)
	}
}

// ---- 物理链下载、合并与临时 PostgreSQL 18 实例恢复辅助 ----

// restorePhysicalChainAndRead 按链顺序经下载接口逐节点拉取归档、校验下载名与大小、
// 全量直启或经 pg_combinebackup 合并后在隔离临时 PostgreSQL 18 实例上启动并读取 inventory 内容。
func (s *suite) restorePhysicalChainAndRead(t *testing.T, jobID int64, chain []*pgPhysChainNode) map[string][]string {
	t.Helper()
	if len(chain) == 0 {
		t.Fatal("恢复链为空")
	}

	// 在 /tmp 下创建 0755 父目录，保证切换为 postgres 用户时可遍历到子目录
	workDir, err := os.MkdirTemp("", "opsnap-pg-restore-*")
	check(t, err, "创建物理恢复临时目录")
	check(t, os.Chmod(workDir, 0o755), "设置恢复临时目录权限")
	t.Cleanup(func() { _ = os.RemoveAll(workDir) })

	stepDirs := make([]string, len(chain))
	seenNames := make(map[string]bool, len(chain))
	for i, node := range chain {
		if node.Filename == "" || !strings.HasSuffix(node.Filename, ".tar") {
			t.Fatalf("链节点 %d 下载文件名异常：%q", i, node.Filename)
		}
		if seenNames[node.Filename] {
			t.Fatalf("链内下载文件名重复：%q", node.Filename)
		}
		seenNames[node.Filename] = true

		tarBytes := s.downloadPhysicalNode(t, jobID, node)
		tarPath := filepath.Join(workDir, node.Filename)
		check(t, os.WriteFile(tarPath, tarBytes, 0o600), "写入下载归档 %s", node.Filename)

		stepDir := filepath.Join(workDir, fmt.Sprintf("step-%d", i+1))
		check(t, os.MkdirAll(stepDir, 0o700), "创建解压目录")
		//nolint:gosec // tarPath 与 stepDir 均来自本测试创建的私有临时目录
		out, err := exec.Command("tar", "-xf", tarPath, "-C", stepDir).CombinedOutput()
		check(t, err, "解压物理快照 %s：%s", node.Filename, out)
		stepDirs[i] = stepDir
	}

	var dataDir string
	if len(chain) == 1 && chain[0].Kind == "full" {
		// 全量节点无需 pg_combinebackup，直接以解压目录启动
		dataDir = stepDirs[0]
	} else {
		dataDir = filepath.Join(workDir, "combined-data")
		args := make([]string, 0, 2+len(stepDirs))
		args = append(args, "-o", dataDir)
		args = append(args, stepDirs...)
		//nolint:gosec // pgCombineBin 为白名单定位的 pg_combinebackup，参数均为私有临时目录
		out, err := exec.Command(pgBin(t, "pg_combinebackup"), args...).CombinedOutput()
		check(t, err, "pg_combinebackup 合并失败：%s", out)
	}

	// 按恢复步骤清理生产信号文件并调整属主/权限
	_ = os.Remove(filepath.Join(dataDir, "standby.signal"))
	_ = os.Remove(filepath.Join(dataDir, "recovery.signal"))
	pgUID, pgGID := lookupUserIDs(t, "postgres")
	chownTree(t, dataDir, pgUID, pgGID)
	check(t, os.Chmod(dataDir, 0o700), "设置数据目录权限 0700")

	sockDir := filepath.Join(workDir, "sock")
	check(t, os.MkdirAll(sockDir, 0o700), "创建临时 PG socket 目录")
	check(t, os.Chown(sockDir, pgUID, pgGID), "移交 socket 目录属主")

	logFile := filepath.Join(workDir, "pg-temp.log")
	check(t, os.WriteFile(logFile, nil, 0o600), "创建临时 PG 日志文件")
	check(t, os.Chown(logFile, pgUID, pgGID), "移交日志文件属主")

	port := allocLocalPort(t)
	pgCtl := pgBin(t, "pg_ctl")
	pgOpts := fmt.Sprintf(
		"-c listen_addresses=127.0.0.1 -c port=%d -c unix_socket_directories='%s' -c archive_mode=off -c archive_command='' -c restore_command='' -c ssl=off -c summarize_wal=off",
		port, sockDir,
	)

	startCmd := exec.Command(pgCtl, "-D", dataDir, "-l", logFile, "-w", "-t", "60", "-o", pgOpts, "start") //nolint:gosec // 临时目录与白名单 pg_ctl
	startCmd.Env = pgUserEnv()
	startCmd.SysProcAttr = &syscall.SysProcAttr{
		Credential: &syscall.Credential{Uid: uint32(pgUID), Gid: uint32(pgGID)},
	}
	if out, err := startCmd.CombinedOutput(); err != nil {
		pgLog, _ := os.ReadFile(logFile) //nolint:gosec // 私有临时日志文件
		t.Fatalf("启动临时 PostgreSQL 18 实例失败：%v\npg_ctl 输出：%s\npg.log：\n%s", err, out, pgLog)
	}
	t.Cleanup(func() {
		stopCmd := exec.Command(pgCtl, "-D", dataDir, "-m", "immediate", "-w", "stop") //nolint:gosec // 临时目录与白名单 pg_ctl
		stopCmd.Env = pgUserEnv()
		stopCmd.SysProcAttr = &syscall.SysProcAttr{
			Credential: &syscall.Credential{Uid: uint32(pgUID), Gid: uint32(pgGID)},
		}
		_ = stopCmd.Run()
	})

	return pgContentAt(t, "127.0.0.1", port)
}

func (s *suite) downloadPhysicalNode(t *testing.T, jobID int64, node *pgPhysChainNode) []byte {
	t.Helper()
	q := url.Values{"path": []string{node.Path}}
	base := fmt.Sprintf("/jobs/%d/snapshots/%s/download", jobID, node.ID)
	s.api.mustCall(t, http.MethodGet, base+"/check?"+q.Encode(), nil, nil)
	hdr, body, err := s.api.download(base, q)
	check(t, err, "下载物理快照节点 %s（%s）", node.ShortID, node.Path)
	if len(body) == 0 {
		t.Fatalf("下载物理快照节点 %s 得到空文件", node.ShortID)
	}
	if node.ArchiveSize > 0 && int64(len(body)) != node.ArchiveSize {
		t.Fatalf("下载物理快照 %s 长度 %d，与列表报告归档大小 %d 不一致", node.ShortID, len(body), node.ArchiveSize)
	}
	cd := hdr.Get("Content-Disposition")
	_, params, err := mime.ParseMediaType(cd)
	check(t, err, "解析物理快照 %s 的 Content-Disposition %q", node.ShortID, cd)
	if params["filename"] != node.Filename {
		t.Fatalf("下载响应文件名 %q 与快照链节点 Filename %q 不一致", params["filename"], node.Filename)
	}
	return body
}

func (s *suite) waitRunDone(t testing.TB, runID int64) *runItem {
	t.Helper()
	deadline := time.Now().Add(10 * time.Minute)
	for time.Now().Before(deadline) {
		var run runItem
		s.api.mustCall(t, http.MethodGet, fmt.Sprintf("/runs/%d", runID), nil, &run)
		if run.Status != "running" {
			return &run
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("运行 %d 10 分钟内没有结束", runID)
	return nil
}

// ---- 恢复辅助：临时数据目录属主与端口 ----

func lookupUserIDs(t testing.TB, name string) (int, int) {
	t.Helper()
	u, err := user.Lookup(name)
	check(t, err, "查找系统用户 %s", name)
	uid, err := strconv.Atoi(u.Uid)
	check(t, err, "解析 %s uid", name)
	gid, err := strconv.Atoi(u.Gid)
	check(t, err, "解析 %s gid", name)
	return uid, gid
}

func chownTree(t testing.TB, root string, uid, gid int) {
	t.Helper()
	err := filepath.WalkDir(root, func(p string, _ os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		//nolint:gosec // 仅递归修改本测试在私有临时目录中解压/合并的数据目录属主
		return os.Lchown(p, uid, gid)
	})
	check(t, err, "递归修改 %s 属主为 %d:%d", root, uid, gid)
}

func pgUserEnv() []string {
	return []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin:" + pgServerBinDir,
		"USER=postgres",
		"LOGNAME=postgres",
		"HOME=/var/lib/postgresql",
		"LC_ALL=C.UTF-8",
		"LANG=C.UTF-8",
	}
}

func allocLocalPort(t testing.TB) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	check(t, err, "分配本机临时端口")
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}
