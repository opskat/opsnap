package job_svc

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"

	jobapi "github.com/opskat/opsnap/internal/api/job"
	"github.com/opskat/opsnap/internal/model/entity/job_entity"
)

// incrementalPreflight 一种增量引擎在「测试连接」时的专属前置检查。通用层只负责可达与认证两项，
// 其余项目由引擎自己列出；接口只认识 checkBuilder，不认识任何具体数据库
type incrementalPreflight interface {
	// diagnose 采集引擎需要的服务端信息；Reach/Auth 非空表示连不上或认证失败，其余字段可不填。
	// 返回 error 表示探测本身无法进行（例如没有对应的探测实现），整个测试请求失败
	diagnose(ctx context.Context, s *jobSvc, t Target) (PGPhysicalDiagnosis, error)
	// skip 前面的检查没通过时，把引擎自己的项目全部标为跳过
	skip(b *checkBuilder)
	// evaluate 在可达与认证通过后逐项评估引擎前置条件；s 提供引擎需要的注入点（例如内置客户端检查）
	evaluate(ctx context.Context, s *jobSvc, j *job_entity.Job, d PGPhysicalDiagnosis, b *checkBuilder)
}

// preflights 按数据源类型登记的增量引擎前置检查；新增引擎在这里登记一项即可
var preflights = map[string]incrementalPreflight{
	job_entity.SourcePostgres: pgPhysicalPreflight{},
}

// preflightFor 取数据源对应的增量引擎前置检查；没有登记时返回 nil
func preflightFor(sourceType string) incrementalPreflight {
	return preflights[sourceType]
}

// pgPhysicalPreflight PostgreSQL 物理增量的前置检查
type pgPhysicalPreflight struct{}

func (pgPhysicalPreflight) diagnose(ctx context.Context, s *jobSvc, t Target) (PGPhysicalDiagnosis, error) {
	probe, err := s.probes(job_entity.SourcePostgres)
	if err != nil {
		return PGPhysicalDiagnosis{}, err
	}
	pp, ok := probe.(PGPhysicalProbe)
	if !ok {
		return PGPhysicalDiagnosis{}, fmt.Errorf("数据源 %q 不支持物理模式前置检查", job_entity.SourcePostgres)
	}
	return pp.DiagnosePGPhysical(ctx, t), nil
}

func (pgPhysicalPreflight) skip(b *checkBuilder) {
	const (
		versionLabel     = "服务端 PostgreSQL ≥ 17"
		clientLabel      = "内置 pg_basebackup 支持增量且版本兼容"
		walLevelLabel    = "wal_level 不为 minimal"
		replLabel        = "复制权限与物理复制连接"
		summarizeLabel   = "summarize_wal 已开启"
		tablespacesLabel = "无自定义表空间"
		walKeepLabel     = "wal_keep_size 已配置"
	)
	b.skip(jobapi.CheckPGVersion, versionLabel)
	b.skip(jobapi.CheckPGClient, clientLabel)
	b.skip(jobapi.CheckPGWALLevel, walLevelLabel)
	b.skip(jobapi.CheckPGReplication, replLabel)
	b.skip(jobapi.CheckPGSummarizeWAL, summarizeLabel)
	b.skip(jobapi.CheckPGTablespaces, tablespacesLabel)
	b.skip(jobapi.CheckPGWALKeepSize, walKeepLabel)
}

func (pgPhysicalPreflight) evaluate(ctx context.Context, s *jobSvc, j *job_entity.Job, d PGPhysicalDiagnosis, b *checkBuilder) {
	const (
		versionLabel     = "服务端 PostgreSQL ≥ 17"
		clientLabel      = "内置 pg_basebackup 支持增量且版本兼容"
		walLevelLabel    = "wal_level 不为 minimal"
		replLabel        = "复制权限与物理复制连接"
		summarizeLabel   = "summarize_wal 已开启"
		tablespacesLabel = "无自定义表空间"
		walKeepLabel     = "wal_keep_size 已配置"
	)
	if d.QueryErr != "" {
		b.fail(jobapi.CheckPGVersion, versionLabel, "查询服务端参数失败："+d.QueryErr, "")
		for _, check := range []struct{ key, label string }{
			{jobapi.CheckPGClient, clientLabel},
			{jobapi.CheckPGWALLevel, walLevelLabel},
			{jobapi.CheckPGReplication, replLabel},
			{jobapi.CheckPGSummarizeWAL, summarizeLabel},
			{jobapi.CheckPGTablespaces, tablespacesLabel},
			{jobapi.CheckPGWALKeepSize, walKeepLabel},
		} {
			b.skip(check.key, check.label)
		}
		return
	}

	// 1. 服务端 PostgreSQL >= 17
	if d.ServerMajor >= 17 {
		detail := ""
		if d.ServerVersion != "" {
			detail = "PostgreSQL " + d.ServerVersion
		}
		b.ok(jobapi.CheckPGVersion, versionLabel, detail)
	} else {
		ver := d.ServerVersion
		if ver == "" {
			ver = strconv.Itoa(d.ServerMajor)
		}
		b.fail(jobapi.CheckPGVersion, versionLabel,
			fmt.Sprintf("当前服务端版本为 PostgreSQL %s，物理增量备份需要 PostgreSQL 17 及以上", ver), "")
	}

	// 2. 内置 pg_basebackup 支持增量且主版本 >= 服务端主版本
	ci := s.pgClient(ctx)
	switch {
	case !ci.Found:
		reason := "未找到内置 pg_basebackup 客户端"
		if ci.Err != "" {
			reason += "：" + ci.Err
		}
		b.fail(jobapi.CheckPGClient, clientLabel, reason, "")
	case ci.Err != "":
		b.fail(jobapi.CheckPGClient, clientLabel, ci.Err, "")
	case !ci.SupportsInc || ci.Major < 17:
		b.fail(jobapi.CheckPGClient, clientLabel,
			fmt.Sprintf("内置 pg_basebackup（主版本 %d）不支持 --incremental，需升级 opsnap 内置 PostgreSQL 客户端至 17 及以上", ci.Major), "")
	case d.ServerMajor > 0 && ci.Major < d.ServerMajor:
		b.fail(jobapi.CheckPGClient, clientLabel,
			fmt.Sprintf("内置 pg_basebackup 主版本（%d）低于服务端主版本（%d），不支持物理备份", ci.Major, d.ServerMajor), "")
	default:
		b.ok(jobapi.CheckPGClient, clientLabel, fmt.Sprintf("客户端主版本 %d", ci.Major))
	}

	// 3. wal_level 不为 minimal
	if d.WALLevel == "" || strings.EqualFold(d.WALLevel, "minimal") {
		cur := d.WALLevel
		if cur == "" {
			cur = "未知"
		}
		b.fail(jobapi.CheckPGWALLevel, walLevelLabel,
			fmt.Sprintf("当前 wal_level 为 %s，物理备份需要 replica 或 logical", cur),
			"ALTER SYSTEM SET wal_level = 'replica';\n-- 修改 wal_level 后需重启 PostgreSQL 生效")
	} else {
		b.ok(jobapi.CheckPGWALLevel, walLevelLabel, "当前值："+d.WALLevel)
	}

	// 4. 复制权限与物理复制连接（replication=true，覆盖 pg_hba.conf）
	switch {
	case d.HasReplicationRole && d.ReplicationConnErr == "":
		b.ok(jobapi.CheckPGReplication, replLabel, "")
	case !d.HasReplicationRole:
		alterCmd := fmt.Sprintf("ALTER ROLE %s REPLICATION;", quoteIdent(j.DBUser))
		if d.ReplicationConnErr != "" && strings.Contains(strings.ToLower(d.ReplicationConnErr), "pg_hba.conf") {
			b.fail(jobapi.CheckPGReplication, replLabel,
				fmt.Sprintf("当前用户缺少 REPLICATION 权限，且物理复制连接被 pg_hba.conf 拒绝：%s", d.ReplicationConnErr),
				fmt.Sprintf("%s\n# 在 pg_hba.conf 添加复制规则后执行 SELECT pg_reload_conf();\nhost replication %s <客户端网段/CIDR> scram-sha-256", alterCmd, pgHBAUser(j.DBUser)))
		} else {
			b.fail(jobapi.CheckPGReplication, replLabel, "当前用户缺少 REPLICATION 权限", alterCmd)
		}
	default:
		b.fail(jobapi.CheckPGReplication, replLabel,
			fmt.Sprintf("无法建立物理复制连接（请检查 pg_hba.conf 的 replication 规则）：%s", d.ReplicationConnErr),
			fmt.Sprintf("# 在 pg_hba.conf 添加复制连接规则后执行 SELECT pg_reload_conf();\nhost replication %s <客户端网段/CIDR> scram-sha-256", pgHBAUser(j.DBUser)))
	}

	// 5. summarize_wal 已开启
	if d.ServerMajor < 17 {
		b.note(jobapi.CheckPGSummarizeWAL, summarizeLabel, "服务端版本低于 PostgreSQL 17，不支持 summarize_wal")
	} else if strings.EqualFold(d.SummarizeWAL, "on") {
		b.ok(jobapi.CheckPGSummarizeWAL, summarizeLabel, "")
	} else {
		cur := d.SummarizeWAL
		if cur == "" {
			cur = "off"
		}
		b.fail(jobapi.CheckPGSummarizeWAL, summarizeLabel,
			fmt.Sprintf("当前 summarize_wal 为 %s，物理增量备份需要开启", cur),
			"ALTER SYSTEM SET summarize_wal = on;\nSELECT pg_reload_conf();")
	}

	// 6. 无自定义表空间
	if len(d.CustomTablespaces) == 0 {
		b.ok(jobapi.CheckPGTablespaces, tablespacesLabel, "")
	} else {
		b.fail(jobapi.CheckPGTablespaces, tablespacesLabel,
			fmt.Sprintf("检测到自定义表空间（%s），流式物理备份仅支持默认表空间", strings.Join(d.CustomTablespaces, "、")), "")
	}

	// 7. wal_keep_size：为 0 时标警告态（ok=true, warning=true），不阻断 TestResponse.OK
	switch {
	case d.WALKeepSizeMB < 0:
		b.note(jobapi.CheckPGWALKeepSize, walKeepLabel, "服务端不支持 wal_keep_size 参数")
	case d.WALKeepSizeMB == 0:
		b.warn(jobapi.CheckPGWALKeepSize, walKeepLabel,
			"当前 wal_keep_size 为 0，长时间备份期间服务端可能回收所需 WAL 导致失败；建议保留足够覆盖最长备份时间的 WAL",
			"ALTER SYSTEM SET wal_keep_size = '2GB';\nSELECT pg_reload_conf();")
	default:
		detail := d.WALKeepSizeDisplay
		if detail == "" {
			detail = fmt.Sprintf("%dMB", d.WALKeepSizeMB)
		}
		b.ok(jobapi.CheckPGWALKeepSize, walKeepLabel, "当前值："+detail)
	}
}

// PGClientInfo 内置 pg_basebackup 客户端检查结果
type PGClientInfo struct {
	Found       bool
	Major       int
	SupportsInc bool
	Err         string
}

var (
	pgClientParenMajorRe = regexp.MustCompile(`(?i)pg_basebackup\s+\([^)]*\)\s+(\d+)`)
	pgClientDotMajorRe   = regexp.MustCompile(`\b(\d+)\.\d+`)
)

// parsePGBasebackupMajor 从 pg_basebackup --version 输出中提取主版本号
func parsePGBasebackupMajor(out string) (int, bool) {
	if m := pgClientParenMajorRe.FindStringSubmatch(out); len(m) == 2 {
		if v, err := strconv.Atoi(m[1]); err == nil && v > 0 {
			return v, true
		}
	}
	if m := pgClientDotMajorRe.FindStringSubmatch(out); len(m) == 2 {
		if v, err := strconv.Atoi(m[1]); err == nil && v > 0 {
			return v, true
		}
	}
	return 0, false
}

// defaultPGClient 检查本机（容器内置）的 pg_basebackup 版本与 --incremental 支持
func defaultPGClient(ctx context.Context) PGClientInfo {
	if _, err := exec.LookPath("pg_basebackup"); err != nil {
		return PGClientInfo{Found: false, Err: err.Error()}
	}
	verCmd := exec.CommandContext(ctx, "pg_basebackup", "--version")
	verCmd.Env = append(os.Environ(), "LC_ALL=C")
	verOut, err := verCmd.CombinedOutput()
	if err != nil {
		return PGClientInfo{Found: true, Err: fmt.Sprintf("执行 pg_basebackup --version 失败：%v", err)}
	}
	version := strings.TrimSpace(string(verOut))
	major, ok := parsePGBasebackupMajor(version)
	if !ok {
		return PGClientInfo{Found: true, Err: fmt.Sprintf("无法解析 pg_basebackup 版本：%s", version)}
	}
	helpCmd := exec.CommandContext(ctx, "pg_basebackup", "--help")
	helpCmd.Env = append(os.Environ(), "LC_ALL=C")
	helpOut, err := helpCmd.CombinedOutput()
	if err != nil {
		return PGClientInfo{Found: true, Major: major, Err: fmt.Sprintf("执行 pg_basebackup --help 失败：%v", err)}
	}
	return PGClientInfo{
		Found:       true,
		Major:       major,
		SupportsInc: strings.Contains(string(helpOut), "--incremental"),
	}
}
