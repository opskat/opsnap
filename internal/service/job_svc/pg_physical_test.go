package job_svc

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	jobapi "github.com/opskat/opsnap/internal/api/job"
	"github.com/opskat/opsnap/internal/model/entity/job_entity"
	"github.com/opskat/opsnap/internal/repository/backupstate_repo"
)

// logicalOnlyProbe 只支持逻辑导出探测、不支持物理前置检查的探测替身
type logicalOnlyProbe struct{}

func (logicalOnlyProbe) ListDatabases(context.Context, Target) ([]Database, error) { return nil, nil }
func (logicalOnlyProbe) Diagnose(context.Context, Target) Diagnosis                { return Diagnosis{} }

func okPGPhysicalDiagnosis() PGPhysicalDiagnosis {
	return PGPhysicalDiagnosis{
		ServerMajor:        18,
		ServerVersion:      "18.6",
		WALLevel:           "replica",
		HasReplicationRole: true,
		SummarizeWAL:       "on",
		WALKeepSizeMB:      1024,
		WALKeepSizeDisplay: "1GB",
	}
}

func (f *fixture) postgresInput() jobapi.JobInput {
	return jobapi.JobInput{
		Name: "pg-main", SourceType: jobapi.SourcePostgres, BackupMode: jobapi.BackupModeLogical,
		ServerID: f.srvID, ConnMode: jobapi.ConnSSH,
		DBHost: "172.18.0.6", DBPort: 5432, DBUser: "backup", DBPassword: "pw",
		Databases: []string{"app", "orders"},
		RepoID:    f.repoID,
		Schedule:  jobapi.ScheduleInput{Kind: "daily", Time: "03:00"},
		Retention: jobapi.RetentionInput{Preset: "30d"},
		Advanced:  jobapi.AdvancedInput{ExtraArgs: []string{"--no-owner"}},
	}
}

func TestPostgresPhysicalConfigAndPreservation(t *testing.T) {
	f := setupJobTest(t)

	t.Run("未传 backup_mode 默认 logical，未传 full_interval_days 默认 7", func(t *testing.T) {
		in := f.postgresInput()
		in.BackupMode = ""
		in.Advanced.FullIntervalDays = nil
		created := f.create(t, in)
		assert.Equal(t, jobapi.BackupModeLogical, created.BackupMode)
		require.NotNil(t, created.Advanced.FullIntervalDays)
		assert.Equal(t, 7, *created.Advanced.FullIntervalDays)
	})

	t.Run("显式传 full_interval_days=0 保留 0，边界外报错", func(t *testing.T) {
		in := f.postgresInput()
		in.BackupMode = jobapi.BackupModeIncremental
		in.Databases = nil
		in.Advanced.FullIntervalDays = ptr(0)
		created := f.create(t, in)
		assert.Equal(t, jobapi.BackupModeIncremental, created.BackupMode)
		require.NotNil(t, created.Advanced.FullIntervalDays)
		assert.Equal(t, 0, *created.Advanced.FullIntervalDays)

		// 365 合法
		in.Advanced.FullIntervalDays = ptr(365)
		upd, err := f.svc.Update(f.ctx, jobapi.NewUpdateRequest(created.ID, &in))
		require.NoError(t, err)
		require.NotNil(t, upd.Advanced.FullIntervalDays)
		assert.Equal(t, 365, *upd.Advanced.FullIntervalDays)

		// -1 与 366 均按字段错误拒绝
		for _, bad := range []int{-1, 366} {
			in.Advanced.FullIntervalDays = ptr(bad)
			_, err := f.svc.Update(f.ctx, jobapi.NewUpdateRequest(created.ID, &in))
			assert.Contains(t, fieldErrors(t, err), "advanced.full_interval_days", bad)
		}
	})

	t.Run("非 PostgreSQL 任务不能选物理模式", func(t *testing.T) {
		for _, in := range []jobapi.JobInput{f.mysqlInput(), f.filesInput()} {
			in.BackupMode = jobapi.BackupModeIncremental
			_, err := f.svc.Create(f.ctx, jobapi.NewCreateRequest(&in))
			assert.Contains(t, fieldErrors(t, err), "backup_mode", in.SourceType)
		}
	})

	t.Run("PG 从逻辑切到物理时保留原库列表、全部库开关与附加参数，切回逻辑时恢复校验", func(t *testing.T) {
		in := f.postgresInput()
		in.Databases = []string{"app", "orders"}
		in.AllDatabases = false
		in.Advanced.ExtraArgs = []string{"--no-owner", "--verbose"}
		created := f.create(t, in)

		// 切到物理模式，即使前端不再传 databases/all_databases/extra_args，后端也保留原值
		phys := in
		phys.BackupMode = jobapi.BackupModeIncremental
		phys.Databases = nil
		phys.AllDatabases = true
		phys.Advanced.ExtraArgs = []string{"--should-be-ignored"}
		phys.Advanced.FullIntervalDays = ptr(14)
		upd, err := f.svc.Update(f.ctx, jobapi.NewUpdateRequest(created.ID, &phys))
		require.NoError(t, err)
		assert.Equal(t, jobapi.BackupModeIncremental, upd.BackupMode)
		assert.Equal(t, []string{"app", "orders"}, upd.Databases, "物理模式应保留原库列表")
		assert.False(t, upd.AllDatabases, "物理模式应保留原全部库开关")
		assert.Equal(t, []string{"--no-owner", "--verbose"}, upd.Advanced.ExtraArgs, "物理模式应保留原附加参数")
		require.NotNil(t, upd.Advanced.FullIntervalDays)
		assert.Equal(t, 14, *upd.Advanced.FullIntervalDays)

		// 再次编辑物理任务（如改名字），原值依然保留
		phys2 := phys
		phys2.Name = "pg-main-renamed"
		phys2.DBPassword = "已设置"
		upd2, err := f.svc.Update(f.ctx, jobapi.NewUpdateRequest(created.ID, &phys2))
		require.NoError(t, err)
		assert.Equal(t, []string{"app", "orders"}, upd2.Databases)
		assert.Equal(t, []string{"--no-owner", "--verbose"}, upd2.Advanced.ExtraArgs)

		// 切回逻辑导出：此时若未选库应报 databases 错，填回库后正常保存
		backBad := phys2
		backBad.BackupMode = jobapi.BackupModeLogical
		backBad.Databases = nil
		backBad.AllDatabases = false
		_, err = f.svc.Update(f.ctx, jobapi.NewUpdateRequest(created.ID, &backBad))
		assert.Contains(t, fieldErrors(t, err), "databases")

		backOK := backBad
		backOK.Databases = upd2.Databases
		backOK.Advanced.ExtraArgs = upd2.Advanced.ExtraArgs
		// 前端切回逻辑导出时会省略 full_interval_days，后端必须保留原值（14）而不是重置为 7
		backOK.Advanced.FullIntervalDays = nil
		upd3, err := f.svc.Update(f.ctx, jobapi.NewUpdateRequest(created.ID, &backOK))
		require.NoError(t, err)
		assert.Equal(t, jobapi.BackupModeLogical, upd3.BackupMode)
		assert.Equal(t, []string{"app", "orders"}, upd3.Databases)
		assert.Equal(t, []string{"--no-owner", "--verbose"}, upd3.Advanced.ExtraArgs)
		require.NotNil(t, upd3.Advanced.FullIntervalDays)
		assert.Equal(t, 14, *upd3.Advanced.FullIntervalDays, "切回逻辑导出且未传 full_interval_days 时应保留原值")

		// 全量间隔为 0 的物理任务在切回逻辑并省略 full_interval_days 时同样应保留 0
		zeroPhys := phys2
		zeroPhys.Advanced.FullIntervalDays = ptr(0)
		updZero, err := f.svc.Update(f.ctx, jobapi.NewUpdateRequest(created.ID, &zeroPhys))
		require.NoError(t, err)
		require.NotNil(t, updZero.Advanced.FullIntervalDays)
		assert.Equal(t, 0, *updZero.Advanced.FullIntervalDays)

		backFromZero := backOK
		backFromZero.Advanced.FullIntervalDays = nil
		updZeroBack, err := f.svc.Update(f.ctx, jobapi.NewUpdateRequest(created.ID, &backFromZero))
		require.NoError(t, err)
		require.NotNil(t, updZeroBack.Advanced.FullIntervalDays)
		assert.Equal(t, 0, *updZeroBack.Advanced.FullIntervalDays, "全量间隔为 0 的任务切回逻辑省略字段时不应被重置为 7")
	})
}

func TestDuplicateAndDeleteWithBackupState(t *testing.T) {
	f := setupJobTest(t)
	in := f.postgresInput()
	in.BackupMode = jobapi.BackupModeIncremental
	in.Advanced.FullIntervalDays = ptr(0)
	src := f.create(t, in)

	seedState := func(jobID int64) {
		st := &job_entity.JobBackupState{JobID: jobID, Engine: "pg-physical", RunID: 100, Createtime: 100, Updatetime: 100}
		require.NoError(t, st.SetState([]byte(`{"snapshot":"snap-1"}`)))
		require.NoError(t, backupstate_repo.BackupState().Save(f.ctx, st))
	}
	seedState(src.ID)

	// 复制沿用备份方式与全量间隔，不复制本地引擎状态
	dup, err := f.svc.Duplicate(f.ctx, src.ID)
	require.NoError(t, err)
	assert.Equal(t, jobapi.BackupModeIncremental, dup.BackupMode)
	require.NotNil(t, dup.Advanced.FullIntervalDays)
	assert.Equal(t, 0, *dup.Advanced.FullIntervalDays)

	dupSt, err := backupstate_repo.BackupState().Latest(f.ctx, dup.ID)
	require.NoError(t, err)
	assert.Nil(t, dupSt, "复制任务不能带原任务的本地增量备份状态")

	// 原任务状态仍在
	srcSt, err := backupstate_repo.BackupState().Latest(f.ctx, src.ID)
	require.NoError(t, err)
	require.NotNil(t, srcSt)

	// 删除原任务一并清理其状态
	require.NoError(t, f.svc.Delete(f.ctx, src.ID))
	srcSt, err = backupstate_repo.BackupState().Latest(f.ctx, src.ID)
	require.NoError(t, err)
	assert.Nil(t, srcSt, "删除任务必须同步清理其本地增量备份状态")
}

func TestConnectionPostgresPhysical(t *testing.T) {
	f := setupJobTest(t)

	physInput := func() jobapi.JobInput {
		in := f.postgresInput()
		in.BackupMode = jobapi.BackupModeIncremental
		in.Databases = nil
		return in
	}

	t.Run("查询服务端参数失败时只报告版本错误并跳过其余项目", func(t *testing.T) {
		f.probe.pgPhysical = PGPhysicalDiagnosis{QueryErr: "permission denied for function pg_control_system"}
		f.pgClient = PGClientInfo{Found: true, Major: 18, SupportsInc: true}
		resp, err := f.svc.Test(f.ctx, jobapi.NewTestRequest(0, ptr(physInput())))
		require.NoError(t, err)
		assert.False(t, resp.OK)
		assert.True(t, checkOf(t, resp, jobapi.CheckDBReach).OK)
		assert.True(t, checkOf(t, resp, jobapi.CheckDBAuth).OK)
		version := checkOf(t, resp, jobapi.CheckPGVersion)
		assert.False(t, version.OK)
		assert.Contains(t, version.Reason, "查询服务端参数失败：permission denied for function pg_control_system")
		for _, key := range []string{jobapi.CheckPGClient, jobapi.CheckPGWALLevel, jobapi.CheckPGReplication, jobapi.CheckPGSummarizeWAL, jobapi.CheckPGTablespaces, jobapi.CheckPGWALKeepSize} {
			assert.True(t, checkOf(t, resp, key).Skipped, key)
		}
	})
	t.Run("取不到物理前置检查的探测实现时整个测试请求报错，不把可达与认证标为通过", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			probes func(string) (Probe, error)
		}{
			{"探测实现返回错误", func(string) (Probe, error) { return nil, errors.New("探测不可用") }},
			{"探测实现不支持物理前置检查", func(string) (Probe, error) { return logicalOnlyProbe{}, nil }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				svc := NewJob(Deps{
					Now:      func() time.Time { return f.now },
					Tunnel:   f.tunnel.open,
					Probes:   tc.probes,
					PGClient: func(context.Context) PGClientInfo { return PGClientInfo{Found: true, Major: 18, SupportsInc: true} },
					OpenFS: func(context.Context, int64) (Browser, func(), error) {
						return okPaths{}, func() {}, nil
					},
				})
				resp, err := svc.Test(f.ctx, jobapi.NewTestRequest(0, ptr(physInput())))
				require.Error(t, err)
				assert.Nil(t, resp)
			})
		}
	})

	t.Run("全部前置检查通过", func(t *testing.T) {
		f.probe.pgPhysical = okPGPhysicalDiagnosis()
		f.pgClient = PGClientInfo{Found: true, Major: 18, SupportsInc: true}
		resp, err := f.svc.Test(f.ctx, jobapi.NewTestRequest(0, ptr(physInput())))
		require.NoError(t, err)
		assert.True(t, resp.OK)
		assert.Equal(t, []string{
			jobapi.CheckSSH, jobapi.CheckDBReach, jobapi.CheckDBAuth,
			jobapi.CheckPGVersion, jobapi.CheckPGClient, jobapi.CheckPGWALLevel,
			jobapi.CheckPGReplication, jobapi.CheckPGSummarizeWAL, jobapi.CheckPGTablespaces,
			jobapi.CheckPGWALKeepSize, jobapi.CheckRepo,
		}, keys(resp))
		for _, c := range resp.Checks {
			assert.True(t, c.OK, c.Key)
			assert.False(t, c.Warning, c.Key)
		}
	})

	t.Run("wal_keep_size=0 返回警告态但不阻断 TestResponse.OK 且给出可复制设置命令", func(t *testing.T) {
		d := okPGPhysicalDiagnosis()
		d.WALKeepSizeMB = 0
		d.WALKeepSizeDisplay = "0"
		f.probe.pgPhysical = d
		resp, err := f.svc.Test(f.ctx, jobapi.NewTestRequest(0, ptr(physInput())))
		require.NoError(t, err)
		assert.True(t, resp.OK, "wal_keep_size=0 只标警告，不能把 TestResponse.OK 置为 false")
		wk := checkOf(t, resp, jobapi.CheckPGWALKeepSize)
		assert.True(t, wk.OK)
		assert.True(t, wk.Warning)
		assert.NotEmpty(t, wk.Reason)
		assert.Contains(t, wk.Fix, "wal_keep_size")
	})

	t.Run("内置 pg_basebackup 主版本低于服务端或不支持增量时失败", func(t *testing.T) {
		f.probe.pgPhysical = okPGPhysicalDiagnosis()
		f.pgClient = PGClientInfo{Found: true, Major: 17, SupportsInc: true}
		resp, err := f.svc.Test(f.ctx, jobapi.NewTestRequest(0, ptr(physInput())))
		require.NoError(t, err)
		assert.False(t, resp.OK)
		c := checkOf(t, resp, jobapi.CheckPGClient)
		assert.False(t, c.OK)
		assert.Contains(t, c.Reason, "17")
		assert.Contains(t, c.Reason, "18")

		f.pgClient = PGClientInfo{Found: true, Major: 18, SupportsInc: false}
		resp, err = f.svc.Test(f.ctx, jobapi.NewTestRequest(0, ptr(physInput())))
		require.NoError(t, err)
		assert.False(t, resp.OK)
		assert.False(t, checkOf(t, resp, jobapi.CheckPGClient).OK)
		f.pgClient = PGClientInfo{Found: true, Major: 18, SupportsInc: true}
	})

	t.Run("服务端 PG<17、wal_level=minimal、缺复制权限、缺 pg_hba、summarize_wal=off、自定义表空间逐项报错并给修复示例", func(t *testing.T) {
		// 缺复制权限 + summarize_wal=off + wal_level=minimal + 自定义表空间
		f.probe.pgPhysical = PGPhysicalDiagnosis{
			ServerMajor:        18,
			ServerVersion:      "18.6",
			WALLevel:           "minimal",
			HasReplicationRole: false,
			ReplicationConnErr: `no pg_hba.conf entry for replication connection from host "172.18.0.1"`,
			SummarizeWAL:       "off",
			CustomTablespaces:  []string{"fast_ssd"},
			WALKeepSizeMB:      0,
			WALKeepSizeDisplay: "0",
		}
		resp, err := f.svc.Test(f.ctx, jobapi.NewTestRequest(0, ptr(physInput())))
		require.NoError(t, err)
		assert.False(t, resp.OK)

		wl := checkOf(t, resp, jobapi.CheckPGWALLevel)
		assert.False(t, wl.OK)
		assert.Contains(t, wl.Fix, "wal_level")

		rep := checkOf(t, resp, jobapi.CheckPGReplication)
		assert.False(t, rep.OK)
		assert.Contains(t, rep.Fix, `ALTER ROLE "backup" REPLICATION;`)
		assert.Contains(t, rep.Fix, "pg_hba.conf")

		sw := checkOf(t, resp, jobapi.CheckPGSummarizeWAL)
		assert.False(t, sw.OK)
		assert.Contains(t, sw.Fix, "ALTER SYSTEM SET summarize_wal = on;")
		assert.Contains(t, sw.Fix, "pg_reload_conf()")

		ts := checkOf(t, resp, jobapi.CheckPGTablespaces)
		assert.False(t, ts.OK)
		assert.Contains(t, ts.Reason, "fast_ssd")

		// 有复制权限但仅 pg_hba 拒绝物理复制连接
		d := okPGPhysicalDiagnosis()
		d.ReplicationConnErr = `no pg_hba.conf entry for replication connection from host "10.0.0.2"`
		f.probe.pgPhysical = d
		resp, err = f.svc.Test(f.ctx, jobapi.NewTestRequest(0, ptr(physInput())))
		require.NoError(t, err)
		assert.False(t, resp.OK)
		rep = checkOf(t, resp, jobapi.CheckPGReplication)
		assert.False(t, rep.OK)
		assert.Contains(t, rep.Fix, "host replication backup")
		assert.Contains(t, rep.Fix, "pg_reload_conf()")

		// 服务端 PG 16：pg_version 失败且 pg_summarize_wal 跳过
		d16 := okPGPhysicalDiagnosis()
		d16.ServerMajor = 16
		d16.ServerVersion = "16.4"
		d16.SummarizeWAL = ""
		f.probe.pgPhysical = d16
		resp, err = f.svc.Test(f.ctx, jobapi.NewTestRequest(0, ptr(physInput())))
		require.NoError(t, err)
		assert.False(t, resp.OK)
		assert.False(t, checkOf(t, resp, jobapi.CheckPGVersion).OK)
		assert.True(t, checkOf(t, resp, jobapi.CheckPGSummarizeWAL).Skipped)
	})

	t.Run("连接测试提交非法的 backup_mode 直接报字段错误，不发网络请求", func(t *testing.T) {
		f.tunnel.calls = nil
		in := f.mysqlInput()
		in.BackupMode = jobapi.BackupModeIncremental
		_, err := f.svc.Test(f.ctx, jobapi.NewTestRequest(0, &in))
		assert.Contains(t, fieldErrors(t, err), "backup_mode")
		assert.Empty(t, f.tunnel.calls)
	})

	t.Run("直连、SSH 不通、连不上或认证失败时正确跳过物理前置检查", func(t *testing.T) {
		// 直连不含 ssh 检查项
		f.probe.pgPhysical = okPGPhysicalDiagnosis()
		directIn := physInput()
		directIn.ConnMode, directIn.ServerID = jobapi.ConnDirect, 0
		resp, err := f.svc.Test(f.ctx, jobapi.NewTestRequest(0, &directIn))
		require.NoError(t, err)
		assert.True(t, resp.OK)
		assert.NotContains(t, keys(resp), jobapi.CheckSSH)

		// 认证失败跳过所有 pg_* 检查项
		f.probe.pgPhysical = PGPhysicalDiagnosis{Auth: &ProbeError{Reason: ReasonAuthFailed, Message: "password failed"}}
		resp, err = f.svc.Test(f.ctx, jobapi.NewTestRequest(0, ptr(physInput())))
		require.NoError(t, err)
		assert.False(t, resp.OK)
		assert.True(t, checkOf(t, resp, jobapi.CheckDBReach).OK)
		assert.False(t, checkOf(t, resp, jobapi.CheckDBAuth).OK)
		for _, k := range []string{
			jobapi.CheckPGVersion, jobapi.CheckPGClient, jobapi.CheckPGWALLevel,
			jobapi.CheckPGReplication, jobapi.CheckPGSummarizeWAL, jobapi.CheckPGTablespaces, jobapi.CheckPGWALKeepSize,
		} {
			assert.True(t, checkOf(t, resp, k).Skipped, k)
		}

		// 内置 pg_basebackup 缺失时报错
		f.probe.pgPhysical = okPGPhysicalDiagnosis()
		f.pgClient = PGClientInfo{Found: false, Err: "executable file not found"}
		resp, err = f.svc.Test(f.ctx, jobapi.NewTestRequest(0, ptr(physInput())))
		require.NoError(t, err)
		assert.False(t, resp.OK)
		assert.False(t, checkOf(t, resp, jobapi.CheckPGClient).OK)
		f.pgClient = PGClientInfo{Found: true, Major: 18, SupportsInc: true}
	})
}

func TestParsePGBasebackupMajor(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want int
		ok   bool
	}{
		{"pg_basebackup (PostgreSQL) 18.4 (Debian 18.4-1.pgdg120+1)", 18, true},
		{"pg_basebackup (PostgreSQL) 17.0", 17, true},
		{"pg_basebackup (PostgreSQL) 18beta1", 18, true},
		{"pg_basebackup (Debian 12) 17.4", 17, true},
		{"pg_basebackup 17.2", 17, true},
		{"unknown output", 0, false},
	} {
		got, ok := parsePGBasebackupMajor(tc.in)
		assert.Equal(t, tc.ok, ok, tc.in)
		assert.Equal(t, tc.want, got, tc.in)
	}
}
