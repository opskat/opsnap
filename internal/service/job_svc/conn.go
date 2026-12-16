package job_svc

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/cago-frame/cago/pkg/i18n"
	jobapi "github.com/opskat/opsnap/internal/api/job"
	"github.com/opskat/opsnap/internal/model/entity/job_entity"
	"github.com/opskat/opsnap/internal/pkg/code"
	"github.com/opskat/opsnap/internal/pkg/sshconn"
)

// probeTimeout 一次读取库列表或测试连接的总时限
const probeTimeout = 45 * time.Second

// connectionFields 测试连接和读取库列表只关心的字段；其余字段（名称、计划、保留……）允许还没填好。
//
// paths 不在这里：它决定的是「备份什么」，不是「能不能连上」。留在里面会让路径框还空着时
// 测试连接直接报「请至少填写一个要备份的路径」，也就永远跑不到目录可读那一项。
var connectionFields = map[string]bool{
	"source_type": true, "backup_mode": true, "server_id": true, "conn_mode": true, "db_host": true, "db_port": true,
	"db_user": true, "db_password": true, "auth_db": true,
}

// prepareConn 整理未保存的配置并只校验连接相关字段。id 非 0 时表示编辑中的已保存任务，占位密码取它的值。
func (s *jobSvc) prepareConn(ctx context.Context, id int64, in *jobapi.JobInput) (*job_entity.Job, error) {
	var old *job_entity.Job
	if id != 0 {
		var err error
		if old, err = s.find(ctx, id); err != nil {
			return nil, err
		}
	}
	j, errs, err := s.assemble(ctx, old, in)
	if err != nil {
		return nil, err
	}
	for _, fe := range j.ValidateConfig() {
		if connectionFields[fe.Field] {
			errs = append(errs, fe)
		}
	}
	more, err := s.checkServer(ctx, j, errs)
	if err != nil {
		return nil, err
	}
	if err := append(errs, more...).Err(ctx); err != nil {
		return nil, err
	}
	return j, nil
}

func (s *jobSvc) checkServer(ctx context.Context, j *job_entity.Job, prior job_entity.FieldErrors) (job_entity.FieldErrors, error) {
	repoless := *j
	repoless.RepoID = 0
	return s.checkResources(ctx, &repoless, prior)
}

// connect 返回 opsnap 本机可连的数据库地址：直连是原地址，经 SSH 是本地转发端口
func (s *jobSvc) connect(ctx context.Context, j *job_entity.Job) (string, func(), error) {
	if j.ConnMode != job_entity.ConnSSH {
		return j.DBAddr(), func() {}, nil
	}
	return s.tunnel(ctx, j.ServerID, j.DBAddr())
}

func (s *jobSvc) target(j *job_entity.Job, addr string) (Target, error) {
	plain, err := plainPassword(j.DBPassword)
	if err != nil {
		return Target{}, err
	}
	return Target{Type: j.SourceType, Addr: addr, User: j.DBUser, Password: plain, AuthDB: j.AuthDB}, nil
}

// describe 把连接过程的错误整理成面板展示用的原因、标签和消息
func describe(err error) (reason, label, message string) {
	var he *sshconn.HopError
	var pe *ProbeError
	switch {
	case errors.As(err, &he):
		return string(he.Reason), he.Reason.Label(), he.Error()
	case errors.As(err, &pe):
		return pe.Reason, probeLabel(pe.Reason), pe.Message
	}
	return ReasonFailed, probeLabel(ReasonFailed), err.Error()
}

func probeLabel(reason string) string {
	switch reason {
	case ReasonUnreachable:
		return "连不上"
	case ReasonAuthFailed:
		return "认证失败"
	case ReasonTimeout:
		return "超时"
	}
	return "失败"
}

func (s *jobSvc) listDatabases(ctx context.Context, req *jobapi.DatabasesRequest) (*jobapi.DatabasesResponse, error) {
	if !job_entity.HasDatabaseList(req.SourceType) {
		return nil, i18n.NewError(ctx, code.JobSourceNotListed)
	}
	j, err := s.prepareConn(ctx, req.ID, req.Input())
	if err != nil {
		return nil, err
	}
	probe, err := s.probes(j.SourceType)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	fail := func(err error) *jobapi.DatabasesResponse {
		reason, label, msg := describe(err)
		return &jobapi.DatabasesResponse{List: []*jobapi.Database{}, Reason: reason, ReasonLabel: label, Message: msg}
	}
	addr, closeFn, err := s.connect(ctx, j)
	if err != nil {
		return fail(err), nil
	}
	defer closeFn()
	tgt, err := s.target(j, addr)
	if err != nil {
		return nil, err
	}
	dbs, err := probe.ListDatabases(ctx, tgt)
	if err != nil {
		return fail(asProbeError(ctx, err)), nil
	}
	sort.Slice(dbs, func(a, b int) bool { return dbs[a].Name < dbs[b].Name })
	resp := &jobapi.DatabasesResponse{OK: true, List: make([]*jobapi.Database, 0, len(dbs))}
	for _, d := range dbs {
		sys := job_entity.IsSystemDatabase(j.SourceType, d.Name)
		resp.List = append(resp.List, &jobapi.Database{Name: d.Name, SizeBytes: d.SizeBytes, System: sys, Selectable: !sys})
	}
	return resp, nil
}

func (s *jobSvc) testConnection(ctx context.Context, req *jobapi.TestRequest) (*jobapi.TestResponse, error) {
	j, err := s.prepareConn(ctx, req.ID, req.Input())
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	b := &checkBuilder{}

	isDB := job_entity.IsDatabase(j.SourceType)
	usesSSH := !isDB || j.ConnMode == job_entity.ConnSSH
	addr := j.DBAddr()
	if !isDB {
		addr = "" // 文件任务只检查链路
	}

	sshOK := true
	if usesSSH {
		local, closeFn, err := s.tunnel(ctx, j.ServerID, addr)
		if err != nil {
			_, _, msg := describe(err)
			b.fail(jobapi.CheckSSH, "SSH 链路可达", msg, "")
			sshOK = false
		} else {
			defer closeFn()
			b.ok(jobapi.CheckSSH, "SSH 链路可达", "")
			if isDB {
				addr = local
			}
		}
	}
	if isDB {
		if err := s.checkDatabase(ctx, j, addr, sshOK, b); err != nil {
			return nil, err
		}
	} else {
		s.checkFiles(ctx, j, sshOK, b)
	}
	b.add(s.checkRepo(ctx, j.RepoID))
	return b.response(), nil
}

// checkDatabase 数据库的可达、认证、权限三项（PostgreSQL 物理模式走专属前置检查）；SSH 不通时全部跳过
func (s *jobSvc) checkDatabase(ctx context.Context, j *job_entity.Job, addr string, sshOK bool, b *checkBuilder) error {
	if j.IsPhysical() {
		return s.checkPGPhysical(ctx, j, addr, sshOK, b)
	}
	const (
		reachLabel = "数据库可达"
		authLabel  = "认证通过"
		privsLabel = "权限足够导出"
	)
	if !sshOK {
		b.skip(jobapi.CheckDBReach, reachLabel)
		b.skip(jobapi.CheckDBAuth, authLabel)
		b.skip(jobapi.CheckDBPrivs, privsLabel)
		return nil
	}
	probe, err := s.probes(j.SourceType)
	if err != nil {
		return err
	}
	tgt, err := s.target(j, addr)
	if err != nil {
		return err
	}
	d := probe.Diagnose(ctx, tgt)
	switch {
	case d.Reach != nil:
		b.fail(jobapi.CheckDBReach, reachLabel, d.Reach.Message, "")
		b.skip(jobapi.CheckDBAuth, authLabel)
		b.skip(jobapi.CheckDBPrivs, privsLabel)
	case d.Auth != nil:
		b.ok(jobapi.CheckDBReach, reachLabel, "")
		b.fail(jobapi.CheckDBAuth, authLabel, d.Auth.Message, "")
		b.skip(jobapi.CheckDBPrivs, privsLabel)
	case len(d.Missing) > 0:
		b.ok(jobapi.CheckDBReach, reachLabel, "")
		b.ok(jobapi.CheckDBAuth, authLabel, "")
		b.fail(jobapi.CheckDBPrivs, privsLabel, "缺少权限："+strings.Join(d.Missing, "、"), fixCommand(j.SourceType, j.DBUser, d.Missing))
	default:
		b.ok(jobapi.CheckDBReach, reachLabel, "")
		b.ok(jobapi.CheckDBAuth, authLabel, "")
		b.ok(jobapi.CheckDBPrivs, privsLabel, "")
	}
	return nil
}

// checkPGPhysical PostgreSQL 物理模式连接前置检查：逐项检查服务端版本、内置客户端、wal_level、
// 复制权限与物理复制连接、summarize_wal、自定义表空间，以及 wal_keep_size（为 0 时标警告态）。
func (s *jobSvc) checkPGPhysical(ctx context.Context, j *job_entity.Job, addr string, sshOK bool, b *checkBuilder) error {
	const (
		reachLabel       = "数据库可达"
		authLabel        = "认证通过"
		versionLabel     = "服务端 PostgreSQL ≥ 17"
		clientLabel      = "内置 pg_basebackup 支持增量且版本兼容"
		walLevelLabel    = "wal_level 不为 minimal"
		replLabel        = "复制权限与物理复制连接"
		summarizeLabel   = "summarize_wal 已开启"
		tablespacesLabel = "无自定义表空间"
		walKeepLabel     = "wal_keep_size 已配置"
	)
	skipPhysical := func() {
		b.skip(jobapi.CheckPGVersion, versionLabel)
		b.skip(jobapi.CheckPGClient, clientLabel)
		b.skip(jobapi.CheckPGWALLevel, walLevelLabel)
		b.skip(jobapi.CheckPGReplication, replLabel)
		b.skip(jobapi.CheckPGSummarizeWAL, summarizeLabel)
		b.skip(jobapi.CheckPGTablespaces, tablespacesLabel)
		b.skip(jobapi.CheckPGWALKeepSize, walKeepLabel)
	}
	if !sshOK {
		b.skip(jobapi.CheckDBReach, reachLabel)
		b.skip(jobapi.CheckDBAuth, authLabel)
		skipPhysical()
		return nil
	}
	probe, err := s.probes(j.SourceType)
	if err != nil {
		return err
	}
	pp, ok := probe.(PGPhysicalProbe)
	if !ok {
		return fmt.Errorf("数据源 %q 不支持物理模式前置检查", j.SourceType)
	}
	tgt, err := s.target(j, addr)
	if err != nil {
		return err
	}
	d := pp.DiagnosePGPhysical(ctx, tgt)
	switch {
	case d.Reach != nil:
		b.fail(jobapi.CheckDBReach, reachLabel, d.Reach.Message, "")
		b.skip(jobapi.CheckDBAuth, authLabel)
		skipPhysical()
	case d.Auth != nil:
		b.ok(jobapi.CheckDBReach, reachLabel, "")
		b.fail(jobapi.CheckDBAuth, authLabel, d.Auth.Message, "")
		skipPhysical()
	case d.QueryErr != "":
		b.ok(jobapi.CheckDBReach, reachLabel, "")
		b.ok(jobapi.CheckDBAuth, authLabel, "")
		b.fail(jobapi.CheckPGVersion, versionLabel, "查询服务端参数失败："+d.QueryErr, "")
		b.skip(jobapi.CheckPGClient, clientLabel)
		b.skip(jobapi.CheckPGWALLevel, walLevelLabel)
		b.skip(jobapi.CheckPGReplication, replLabel)
		b.skip(jobapi.CheckPGSummarizeWAL, summarizeLabel)
		b.skip(jobapi.CheckPGTablespaces, tablespacesLabel)
		b.skip(jobapi.CheckPGWALKeepSize, walKeepLabel)
	default:
		b.ok(jobapi.CheckDBReach, reachLabel, "")
		b.ok(jobapi.CheckDBAuth, authLabel, "")
		s.evalPGPhysicalChecks(ctx, j, d, b)
	}
	return nil
}

// evalPGPhysicalChecks 在数据库连接与认证通过后，逐项评估 PostgreSQL 物理模式前置条件。
func (s *jobSvc) evalPGPhysicalChecks(ctx context.Context, j *job_entity.Job, d PGPhysicalDiagnosis, b *checkBuilder) {
	const (
		versionLabel     = "服务端 PostgreSQL ≥ 17"
		clientLabel      = "内置 pg_basebackup 支持增量且版本兼容"
		walLevelLabel    = "wal_level 不为 minimal"
		replLabel        = "复制权限与物理复制连接"
		summarizeLabel   = "summarize_wal 已开启"
		tablespacesLabel = "无自定义表空间"
		walKeepLabel     = "wal_keep_size 已配置"
	)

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

// checkRepo 目标存储位置存在且已挂载
func (s *jobSvc) checkRepo(ctx context.Context, repoID int64) *jobapi.CheckItem {
	const label = "存储位置可达、已挂载"
	if repoID <= 0 {
		return &jobapi.CheckItem{Key: jobapi.CheckRepo, Label: label, Reason: "请选择存到哪个存储位置"}
	}
	msg, err := repoProblem(ctx, repoID)
	if err != nil {
		msg = err.Error()
	}
	if msg != "" {
		return &jobapi.CheckItem{Key: jobapi.CheckRepo, Label: label, Reason: msg}
	}
	return &jobapi.CheckItem{Key: jobapi.CheckRepo, Label: label, OK: true}
}

type checkBuilder struct{ items []*jobapi.CheckItem }

func (b *checkBuilder) add(c *jobapi.CheckItem) { b.items = append(b.items, c) }
func (b *checkBuilder) ok(key, label, detail string) {
	b.add(&jobapi.CheckItem{Key: key, Label: label, OK: true, Reason: detail})
}
func (b *checkBuilder) warn(key, label, reason, fix string) {
	b.add(&jobapi.CheckItem{Key: key, Label: label, OK: true, Warning: true, Reason: reason, Fix: fix})
}
func (b *checkBuilder) skip(key, label string) {
	b.add(&jobapi.CheckItem{Key: key, Label: label, Skipped: true, Reason: "前面的检查没有通过，已跳过"})
}

// note 这一项没有失败，但也没有真正检查（例如还没填路径）
func (b *checkBuilder) note(key, label, reason string) {
	b.add(&jobapi.CheckItem{Key: key, Label: label, Skipped: true, Reason: reason})
}
func (b *checkBuilder) fail(key, label, reason, fix string) {
	b.add(&jobapi.CheckItem{Key: key, Label: label, Reason: reason, Fix: fix})
}

func (b *checkBuilder) response() *jobapi.TestResponse {
	resp := &jobapi.TestResponse{OK: true, Checks: b.items}
	for _, c := range b.items {
		if !c.OK {
			resp.OK = false
		}
	}
	return resp
}

// ListDatabases 运行时展开「全部，含以后新建」：在 addr（opsnap 本机可连的地址：直连是数据库地址，
// 经 SSH 是已建立的本地转发）上列出全部库，去掉系统库，按名称排序。
func ListDatabases(ctx context.Context, j *job_entity.Job, addr string) ([]string, error) {
	probe, err := defaultProbes(j.SourceType)
	if err != nil {
		return nil, err
	}
	plain, err := plainPassword(j.DBPassword)
	if err != nil {
		return nil, err
	}
	dbs, err := probe.ListDatabases(ctx, Target{Type: j.SourceType, Addr: addr, User: j.DBUser, Password: plain, AuthDB: j.AuthDB})
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(dbs))
	for _, d := range dbs {
		if !job_entity.IsSystemDatabase(j.SourceType, d.Name) {
			names = append(names, d.Name)
		}
	}
	sort.Strings(names)
	return names, nil
}
