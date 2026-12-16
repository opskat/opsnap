package run_svc

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cago-frame/cago/pkg/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/opskat/opsnap/internal/model/entity/job_entity"
	"github.com/opskat/opsnap/internal/model/entity/repo_entity"
	"github.com/opskat/opsnap/internal/model/entity/run_entity"
	"github.com/opskat/opsnap/internal/pkg/cmdbuild"
	"github.com/opskat/opsnap/internal/pkg/executor"
	"github.com/opskat/opsnap/internal/pkg/repolock"
	"github.com/opskat/opsnap/internal/pkg/secret"
	"github.com/opskat/opsnap/internal/repository/job_repo"
	"github.com/opskat/opsnap/internal/repository/repo_repo"
	"github.com/opskat/opsnap/internal/repository/run_repo"
)

// logRecorder 收集日志文本，用来断言「同一个失败原因只记一次」
type logRecorder struct {
	mu    sync.Mutex
	lines []string
}

func (r *logRecorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, string(p))
	return len(p), nil
}

func (r *logRecorder) contains(s string) bool { return r.count(s) > 0 }

func (r *logRecorder) count(s string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, l := range r.lines {
		if strings.Contains(l, s) {
			n++
		}
	}
	return n
}

// captureLog 把全局日志换成收集器；补做清理没有运行记录，靠日志观察
func captureLog(t *testing.T) *logRecorder {
	t.Helper()
	rec := &logRecorder{}
	core := zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()), zapcore.AddSync(rec), zapcore.InfoLevel)
	old := logger.Default()
	logger.SetLogger(zap.New(core))
	t.Cleanup(func() { logger.SetLogger(old) })
	return rec
}

// otherRepo 再建一个存储位置，用于验证「一个位置忙不影响另一个」
func (f *fixture) otherRepo(t *testing.T) int64 {
	t.Helper()
	key, err := secret.Default().Encrypt(repoKey)
	require.NoError(t, err)
	rp := &repo_entity.Repo{
		Name: "nas-2", Type: repo_entity.TypeLocal, Params: repo_entity.Params{Path: f.mount},
		OpsnapKey: key, Status: repo_entity.StatusOK, FreeSpace: repo_entity.FreeSpaceUnknown,
	}
	require.NoError(t, repo_repo.Repo().Create(f.ctx, rp))
	return rp.ID
}

// pendingJob 保存一个带待清理标记的任务
func (f *fixture) pendingJob(t *testing.T, repoID int64, name string, at int64) *job_entity.Job {
	t.Helper()
	j := f.addJob(t, &job_entity.Job{
		Name: name, SourceType: job_entity.SourceRedis, ConnMode: job_entity.ConnDirect, DBHost: "h", DBPort: 1,
	})
	if repoID != f.repoID {
		require.NoError(t, f.db.Model(&job_entity.Job{}).Where("id = ?", j.ID).Update("repo_id", repoID).Error)
		j.RepoID = repoID
	}
	require.NoError(t, job_repo.Job().SetForgetPending(f.ctx, j.ID, at, ""))
	j.ForgetPendingAt = at
	return j
}

// stubExpiredForJob 为指定任务预置一组包含过期快照的 restic snapshots 输出
func stubExpiredForJob(f *fixture, j *job_entity.Job, expiredID, keepID string, age time.Duration) {
	now := time.Date(2026, 12, 15, 3, 0, 0, 0, time.UTC)
	jt := jobTag(j.ID)
	out := "[" + strings.Join([]string{
		makeSnapJSON(expiredID, now.Add(-age), nil, []string{"/redis/dump.rdb"}, []string{jt}),
		makeSnapJSON(keepID, now, nil, []string{"/redis/dump.rdb"}, []string{jt}),
	}, ",") + "]"
	f.exec.On(func(c cmdbuild.Cmd) bool {
		return c.Name == "restic" && len(c.Args) > 0 && c.Args[0] == "snapshots" && strings.Contains(strings.Join(c.Args, " "), jt)
	}, executor.Step{Output: out})
}

func TestCleanupForgetPending(t *testing.T) {
	t.Run("存储位置被占用时一条 forget 都不执行", func(t *testing.T) {
		f := setupRunTest(t)
		j := f.pendingJob(t, f.repoID, "待清理", 1000)
		busy, ok := repolock.TryAcquire(f.repoID, repolock.Shared)
		require.True(t, ok)
		defer busy()

		require.NoError(t, f.svc.CleanupForgetPending(f.ctx))

		assert.Empty(t, calls(f.exec, "restic", "forget"), "有备份在写时不碰仓库")
		got, err := job_repo.Job().Find(f.ctx, j.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(1000), got.ForgetPendingAt, "标记留着等下一轮")
	})

	t.Run("空闲时按各任务当下的保留规则补做并清标记", func(t *testing.T) {
		f := setupRunTest(t)
		week := f.pendingJob(t, f.repoID, "七天", 1000)
		require.NoError(t, f.db.Model(&job_entity.Job{}).Where("id = ?", week.ID).
			Update("retention_preset", "7d").Error)
		long := f.pendingJob(t, f.repoID, "长期", 2000)
		require.NoError(t, f.db.Model(&job_entity.Job{}).Where("id = ?", long.ID).
			Update("retention_preset", "long").Error)
		// 已暂停的任务也要补做
		require.NoError(t, job_repo.Job().SetPaused(f.ctx, week.ID, true, 1))

		// week（7d）：10 天前快照应被删；long（7d/4w/6m）：8 个月前快照应被删
		stubExpiredForJob(f, week, "1111aaaa1111aaaa", "1111bbbb1111bbbb", 10*24*time.Hour)
		now := time.Date(2026, 12, 15, 3, 0, 0, 0, time.UTC)
		longTag := jobTag(long.ID)
		var longSnaps []string
		// 构造 8 个不同月的快照，最老的一个超出 long 的 7 天/4 周/6 月名额
		for m := 0; m < 8; m++ {
			id := fmt.Sprintf("222200000000000%d", m)
			longSnaps = append(longSnaps, makeSnapJSON(id, now.AddDate(0, -m, 0), nil, []string{"/redis/dump.rdb"}, []string{longTag}))
		}
		f.exec.On(func(c cmdbuild.Cmd) bool {
			return c.Name == "restic" && len(c.Args) > 0 && c.Args[0] == "snapshots" && strings.Contains(strings.Join(c.Args, " "), longTag)
		}, executor.Step{Output: "[" + strings.Join(longSnaps, ",") + "]"})

		require.NoError(t, f.svc.CleanupForgetPending(f.ctx))

		forgets := calls(f.exec, "restic", "forget")
		require.Len(t, forgets, 2)
		// 按任务 ID 升序，经 retention.Evaluate 演算后各删自己的过期快照 ID
		assert.Equal(t, []string{"--", "1111aaaa1111aaaa"}, forgets[0].Args[len(forgets[0].Args)-2:])
		assert.Equal(t, []string{"--", "2222000000000007"}, forgets[1].Args[len(forgets[1].Args)-2:])

		for _, j := range []*job_entity.Job{week, long} {
			got, ferr := job_repo.Job().Find(f.ctx, j.ID)
			require.NoError(t, ferr)
			assert.Zero(t, got.ForgetPendingAt, "补做成功后清标记")
			assert.Empty(t, got.ForgetPendingError)
		}
		pending, err := job_repo.Job().ListForgetPending(f.ctx)
		require.NoError(t, err)
		assert.Empty(t, pending)
	})

	t.Run("一个存储位置忙不影响另一个空闲的", func(t *testing.T) {
		f := setupRunTest(t)
		free := f.pendingJob(t, f.repoID, "空闲位置上的任务", 1000)
		stubExpiredForJob(f, free, "3333aaaa3333aaaa", "3333bbbb3333bbbb", 40*24*time.Hour)
		busyRepo := f.otherRepo(t)
		busyJob := f.pendingJob(t, busyRepo, "忙位置上的任务", 2000)
		stubExpiredForJob(f, busyJob, "4444aaaa4444aaaa", "4444bbbb4444bbbb", 40*24*time.Hour)
		busy, ok := repolock.TryAcquire(busyRepo, repolock.Shared)
		require.True(t, ok)
		defer busy()

		require.NoError(t, f.svc.CleanupForgetPending(f.ctx))

		forgets := calls(f.exec, "restic", "forget")
		require.Len(t, forgets, 1)
		assert.Contains(t, forgets[0].Args, "3333aaaa3333aaaa")
	})

	t.Run("补做时又撞锁：标记留着，不算失败", func(t *testing.T) {
		f := setupRunTest(t)
		j := f.pendingJob(t, f.repoID, "待清理", 1000)
		stubExpiredForJob(f, j, "5555aaaa5555aaaa", "5555bbbb5555bbbb", 40*24*time.Hour)
		f.exec.On(executor.Match("restic", "forget"), executor.Step{ExitCode: 11, Output: lockedOutput})

		rec := captureLog(t)
		require.NoError(t, f.svc.CleanupForgetPending(f.ctx))

		got, err := job_repo.Job().Find(f.ctx, j.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(1000), got.ForgetPendingAt)
		assert.Empty(t, got.ForgetPendingError, "撞锁不是失败，不记原因")
		assert.False(t, rec.contains("补做清理旧快照失败"))
	})

	t.Run("被锁以外的失败：保留标记与原因，同一原因只记一次日志", func(t *testing.T) {
		f := setupRunTest(t)
		j := f.pendingJob(t, f.repoID, "待清理", 1000)
		stubExpiredForJob(f, j, "6666aaaa6666aaaa", "6666bbbb6666bbbb", 40*24*time.Hour)
		// 同一个失败原因两次，然后换一个原因
		f.exec.On(executor.Match("restic", "forget"),
			executor.Step{ExitCode: 1, Output: `{"message_type":"exit_error","code":1,"message":"wrong password"}`},
			executor.Step{ExitCode: 1, Output: `{"message_type":"exit_error","code":1,"message":"wrong password"}`},
			executor.Step{ExitCode: 1, Output: `{"message_type":"exit_error","code":1,"message":"no such host"}`})

		rec := captureLog(t)
		require.NoError(t, f.svc.CleanupForgetPending(f.ctx))
		got, err := job_repo.Job().Find(f.ctx, j.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(1000), got.ForgetPendingAt, "还欠着这次清理")
		assert.Contains(t, got.ForgetPendingError, "wrong password")
		assert.Equal(t, 1, rec.count("补做清理旧快照失败"), "第一次失败记一条")

		// 同一个原因再来一次：不重复刷日志
		require.NoError(t, f.svc.CleanupForgetPending(f.ctx))
		assert.Equal(t, 1, rec.count("补做清理旧快照失败"))

		// 换了个原因：再记一条
		require.NoError(t, f.svc.CleanupForgetPending(f.ctx))
		assert.Equal(t, 2, rec.count("补做清理旧快照失败"))
	})

	t.Run("成功时写一条日志，说明删了几个过期快照", func(t *testing.T) {
		f := setupRunTest(t)
		j := f.pendingJob(t, f.repoID, "待清理", 1000)
		stubExpiredForJob(f, j, "7777aaaa7777aaaa", "7777bbbb7777bbbb", 40*24*time.Hour)
		f.exec.On(executor.Match("restic", "forget"), executor.Step{Output: `[{"remove":[{"id":"aaaa"},{"id":"bbbb"}]}]`})

		rec := captureLog(t)
		require.NoError(t, f.svc.CleanupForgetPending(f.ctx))
		assert.True(t, rec.contains("删除了 2 个过期快照"), strings.Join(rec.lines, ""))
	})

	t.Run("存储位置读不出来：记一条日志，其他任务照做，标记留着", func(t *testing.T) {
		f := setupRunTest(t)
		gone := f.pendingJob(t, f.repoID, "位置没了", 1000)
		fine := f.pendingJob(t, f.repoID, "正常", 2000)
		stubExpiredForJob(f, fine, "8888aaaa8888aaaa", "8888bbbb8888bbbb", 40*24*time.Hour)
		// 让第一个任务指向一个不存在的存储位置
		require.NoError(t, f.db.Model(&job_entity.Job{}).Where("id = ?", gone.ID).Update("repo_id", 9999).Error)

		rec := captureLog(t)
		require.NoError(t, f.svc.CleanupForgetPending(f.ctx))

		forgets := calls(f.exec, "restic", "forget")
		require.Len(t, forgets, 1)
		assert.Contains(t, forgets[0].Args, "8888aaaa8888aaaa")
		assert.True(t, rec.contains("补做清理旧快照失败"))
		got, err := job_repo.Job().Find(f.ctx, gone.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(1000), got.ForgetPendingAt, "位置没了不算这个任务的错，标记留着")
	})
}

// TestCleanupForgetPendingDiscardsFailedRuns 补做同时删除失败运行留下的快照：
// 回滚撞锁时没删掉的快照仍带着 run:<id> 标签，按运行记录的状态找出来删掉
func TestCleanupForgetPendingDiscardsFailedRuns(t *testing.T) {
	addRun := func(f *fixture, j *job_entity.Job, status string) int64 {
		r := run_entity.New(j.ID, j.Name, run_entity.TriggerSchedule, time.Now())
		r.Status = status
		require.NoError(t, run_repo.Run().Create(f.ctx, r))
		return r.ID
	}
	base := time.Date(2026, 12, 15, 3, 0, 0, 0, time.UTC)
	snapAt := func(id string, at time.Time, tags ...string) string {
		return makeSnapJSON(id, at, nil, []string{"/redis/dump.rdb"}, tags)
	}

	t.Run("只删失败运行的快照，然后照常按保留规则清理并清标记", func(t *testing.T) {
		f := setupRunTest(t)
		j := f.pendingJob(t, f.repoID, "待清理", 1000)
		failed := addRun(f, j, run_entity.StatusFailed)
		ok := addRun(f, j, run_entity.StatusSuccess)
		warn := addRun(f, j, run_entity.StatusWarning)
		jt := "job:" + strconv.FormatInt(j.ID, 10)
		f.exec.On(executor.Match("restic", "snapshots"), executor.Step{Output: "[" + strings.Join([]string{
			snapAt("aaaaaaaa1111", base, jt, fmt.Sprintf("run:%d", failed)),
			snapAt("bbbbbbbb2222", base, jt, fmt.Sprintf("run:%d", ok)),
			snapAt("cccccccc3333", base.Add(-24*time.Hour), jt, fmt.Sprintf("run:%d", warn)),
			snapAt("dddddddd4444", base.Add(-2*24*time.Hour), jt, "run:99999"), // 运行记录已过期：不知道结果，不动
			snapAt("eeeeeeee5555", base.Add(-40*24*time.Hour), jt),             // 超过 30 天保留期的有效快照：应由保留规则删除
		}, ",") + "]"})

		rec := captureLog(t)
		require.NoError(t, f.svc.CleanupForgetPending(f.ctx))

		snaps := calls(f.exec, "restic", "snapshots")
		require.Len(t, snaps, 1)
		assert.Contains(t, strings.Join(snaps[0].Args, " "), "--tag "+jt, "只查这个任务的快照")
		forgets := calls(f.exec, "restic", "forget")
		require.Len(t, forgets, 2)
		assert.Equal(t, []string{"--", "aaaaaaaa1111"}, forgets[0].Args[len(forgets[0].Args)-2:])
		assert.NotContains(t, forgets[0].Args, "--retry-lock", "补做持有独占锁，不再等")
		assert.Equal(t, []string{"--", "eeeeeeee5555"}, forgets[1].Args[len(forgets[1].Args)-2:], "随后按保留规则删除过期快照 ID")

		got, err := job_repo.Job().Find(f.ctx, j.ID)
		require.NoError(t, err)
		assert.Zero(t, got.ForgetPendingAt)
		assert.True(t, rec.contains("1 个失败运行留下的快照"), strings.Join(rec.lines, ""))
	})

	t.Run("快照所属的运行还没记完结果：先不删，标记留着等下一轮", func(t *testing.T) {
		f := setupRunTest(t)
		j := f.pendingJob(t, f.repoID, "待清理", 1000)
		running := addRun(f, j, run_entity.StatusRunning)
		jt := "job:" + strconv.FormatInt(j.ID, 10)
		f.exec.On(executor.Match("restic", "snapshots"), executor.Step{Output: "[" + strings.Join([]string{
			snapAt("aaaaaaaa1111", base, jt, fmt.Sprintf("run:%d", running)),
			snapAt("eeeeeeee5555", base.Add(-40*24*time.Hour), jt),
			snapAt("bbbbbbbb2222", base, jt),
		}, ",") + "]"})

		require.NoError(t, f.svc.CleanupForgetPending(f.ctx))

		forgets := calls(f.exec, "restic", "forget")
		require.Len(t, forgets, 1, "只做按保留规则的清理")
		assert.NotContains(t, forgets[0].Args, "aaaaaaaa1111")
		assert.Contains(t, forgets[0].Args, "eeeeeeee5555")
		got, err := job_repo.Job().Find(f.ctx, j.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(1000), got.ForgetPendingAt, "还欠着这个快照的去留")
	})

	t.Run("删除时撞锁：标记留着，不算失败，也不做按保留规则的清理", func(t *testing.T) {
		f := setupRunTest(t)
		j := f.pendingJob(t, f.repoID, "待清理", 1000)
		failed := addRun(f, j, run_entity.StatusFailed)
		f.exec.On(executor.Match("restic", "snapshots"), executor.Step{Output: "[" +
			snapAt("aaaaaaaa1111", base, "job:"+strconv.FormatInt(j.ID, 10), fmt.Sprintf("run:%d", failed)) + "]"})
		f.exec.On(executor.Match("restic", "forget"), executor.Step{ExitCode: 11, Output: lockedOutput})

		require.NoError(t, f.svc.CleanupForgetPending(f.ctx))

		assert.Len(t, calls(f.exec, "restic", "forget"), 1)
		got, err := job_repo.Job().Find(f.ctx, j.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(1000), got.ForgetPendingAt)
		assert.Empty(t, got.ForgetPendingError)
	})

	t.Run("查询快照失败：保留标记并记下原因", func(t *testing.T) {
		f := setupRunTest(t)
		j := f.pendingJob(t, f.repoID, "待清理", 1000)
		f.exec.On(executor.Match("restic", "snapshots"),
			executor.Step{ExitCode: 1, Output: `{"message_type":"exit_error","code":1,"message":"wrong password"}`})

		require.NoError(t, f.svc.CleanupForgetPending(f.ctx))

		assert.Empty(t, calls(f.exec, "restic", "forget"))
		got, err := job_repo.Job().Find(f.ctx, j.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(1000), got.ForgetPendingAt)
		assert.Contains(t, got.ForgetPendingError, "wrong password")
	})
}

// TestCleanupForgetPendingWithoutRetry 补做不再等锁：它已持有存储位置独占锁，再等只会挡住新备份
func TestCleanupForgetPendingWithoutRetry(t *testing.T) {
	f := setupRunTest(t)
	j := f.pendingJob(t, f.repoID, "待清理", 1000)
	stubExpiredForJob(f, j, "9999aaaa9999aaaa", "9999bbbb9999bbbb", 40*24*time.Hour)

	require.NoError(t, f.svc.CleanupForgetPending(f.ctx))

	forgets := calls(f.exec, "restic", "forget")
	require.Len(t, forgets, 1)
	assert.NotContains(t, forgets[0].Args, "--retry-lock")
}
