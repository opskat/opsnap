package job_svc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"

	"github.com/opskat/opsnap/internal/model/entity/job_entity"
)

// 探测失败的原因
const (
	ReasonUnreachable = "unreachable" // 连不上
	ReasonAuthFailed  = "auth_failed" // 用户或密码不对
	ReasonTimeout     = "timeout"     // 超时
	ReasonFailed      = "failed"      // 其他错误
)

// ProbeError 数据库探测失败，带面板可展示的原因分类
type ProbeError struct {
	Reason  string
	Message string
}

func (e *ProbeError) Error() string { return e.Message }

// Target 探测的目标。Addr 是 opsnap 本机能连上的地址：直连时是数据库地址，经 SSH 时是本地转发端口。
// Password 是明文，只在进程内传递，不写日志。
type Target struct {
	Type     string
	Addr     string
	User     string
	Password string
	AuthDB   string
}

// Database 一个库
type Database struct {
	Name      string
	SizeBytes int64 // 未知为 -1
}

// Diagnosis 一次连接诊断。Reach 非空表示连不上，Auth 非空表示认证失败；
// 两者都为空时 Missing 是导出所缺的权限名。
type Diagnosis struct {
	Reach   *ProbeError
	Auth    *ProbeError
	Missing []string
}

// Probe 数据库专属的查询，放在小接口后面，单元测试用替身，真实驱动由集成测试覆盖。
type Probe interface {
	// ListDatabases 列出全部库及大小，含系统库
	ListDatabases(ctx context.Context, t Target) ([]Database, error)
	// Diagnose 依次确认可达、认证、导出所需权限
	Diagnose(ctx context.Context, t Target) Diagnosis
}

// PGClientInfo 内置 pg_basebackup 客户端检查结果
type PGClientInfo struct {
	Found       bool
	Version     string
	Major       int
	SupportsInc bool
	Err         string
}

// PGPhysicalDiagnosis PostgreSQL 物理模式的前置连接诊断结果。
// Reach 非空表示连不上，Auth 非空表示认证失败；两者都为空时其余字段填充服务端实测值。
type PGPhysicalDiagnosis struct {
	Reach              *ProbeError
	Auth               *ProbeError
	ServerMajor        int
	ServerVersion      string
	WALLevel           string
	HasReplicationRole bool
	ReplicationConnErr string   // 建立 replication=true 连接失败时的原因，空串表示成功
	SummarizeWAL       string   // "on" | "off" | ""（PG < 17）
	CustomTablespaces  []string // 除 pg_default、pg_global 外的自定义表空间名
	WALKeepSizeMB      int      // pg_settings.wal_keep_size（单位 MB）；-1 表示未知（PG < 13）
	WALKeepSizeDisplay string   // 展示值，例如 "0"、"2GB"
	QueryErr           string   // 查询服务端参数时的意外错误
}

// PGPhysicalProbe PostgreSQL 物理备份的专属前置检查接口
type PGPhysicalProbe interface {
	DiagnosePGPhysical(ctx context.Context, t Target) PGPhysicalDiagnosis
}

// ProbeFor 按数据源类型取得探测实现
type ProbeFor func(sourceType string) (Probe, error)

// defaultProbes 真实驱动
func defaultProbes(sourceType string) (Probe, error) {
	switch sourceType {
	case job_entity.SourceMySQL:
		return mysqlProbe{}, nil
	case job_entity.SourcePostgres:
		return postgresProbe{}, nil
	case job_entity.SourceMongoDB:
		return mongoProbe{}, nil
	case job_entity.SourceRedis:
		return redisProbe{}, nil
	}
	return nil, fmt.Errorf("数据源 %q 没有数据库探测", sourceType)
}

// requiredMySQLPrivileges mysqldump 以 --single-transaction --routines --triggers 导出所需的权限
var requiredMySQLPrivileges = []string{"SELECT", "SHOW VIEW", "TRIGGER", "LOCK TABLES"}

// fixCommand 缺少权限时的修复命令；没有缺失或没有已知的修复办法返回空串
func fixCommand(sourceType, user string, missing []string) string {
	if len(missing) == 0 {
		return ""
	}
	switch sourceType {
	case job_entity.SourceMySQL:
		u := strings.ReplaceAll(user, "'", "''")
		return fmt.Sprintf("GRANT %s ON *.* TO '%s'@'%%';", strings.Join(missing, ", "), u)
	case job_entity.SourcePostgres:
		return fmt.Sprintf("GRANT pg_read_all_data TO %s;", quoteIdent(user))
	case job_entity.SourceMongoDB:
		u := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(user)
		return fmt.Sprintf(`db.getSiblingDB("admin").grantRolesToUser("%s", [{ role: "backup", db: "admin" }])`, u)
	}
	return ""
}

func quoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

// pgHBAUser pg_hba.conf 的用户字段：含空白或引号时用双引号包裹
func pgHBAUser(s string) string {
	if s == "" || strings.ContainsAny(s, " \t\"") {
		return quoteIdent(s)
	}
	return s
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
		return PGClientInfo{Found: true, Version: version, Err: fmt.Sprintf("无法解析 pg_basebackup 版本：%s", version)}
	}
	helpCmd := exec.CommandContext(ctx, "pg_basebackup", "--help")
	helpCmd.Env = append(os.Environ(), "LC_ALL=C")
	helpOut, err := helpCmd.CombinedOutput()
	if err != nil {
		return PGClientInfo{Found: true, Version: version, Major: major, Err: fmt.Sprintf("执行 pg_basebackup --help 失败：%v", err)}
	}
	return PGClientInfo{
		Found:       true,
		Version:     version,
		Major:       major,
		SupportsInc: strings.Contains(string(helpOut), "--incremental"),
	}
}

// asProbeError 把驱动错误归类
func asProbeError(ctx context.Context, err error) *ProbeError {
	var pe *ProbeError
	if errors.As(err, &pe) {
		return pe
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return &ProbeError{Reason: ReasonTimeout, Message: "连接超时"}
	}
	return &ProbeError{Reason: ReasonFailed, Message: err.Error()}
}
