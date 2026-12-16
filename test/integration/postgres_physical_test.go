//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"
	"gorm.io/gorm"
)

const (
	// opsnapDataDir runner 共享挂载的 opsnap /data 目录，用于模拟本地清单缺失场景
	opsnapDataDir = "/opsnap-data"
	// pgCustomTablespaceDir postgres 容器内预建的自定义表空间空目录（属主 postgres:postgres，0700）
	pgCustomTablespaceDir = "/tmp/it-custom-ts"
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

type pgPhysCheckItem struct {
	Key     string `json:"key"`
	Label   string `json:"label"`
	OK      bool   `json:"ok"`
	Warning bool   `json:"warning"`
	Skipped bool   `json:"skipped"`
	Reason  string `json:"reason"`
	Fix     string `json:"fix"`
}

type pgPhysTestResponse struct {
	OK     bool               `json:"ok"`
	Checks []*pgPhysCheckItem `json:"checks"`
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
	Kind           string             `json:"kind"`
	ChainID        string             `json:"chain_id"`
	Seq            int                `json:"seq"`
	ParentID       string             `json:"parent_id"`
	SystemID       string             `json:"system_id"`
	PGMajor        int                `json:"pg_major"`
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
	Physical   *pgPhysInfo `json:"physical,omitempty"`
}

type pgPhysSnapshotList struct {
	JobName          string                `json:"job_name"`
	SourceType       string                `json:"source_type"`
	BackupMode       string                `json:"backup_mode"`
	FullIntervalDays int                   `json:"full_interval_days"`
	Snapshots        []*pgPhysSnapshotItem `json:"snapshots"`
}

func intPtr(v int) *int { return &v }

// testPostgresPhysical PostgreSQL 18 物理增量端到端集成测试入口，按顺序覆盖全部物理增量、恢复、降级、锁与前置检查场景。
func (s *suite) testPostgresPhysical(t *testing.T) {
	s.verifyPGPhysicalTools(t)

	t.Run("preflight_checks", s.testPGPhysicalPreflightChecks)
	t.Run("chain_restore_and_point_in_time", s.testPGPhysicalChainRestore)
	t.Run("killed_midway_no_snapshot", s.testPGPhysicalKilledMidway)
	t.Run("missing_manifest_and_wal_summary_auto_full", s.testPGPhysicalAutoFullFallback)
	t.Run("rollback_lock_hard_fail", s.testPGPhysicalRollbackLock)
	t.Run("retention_ancestor_protection_and_logical_expiry", s.testPGPhysicalRetention)
	t.Run("repo_switch_and_deleted_ancestor_auto_full", s.testPGPhysicalRepoSwitchAndDeletedAncestor)
}

// verifyPGPhysicalTools 校验 runner 内的 pg_basebackup / pg_combinebackup / pg_ctl / postgres 主版本与源库一致（PG 18）。
func (s *suite) verifyPGPhysicalTools(t *testing.T) {
	t.Helper()
	c := pgConnect(t, hostPostgres, "postgres")
	var serverMajor int
	check(t, c.QueryRow(context.Background(), "SELECT current_setting('server_version_num')::int / 10000").Scan(&serverMajor), "读取 PG 主版本")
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
		BackupMode: "physical",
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

func (s *suite) updatePGPhysJob(t testing.TB, jobID int64, in pgPhysJobInput) *jobItem {
	t.Helper()
	var job jobItem
	s.api.mustCall(t, http.MethodPut, fmt.Sprintf("/jobs/%d", jobID), in, &job)
	return &job
}

func (s *suite) testPGPhysConn(t testing.TB, in pgPhysJobInput) *pgPhysTestResponse {
	t.Helper()
	var resp pgPhysTestResponse
	s.api.mustCall(t, http.MethodPost, "/jobs/test", in, &resp)
	return &resp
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

func findCheck(t testing.TB, resp *pgPhysTestResponse, key string) *pgPhysCheckItem {
	t.Helper()
	for _, c := range resp.Checks {
		if c.Key == key {
			return c
		}
	}
	t.Fatalf("测试连接响应缺少检查项 %q：%+v", key, resp.Checks)
	return nil
}

// ---- 场景 1：物理模式前置连接检查（含正常、wal_keep_size=0 警告、自定义表空间拒绝、客户端主版本低于服务端拒绝） ----

func (s *suite) testPGPhysicalPreflightChecks(t *testing.T) {
	in := s.newPGPhysicalInput(t, "it-pg-phys-preflight", s.local.ID)

	// 1. 正常物理环境：全部检查项通过且无警告
	resp := s.testPGPhysConn(t, in)
	if !resp.OK {
		t.Fatalf("正常 PG 18 物理环境测试连接应通过：%+v", resp.Checks)
	}
	for _, key := range []string{"ssh", "db_reach", "db_auth", "pg_version", "pg_client", "pg_wal_level", "pg_replication", "pg_summarize_wal", "pg_tablespaces", "pg_wal_keep_size", "repo"} {
		c := findCheck(t, resp, key)
		if !c.OK || c.Warning || c.Skipped {
			t.Fatalf("正常环境下检查项 %s 应为通过且无警告，实际 %+v", key, c)
		}
	}

	// 2. wal_keep_size=0 返回警告态但不阻断 TestResponse.OK
	t.Run("wal_keep_size_warning", func(t *testing.T) {
		pgSetSystemParam(t, hostPostgres, "wal_keep_size", "0")
		t.Cleanup(func() { pgResetSystemParam(t, hostPostgres, "wal_keep_size") })

		r := s.testPGPhysConn(t, in)
		if !r.OK {
			t.Fatalf("wal_keep_size=0 仅标警告态，不应阻断 TestResponse.OK：%+v", r.Checks)
		}
		wk := findCheck(t, r, "pg_wal_keep_size")
		if !wk.OK || !wk.Warning || wk.Fix == "" {
			t.Fatalf("pg_wal_keep_size 应返回 ok=true, warning=true 且带修复命令，实际 %+v", wk)
		}
	})

	// 3. 自定义表空间拒绝检查
	t.Run("custom_tablespace_rejected", func(t *testing.T) {
		admin := pgConnect(t, hostPostgres, "postgres")
		pgExec(t, admin, "DROP TABLESPACE IF EXISTS it_custom_ts")
		pgExec(t, admin, fmt.Sprintf("CREATE TABLESPACE it_custom_ts LOCATION '%s'", pgCustomTablespaceDir))
		t.Cleanup(func() {
			c := pgConnect(t, hostPostgres, "postgres")
			pgExec(t, c, "DROP TABLESPACE IF EXISTS it_custom_ts")
		})

		r := s.testPGPhysConn(t, in)
		if r.OK {
			t.Fatalf("存在自定义表空间时测试连接应失败：%+v", r.Checks)
		}
		ts := findCheck(t, r, "pg_tablespaces")
		if ts.OK || !strings.Contains(ts.Reason, "it_custom_ts") {
			t.Fatalf("pg_tablespaces 应失败并指出 it_custom_ts，实际 %+v", ts)
		}
	})

	// 4. 客户端主版本低于服务端拒绝检查（runner 在 edge 内网起一个报告 PG 99.0 的最小 PG v3 协议服务端）
	t.Run("client_major_lower_than_server_rejected", func(t *testing.T) {
		edgeIP := runnerEdgeIP(t)
		port := startFakePGServer(t, edgeIP, 990000, "99.0")
		fakeIn := s.newPGPhysicalInput(t, "it-pg-phys-ver-mismatch", s.local.ID)
		fakeIn.ConnMode = "direct"
		fakeIn.ServerID = 0
		fakeIn.DBHost = edgeIP
		fakeIn.DBPort = port

		r := s.testPGPhysConn(t, fakeIn)
		if r.OK {
			t.Fatalf("客户端主版本低于服务端（PG 99）时测试连接应失败：%+v", r.Checks)
		}
		ver := findCheck(t, r, "pg_version")
		if !ver.OK {
			t.Fatalf("服务端为 PG 99 时 pg_version 应通过，实际 %+v", ver)
		}
		cli := findCheck(t, r, "pg_client")
		if cli.OK || !strings.Contains(cli.Reason, "低于服务端主版本") || !strings.Contains(cli.Reason, "99") {
			t.Fatalf("pg_client 应因主版本低于服务端 99 而失败，实际 %+v", cli)
		}
	})
}

// ---- 场景 2：全量 → 改数据 → 增量 → 再改数据 → 增量 → 逐节点下载 → pg_combinebackup 合并与全量直启 → 校验各节点时间点数据 ----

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
	if snapFull.Physical == nil || snapFull.Physical.Kind != "full" || snapFull.Physical.Seq != 1 || snapFull.Physical.ParentID != "" {
		t.Fatalf("首次物理备份应为全量 seq=1，实际 %+v", snapFull.Physical)
	}
	if !snapFull.Physical.Recoverable || len(snapFull.Physical.Chain) != 1 || snapFull.Physical.PGMajor < 18 {
		t.Fatalf("全量快照链状态异常：%+v", snapFull.Physical)
	}
	if strings.Contains(snapFull.Physical.RestoreCommand, "pg_combinebackup") {
		t.Fatalf("全量节点恢复步骤不应包含 pg_combinebackup：\n%s", snapFull.Physical.RestoreCommand)
	}
	if strings.Contains(snapFull.Physical.RestoreCommand, env(t, "IT_PG_PASSWORD")) {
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

	_, snapInc1 := s.backupPGPhysicalOne(t, job.ID, "success")
	if snapInc1.Physical == nil || snapInc1.Physical.Kind != "inc" || snapInc1.Physical.Seq != 2 ||
		snapInc1.Physical.ParentID != snapFull.ID || snapInc1.Physical.ChainID != snapFull.Physical.ChainID {
		t.Fatalf("第二次物理备份应为同链增量 seq=2，实际 %+v", snapInc1.Physical)
	}
	if !snapInc1.Physical.Recoverable || len(snapInc1.Physical.Chain) != 2 {
		t.Fatalf("增量 1 链应完整且含 2 个节点：%+v", snapInc1.Physical)
	}
	if !strings.Contains(snapInc1.Physical.RestoreCommand, "pg_combinebackup") {
		t.Fatalf("增量节点恢复步骤应包含 pg_combinebackup：\n%s", snapInc1.Physical.RestoreCommand)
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
	if snapInc2.Physical == nil || snapInc2.Physical.Kind != "inc" || snapInc2.Physical.Seq != 3 ||
		snapInc2.Physical.ParentID != snapInc1.ID || snapInc2.Physical.ChainID != snapFull.Physical.ChainID {
		t.Fatalf("第三次物理备份应为同链增量 seq=3，实际 %+v", snapInc2.Physical)
	}
	if !snapInc2.Physical.Recoverable || len(snapInc2.Physical.Chain) != 3 {
		t.Fatalf("增量 2 链应完整且含 3 个节点：%+v", snapInc2.Physical)
	}

	// 4. 逐节点恢复并对比各时间点数据
	// 4a. 全量节点 T0：无需 pg_combinebackup，直接解压启动临时 PG 18
	t.Run("restore_full_standalone", func(t *testing.T) {
		got := s.restorePhysicalChainAndRead(t, job.ID, snapFull.Physical.Chain)
		sameContent(t, wantT0, got, map[string]int{"rows:public.products": 400, "rows:public.physical_timeline": 1})
		assertTimelineStages(t, got["rows:public.physical_timeline"], []string{"full"}, []string{"inc1", "inc2"})
	})

	// 4b. 增量 1 节点 T1：下载 [Full, Inc1] 并用 pg_combinebackup 合并，只包含到 T1 的数据（不含 T2）
	t.Run("restore_inc1_point_in_time", func(t *testing.T) {
		got := s.restorePhysicalChainAndRead(t, job.ID, snapInc1.Physical.Chain)
		sameContent(t, wantT1, got, map[string]int{"rows:public.products": 401, "rows:public.physical_timeline": 2})
		assertTimelineStages(t, got["rows:public.physical_timeline"], []string{"full", "inc1"}, []string{"inc2"})
	})

	// 4c. 增量 2 节点 T2：下载 [Full, Inc1, Inc2] 并用 pg_combinebackup 合并，包含到 T2 的全部数据
	t.Run("restore_inc2_point_in_time", func(t *testing.T) {
		got := s.restorePhysicalChainAndRead(t, job.ID, snapInc2.Physical.Chain)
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

// ---- 场景 3：中途杀掉 pg_basebackup 不留快照 ----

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

// ---- 场景 4：缺少本地清单 / WAL Summary 缺失或 summarize_wal=off 触发自动全量 ----

func (s *suite) testPGPhysicalAutoFullFallback(t *testing.T) {
	repo, _, _ := s.newLocalRepo(t, "it-pg-phys-fallback", "pg-phys-fallback")
	job := s.createPGPhysJob(t, s.newPGPhysicalInput(t, "it-pg-phys-fallback", repo.ID))

	// 4a. 先建立 Full -> Inc，再删除本地 SQLite 中该任务的备份清单，确认下次自动开新链做全量
	_, full1 := s.backupPGPhysicalOne(t, job.ID, "success")
	pgWaitWALSummaryReady(t, hostPostgres)
	_, inc1 := s.backupPGPhysicalOne(t, job.ID, "success")
	if inc1.Physical == nil || inc1.Physical.Kind != "inc" {
		t.Fatalf("前置增量应为 inc，实际 %+v", inc1.Physical)
	}

	deleteLocalPGManifest(t, job.ID)

	runNoManifest, fullAfterMissing := s.backupPGPhysicalOne(t, job.ID, "success")
	if fullAfterMissing.Physical == nil || fullAfterMissing.Physical.Kind != "full" ||
		fullAfterMissing.Physical.Seq != 1 || fullAfterMissing.Physical.ChainID == full1.Physical.ChainID {
		t.Fatalf("缺少本地清单后应自动开新链全量，实际 %+v", fullAfterMissing.Physical)
	}
	if log := s.api.runLog(t, runNoManifest.ID); !strings.Contains(log, "本地没有可用的上一份备份清单") {
		t.Fatalf("缺少本地清单降级日志应说明原因：\n%s", log)
	}

	// 4b. summarize_wal=off 触发自动全量并记运行警告
	pgSetSystemParam(t, hostPostgres, "summarize_wal", "off")
	t.Cleanup(func() {
		pgSetSystemParam(t, hostPostgres, "summarize_wal", "on")
		pgWaitWALSummaryReady(t, hostPostgres)
	})

	runOff, fullWhenOff := s.backupPGPhysicalOne(t, job.ID, "warning")
	if fullWhenOff.Physical == nil || fullWhenOff.Physical.Kind != "full" ||
		fullWhenOff.Physical.Seq != 1 || fullWhenOff.Physical.ChainID == fullAfterMissing.Physical.ChainID {
		t.Fatalf("summarize_wal=off 时应降级开新链全量，实际 %+v", fullWhenOff.Physical)
	}
	if !strings.Contains(runOff.Reason, "summarize_wal") {
		t.Fatalf("summarize_wal=off 降级警告原因应提及 summarize_wal，实际 %q", runOff.Reason)
	}

	// 4c. WAL Summary 覆盖存在缺口（summarize_wal=on 但存在未覆盖空洞）触发自动全量
	pgSetSystemParam(t, hostPostgres, "summarize_wal", "on")
	pgWaitWALSummaryReady(t, hostPostgres)
	_, fullBeforeExpire := s.backupPGPhysicalOne(t, job.ID, "success")
	admin := pgConnect(t, hostPostgres, "postgres")

	// 通过关闭 summarize_wal 期间临时将 wal_keep_size 设为 0 并连续两次切 WAL + CHECKPOINT 回收旧 WAL 段，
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
	var afterBackupLSN string
	check(t, admin.QueryRow(context.Background(), "SELECT pg_current_wal_lsn()::text").Scan(&afterBackupLSN), "读取关闭 summarize_wal 时的 LSN")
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

	// 校验 summarize_wal=on 且 pg_available_wal_summaries() 在 afterBackupLSN 处确实存在覆盖空洞：
	// 既有位于 afterBackupLSN 之后的新摘要，又没有任何摘要跨过 afterBackupLSN，从而无法从上次备份起点连续覆盖到最新摘要末尾
	var hasGap bool
	check(t, admin.QueryRow(context.Background(), `SELECT
		current_setting('summarize_wal') = 'on'
		AND EXISTS (SELECT 1 FROM pg_available_wal_summaries() WHERE start_lsn > $1::pg_lsn)
		AND NOT EXISTS (SELECT 1 FROM pg_available_wal_summaries() WHERE start_lsn <= $1::pg_lsn AND end_lsn > $1::pg_lsn)`,
		afterBackupLSN,
	).Scan(&hasGap), "校验 WAL Summary 缺口")
	if !hasGap {
		var summaries []string
		rows, rerr := admin.Query(context.Background(), "SELECT tli::text || ':' || start_lsn::text || '-' || end_lsn::text FROM pg_available_wal_summaries() ORDER BY tli, start_lsn")
		if rerr == nil {
			for rows.Next() {
				var item string
				if rows.Scan(&item) == nil {
					summaries = append(summaries, item)
				}
			}
			rows.Close()
		}
		t.Fatalf("未能构造覆盖 %s 的真实 WAL Summary 缺口，当前摘要：%v", afterBackupLSN, summaries)
	}

	runGap, fullAfterGap := s.backupPGPhysicalOne(t, job.ID, "success")
	if fullAfterGap.Physical == nil || fullAfterGap.Physical.Kind != "full" ||
		fullAfterGap.Physical.Seq != 1 || fullAfterGap.Physical.ChainID == fullBeforeExpire.Physical.ChainID {
		t.Fatalf("WAL Summary 缺失覆盖区间时应自动开新链全量，实际 %+v", fullAfterGap.Physical)
	}
	if log := s.api.runLog(t, runGap.ID); !strings.Contains(log, "WAL Summary") {
		t.Fatalf("WAL Summary 缺失降级日志应说明 WAL Summary 原因：\n%s", log)
	}

	// 验证自动全量重建新链后紧接着可以正常增量
	pgWaitWALSummaryReady(t, hostPostgres)
	_, incRecovered := s.backupPGPhysicalOne(t, job.ID, "success")
	if incRecovered.Physical == nil || incRecovered.Physical.Kind != "inc" || incRecovered.Physical.ParentID != fullAfterGap.ID {
		t.Fatalf("自动全量重建新链后下一次应恢复增量，实际 %+v", incRecovered.Physical)
	}
}

// ---- 场景 5：回滚撞锁不降级硬失败 ----

func (s *suite) testPGPhysicalRollbackLock(t *testing.T) {
	repo, repoDir, repoKey := s.newLocalRepo(t, "it-pg-phys-lock", "pg-phys-lock")

	// 启动经 runner edge 内网转发到真实 postgres:5432 的协议感知代理，精确在增量失败后的复检窗口加真实 restic 独占锁
	edgeIP := runnerEdgeIP(t)
	proxy := startPGProxy(t, edgeIP, hostPostgres+":5432")
	t.Cleanup(func() {
		pgSetSystemParam(t, hostPostgres, "summarize_wal", "on")
		pgWaitWALSummaryReady(t, hostPostgres)
	})

	in := s.newPGPhysicalInput(t, "it-pg-phys-lock", repo.ID)
	in.ConnMode = "direct"
	in.ServerID = 0
	in.DBHost = edgeIP
	in.DBPort = proxy.port
	job := s.createPGPhysJob(t, in)

	// 先通过代理完成首次全量并确保 WAL Summary 覆盖，这样第二次运行会规划为增量
	_, fullSnap := s.backupPGPhysicalOne(t, job.ID, "success")
	pgWaitWALSummaryReady(t, hostPostgres)

	var lockStop func()
	var lockMu sync.Mutex
	t.Cleanup(func() {
		lockMu.Lock()
		fn := lockStop
		lockMu.Unlock()
		if fn != nil {
			fn()
		}
	})

	pgPassword := env(t, "IT_PG_PASSWORD")
	proxy.armRollbackLock(
		func() error {
			// pg_basebackup 复制连接到达时关闭 summarize_wal，使增量 pg_basebackup 因可降级前置条件失败
			return setPGParamNoT(hostPostgres, pgPassword, "summarize_wal", "off")
		},
		func() error {
			// classifyPGIncFailure 的 SQL 复检到达时，对 repoDir 持有真实的 restic 独占锁，
			// 使随后的 rollbackWithStatus() 查询/清理撞锁失败并中止降级
			stop, err := holdResticExclusiveLockNoT(repoDir, repoKey)
			if err != nil {
				return err
			}
			lockMu.Lock()
			lockStop = stop
			lockMu.Unlock()
			return nil
		},
	)

	run := s.api.runJob(t, job.ID)
	check(t, proxy.err(), "回滚撞锁代理钩子执行失败")
	log := s.api.runLog(t, run.ID)
	if run.Status != "failed" {
		t.Fatalf("回滚撞锁时必须中止降级并硬失败，实际状态 %s，原因 %q；日志：\n%s", run.Status, run.Reason, log)
	}
	if !strings.Contains(log, "中止降级") && !strings.Contains(run.Reason, "中止降级") {
		t.Fatalf("回滚撞锁日志或失败原因应包含「中止降级」，原因 %q；日志：\n%s", run.Reason, log)
	}
	// 确认没有降级生成新的全量快照，仓库里仍只有最初的 fullSnap
	snaps := resticSnapshots(t, repoDir, repoKey, fmt.Sprintf("job:%d", job.ID))
	if len(snaps) != 1 || !strings.HasPrefix(snaps[0], fullSnap.ID[:8]) {
		t.Fatalf("回滚撞锁后不应降级写入新快照，期望仅剩 %s，实际 %v；日志：\n%s", fullSnap.ID[:8], snaps, log)
	}
}

// ---- 场景 6：链感知保留清理（祖先保护 + 淘汰旧逻辑分组 + 清理后恢复 + 新链取代后释放旧链） ----

func (s *suite) testPGPhysicalRetention(t *testing.T) {
	repo, repoDir, repoKey := s.newLocalRepo(t, "it-pg-phys-ret", "pg-phys-ret")

	// 1. 先建为逻辑导出任务，保留规则 custom(days=1)：同一天仅保留 1 份运行槽位
	in := s.newPGPhysicalInput(t, "it-pg-phys-ret", repo.ID)
	in.BackupMode = "logical"
	in.Databases = []string{pgDB}
	in.Retention = pgPhysRetentionInput{Preset: "custom", Days: 1}
	job := s.createPGPhysJob(t, in)

	_, logicalSnap := s.backupPGPhysicalOne(t, job.ID, "success")
	if logicalSnap.Physical != nil {
		t.Fatalf("逻辑模式下生成的快照不应带 physical 元数据：%+v", logicalSnap)
	}

	// 2. 切换为物理模式并运行首次全量 P1：跨模式共享运行槽位，旧逻辑快照应被淘汰
	in.BackupMode = "physical"
	s.updatePGPhysJob(t, job.ID, in)
	_, p1 := s.backupPGPhysicalOne(t, job.ID, "success")
	if p1.Physical == nil || p1.Physical.Kind != "full" {
		t.Fatalf("切换物理模式后首次备份应为 full，实际 %+v", p1.Physical)
	}
	afterSwitch := s.pgPhysSnapshots(t, job.ID).Snapshots
	for _, sn := range afterSwitch {
		if sn.ID == logicalSnap.ID {
			t.Fatalf("切换物理模式并完成新全量后，同日旧逻辑快照 %s 应被淘汰，实际仍存在", logicalSnap.ID)
		}
	}
	if len(afterSwitch) != 1 || afterSwitch[0].ID != p1.ID {
		t.Fatalf("淘汰旧逻辑后应只剩 P1（%s），实际 %d 个", p1.ID, len(afterSwitch))
	}

	// 3. 修改数据并连续做两次增量 P2、P3：策略仅选中最新 P3（daily），但 P1 与 P2 必须因被依赖而受保护
	c := pgConnect(t, hostPostgres, pgDB)
	pgExec(t, c,
		`CREATE TABLE IF NOT EXISTS physical_timeline (stage text PRIMARY KEY, note text NOT NULL)`,
		`INSERT INTO physical_timeline(stage, note) VALUES ('ret-p2', 'retention-inc1') ON CONFLICT (stage) DO UPDATE SET note = EXCLUDED.note`,
		`CHECKPOINT`,
	)
	pgWaitWALSummaryReady(t, hostPostgres)
	_, p2 := s.backupPGPhysicalOne(t, job.ID, "success")
	if p2.Physical == nil || p2.Physical.Kind != "inc" || p2.Physical.ParentID != p1.ID {
		t.Fatalf("P2 应为依赖 P1 的增量，实际 %+v", p2.Physical)
	}

	pgExec(t, c,
		`INSERT INTO physical_timeline(stage, note) VALUES ('ret-p3', 'retention-inc2') ON CONFLICT (stage) DO UPDATE SET note = EXCLUDED.note`,
		`CHECKPOINT`,
	)
	pgWaitWALSummaryReady(t, hostPostgres)
	wantP3 := pgContent(t, hostPostgres)
	_, p3 := s.backupPGPhysicalOne(t, job.ID, "success")
	if p3.Physical == nil || p3.Physical.Kind != "inc" || p3.Physical.ParentID != p2.ID {
		t.Fatalf("P3 应为依赖 P2 的增量，实际 %+v", p3.Physical)
	}

	byID := map[string]*pgPhysSnapshotItem{}
	for _, sn := range s.pgPhysSnapshots(t, job.ID).Snapshots {
		byID[sn.ID] = sn
	}
	if len(byID) != 3 {
		t.Fatalf("保留清理后 P1/P2 必须受祖先保护与 P3 一同留存，期望 3 个快照，实际 %d 个", len(byID))
	}
	if !slices.Contains(byID[p3.ID].Reasons, "daily") {
		t.Fatalf("最新增量 P3 应因 daily 保留，实际 reasons=%v", byID[p3.ID].Reasons)
	}
	for _, ancID := range []string{p1.ID, p2.ID} {
		if !slices.Equal(byID[ancID].Reasons, []string{"dependency"}) {
			t.Fatalf("祖先快照 %s 应仅因被后续增量依赖而保留（reasons=[dependency]），实际 %v", ancID, byID[ancID].Reasons)
		}
	}

	// 4. 用保留清理后的链恢复 P3，确认被保留时间点数据完整可恢复
	gotP3 := s.restorePhysicalChainAndRead(t, job.ID, byID[p3.ID].Physical.Chain)
	sameContent(t, wantP3, gotP3, map[string]int{"rows:public.products": 400})

	// 5. 删除本地清单触发全新链 P4 后，旧链 P1/P2/P3 不再被任何保留节点依赖，应全部清理
	deleteLocalPGManifest(t, job.ID)
	_, p4 := s.backupPGPhysicalOne(t, job.ID, "success")
	if p4.Physical == nil || p4.Physical.Kind != "full" || p4.Physical.ChainID == p1.Physical.ChainID {
		t.Fatalf("P4 应为新链全量，实际 %+v", p4.Physical)
	}
	remaining := s.pgPhysSnapshots(t, job.ID).Snapshots
	if len(remaining) != 1 || remaining[0].ID != p4.ID {
		t.Fatalf("新链 P4 建立后无依赖的旧链 P1/P2/P3 应被清理，实际剩余 %d 个", len(remaining))
	}
	if rawSnaps := resticSnapshots(t, repoDir, repoKey, fmt.Sprintf("job:%d", job.ID)); len(rawSnaps) != 1 {
		t.Fatalf("直接打开 restic 仓库应仅剩 P4 一个快照，实际 %v", rawSnaps)
	}
}

// ---- 场景 7：外部删除祖先与换存储位置均强制触发自动全量 ----

func (s *suite) testPGPhysicalRepoSwitchAndDeletedAncestor(t *testing.T) {
	repoA, repoADir, repoAKey := s.newLocalRepo(t, "it-pg-phys-a", "pg-phys-a")
	repoB, repoBDir, repoBKey := s.newLocalRepo(t, "it-pg-phys-b", "pg-phys-b")

	in := s.newPGPhysicalInput(t, "it-pg-phys-switch", repoA.ID)
	job := s.createPGPhysJob(t, in)

	// 在 repoA 中建立 Full(S1) -> Inc(S2)
	_, s1 := s.backupPGPhysicalOne(t, job.ID, "success")
	pgWaitWALSummaryReady(t, hostPostgres)
	_, s2 := s.backupPGPhysicalOne(t, job.ID, "success")
	if s2.Physical == nil || s2.Physical.Kind != "inc" || s2.Physical.ParentID != s1.ID {
		t.Fatalf("S2 应为依赖 S1 的增量，实际 %+v", s2.Physical)
	}

	// 7a. 外部直接用 restic forget 删除祖先全量快照 S1
	resticForgetAsOpsnap(t, repoADir, repoAKey, s1.ID)

	// 验证 S2 在快照列表中被标为不可恢复且不生成完整恢复命令
	var s2After *pgPhysSnapshotItem
	for _, sn := range s.pgPhysSnapshots(t, job.ID).Snapshots {
		if sn.ID == s2.ID {
			s2After = sn
		}
	}
	if s2After == nil || s2After.Physical == nil || s2After.Physical.Recoverable ||
		s2After.Physical.BrokenReason == "" || s2After.Physical.RestoreCommand != "" {
		t.Fatalf("外部删除祖先 S1 后，S2 应标为不可恢复且恢复命令为空，实际 %+v", s2After)
	}

	// 下一次运行必须检测到祖先链不完整，自动开新链全量 S3
	_, s3 := s.backupPGPhysicalOne(t, job.ID, "success")
	if s3.Physical == nil || s3.Physical.Kind != "full" || s3.Physical.Seq != 1 ||
		s3.Physical.ChainID == s1.Physical.ChainID || !s3.Physical.Recoverable {
		t.Fatalf("外部删祖先后下一次备份应自动开新链全量，实际 %+v", s3.Physical)
	}

	// 7b. 将任务切换到新存储位置 repoB，下一次运行必须强制执行全量 S4
	in.RepoID = repoB.ID
	s.updatePGPhysJob(t, job.ID, in)

	_, s4 := s.backupPGPhysicalOne(t, job.ID, "success")
	if s4.Physical == nil || s4.Physical.Kind != "full" || s4.Physical.Seq != 1 ||
		s4.Physical.ChainID == s3.Physical.ChainID || !s4.Physical.Recoverable {
		t.Fatalf("切换存储位置到 repoB 后首次备份应强制全量，实际 %+v", s4.Physical)
	}
	if snapsB := resticSnapshots(t, repoBDir, repoBKey, fmt.Sprintf("job:%d", job.ID)); len(snapsB) != 1 {
		t.Fatalf("repoB 中应已有 1 个新全量快照，实际 %v", snapsB)
	}

	// 切换仓库完成全量后，再运行一次应正常基于 S4 做增量 S5
	pgWaitWALSummaryReady(t, hostPostgres)
	_, s5 := s.backupPGPhysicalOne(t, job.ID, "success")
	if s5.Physical == nil || s5.Physical.Kind != "inc" || s5.Physical.ParentID != s4.ID || s5.Physical.ChainID != s4.Physical.ChainID {
		t.Fatalf("repoB 全量后下一次备份应正常增量，实际 %+v", s5.Physical)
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

// ---- 系统与辅助工具：SQLite 清单删除、restic 锁/删除、临时端口、用户属主 ----

// deleteLocalPGManifest 删除 opsnap SQLite 数据库中指定任务的已提交备份清单，用于模拟本地清单缺失。
func deleteLocalPGManifest(t testing.TB, jobID int64) {
	t.Helper()
	dbPath := filepath.Join(opsnapDataDir, "opsnap.db")
	dsn := dbPath + "?_pragma=busy_timeout(5000)"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	check(t, err, "打开 opsnap SQLite 数据库 %s", dbPath)
	sqlDB, err := db.DB()
	check(t, err, "获取底层 sql.DB")
	defer func() {
		_ = sqlDB.Close()
		for _, suffix := range []string{"", "-wal", "-shm"} {
			_ = os.Chown(dbPath+suffix, opsnapUID, opsnapUID)
		}
	}()
	res := db.Exec("DELETE FROM job_pg_manifests WHERE job_id = ?", jobID)
	check(t, res.Error, "删除任务 %d 的本地备份清单", jobID)
	if res.RowsAffected == 0 {
		t.Fatalf("任务 %d 在 job_pg_manifests 中没有可删除的清单记录", jobID)
	}
}

// resticForgetAsOpsnap 以 opsnap 用户身份直接删除仓库中的指定快照，模拟外部删除祖先。
func resticForgetAsOpsnap(t testing.TB, repoDir, password, snapID string) {
	t.Helper()
	//nolint:gosec // 仅测试用固定 restic 参数，密码经环境变量传入
	cmd := exec.Command("restic", "-r", repoDir, "--no-cache", "forget", "--", snapID)
	cmd.Env = append(os.Environ(), "RESTIC_PASSWORD="+password)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Credential: &syscall.Credential{Uid: opsnapUID, Gid: opsnapUID},
	}
	out, err := cmd.CombinedOutput()
	check(t, err, "外部 restic forget %s：%s", snapID, out)
}

// setPGParamNoT 在非测试主 goroutine（如代理连接钩子）中安全修改可重载 PG 参数，不调用 testing.TB.Fatalf。
func setPGParamNoT(host, password, name, value string) error {
	if !isSimplePGIdent(name) {
		return fmt.Errorf("非法的 PostgreSQL 参数名：%q", name)
	}
	cfg, err := pgx.ParseConfig("")
	if err != nil {
		return err
	}
	cfg.Host, cfg.Port, cfg.User, cfg.Database, cfg.Password = host, 5432, "postgres", "postgres", password
	cfg.ConnectTimeout = 5 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(context.Background()) }()
	quoted := strings.ReplaceAll(value, "'", "''")
	if _, err := conn.Exec(ctx, fmt.Sprintf("ALTER SYSTEM SET %s = '%s'", name, quoted)); err != nil {
		return err
	}
	if _, err := conn.Exec(ctx, "SELECT pg_reload_conf()"); err != nil {
		return err
	}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		var cur string
		if err := conn.QueryRow(ctx, "SHOW "+name).Scan(&cur); err == nil && strings.EqualFold(cur, value) {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("等待 PostgreSQL 参数 %s=%s 生效超时", name, value)
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// holdResticExclusiveLockNoT 以 opsnap 用户身份经 rclone local 远端启动限速 1 KiB/s 的 restic check --read-data
// 持有本地仓库的真实独占锁（直接访问本地路径时 restic 会忽略 --limit-download 导致极快退出），
// 等待锁文件生效并经 restic snapshots 验证撞锁后返回释放函数；可在后台 goroutine 中安全调用。
func holdResticExclusiveLockNoT(repoDir, password string) (func(), error) {
	ctx, cancel := context.WithCancel(context.Background())
	//nolint:gosec // 测试内固定 restic 命令，密码与 rclone 配置经环境变量传入
	cmd := exec.CommandContext(ctx, "restic", "-r", "rclone:opsnap:"+repoDir, "--no-cache", "--retry-lock", "5s", "--limit-download", "1", "check", "--read-data")
	cmd.Env = append(os.Environ(),
		"RESTIC_PASSWORD="+password,
		"HOME=/home/opsnap",
		"RCLONE_CONFIG=/dev/null",
		"RCLONE_CONFIG_OPSNAP_TYPE=local",
		"RCLONE_BWLIMIT=1k",
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Credential: &syscall.Credential{Uid: opsnapUID, Gid: opsnapUID},
		Setpgid:    true,
	}
	cmd.WaitDelay = 2 * time.Second
	var stderr syncBuffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("启动 restic check 持有独占锁失败：%w", err)
	}

	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			cancel()
			if cmd.Process != nil {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			}
			_ = cmd.Wait()
			// 清理可能残留的锁文件，确保后续检查干净
			unlock := exec.Command("restic", "-r", repoDir, "--no-cache", "unlock", "--remove-all") //nolint:gosec // 密码经环境变量传入
			unlock.Env = append(os.Environ(), "RESTIC_PASSWORD="+password, "HOME=/home/opsnap")
			unlock.SysProcAttr = &syscall.SysProcAttr{
				Credential: &syscall.Credential{Uid: opsnapUID, Gid: opsnapUID},
			}
			_ = unlock.Run()
		})
	}

	// 先等待 <repoDir>/locks/ 出现锁文件，避免过早执行 probe 持非独占锁与 check 抢锁；
	// 随后经普通不带 --no-lock 的 restic snapshots 确认报 already locked（整体须远小于 pgx 10s connect_timeout）
	locksDir := filepath.Join(repoDir, "locks")
	deadline := time.Now().Add(8 * time.Second)
	var lastMsg string
	for time.Now().Before(deadline) {
		entries, rerr := os.ReadDir(locksDir)
		if rerr != nil || len(entries) == 0 {
			lastMsg = fmt.Sprintf("locksDir err=%v count=%d checkStderr=%s", rerr, len(entries), stderr.String())
			time.Sleep(50 * time.Millisecond)
			continue
		}
		pctx, pcancel := context.WithTimeout(context.Background(), 3*time.Second)
		probe := exec.CommandContext(pctx, "restic", "-r", repoDir, "--no-cache", "snapshots", "--json") //nolint:gosec // 密码经环境变量传入
		probe.Env = append(os.Environ(), "RESTIC_PASSWORD="+password, "HOME=/home/opsnap")
		probe.SysProcAttr = &syscall.SysProcAttr{
			Credential: &syscall.Credential{Uid: opsnapUID, Gid: opsnapUID},
		}
		out, err := probe.CombinedOutput()
		pcancel()
		if err != nil && strings.Contains(strings.ToLower(string(out)), "already locked") {
			return stop, nil
		}
		lastMsg = fmt.Sprintf("err=%v out=%s checkStderr=%s", err, out, stderr.String())
		time.Sleep(150 * time.Millisecond)
	}
	stop()
	return nil, fmt.Errorf("等待 restic 独占锁生效超时：%s", lastMsg)
}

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

// runnerEdgeIP 获取 runner 在 edge 内网（可被 opsnap 直连）的 IP 地址。
func runnerEdgeIP(t testing.TB) string {
	t.Helper()
	u, err := url.Parse(env(t, "OPSNAP_IT_URL"))
	check(t, err, "解析 OPSNAP_IT_URL")
	host := u.Host
	if !strings.Contains(host, ":") {
		host += ":80"
	}
	conn, err := net.DialTimeout("tcp", host, 5*time.Second)
	check(t, err, "探测 runner 在 edge 网络上的出口地址")
	defer func() { _ = conn.Close() }()
	return conn.LocalAddr().(*net.TCPAddr).IP.String()
}

// ---- 场景 5 专用：协议感知 TCP 代理（精准拦截 replication 连接与复检 SQL 连接） ----

type pgProxy struct {
	port int

	mu                sync.Mutex
	armed             bool
	sawReplication    bool
	locked            bool
	hookErr           error
	onReplicationConn func() error
	onRecheckSQLConn  func() error
}

func startPGProxy(t testing.TB, bindIP, targetAddr string) *pgProxy {
	t.Helper()
	ln, err := net.Listen("tcp", net.JoinHostPort(bindIP, "0"))
	check(t, err, "监听 PG 代理端口")
	p := &pgProxy{port: ln.Addr().(*net.TCPAddr).Port}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			cli, err := ln.Accept()
			if err != nil {
				return
			}
			go p.handle(cli, targetAddr)
		}
	}()
	return p
}

func (p *pgProxy) armRollbackLock(onRepl, onRecheck func() error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.armed = true
	p.sawReplication = false
	p.locked = false
	p.hookErr = nil
	p.onReplicationConn = onRepl
	p.onRecheckSQLConn = onRecheck
}

func (p *pgProxy) err() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.hookErr
}

func (p *pgProxy) handle(cli net.Conn, targetAddr string) {
	defer func() { _ = cli.Close() }()
	startup, isRepl, err := readPGStartupPacket(cli)
	if err != nil {
		return
	}

	var hook func() error
	p.mu.Lock()
	if p.armed {
		switch {
		case isRepl && !p.sawReplication:
			p.sawReplication = true
			hook = p.onReplicationConn
		case !isRepl && p.sawReplication && !p.locked:
			p.locked = true
			hook = p.onRecheckSQLConn
		}
	}
	p.mu.Unlock()
	if hook != nil {
		if herr := hook(); herr != nil {
			p.mu.Lock()
			if p.hookErr == nil {
				p.hookErr = herr
			}
			p.mu.Unlock()
		}
	}

	up, err := net.DialTimeout("tcp", targetAddr, 10*time.Second)
	if err != nil {
		return
	}
	defer func() { _ = up.Close() }()
	if _, err := up.Write(startup); err != nil {
		return
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(up, cli)
		if tc, ok := up.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(cli, up)
		if tc, ok := cli.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	wg.Wait()
}

// readPGStartupPacket 读取客户端的 PostgreSQL StartupMessage；遇到 SSLRequest 时回复 'N' 降级明文再继续读取。
func readPGStartupPacket(conn net.Conn) (raw []byte, isReplication bool, err error) {
	const sslRequestCode = 80877103
	for {
		var hdr [8]byte
		if _, err := io.ReadFull(conn, hdr[:]); err != nil {
			return nil, false, err
		}
		length := binary.BigEndian.Uint32(hdr[0:4])
		code := binary.BigEndian.Uint32(hdr[4:8])
		if length == 8 && code == sslRequestCode {
			if _, err := conn.Write([]byte{'N'}); err != nil {
				return nil, false, err
			}
			continue
		}
		if length < 8 || length > 64*1024 {
			return nil, false, fmt.Errorf("非法 StartupMessage 长度：%d", length)
		}
		buf := make([]byte, length)
		copy(buf[0:8], hdr[:])
		if _, err := io.ReadFull(conn, buf[8:]); err != nil {
			return nil, false, err
		}
		isRepl := bytes.Contains(buf[8:], []byte("replication\x00"))
		return buf, isRepl, nil
	}
}

// ---- 场景 1 专用：最小 PostgreSQL v3 协议服务端（报告自定义高主版本，验证客户端主版本低于服务端的拒绝检查） ----

func startFakePGServer(t testing.TB, bindIP string, versionNum int, versionText string) int {
	t.Helper()
	ln, err := net.Listen("tcp", net.JoinHostPort(bindIP, "0"))
	check(t, err, "监听模拟高版本 PG 端口")
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go serveFakePGConn(conn, versionNum, versionText)
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

type fakePGPortal struct {
	query       string
	formatCodes []int16
}

func serveFakePGConn(conn net.Conn, versionNum int, versionText string) {
	defer func() { _ = conn.Close() }()
	backend := pgproto3.NewBackend(conn, conn)

	for {
		msg, err := backend.ReceiveStartupMessage()
		if err != nil {
			return
		}
		switch msg.(type) {
		case *pgproto3.SSLRequest:
			if _, err := conn.Write([]byte{'N'}); err != nil {
				return
			}
			continue
		case *pgproto3.StartupMessage:
			backend.Send(&pgproto3.AuthenticationOk{})
			backend.Send(&pgproto3.ParameterStatus{Name: "server_version", Value: versionText})
			backend.Send(&pgproto3.ParameterStatus{Name: "client_encoding", Value: "UTF8"})
			backend.Send(&pgproto3.ParameterStatus{Name: "standard_conforming_strings", Value: "on"})
			backend.Send(&pgproto3.ParameterStatus{Name: "DateStyle", Value: "ISO, MDY"})
			backend.Send(&pgproto3.BackendKeyData{ProcessID: 1, SecretKey: []byte{0, 0, 0, 1}})
			backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
			if err := backend.Flush(); err != nil {
				return
			}
		default:
			return
		}
		break
	}

	stmts := map[string]string{}
	portals := map[string]fakePGPortal{}

	sendRowDesc := func(q string, formats []int16) {
		fields, _ := fakePGQueryResult(q, versionNum, versionText, formats)
		if len(fields) == 0 {
			backend.Send(&pgproto3.NoData{})
			return
		}
		backend.Send(&pgproto3.RowDescription{Fields: fields})
	}
	sendRows := func(q string, formats []int16) {
		_, rows := fakePGQueryResult(q, versionNum, versionText, formats)
		for _, r := range rows {
			backend.Send(&pgproto3.DataRow{Values: r})
		}
		tag := fmt.Sprintf("SELECT %d", len(rows))
		if strings.EqualFold(strings.TrimSpace(q), "IDENTIFY_SYSTEM") {
			tag = "IDENTIFY_SYSTEM"
		}
		backend.Send(&pgproto3.CommandComplete{CommandTag: []byte(tag)})
	}

	for {
		msg, err := backend.Receive()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return
			}
			return
		}
		switch m := msg.(type) {
		case *pgproto3.Parse:
			stmts[m.Name] = m.Query
			backend.Send(&pgproto3.ParseComplete{})
		case *pgproto3.Bind:
			portals[m.DestinationPortal] = fakePGPortal{
				query:       stmts[m.PreparedStatement],
				formatCodes: append([]int16(nil), m.ResultFormatCodes...),
			}
			backend.Send(&pgproto3.BindComplete{})
		case *pgproto3.Describe:
			if m.ObjectType == 'S' {
				backend.Send(&pgproto3.ParameterDescription{})
				sendRowDesc(stmts[m.Name], nil)
			} else {
				p := portals[m.Name]
				sendRowDesc(p.query, p.formatCodes)
			}
		case *pgproto3.Execute:
			p := portals[m.Portal]
			sendRows(p.query, p.formatCodes)
		case *pgproto3.Close:
			if m.ObjectType == 'S' {
				delete(stmts, m.Name)
			} else {
				delete(portals, m.Name)
			}
			backend.Send(&pgproto3.CloseComplete{})
		case *pgproto3.Sync:
			backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
			if err := backend.Flush(); err != nil {
				return
			}
		case *pgproto3.Query:
			q := strings.TrimSpace(m.String)
			if q == "" || q == ";" {
				backend.Send(&pgproto3.EmptyQueryResponse{})
			} else {
				sendRowDesc(q, nil)
				sendRows(q, nil)
			}
			backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
			if err := backend.Flush(); err != nil {
				return
			}
		case *pgproto3.Terminate:
			return
		}
	}
}

func pgColFormat(formats []int16, col int) int16 {
	switch {
	case len(formats) == 0:
		return 0
	case len(formats) == 1:
		return formats[0]
	case col < len(formats):
		return formats[col]
	default:
		return 0
	}
}

func fakePGQueryResult(q string, versionNum int, versionText string, formats []int16) ([]pgproto3.FieldDescription, [][][]byte) {
	lower := strings.ToLower(strings.TrimSpace(q))
	switch {
	case strings.Contains(lower, "server_version_num"):
		fields := []pgproto3.FieldDescription{
			{Name: []byte("server_version_num"), DataTypeOID: 23, DataTypeSize: 4, TypeModifier: -1, Format: pgColFormat(formats, 0)},
			{Name: []byte("server_version"), DataTypeOID: 25, DataTypeSize: -1, TypeModifier: -1, Format: pgColFormat(formats, 1)},
			{Name: []byte("wal_level"), DataTypeOID: 25, DataTypeSize: -1, TypeModifier: -1, Format: pgColFormat(formats, 2)},
			{Name: []byte("has_repl"), DataTypeOID: 16, DataTypeSize: 1, TypeModifier: -1, Format: pgColFormat(formats, 3)},
			{Name: []byte("summarize_wal"), DataTypeOID: 25, DataTypeSize: -1, TypeModifier: -1, Format: pgColFormat(formats, 4)},
			{Name: []byte("wal_keep_raw"), DataTypeOID: 25, DataTypeSize: -1, TypeModifier: -1, Format: pgColFormat(formats, 5)},
			{Name: []byte("wal_keep_disp"), DataTypeOID: 25, DataTypeSize: -1, TypeModifier: -1, Format: pgColFormat(formats, 6)},
		}
		verVal := []byte(strconv.Itoa(versionNum))
		if fields[0].Format == 1 {
			verVal = binary.BigEndian.AppendUint32(nil, uint32(versionNum))
		}
		replVal := []byte("t")
		if fields[3].Format == 1 {
			replVal = []byte{1}
		}
		rows := [][][]byte{{
			verVal,
			[]byte(versionText),
			[]byte("replica"),
			replVal,
			[]byte("on"),
			[]byte("128"),
			[]byte("128MB"),
		}}
		return fields, rows
	case strings.Contains(lower, "pg_tablespace"):
		fields := []pgproto3.FieldDescription{
			{Name: []byte("spcname"), DataTypeOID: 19, DataTypeSize: 64, TypeModifier: -1, Format: pgColFormat(formats, 0)},
		}
		return fields, nil
	case lower == "identify_system":
		fields := []pgproto3.FieldDescription{
			{Name: []byte("systemid"), DataTypeOID: 25, DataTypeSize: -1, TypeModifier: -1, Format: pgColFormat(formats, 0)},
			{Name: []byte("timeline"), DataTypeOID: 23, DataTypeSize: 4, TypeModifier: -1, Format: pgColFormat(formats, 1)},
			{Name: []byte("xlogpos"), DataTypeOID: 25, DataTypeSize: -1, TypeModifier: -1, Format: pgColFormat(formats, 2)},
			{Name: []byte("dbname"), DataTypeOID: 25, DataTypeSize: -1, TypeModifier: -1, Format: pgColFormat(formats, 3)},
		}
		tliVal := []byte("1")
		if fields[1].Format == 1 {
			tliVal = binary.BigEndian.AppendUint32(nil, 1)
		}
		rows := [][][]byte{{
			[]byte("7999999999999999999"),
			tliVal,
			[]byte("0/1000000"),
			nil,
		}}
		return fields, rows
	default:
		return nil, nil
	}
}
