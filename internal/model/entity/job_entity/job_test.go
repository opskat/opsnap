package job_entity

import (
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/opskat/opsnap/internal/pkg/secret"
)

func TestDBAddr(t *testing.T) {
	for _, c := range []struct{ host, want string }{
		{"10.0.0.5", "10.0.0.5:3306"},
		{"db.internal", "db.internal:3306"},
		// IPv6 地址要加方括号，否则端口和地址分不开，转发、探测和导出都会失败
		{"fd00::5", "[fd00::5]:3306"},
	} {
		j := &Job{DBHost: c.host, DBPort: 3306}
		assert.Equal(t, c.want, j.DBAddr(), c.host)
		host, port, err := net.SplitHostPort(j.DBAddr())
		require.NoError(t, err, c.host)
		assert.Equal(t, c.host, host)
		assert.Equal(t, "3306", port)
	}
}

// 保存时就拒绝导出命令在运行时才会拒绝的值，否则任务能保存却每次运行都失败
func TestValidateRejectsWhatDumpRejects(t *testing.T) {
	base := func() *Job {
		return &Job{
			Name: "db", SourceType: SourcePostgres, ConnMode: ConnDirect,
			DBHost: "10.0.0.5", DBPort: 5432, DBUser: "backup", Databases: []string{"app"},
		}
	}
	fields := func(j *Job) []string {
		errs := j.ValidateConfig()
		out := make([]string, 0, len(errs))
		for _, e := range errs {
			out = append(out, e.Field)
		}
		return out
	}
	require.NotContains(t, fields(base()), "databases")
	require.NotContains(t, fields(base()), "db_host")

	j := base()
	j.DBHost = "-oProxyCommand=x"
	assert.Contains(t, fields(j), "db_host")
	for _, db := range []string{"-v", "dbname=other host=evil", "postgresql://evil/app"} {
		j := base()
		j.Databases = []string{db}
		assert.Contains(t, fields(j), "databases", db)
	}
	j = base()
	j.SourceType = SourceMySQL
	j.DBPort = 3306
	j.Databases = []string{"--all-databases"}
	assert.Contains(t, fields(j), "databases")
}

func TestValidateIncrementalMode(t *testing.T) {
	validBase := func() *Job {
		return &Job{
			Name: "pg", SourceType: SourcePostgres, BackupMode: BackupModeIncremental,
			ConnMode: ConnDirect, DBHost: "10.0.0.5", DBPort: 5432, DBUser: "backup",
			RepoID: 1, ScheduleKind: "daily", ScheduleTime: "03:00",
			RetentionPreset: "7d", TimeoutSec: DefaultTimeoutSec, Compression: CompressionAuto,
			FullIntervalDays: DefaultFullIntervalDays,
		}
	}

	t.Run("增量模式不需要库列表，也不校验保留的附加参数", func(t *testing.T) {
		j := validBase()
		j.Databases = nil
		j.AllDatabases = false
		j.ExtraArgs = []string{"--bad\narg"}
		assert.True(t, j.IsIncremental())
		assert.Equal(t, "pg-physical", j.IncrementalEngine())
		assert.Empty(t, j.ValidateConfig())
	})

	t.Run("没有登记增量引擎的数据源不允许增量模式", func(t *testing.T) {
		for _, src := range []string{SourceMySQL, SourceRedis, SourceMongoDB, SourceFiles} {
			j := validBase()
			j.SourceType = src
			j.BackupMode = BackupModeIncremental
			if src == SourceFiles {
				j.ServerID = 1
				j.Paths = []string{"/data"}
			}
			assert.False(t, j.IsIncremental(), src)
			assert.Empty(t, j.IncrementalEngine(), src)
			assert.True(t, j.ValidateConfig().Has("backup_mode"), src)
		}
	})

	t.Run("非法的备份方式值归到 backup_mode", func(t *testing.T) {
		j := validBase()
		j.BackupMode = "physical-unknown"
		assert.True(t, j.ValidateConfig().Has("backup_mode"))
	})

	t.Run("全量间隔 0 到 365 合法，越界归到 advanced.full_interval_days", func(t *testing.T) {
		for _, d := range []int{0, 1, 7, 365} {
			j := validBase()
			j.FullIntervalDays = d
			assert.False(t, j.ValidateConfig().Has("advanced.full_interval_days"), d)
		}
		for _, d := range []int{-1, 366, 1000} {
			j := validBase()
			j.FullIntervalDays = d
			assert.True(t, j.ValidateConfig().Has("advanced.full_interval_days"), d)
		}
	})
}

func TestJobBackupStateEncodeDecode(t *testing.T) {
	s, err := secret.New("manifest-test-master-key")
	require.NoError(t, err)
	secret.SetDefault(s)
	t.Cleanup(func() { secret.SetDefault(nil) })

	raw := []byte(`{"PostgreSQL-Backup-Manifest-Version":2,"Files":[{"Path":"PG_VERSION","Size":3}]}`)
	m := &JobBackupState{JobID: 1, Engine: "pg-physical", RunID: 1}
	require.NoError(t, m.SetState(raw))
	assert.NotEmpty(t, m.StateEnc)
	assert.NotContains(t, m.StateEnc, "PG_VERSION", "状态应经过压缩和加密，不存明文")

	got, err := m.DecodeState()
	require.NoError(t, err)
	assert.Equal(t, raw, got)

	// 换错误的主密钥解不开
	other, err := secret.New("other-master-key")
	require.NoError(t, err)
	secret.SetDefault(other)
	_, err = m.DecodeState()
	assert.Error(t, err)
}
