package job_repo

import (
	"context"
	"testing"

	"github.com/cago-frame/cago/database/db"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/opskat/opsnap/internal/model/entity/job_entity"
	"github.com/opskat/opsnap/migrations"
)

func setupDB(t *testing.T) context.Context {
	t.Helper()
	gdb, err := gorm.Open(sqlite.Open("file::memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := gdb.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, migrations.RunMigrations(gdb))
	return db.WithContextDB(context.Background(), gdb)
}

// newJob 保存一个最小可用的任务
func newJob(t *testing.T, ctx context.Context, name string) *job_entity.Job {
	t.Helper()
	j := &job_entity.Job{
		Name: name, SourceType: job_entity.SourceFiles, RepoID: 1,
		Paths: []string{"/data"}, Excludes: []string{}, Databases: []string{}, ExtraArgs: []string{},
		ScheduleKind: "daily", ScheduleTime: "03:00", RetentionPreset: "30d",
		TimeoutSec: job_entity.DefaultTimeoutSec, Compression: job_entity.CompressionAuto,
	}
	require.NoError(t, NewJob().Create(ctx, j))
	return j
}

func TestForgetPending(t *testing.T) {
	ctx := setupDB(t)
	repo := NewJob()
	clean := newJob(t, ctx, "没有待清理")
	pending := newJob(t, ctx, "待清理")
	other := newJob(t, ctx, "另一个待清理")

	// 默认没有待清理
	list, err := repo.ListForgetPending(ctx)
	require.NoError(t, err)
	assert.Empty(t, list)

	require.NoError(t, repo.SetForgetPending(ctx, other.ID, 200, "密钥不对"))
	require.NoError(t, repo.SetForgetPending(ctx, pending.ID, 100, ""))

	list, err = repo.ListForgetPending(ctx)
	require.NoError(t, err)
	require.Len(t, list, 2)
	assert.Equal(t, pending.ID, list[0].ID, "按 ID 升序")
	assert.Equal(t, other.ID, list[1].ID)
	assert.Equal(t, int64(100), list[0].ForgetPendingAt)
	assert.Empty(t, list[0].ForgetPendingError)
	assert.Equal(t, "密钥不对", list[1].ForgetPendingError)

	// 只改这两列：配置不动
	got, err := repo.Find(ctx, pending.ID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "待清理", got.Name)
	assert.Equal(t, []string{"/data"}, got.Paths)
	assert.Zero(t, got.Updatetime)

	// 清除标记后不再列出
	require.NoError(t, repo.SetForgetPending(ctx, pending.ID, 0, ""))
	list, err = repo.ListForgetPending(ctx)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, other.ID, list[0].ID)

	// 没有标记的任务始终不在列表里
	got, err = repo.Find(ctx, clean.ID)
	require.NoError(t, err)
	assert.Zero(t, got.ForgetPendingAt)
}

// TestUpdateKeepsForgetPending 编辑任务不能清掉待清理：Update 是整体保存配置，运行状态不归它管
func TestUpdateKeepsForgetPending(t *testing.T) {
	ctx := setupDB(t)
	repo := NewJob()
	j := newJob(t, ctx, "改了名字")
	require.NoError(t, repo.SetForgetPending(ctx, j.ID, 1000, "密钥不对"))

	// 模拟编辑：拿到任务、改配置、整体保存
	got, err := repo.Find(ctx, j.ID)
	require.NoError(t, err)
	got.Name = "新名字"
	got.RetentionPreset = "long"
	require.NoError(t, repo.Update(ctx, got))

	after, err := repo.Find(ctx, j.ID)
	require.NoError(t, err)
	assert.Equal(t, "新名字", after.Name)
	assert.Equal(t, "long", after.RetentionPreset)
	assert.Equal(t, int64(1000), after.ForgetPendingAt, "待清理是运行状态，编辑配置不该清掉它")
	assert.Equal(t, "密钥不对", after.ForgetPendingError)
}

// TestMarkForgetPendingOnlySetsAnchorOnce 打标记只在没有锚点时写入：运行途中补做刚清掉标记时不能凭内存里的旧值跳过
func TestMarkForgetPendingOnlySetsAnchorOnce(t *testing.T) {
	ctx := setupDB(t)
	repo := NewJob()
	j := newJob(t, ctx, "j")

	require.NoError(t, repo.MarkForgetPending(ctx, j.ID, 1000))
	got, err := repo.Find(ctx, j.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(1000), got.ForgetPendingAt)

	// 已有锚点：第二次延后不覆盖首次时间
	require.NoError(t, repo.MarkForgetPending(ctx, j.ID, 2000))
	got, err = repo.Find(ctx, j.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(1000), got.ForgetPendingAt)

	// 补做清掉标记之后，下一次延后重新写锚点
	require.NoError(t, repo.SetForgetPending(ctx, j.ID, 0, ""))
	require.NoError(t, repo.MarkForgetPending(ctx, j.ID, 3000))
	got, err = repo.Find(ctx, j.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(3000), got.ForgetPendingAt)
}

func TestPGManifestLifecycleAndDeleteCleanup(t *testing.T) {
	ctx := setupDB(t)
	repo := NewJob()
	j1 := newJob(t, ctx, "pg-1")
	j2 := newJob(t, ctx, "pg-2")

	// 初始没有已提交清单
	got, err := repo.LatestCommittedPGManifest(ctx, j1.ID)
	require.NoError(t, err)
	assert.Nil(t, got)

	// 暂存清单不会作为已提交清单返回
	m1 := &job_entity.JobPGManifest{
		JobID: j1.ID, SnapshotID: "snap-1", ChainID: "chain-a", Seq: 1,
		SystemID: "sys-1", PGMajor: 18, ManifestEnc: "enc-1",
		Createtime: 100, Updatetime: 100,
	}
	require.NoError(t, repo.StagePGManifest(ctx, m1))
	got, err = repo.LatestCommittedPGManifest(ctx, j1.ID)
	require.NoError(t, err)
	assert.Nil(t, got, "未提交的暂存清单不应被 LatestCommittedPGManifest 返回")

	// 提交 snap-1 后成为最新已提交清单
	require.NoError(t, repo.CommitPGManifest(ctx, j1.ID, "snap-1", 110))
	got, err = repo.LatestCommittedPGManifest(ctx, j1.ID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "snap-1", got.SnapshotID)
	assert.Equal(t, "enc-1", got.ManifestEnc)
	assert.True(t, got.Committed)
	assert.Equal(t, int64(110), got.Updatetime)

	// 暂存 snap-2 但随后回滚删除：snap-1 仍保持完好
	m2 := &job_entity.JobPGManifest{
		JobID: j1.ID, SnapshotID: "snap-2", ChainID: "chain-a", Seq: 2,
		SystemID: "sys-1", PGMajor: 18, ManifestEnc: "enc-2",
		Createtime: 200, Updatetime: 200,
	}
	require.NoError(t, repo.StagePGManifest(ctx, m2))
	require.NoError(t, repo.DeletePGManifest(ctx, j1.ID, "snap-2"))
	got, err = repo.LatestCommittedPGManifest(ctx, j1.ID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "snap-1", got.SnapshotID, "删除暂存清单不得影响上一份已提交清单")

	// 提交一个不存在的快照必须报错，且不能删掉上一份已提交清单
	assert.Error(t, repo.CommitPGManifest(ctx, j1.ID, "snap-missing", 210))
	got, err = repo.LatestCommittedPGManifest(ctx, j1.ID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "snap-1", got.SnapshotID)

	// 暂存 snap-3 并提交：成为新清单，旧清单 snap-1 被原子清理（只保留最新一份）
	m3 := &job_entity.JobPGManifest{
		JobID: j1.ID, SnapshotID: "snap-3", ChainID: "chain-a", Seq: 2,
		SystemID: "sys-1", PGMajor: 18, ManifestEnc: "enc-3",
		Createtime: 300, Updatetime: 300,
	}
	require.NoError(t, repo.StagePGManifest(ctx, m3))
	require.NoError(t, repo.CommitPGManifest(ctx, j1.ID, "snap-3", 310))
	got, err = repo.LatestCommittedPGManifest(ctx, j1.ID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "snap-3", got.SnapshotID)
	var count int64
	require.NoError(t, db.Ctx(ctx).Model(&job_entity.JobPGManifest{}).Where("job_id = ?", j1.ID).Count(&count).Error)
	assert.Equal(t, int64(1), count, "提交新清单后该任务只保留一份最新清单")

	// 给 j2 也写入一份已提交清单，验证删除 j1 不影响 j2
	mOther := &job_entity.JobPGManifest{
		JobID: j2.ID, SnapshotID: "snap-other", ChainID: "chain-b", Seq: 1,
		SystemID: "sys-2", PGMajor: 18, ManifestEnc: "enc-other",
		Createtime: 400, Updatetime: 400,
	}
	require.NoError(t, repo.StagePGManifest(ctx, mOther))
	require.NoError(t, repo.CommitPGManifest(ctx, j2.ID, "snap-other", 410))

	// 删除任务 j1 一并清理其清单
	require.NoError(t, repo.Delete(ctx, j1.ID))
	got, err = repo.LatestCommittedPGManifest(ctx, j1.ID)
	require.NoError(t, err)
	assert.Nil(t, got)
	require.NoError(t, db.Ctx(ctx).Model(&job_entity.JobPGManifest{}).Where("job_id = ?", j1.ID).Count(&count).Error)
	assert.Zero(t, count)

	// j2 清单完好，DeletePGManifestsByJob 可显式清空 j2
	got, err = repo.LatestCommittedPGManifest(ctx, j2.ID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "snap-other", got.SnapshotID)
	require.NoError(t, repo.DeletePGManifestsByJob(ctx, j2.ID))
	got, err = repo.LatestCommittedPGManifest(ctx, j2.ID)
	require.NoError(t, err)
	assert.Nil(t, got)
}
