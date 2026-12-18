package run_svc

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	runapi "github.com/opskat/opsnap/internal/api/run"
	"github.com/opskat/opsnap/internal/model/entity/job_entity"
	"github.com/opskat/opsnap/internal/model/entity/run_entity"
	"github.com/opskat/opsnap/internal/pkg/chain"
	"github.com/opskat/opsnap/internal/pkg/cmdbuild"
	"github.com/opskat/opsnap/internal/pkg/executor"
	"github.com/opskat/opsnap/internal/pkg/pgphysical"
	"github.com/opskat/opsnap/internal/pkg/secret"
	"github.com/opskat/opsnap/internal/repository/backupstate_repo"
	"github.com/opskat/opsnap/internal/repository/job_repo"
	"github.com/opskat/opsnap/internal/repository/run_repo"
)

const (
	testPGSysID   = "7351234567890123456"
	testPGSysID2  = "7359999999999999999"
	testFullID1   = "1111111111111111111111111111111111111111111111111111111111111111"
	testIncID2    = "2222222222222222222222222222222222222222222222222222222222222222"
	testIncID3    = "3333333333333333333333333333333333333333333333333333333333333333"
	testFullID4   = "4444444444444444444444444444444444444444444444444444444444444444"
	testOrphanID  = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
	testExpiredID = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
)

func TestPGPhysicalBuildRequiresIncrementalManifest(t *testing.T) {
	eng := pgPhysicalEngine{}
	inc := chain.Node{Engine: pgphysical.Engine, Kind: chain.KindInc, ChainID: "chain", Seq: 2, ParentID: "parent", Identity: pgphysical.Identity(testPGSysID, 18)}
	for _, engineExtra := range []any{nil, &pgPlanExtra{}} {
		_, _, err := eng.Build(Plan{Node: inc, Engine: engineExtra}, cmdbuild.DBConn{Host: "db", Port: 5432, User: "backup"}, t.TempDir(), BuildEnv{Self: "/opt/opsnap/opsnap"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "增量计划缺少上一次备份的清单")
	}
}
func makeTestManifest(sysID string, tli uint32, startLSN, endLSN string) []byte {
	return []byte(fmt.Sprintf(`{
  "PostgreSQL-Backup-Manifest-Version": 2,
  "System-Identifier": %s,
  "WAL-Ranges": [
    { "Timeline": %d, "Start-LSN": %q, "End-LSN": %q }
  ],
  "Manifest-Checksum": "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
}`, sysID, tli, startLSN, endLSN))
}

// manifestWritingRunner 包装 executor.Fake：在 restic backup 调用 pg-basebackup-wrap 成功时
// 自动将预设清单写入 --manifest-out 路径，并记录参数里的临时清单路径与权限供断言。
type manifestWritingRunner struct {
	*executor.Fake
	mu           sync.Mutex
	manifests    [][]byte
	nextManifest int
	outPaths     []string
	inPaths      []string
	inModes      []os.FileMode
	inContents   [][]byte
}

func (r *manifestWritingRunner) Run(ctx context.Context, cmd cmdbuild.Cmd, out io.Writer) (int, error) {
	var outPath, inPath string
	if cmd.Name == "restic" && len(cmd.Args) > 0 && cmd.Args[0] == "backup" {
		for i, a := range cmd.Args {
			if a == "--manifest-out" && i+1 < len(cmd.Args) {
				outPath = cmd.Args[i+1]
			}
			if v, ok := strings.CutPrefix(a, "--incremental="); ok {
				inPath = v
			}
		}
		r.mu.Lock()
		if outPath != "" {
			r.outPaths = append(r.outPaths, outPath)
		}
		if inPath != "" {
			r.inPaths = append(r.inPaths, inPath)
			if st, err := os.Stat(inPath); err == nil {
				r.inModes = append(r.inModes, st.Mode().Perm())
			}
			if data, err := os.ReadFile(inPath); err == nil { // #nosec G304 -- 测试替身读取引擎传入的临时清单文件
				r.inContents = append(r.inContents, data)
			}
		}
		r.mu.Unlock()
	}

	code, err := r.Fake.Run(ctx, cmd, out)
	if err == nil && code == 0 && outPath != "" {
		r.mu.Lock()
		var data []byte
		if len(r.manifests) > 0 {
			idx := r.nextManifest
			if idx >= len(r.manifests) {
				idx = len(r.manifests) - 1
			}
			data = r.manifests[idx]
			r.nextManifest++
		}
		r.mu.Unlock()
		if data != nil {
			_ = os.WriteFile(outPath, data, 0o600)
		}
	}
	return code, err
}

func makeSnapJSON(id string, t time.Time, backupStart *time.Time, paths, tags []string) string {
	obj := map[string]any{
		"id":       id,
		"short_id": id[:8],
		"time":     t.UTC().Format(time.RFC3339Nano),
		"paths":    paths,
		"tags":     tags,
	}
	if backupStart != nil {
		obj["summary"] = map[string]any{
			"backup_start": backupStart.UTC().Format(time.RFC3339Nano),
			"backup_end":   t.UTC().Format(time.RFC3339Nano),
		}
	}
	b, _ := json.Marshal(obj)
	return string(b)
}

func parseTagsFromBackupCmd(cmd cmdbuild.Cmd) []string {
	var tags []string
	for i := 0; i < len(cmd.Args)-1; i++ {
		if cmd.Args[i] == "--tag" {
			tags = append(tags, cmd.Args[i+1])
		}
	}
	return tags
}

func (f *fixture) pgPhysicalJob(t *testing.T, intervalDays int) *job_entity.Job {
	t.Helper()
	return f.addJob(t, &job_entity.Job{
		Name:             "pg-phys",
		SourceType:       job_entity.SourcePostgres,
		BackupMode:       job_entity.BackupModeIncremental,
		ConnMode:         job_entity.ConnDirect,
		DBHost:           "10.0.0.8",
		DBPort:           5432,
		DBUser:           "replicator",
		DBPassword:       dbPassword,
		Databases:        []string{"legacy_db"},
		ExtraArgs:        []string{"--should-be-ignored"},
		FullIntervalDays: intervalDays,
	})
}

func (f *fixture) withPGPhysical(
	now func() time.Time,
	runner executor.Runner,
	inspect func(ctx context.Context, conn cmdbuild.DBConn) (PGPhysicalInfo, error),
) {
	if now == nil {
		now = time.Now
	}
	if runner == nil {
		runner = f.exec
	}
	f.svc = newRun(Deps{
		Runner:        runner,
		Now:           now,
		DataDir:       f.dataDir,
		Self:          "/opt/opsnap/opsnap",
		ListDatabases: f.lister.list,
		Notify:        f.notify.send,
	})
	if inspect != nil {
		old := inspectPG
		f.t.Cleanup(func() { inspectPG = old })
		inspectPG = inspect
	}
}

// jobSnapshotListings 按任务列快照的 restic 调用（不含回滚时按运行标签的查询）
func jobSnapshotListings(f *fixture) []cmdbuild.Cmd {
	var out []cmdbuild.Cmd
	for _, c := range calls(f.exec, "restic", "snapshots") {
		if !strings.Contains(strings.Join(c.Args, " "), "run:") {
			out = append(out, c)
		}
	}
	return out
}

// savedStateOf 读取任务已保存的引擎状态并解析；没有时返回 nil
func (f *fixture) savedStateOf(t *testing.T, jobID int64) *SavedState {
	t.Helper()
	st, err := loadSavedState(f.ctx, pgPhysicalEngine{}, jobID)
	require.NoError(t, err)
	return st
}

// seedSavedState 直接写入一份已保存的引擎状态（模拟上一次成功备份后留下的清单）
// seedSavedState 写入一份已保存的引擎状态；seq 为 1 时是全量节点，否则是 parentID 之下的增量节点
func (f *fixture) seedSavedState(t *testing.T, jobID int64, snapID, chainID string, seq int, parentID, sysID string, major int, raw []byte) {
	t.Helper()
	eng := pgPhysicalEngine{}
	kind := chain.KindFull
	if seq > 1 {
		kind = chain.KindInc
	}
	node := pgphysical.NewNode(kind, chainID, seq, parentID, sysID, major)
	payload, err := eng.EncodeState(node, snapID, raw)
	require.NoError(t, err)
	st := &job_entity.JobBackupState{JobID: jobID, Engine: eng.Name(), RunID: 100, Createtime: 100, Updatetime: 100}
	require.NoError(t, st.SetState(payload))
	require.NoError(t, backupstate_repo.BackupState().Save(f.ctx, st))
}

func TestPGPhysicalChainSelection(t *testing.T) {
	baseTime := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	healthyInfo := PGPhysicalInfo{
		SystemID:      testPGSysID,
		PGMajor:       18,
		SummarizeWAL:  "on",
		WALSummaries:  []PGWALSummary{{Timeline: 1, StartLSN: "0/2000000", EndLSN: "0/3000000"}},
		SummarizedTLI: 1,
		SummarizedLSN: "0/3000000",
	}

	t.Run("首次运行执行全量、写完整标签与固定路径、提交清单且清理临时文件", func(t *testing.T) {
		f := setupRunTest(t)
		j := f.pgPhysicalJob(t, 7)
		mr := &manifestWritingRunner{
			Fake:      f.exec,
			manifests: [][]byte{makeTestManifest(testPGSysID, 1, "0/2000028", "0/2000100")},
		}
		f.withPGPhysical(func() time.Time { return baseTime }, mr, func(context.Context, cmdbuild.DBConn) (PGPhysicalInfo, error) {
			return healthyInfo, nil
		})
		f.exec.On(executor.Match("restic", "backup"), executor.Step{Output: summary(testFullID1, 4096, 2048)})

		r := f.run(t, j.ID, run_entity.TriggerManual)
		require.Equal(t, run_entity.StatusSuccess, r.Status, logText(r))
		assert.Equal(t, []string{testFullID1}, r.SnapshotIDs)

		backups := calls(f.exec, "restic", "backup")
		require.Len(t, backups, 1)
		args := strings.Join(backups[0].Args, " ")
		assert.Contains(t, args, "--stdin-from-command")
		assert.Contains(t, args, "--stdin-filename "+pgphysical.SnapshotPath)
		assert.Contains(t, args, "/opt/opsnap/opsnap pg-basebackup-wrap")
		assert.NotContains(t, args, "--incremental=")
		assert.NotContains(t, args, "--should-be-ignored")
		assert.NotContains(t, args, dbPassword)
		assert.NotContains(t, args, repoKey)
		assert.Contains(t, backups[0].Env, "PGPASSWORD="+dbPassword)
		assert.Contains(t, backups[0].Env, "LC_ALL=C")

		meta, isPhys, err := chain.ParseTags(parseTagsFromBackupCmd(backups[0]))
		require.NoError(t, err)
		require.True(t, isPhys)
		assert.Equal(t, chain.KindFull, meta.Kind)
		assert.Equal(t, 1, meta.Seq)
		assert.Empty(t, meta.ParentID)
		assert.Equal(t, testPGSysID+"/18", meta.Identity)
		assert.NotEmpty(t, meta.ChainID)

		// 清单已提交落库
		saved := f.savedStateOf(t, j.ID)
		require.NotNil(t, saved)
		assert.Equal(t, testFullID1, saved.SnapshotID)
		assert.Equal(t, meta.ChainID, saved.Node.ChainID)
		assert.Equal(t, 1, saved.Node.Seq)

		// 临时清单文件已清理
		require.Len(t, mr.outPaths, 1)
		_, statErr := os.Stat(mr.outPaths[0])
		assert.True(t, os.IsNotExist(statErr), "临时清单输出文件应已删除")
		_, dirErr := os.Stat(filepath.Dir(mr.outPaths[0]))
		assert.True(t, os.IsNotExist(dirErr), "临时目录应已删除")
	})

	t.Run("全量间隔防漂移边界：N*24h-5m-1s 仍增量，N*24h-5m 开新链全量", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			offset   time.Duration
			wantKind string
			wantSeq  int
		}{
			{"差 1 秒未到边界仍增量", 7*24*time.Hour - 5*time.Minute - time.Second, chain.KindInc, 2},
			{"恰好满 N*24h-5m 改做全量", 7*24*time.Hour - 5*time.Minute, chain.KindFull, 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := setupRunTest(t)
				j := f.pgPhysicalJob(t, 7)
				prevRaw := makeTestManifest(testPGSysID, 1, "0/2000028", "0/2000100")
				f.seedSavedState(t, j.ID, testFullID1, "chain-a", 1, "", testPGSysID, 18, prevRaw)

				// backup_start 早于 snapshot.time 10 分钟，验证以 backup_start 为准
				backupStart := baseTime
				snapTime := baseTime.Add(10 * time.Minute)
				fullTags := append([]string{jobTag(j.ID), "run:1"}, chain.FormatTags(chain.Node{Engine: "pg-physical",
					Kind: chain.KindFull, ChainID: "chain-a", Seq: 1, Identity: testPGSysID + "/18"})...)
				f.exec.On(executor.Match("restic", "snapshots"), executor.Step{
					Output: "[" + makeSnapJSON(testFullID1, snapTime, &backupStart, []string{"/" + pgphysical.SnapshotPath}, fullTags) + "]",
				})
				mr := &manifestWritingRunner{
					Fake:      f.exec,
					manifests: [][]byte{makeTestManifest(testPGSysID, 1, "0/2500028", "0/2500100")},
				}
				now := backupStart.Add(tc.offset)
				f.withPGPhysical(func() time.Time { return now }, mr, func(context.Context, cmdbuild.DBConn) (PGPhysicalInfo, error) {
					return healthyInfo, nil
				})
				f.exec.On(executor.Match("restic", "backup"), executor.Step{Output: summary(testIncID2, 1024, 512)})

				r := f.run(t, j.ID, run_entity.TriggerSchedule)
				require.Equal(t, run_entity.StatusSuccess, r.Status, logText(r))

				backups := calls(f.exec, "restic", "backup")
				require.Len(t, backups, 1)
				meta, isPhys, err := chain.ParseTags(parseTagsFromBackupCmd(backups[0]))
				require.NoError(t, err)
				require.True(t, isPhys)
				assert.Equal(t, tc.wantKind, meta.Kind)
				assert.Equal(t, tc.wantSeq, meta.Seq)
				if tc.wantKind == chain.KindInc {
					assert.Equal(t, "chain-a", meta.ChainID)
					assert.Equal(t, testFullID1, meta.ParentID)
					require.Len(t, mr.inPaths, 1)
					assert.Equal(t, os.FileMode(0o600), mr.inModes[0], "临时输入清单权限必须为 0600")
					// 必须逐字节一致：backup_manifest 的 Manifest-Checksum 按原始字节计算，任何重新序列化都会让 pg_basebackup --incremental 拒绝
					assert.Equal(t, prevRaw, mr.inContents[0], "传给 --incremental 的应是上一次备份的清单原文")
					_, statErr := os.Stat(mr.inPaths[0])
					assert.True(t, os.IsNotExist(statErr), "临时输入清单应已删除")
				} else {
					assert.NotEqual(t, "chain-a", meta.ChainID)
					assert.Empty(t, meta.ParentID)
					assert.Empty(t, mr.inPaths)
				}
			})
		}
	})

	t.Run("全量间隔为 0 时不自动触发全量", func(t *testing.T) {
		f := setupRunTest(t)
		j := f.pgPhysicalJob(t, 0)
		prevRaw := makeTestManifest(testPGSysID, 1, "0/2000028", "0/2000100")
		f.seedSavedState(t, j.ID, testFullID1, "chain-0", 1, "", testPGSysID, 18, prevRaw)

		fullTags := append([]string{jobTag(j.ID)}, chain.FormatTags(chain.Node{Engine: "pg-physical",
			Kind: chain.KindFull, ChainID: "chain-0", Seq: 1, Identity: testPGSysID + "/18"})...)
		f.exec.On(executor.Match("restic", "snapshots"), executor.Step{
			Output: "[" + makeSnapJSON(testFullID1, baseTime, nil, []string{"/" + pgphysical.SnapshotPath}, fullTags) + "]",
		})
		mr := &manifestWritingRunner{
			Fake:      f.exec,
			manifests: [][]byte{makeTestManifest(testPGSysID, 1, "0/2500028", "0/2500100")},
		}
		// 距首次全量已过 400 天，仍执行增量
		f.withPGPhysical(func() time.Time { return baseTime.Add(400 * 24 * time.Hour) }, mr, func(context.Context, cmdbuild.DBConn) (PGPhysicalInfo, error) {
			return healthyInfo, nil
		})
		f.exec.On(executor.Match("restic", "backup"), executor.Step{Output: summary(testIncID2, 512, 128)})

		r := f.run(t, j.ID, run_entity.TriggerSchedule)
		require.Equal(t, run_entity.StatusSuccess, r.Status, logText(r))
		backups := calls(f.exec, "restic", "backup")
		require.Len(t, backups, 1)
		meta, _, err := chain.ParseTags(parseTagsFromBackupCmd(backups[0]))
		require.NoError(t, err)
		assert.Equal(t, chain.KindInc, meta.Kind)
		assert.Equal(t, "chain-0", meta.ChainID)
		assert.Equal(t, testFullID1, meta.ParentID)
	})

	t.Run("集群标识变化、主版本变化、换仓库或外部删祖先均强制全量", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			info      PGPhysicalInfo
			snapshots string
		}{
			{
				name: "集群标识变化",
				info: PGPhysicalInfo{
					SystemID: testPGSysID2, PGMajor: 18, SummarizeWAL: "on",
					WALSummaries: []PGWALSummary{{Timeline: 1, StartLSN: "0/2000000", EndLSN: "0/3000000"}},
				},
				snapshots: "[" + makeSnapJSON(testFullID1, baseTime, nil, []string{"/" + pgphysical.SnapshotPath},
					append([]string{"job:1"}, chain.FormatTags(chain.Node{Engine: "pg-physical",
						Kind: chain.KindFull, ChainID: "chain-x", Seq: 1, Identity: testPGSysID + "/18"})...)) + "]",
			},
			{
				name: "PG 主版本变化",
				info: PGPhysicalInfo{
					SystemID: testPGSysID, PGMajor: 19, SummarizeWAL: "on",
					WALSummaries: []PGWALSummary{{Timeline: 1, StartLSN: "0/2000000", EndLSN: "0/3000000"}},
				},
				snapshots: "[" + makeSnapJSON(testFullID1, baseTime, nil, []string{"/" + pgphysical.SnapshotPath},
					append([]string{"job:1"}, chain.FormatTags(chain.Node{Engine: "pg-physical",
						Kind: chain.KindFull, ChainID: "chain-x", Seq: 1, Identity: testPGSysID + "/18"})...)) + "]",
			},
			{
				name:      "换仓库后目标存储位置无参考快照",
				info:      healthyInfo,
				snapshots: "[]",
			},
			{
				name: "外部删掉祖先导致链不完整",
				info: healthyInfo,
				// 只有 seq=2 的增量，没有它的父快照 testFullID1
				snapshots: "[" + makeSnapJSON(testIncID2, baseTime.Add(time.Hour), nil, []string{"/" + pgphysical.SnapshotPath},
					append([]string{"job:1"}, chain.FormatTags(chain.Node{Engine: "pg-physical",
						Kind: chain.KindInc, ChainID: "chain-x", Seq: 2, ParentID: testFullID1, Identity: testPGSysID + "/18"})...)) + "]",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := setupRunTest(t)
				j := f.pgPhysicalJob(t, 7)
				prevSnap, prevSeq, prevParent := testFullID1, 1, ""
				if tc.name == "外部删掉祖先导致链不完整" {
					prevSnap, prevSeq, prevParent = testIncID2, 2, testFullID1
				}
				f.seedSavedState(t, j.ID, prevSnap, "chain-x", prevSeq, prevParent, testPGSysID, 18, makeTestManifest(testPGSysID, 1, "0/2000028", "0/2000100"))
				f.exec.On(executor.Match("restic", "snapshots"), executor.Step{Output: tc.snapshots})
				mr := &manifestWritingRunner{
					Fake:      f.exec,
					manifests: [][]byte{makeTestManifest(tc.info.SystemID, 1, "0/2500028", "0/2500100")},
				}
				f.withPGPhysical(func() time.Time { return baseTime.Add(2 * time.Hour) }, mr, func(context.Context, cmdbuild.DBConn) (PGPhysicalInfo, error) {
					return tc.info, nil
				})
				f.exec.On(executor.Match("restic", "backup"), executor.Step{Output: summary(testFullID4, 2048, 1024)})

				r := f.run(t, j.ID, run_entity.TriggerManual)
				require.Equal(t, run_entity.StatusSuccess, r.Status, logText(r))
				backups := calls(f.exec, "restic", "backup")
				require.Len(t, backups, 1)
				meta, _, err := chain.ParseTags(parseTagsFromBackupCmd(backups[0]))
				require.NoError(t, err)
				assert.Equal(t, chain.KindFull, meta.Kind)
				assert.Equal(t, 1, meta.Seq)
				assert.NotEqual(t, "chain-x", meta.ChainID)
			})
		}
	})

	t.Run("绝不引用失败运行的残余物理快照", func(t *testing.T) {
		f := setupRunTest(t)
		j := f.pgPhysicalJob(t, 7)
		f.seedSavedState(t, j.ID, testFullID1, "chain-ok", 1, "", testPGSysID, 18, makeTestManifest(testPGSysID, 1, "0/2000028", "0/2000100"))
		failedRun := run_entity.New(j.ID, j.Name, run_entity.TriggerManual, baseTime.Add(time.Hour))
		failedRun.Status = run_entity.StatusFailed
		require.NoError(t, run_repo.Run().Create(f.ctx, failedRun))

		fullTags := append([]string{jobTag(j.ID)}, chain.FormatTags(chain.Node{Engine: "pg-physical",
			Kind: chain.KindFull, ChainID: "chain-ok", Seq: 1, Identity: testPGSysID + "/18"})...)
		orphanTags := append([]string{jobTag(j.ID), fmt.Sprintf("run:%d", failedRun.ID)}, chain.FormatTags(chain.Node{Engine: "pg-physical",
			Kind: chain.KindInc, ChainID: "chain-ok", Seq: 2, ParentID: testFullID1, Identity: testPGSysID + "/18"})...)
		f.exec.On(executor.Match("restic", "snapshots"), executor.Step{
			Output: "[" + strings.Join([]string{
				makeSnapJSON(testFullID1, baseTime, nil, []string{"/" + pgphysical.SnapshotPath}, fullTags),
				makeSnapJSON(testOrphanID, baseTime.Add(time.Hour), nil, []string{"/" + pgphysical.SnapshotPath}, orphanTags),
			}, ",") + "]",
		})
		mr := &manifestWritingRunner{
			Fake:      f.exec,
			manifests: [][]byte{makeTestManifest(testPGSysID, 1, "0/2500028", "0/2500100")},
		}
		f.withPGPhysical(func() time.Time { return baseTime.Add(2 * time.Hour) }, mr, func(context.Context, cmdbuild.DBConn) (PGPhysicalInfo, error) {
			return healthyInfo, nil
		})
		f.exec.On(executor.Match("restic", "backup"), executor.Step{Output: summary(testIncID2, 512, 256)})

		r := f.run(t, j.ID, run_entity.TriggerManual)
		require.Equal(t, run_entity.StatusSuccess, r.Status, logText(r))
		backups := calls(f.exec, "restic", "backup")
		require.Len(t, backups, 1)
		meta, _, err := chain.ParseTags(parseTagsFromBackupCmd(backups[0]))
		require.NoError(t, err)
		assert.Equal(t, chain.KindInc, meta.Kind)
		assert.Equal(t, 2, meta.Seq)
		assert.Equal(t, testFullID1, meta.ParentID, "应以已提交清单对应的成功快照为父，而非失败残余快照")
	})

	t.Run("缺失 summary.backup_start 时退回 snapshot.time 判断全量间隔", func(t *testing.T) {
		f := setupRunTest(t)
		j := f.pgPhysicalJob(t, 3)
		f.seedSavedState(t, j.ID, testFullID1, "chain-ts", 1, "", testPGSysID, 18, makeTestManifest(testPGSysID, 1, "0/2000028", "0/2000100"))
		fullTags := append([]string{jobTag(j.ID)}, chain.FormatTags(chain.Node{Engine: "pg-physical",
			Kind: chain.KindFull, ChainID: "chain-ts", Seq: 1, Identity: testPGSysID + "/18"})...)
		f.exec.On(executor.Match("restic", "snapshots"), executor.Step{
			Output: "[" + makeSnapJSON(testFullID1, baseTime, nil, []string{"/" + pgphysical.SnapshotPath}, fullTags) + "]",
		})
		mr := &manifestWritingRunner{
			Fake:      f.exec,
			manifests: [][]byte{makeTestManifest(testPGSysID, 1, "0/2500028", "0/2500100")},
		}
		f.withPGPhysical(func() time.Time { return baseTime.Add(3*24*time.Hour - 5*time.Minute) }, mr, func(context.Context, cmdbuild.DBConn) (PGPhysicalInfo, error) {
			return healthyInfo, nil
		})
		f.exec.On(executor.Match("restic", "backup"), executor.Step{Output: summary(testFullID4, 1024, 512)})

		r := f.run(t, j.ID, run_entity.TriggerSchedule)
		require.Equal(t, run_entity.StatusSuccess, r.Status, logText(r))
		backups := calls(f.exec, "restic", "backup")
		require.Len(t, backups, 1)
		meta, _, err := chain.ParseTags(parseTagsFromBackupCmd(backups[0]))
		require.NoError(t, err)
		assert.Equal(t, chain.KindFull, meta.Kind)
	})

	t.Run("本地清单缺失或损坏时自动降级全量并记成功", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			corrupt bool
		}{
			{"本地无已提交清单", false},
			{"本地清单内容损坏", true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := setupRunTest(t)
				j := f.pgPhysicalJob(t, 7)
				if tc.corrupt {
					// 绕过引擎编码直接写入一段不是合法状态的密文，模拟落库内容损坏
					st := &job_entity.JobBackupState{JobID: j.ID, Engine: "pg-physical", RunID: 100, Createtime: 100, Updatetime: 100}
					require.NoError(t, st.SetState([]byte("not-json")))
					require.NoError(t, backupstate_repo.BackupState().Save(f.ctx, st))
				}
				fullTags := append([]string{jobTag(j.ID)}, chain.FormatTags(chain.Node{Engine: "pg-physical",
					Kind: chain.KindFull, ChainID: "chain-bad", Seq: 1, Identity: testPGSysID + "/18"})...)
				f.exec.On(executor.Match("restic", "snapshots"), executor.Step{
					Output: "[" + makeSnapJSON(testFullID1, baseTime, nil, []string{"/" + pgphysical.SnapshotPath}, fullTags) + "]",
				})
				mr := &manifestWritingRunner{
					Fake:      f.exec,
					manifests: [][]byte{makeTestManifest(testPGSysID, 1, "0/2500028", "0/2500100")},
				}
				f.withPGPhysical(func() time.Time { return baseTime.Add(time.Hour) }, mr, func(context.Context, cmdbuild.DBConn) (PGPhysicalInfo, error) {
					return healthyInfo, nil
				})
				f.exec.On(executor.Match("restic", "backup"), executor.Step{Output: summary(testFullID4, 1024, 512)})

				r := f.run(t, j.ID, run_entity.TriggerManual)
				require.Equal(t, run_entity.StatusSuccess, r.Status, logText(r))
				assert.Contains(t, logText(r), "增量不可用，已改做全量")
				backups := calls(f.exec, "restic", "backup")
				require.Len(t, backups, 1)
				meta, _, err := chain.ParseTags(parseTagsFromBackupCmd(backups[0]))
				require.NoError(t, err)
				assert.Equal(t, chain.KindFull, meta.Kind)
			})
		}
	})

	t.Run("服务端 PG 主版本低于 17 时直接失败且不启动备份", func(t *testing.T) {
		f := setupRunTest(t)
		j := f.pgPhysicalJob(t, 7)
		f.withPGPhysical(func() time.Time { return baseTime }, f.exec, func(context.Context, cmdbuild.DBConn) (PGPhysicalInfo, error) {
			return PGPhysicalInfo{SystemID: testPGSysID, PGMajor: 16}, nil
		})
		r := f.run(t, j.ID, run_entity.TriggerManual)
		assert.Equal(t, run_entity.StatusFailed, r.Status)
		assert.Contains(t, r.Reason, "17")
		assert.Empty(t, calls(f.exec, "restic", "backup"))
		// 预检不通过时不应再按任务列快照选链（加锁、读仓库），避免仓库错误盖住真正原因
		assert.Len(t, jobSnapshotListings(f), 1, "只应有访问存储位置时的那一次列快照")
	})

	t.Run("取不到集群系统标识时直接失败并说明原因，不访问仓库", func(t *testing.T) {
		f := setupRunTest(t)
		j := f.pgPhysicalJob(t, 7)
		f.withPGPhysical(func() time.Time { return baseTime }, f.exec, func(context.Context, cmdbuild.DBConn) (PGPhysicalInfo, error) {
			return PGPhysicalInfo{SystemID: "", PGMajor: 18}, nil
		})
		r := f.run(t, j.ID, run_entity.TriggerManual)
		assert.Equal(t, run_entity.StatusFailed, r.Status)
		assert.Contains(t, r.Reason, "system_identifier")
		assert.NotContains(t, r.Reason, "主版本为 18")
		assert.Len(t, jobSnapshotListings(f), 1, "只应有访问存储位置时的那一次列快照")
		assert.Empty(t, calls(f.exec, "restic", "backup"))
	})

	t.Run("经 SSH 转发执行物理备份并严格遮盖凭据", func(t *testing.T) {
		f := setupRunTest(t)
		_, srvID := f.sshServer(t)
		j := f.addJob(t, &job_entity.Job{
			Name: "pg-ssh", SourceType: job_entity.SourcePostgres, BackupMode: job_entity.BackupModeIncremental,
			ServerID: srvID, ConnMode: job_entity.ConnSSH, DBHost: "127.0.0.1", DBPort: 5432,
			DBUser: "replicator", DBPassword: dbPassword, FullIntervalDays: 7,
		})
		var inspectedHost string
		var inspectedPort int
		mr := &manifestWritingRunner{
			Fake:      f.exec,
			manifests: [][]byte{makeTestManifest(testPGSysID, 1, "0/2000028", "0/2000100")},
		}
		f.withPGPhysical(func() time.Time { return baseTime }, mr, func(_ context.Context, conn cmdbuild.DBConn) (PGPhysicalInfo, error) {
			inspectedHost, inspectedPort = conn.Host, conn.Port
			return healthyInfo, nil
		})
		f.exec.On(executor.Match("restic", "backup"), executor.Step{Output: summary(testFullID1, 1024, 512)})

		r := f.run(t, j.ID, run_entity.TriggerManual)
		require.Equal(t, run_entity.StatusSuccess, r.Status, logText(r))
		assert.Equal(t, "127.0.0.1", inspectedHost)
		assert.NotEqual(t, 5432, inspectedPort, "经 SSH 转发时应连本机随机转发端口")
		backups := calls(f.exec, "restic", "backup")
		require.Len(t, backups, 1)
		args := strings.Join(backups[0].Args, " ")
		assert.Contains(t, args, fmt.Sprintf("--port=%d", inspectedPort))
		assert.NotContains(t, args, dbPassword)
		assert.NotContains(t, args, sshPassword)
		assert.NotContains(t, logText(r), dbPassword)
		assert.NotContains(t, logText(r), sshPassword)
	})

	t.Run("真实 PG 的 WAL Summarizer 短暂追赶时等待落盘后正常增量", func(t *testing.T) {
		f := setupRunTest(t)
		j := f.pgPhysicalJob(t, 7)
		f.seedSavedState(t, j.ID, testFullID1, "chain-wait", 1, "", testPGSysID, 18, makeTestManifest(testPGSysID, 1, "0/2000028", "0/2000100"))
		fullTags := append([]string{jobTag(j.ID)}, chain.FormatTags(chain.Node{Engine: "pg-physical",
			Kind: chain.KindFull, ChainID: "chain-wait", Seq: 1, Identity: testPGSysID + "/18"})...)
		f.exec.On(executor.Match("restic", "snapshots"), executor.Step{
			Output: "[" + makeSnapJSON(testFullID1, baseTime, nil, []string{"/" + pgphysical.SnapshotPath}, fullTags) + "]",
		})
		callsCount := 0
		mr := &manifestWritingRunner{
			Fake:      f.exec,
			manifests: [][]byte{makeTestManifest(testPGSysID, 1, "0/2500028", "0/2500100")},
		}
		f.withPGPhysical(func() time.Time { return baseTime.Add(time.Minute) }, mr, func(context.Context, cmdbuild.DBConn) (PGPhysicalInfo, error) {
			callsCount++
			if callsCount == 1 {
				// 第一次查询时 summarizer 还在追赶（PID>0 且 SummarizedLSN < 0/2000100）
				return PGPhysicalInfo{
					SystemID: testPGSysID, PGMajor: 18, SummarizeWAL: "on",
					SummarizedTLI: 1, SummarizedLSN: "0/2000000", SummarizerPID: 42,
				}, nil
			}
			return healthyInfo, nil
		})
		f.exec.On(executor.Match("restic", "backup"), executor.Step{Output: summary(testIncID2, 512, 256)})

		r := f.run(t, j.ID, run_entity.TriggerManual)
		require.Equal(t, run_entity.StatusSuccess, r.Status, logText(r))
		assert.Equal(t, 2, callsCount)
		backups := calls(f.exec, "restic", "backup")
		require.Len(t, backups, 1)
		meta, _, err := chain.ParseTags(parseTagsFromBackupCmd(backups[0]))
		require.NoError(t, err)
		assert.Equal(t, chain.KindInc, meta.Kind)
	})

	t.Run("参考备份刚完成且无中间检查点（summarized_lsn==Start-LSN）时直接增量不误降级", func(t *testing.T) {
		f := setupRunTest(t)
		j := f.pgPhysicalJob(t, 7)
		f.seedSavedState(t, j.ID, testFullID1, "chain-imm", 1, "", testPGSysID, 18, makeTestManifest(testPGSysID, 1, "0/2000028", "0/2000100"))
		fullTags := append([]string{jobTag(j.ID)}, chain.FormatTags(chain.Node{Engine: "pg-physical",
			Kind: chain.KindFull, ChainID: "chain-imm", Seq: 1, Identity: testPGSysID + "/18"})...)
		f.exec.On(executor.Match("restic", "snapshots"), executor.Step{
			Output: "[" + makeSnapJSON(testFullID1, baseTime, nil, []string{"/" + pgphysical.SnapshotPath}, fullTags) + "]",
		})
		callsCount := 0
		mr := &manifestWritingRunner{
			Fake:      f.exec,
			manifests: [][]byte{makeTestManifest(testPGSysID, 1, "0/2500028", "0/2500100")},
		}
		f.withPGPhysical(func() time.Time { return baseTime.Add(time.Minute) }, mr, func(context.Context, cmdbuild.DBConn) (PGPhysicalInfo, error) {
			callsCount++
			return PGPhysicalInfo{
				SystemID:      testPGSysID,
				PGMajor:       18,
				SummarizeWAL:  "on",
				WALSummaries:  []PGWALSummary{{Timeline: 1, StartLSN: "0/1000028", EndLSN: "0/2000028"}},
				SummarizedTLI: 1,
				SummarizedLSN: "0/2000028",
				SummarizerPID: 42,
			}, nil
		})
		f.exec.On(executor.Match("restic", "backup"), executor.Step{Output: summary(testIncID2, 512, 256)})

		r := f.run(t, j.ID, run_entity.TriggerManual)
		require.Equal(t, run_entity.StatusSuccess, r.Status, logText(r))
		assert.Equal(t, 1, callsCount, "无需额外轮询等待即可直接执行增量")
		backups := calls(f.exec, "restic", "backup")
		require.Len(t, backups, 1)
		meta, _, err := chain.ParseTags(parseTagsFromBackupCmd(backups[0]))
		require.NoError(t, err)
		assert.Equal(t, chain.KindInc, meta.Kind)
		assert.Equal(t, "chain-imm", meta.ChainID)
		assert.Equal(t, testFullID1, meta.ParentID)
	})
}

func TestPGPhysicalDowngrade(t *testing.T) {
	baseTime := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)

	seedExistingFull := func(t *testing.T, f *fixture, j *job_entity.Job) {
		t.Helper()
		f.seedSavedState(t, j.ID, testFullID1, "chain-1", 1, "", testPGSysID, 18, makeTestManifest(testPGSysID, 1, "0/2000028", "0/2000100"))
		fullTags := append([]string{jobTag(j.ID)}, chain.FormatTags(chain.Node{Engine: "pg-physical",
			Kind: chain.KindFull, ChainID: "chain-1", Seq: 1, Identity: testPGSysID + "/18"})...)
		f.exec.On(func(c cmdbuild.Cmd) bool {
			return c.Name == "restic" && len(c.Args) > 0 && c.Args[0] == "snapshots" && strings.Contains(strings.Join(c.Args, " "), "run:")
		}, executor.Step{Output: "[]"})
		f.exec.On(executor.Match("restic", "snapshots"), executor.Step{
			Output: "[" + makeSnapJSON(testFullID1, baseTime, nil, []string{"/" + pgphysical.SnapshotPath}, fullTags) + "]",
		})
	}

	t.Run("SQL 预检发现 summarize_wal=off：同运行改做全量成功并记有警告", func(t *testing.T) {
		f := setupRunTest(t)
		j := f.pgPhysicalJob(t, 7)
		seedExistingFull(t, f, j)
		mr := &manifestWritingRunner{
			Fake:      f.exec,
			manifests: [][]byte{makeTestManifest(testPGSysID, 1, "0/3000028", "0/3000100")},
		}
		f.withPGPhysical(func() time.Time { return baseTime.Add(time.Hour) }, mr, func(context.Context, cmdbuild.DBConn) (PGPhysicalInfo, error) {
			return PGPhysicalInfo{SystemID: testPGSysID, PGMajor: 18, SummarizeWAL: "off"}, nil
		})
		f.exec.On(executor.Match("restic", "backup"), executor.Step{Output: summary(testFullID4, 4096, 2048)})

		r := f.run(t, j.ID, run_entity.TriggerManual)
		assert.Equal(t, run_entity.StatusWarning, r.Status, logText(r))
		assert.Equal(t, run_entity.StepWarning, stepStatuses(r)["export"])
		assert.Contains(t, r.Reason, "summarize_wal")
		assert.Contains(t, logText(r), "服务端未开启 summarize_wal，已改做全量，请重新开启以恢复增量")

		backups := calls(f.exec, "restic", "backup")
		require.Len(t, backups, 1)
		meta, _, err := chain.ParseTags(parseTagsFromBackupCmd(backups[0]))
		require.NoError(t, err)
		assert.Equal(t, chain.KindFull, meta.Kind)
		assert.NotEqual(t, "chain-1", meta.ChainID)
	})

	t.Run("SQL 预检发现 WAL Summary 存在空洞：同运行改做全量且记成功", func(t *testing.T) {
		f := setupRunTest(t)
		j := f.pgPhysicalJob(t, 7)
		seedExistingFull(t, f, j)
		mr := &manifestWritingRunner{
			Fake:      f.exec,
			manifests: [][]byte{makeTestManifest(testPGSysID, 1, "0/4000028", "0/4000100")},
		}
		// 「为空 / 起始过晚 / 有空洞」在服务层走同一分支，算法差异由 TestWALSummaryCovers 覆盖，这里只留最真实的一种
		f.withPGPhysical(func() time.Time { return baseTime.Add(time.Hour) }, mr, func(context.Context, cmdbuild.DBConn) (PGPhysicalInfo, error) {
			return PGPhysicalInfo{
				SystemID: testPGSysID, PGMajor: 18, SummarizeWAL: "on",
				WALSummaries: []PGWALSummary{
					{Timeline: 1, StartLSN: "0/2000000", EndLSN: "0/2500000"},
					{Timeline: 1, StartLSN: "0/3000000", EndLSN: "0/4000000"},
				},
				SummarizedTLI: 1, SummarizedLSN: "0/4000000",
			}, nil
		})
		f.exec.On(executor.Match("restic", "backup"), executor.Step{Output: summary(testFullID4, 4096, 2048)})

		r := f.run(t, j.ID, run_entity.TriggerManual)
		assert.Equal(t, run_entity.StatusSuccess, r.Status, logText(r))
		assert.Contains(t, logText(r), "增量不可用，已改做全量")
		backups := calls(f.exec, "restic", "backup")
		require.Len(t, backups, 1)
		meta, _, err := chain.ParseTags(parseTagsFromBackupCmd(backups[0]))
		require.NoError(t, err)
		assert.Equal(t, chain.KindFull, meta.Kind)
	})

	t.Run("增量执行失败触发回滚核验后改做全量成功", func(t *testing.T) {
		f := setupRunTest(t)
		j := f.pgPhysicalJob(t, 7)
		f.seedSavedState(t, j.ID, testFullID1, "chain-1", 1, "", testPGSysID, 18, makeTestManifest(testPGSysID, 1, "0/2000028", "0/2000100"))
		fullTags := append([]string{jobTag(j.ID)}, chain.FormatTags(chain.Node{Engine: "pg-physical",
			Kind: chain.KindFull, ChainID: "chain-1", Seq: 1, Identity: testPGSysID + "/18"})...)
		f.exec.On(func(c cmdbuild.Cmd) bool {
			return c.Name == "restic" && len(c.Args) > 0 && c.Args[0] == "snapshots" && strings.Contains(strings.Join(c.Args, " "), "run:")
		}, executor.Step{Output: "[]"})
		f.exec.On(executor.Match("restic", "snapshots"), executor.Step{
			Output: "[" + makeSnapJSON(testFullID1, baseTime, nil, []string{"/" + pgphysical.SnapshotPath}, fullTags) + "]",
		})

		probeCount := 0
		mr := &manifestWritingRunner{
			Fake:      f.exec,
			manifests: [][]byte{makeTestManifest(testPGSysID, 1, "0/4000028", "0/4000100")},
		}
		f.withPGPhysical(func() time.Time { return baseTime.Add(time.Hour) }, mr, func(context.Context, cmdbuild.DBConn) (PGPhysicalInfo, error) {
			probeCount++
			if probeCount == 1 {
				// 首次预检通过
				return PGPhysicalInfo{
					SystemID: testPGSysID, PGMajor: 18, SummarizeWAL: "on",
					WALSummaries:  []PGWALSummary{{Timeline: 1, StartLSN: "0/2000000", EndLSN: "0/3000000"}},
					SummarizedTLI: 1, SummarizedLSN: "0/3000000",
				}, nil
			}
			// 失败复检发现 WAL Summary 已被清理
			return PGPhysicalInfo{SystemID: testPGSysID, PGMajor: 18, SummarizeWAL: "on"}, nil
		})
		// 第 1 次增量失败且留下半成品快照 ID，第 2 次降级全量成功
		f.exec.On(executor.Match("restic", "backup"),
			executor.Step{ExitCode: 1, Output: summary(testOrphanID, 100, 50) + "\npg_basebackup: error: WAL summaries are required"},
			executor.Step{Output: summary(testFullID4, 4096, 2048)},
		)

		r := f.run(t, j.ID, run_entity.TriggerManual)
		require.Equal(t, run_entity.StatusSuccess, r.Status, logText(r))
		assert.Equal(t, []string{testFullID4}, r.SnapshotIDs)
		// 先回滚删掉半成品，再做全量
		forgets := calls(f.exec, "restic", "forget")
		require.Len(t, forgets, 1)
		assert.Contains(t, forgets[0].Args, testOrphanID)
		backups := calls(f.exec, "restic", "backup")
		require.Len(t, backups, 2)
		m1, _, _ := chain.ParseTags(parseTagsFromBackupCmd(backups[0]))
		m2, _, _ := chain.ParseTags(parseTagsFromBackupCmd(backups[1]))
		assert.Equal(t, chain.KindInc, m1.Kind)
		assert.Equal(t, chain.KindFull, m2.Kind)
	})

	t.Run("增量回滚撞锁或删除半成品失败：不得降级做全量，本次运行失败", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			forgetStep  executor.Step
			wantPending bool
		}{
			{"回滚撞锁", executor.Step{ExitCode: 11, Output: lockedOutput}, true},
			{"删除半成品失败", executor.Step{ExitCode: 1, Output: "delete failed"}, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := setupRunTest(t)
				j := f.pgPhysicalJob(t, 7)
				f.seedSavedState(t, j.ID, testFullID1, "chain-1", 1, "", testPGSysID, 18, makeTestManifest(testPGSysID, 1, "0/2000028", "0/2000100"))
				fullTags := append([]string{jobTag(j.ID)}, chain.FormatTags(chain.Node{Engine: "pg-physical",
					Kind: chain.KindFull, ChainID: "chain-1", Seq: 1, Identity: testPGSysID + "/18"})...)
				f.exec.On(func(c cmdbuild.Cmd) bool {
					return c.Name == "restic" && len(c.Args) > 0 && c.Args[0] == "snapshots" && strings.Contains(strings.Join(c.Args, " "), "run:")
				}, executor.Step{Output: "[]"})
				f.exec.On(executor.Match("restic", "snapshots"), executor.Step{
					Output: "[" + makeSnapJSON(testFullID1, baseTime, nil, []string{"/" + pgphysical.SnapshotPath}, fullTags) + "]",
				})

				probeCount := 0
				f.withPGPhysical(func() time.Time { return baseTime.Add(time.Hour) }, f.exec, func(context.Context, cmdbuild.DBConn) (PGPhysicalInfo, error) {
					probeCount++
					if probeCount == 1 {
						return PGPhysicalInfo{
							SystemID: testPGSysID, PGMajor: 18, SummarizeWAL: "on",
							WALSummaries:  []PGWALSummary{{Timeline: 1, StartLSN: "0/2000000", EndLSN: "0/3000000"}},
							SummarizedTLI: 1, SummarizedLSN: "0/3000000",
						}, nil
					}
					return PGPhysicalInfo{SystemID: testPGSysID, PGMajor: 18, SummarizeWAL: "off"}, nil
				})
				f.exec.On(executor.Match("restic", "backup"),
					executor.Step{ExitCode: 1, Output: summary(testOrphanID, 100, 50) + "\nincremental backups cannot be taken"},
				)
				f.exec.On(executor.Match("restic", "forget"), tc.forgetStep)

				r := f.run(t, j.ID, run_entity.TriggerManual)
				assert.Equal(t, run_entity.StatusFailed, r.Status, logText(r))
				assert.Len(t, calls(f.exec, "restic", "backup"), 1, "回滚未确认清空半成品时不得降级做全量")
				assert.Empty(t, r.SnapshotIDs)
				got, err := job_repo.Job().Find(f.ctx, j.ID)
				require.NoError(t, err)
				if tc.wantPending {
					assert.NotZero(t, got.ForgetPendingAt)
				}
			})
		}
	})

	t.Run("运行期错误（网络/认证/wal_keep_size 不足）不做降级重试，直接失败", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			output   string
			reprobeE error
		}{
			{"网络连接断开", "pg_basebackup: error: connection to server failed", fmt.Errorf("dial tcp: connection refused")},
			{"wal_keep_size 不足 WAL 被回收", "pg_basebackup: error: requested WAL segment 000000010000000000000003 has already been removed", nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := setupRunTest(t)
				j := f.pgPhysicalJob(t, 7)
				seedExistingFull(t, f, j)
				probeCount := 0
				f.withPGPhysical(func() time.Time { return baseTime.Add(time.Hour) }, f.exec, func(context.Context, cmdbuild.DBConn) (PGPhysicalInfo, error) {
					probeCount++
					if probeCount > 1 && tc.reprobeE != nil {
						return PGPhysicalInfo{}, tc.reprobeE
					}
					return PGPhysicalInfo{
						SystemID: testPGSysID, PGMajor: 18, SummarizeWAL: "on",
						WALSummaries:  []PGWALSummary{{Timeline: 1, StartLSN: "0/2000000", EndLSN: "0/3000000"}},
						SummarizedTLI: 1, SummarizedLSN: "0/3000000",
					}, nil
				})
				f.exec.On(executor.Match("restic", "backup"), executor.Step{ExitCode: 1, Output: tc.output})

				r := f.run(t, j.ID, run_entity.TriggerManual)
				assert.Equal(t, run_entity.StatusFailed, r.Status)
				assert.Len(t, calls(f.exec, "restic", "backup"), 1, "运行期失败不得降级重试")
			})
		}
	})

	t.Run("多行 restic JSON 尾输出不截断 pg_basebackup 的运行期错误特征（WAL 回收不误降级）", func(t *testing.T) {
		f := setupRunTest(t)
		j := f.pgPhysicalJob(t, 7)
		seedExistingFull(t, f, j)
		probeCount := 0
		f.withPGPhysical(func() time.Time { return baseTime.Add(time.Hour) }, f.exec, func(context.Context, cmdbuild.DBConn) (PGPhysicalInfo, error) {
			probeCount++
			if probeCount == 1 {
				return PGPhysicalInfo{
					SystemID: testPGSysID, PGMajor: 18, SummarizeWAL: "on",
					WALSummaries:  []PGWALSummary{{Timeline: 1, StartLSN: "0/2000000", EndLSN: "0/3000000"}},
					SummarizedTLI: 1, SummarizedLSN: "0/3000000",
				}, nil
			}
			// 即使复检时 WAL Summary 也出现变化，前面 pg_basebackup 的 WAL 被回收错误仍须被识别为运行期错误而非降级
			return PGPhysicalInfo{
				SystemID: testPGSysID, PGMajor: 18, SummarizeWAL: "on",
				WALSummaries:  nil,
				SummarizedTLI: 1, SummarizedLSN: "0/3000000",
			}, nil
		})
		multiLineOut := strings.Join([]string{
			"pg_basebackup: error: could not read from server: ERROR: requested WAL segment 000000010000000000000003 has already been removed",
			`{"message_type":"status","bytes_done":1024}`,
			`{"message_type":"error","during":"archival","message":"stdin command exited with status 1"}`,
			`{"message_type":"exit_error","code":1,"message":"Fatal: unable to save snapshot"}`,
			`{"message_type":"exit_error","code":1,"message":"command exited with non-zero status"}`,
		}, "\n")
		f.exec.On(executor.Match("restic", "backup"), executor.Step{ExitCode: 1, Output: multiLineOut})

		r := f.run(t, j.ID, run_entity.TriggerManual)
		assert.Equal(t, run_entity.StatusFailed, r.Status, logText(r))
		assert.Len(t, calls(f.exec, "restic", "backup"), 1, "WAL 被回收属于运行期错误，多行输出后也不得误降级")
	})

	t.Run("增量失败后复检发现主版本变化（集群标识不变）：同运行改做全量", func(t *testing.T) {
		f := setupRunTest(t)
		j := f.pgPhysicalJob(t, 7)
		seedExistingFull(t, f, j)
		mr := &manifestWritingRunner{
			Fake:      f.exec,
			manifests: [][]byte{makeTestManifest(testPGSysID, 1, "0/4000028", "0/4000100")},
		}
		probeCount := 0
		f.withPGPhysical(func() time.Time { return baseTime.Add(time.Hour) }, mr, func(context.Context, cmdbuild.DBConn) (PGPhysicalInfo, error) {
			probeCount++
			major := 18
			if probeCount > 1 {
				major = 19
			}
			// WAL Summary 始终完整覆盖，只有主版本在复检时变化
			return PGPhysicalInfo{
				SystemID: testPGSysID, PGMajor: major, SummarizeWAL: "on",
				WALSummaries:  []PGWALSummary{{Timeline: 1, StartLSN: "0/2000000", EndLSN: "0/3000000"}},
				SummarizedTLI: 1, SummarizedLSN: "0/3000000",
			}, nil
		})
		f.exec.On(executor.Match("restic", "backup"),
			executor.Step{ExitCode: 1, Output: "pg_basebackup: error: unexpected response from server"},
			executor.Step{Output: summary(testFullID4, 4096, 2048)},
		)

		r := f.run(t, j.ID, run_entity.TriggerManual)
		require.Equal(t, run_entity.StatusSuccess, r.Status, logText(r))
		assert.Contains(t, logText(r), "集群标识或 PostgreSQL 主版本发生变化")
		backups := calls(f.exec, "restic", "backup")
		require.Len(t, backups, 2)
		m2, _, _ := chain.ParseTags(parseTagsFromBackupCmd(backups[1]))
		assert.Equal(t, chain.KindFull, m2.Kind)
		assert.Equal(t, testPGSysID+"/19", m2.Identity)
	})

	t.Run("降级全量也失败时整次运行失败、不留快照且保留上一份已提交清单", func(t *testing.T) {
		f := setupRunTest(t)
		j := f.pgPhysicalJob(t, 7)
		seedExistingFull(t, f, j)
		f.withPGPhysical(func() time.Time { return baseTime.Add(time.Hour) }, f.exec, func(context.Context, cmdbuild.DBConn) (PGPhysicalInfo, error) {
			return PGPhysicalInfo{SystemID: testPGSysID, PGMajor: 18, SummarizeWAL: "off"}, nil
		})
		f.exec.On(executor.Match("restic", "backup"), executor.Step{ExitCode: 1, Output: "disk full"})

		r := f.run(t, j.ID, run_entity.TriggerManual)
		assert.Equal(t, run_entity.StatusFailed, r.Status)
		assert.Empty(t, r.SnapshotIDs)
		saved := f.savedStateOf(t, j.ID)
		require.NotNil(t, saved)
		assert.Equal(t, testFullID1, saved.SnapshotID)
	})
}

func TestPGPhysicalManifestAtomicity(t *testing.T) {
	baseTime := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	healthyInfo := PGPhysicalInfo{
		SystemID:      testPGSysID,
		PGMajor:       18,
		SummarizeWAL:  "on",
		WALSummaries:  []PGWALSummary{{Timeline: 1, StartLSN: "0/2000000", EndLSN: "0/3000000"}},
		SummarizedTLI: 1,
		SummarizedLSN: "0/3000000",
	}

	t.Run("StepForget 阶段手动停止触发回滚：删除暂存新清单并保留上一份已提交清单", func(t *testing.T) {
		f := setupRunTest(t)
		j := f.pgPhysicalJob(t, 7)
		prevRaw := makeTestManifest(testPGSysID, 1, "0/2000028", "0/2000100")
		f.seedSavedState(t, j.ID, testFullID1, "chain-atom", 1, "", testPGSysID, 18, prevRaw)

		fullTags := append([]string{jobTag(j.ID)}, chain.FormatTags(chain.Node{Engine: "pg-physical",
			Kind: chain.KindFull, ChainID: "chain-atom", Seq: 1, Identity: testPGSysID + "/18"})...)
		expiredSnap := makeSnapJSON(testExpiredID, baseTime.Add(-40*24*time.Hour), nil, []string{"/postgres/old.dump"}, []string{jobTag(j.ID)})
		currentFull := makeSnapJSON(testFullID1, baseTime, nil, []string{"/" + pgphysical.SnapshotPath}, fullTags)
		// preflight 和 export 返回当前全量，forget 返回含过期快照以触发 restic forget 阻塞
		f.exec.On(func(c cmdbuild.Cmd) bool {
			return c.Name == "restic" && len(c.Args) > 0 && c.Args[0] == "snapshots" && strings.Contains(strings.Join(c.Args, " "), "run:")
		}, executor.Step{Output: "[]"})
		f.exec.On(executor.Match("restic", "snapshots"),
			executor.Step{Output: "[" + currentFull + "]"},
			executor.Step{Output: "[" + currentFull + "]"},
			executor.Step{Output: "[" + currentFull + "," + expiredSnap + "]"},
		)
		f.exec.On(executor.Match("restic", "backup"), executor.Step{Output: summary(testIncID2, 1024, 512)})
		// 第一次 forget 在 StepForget 卡住直到被停止；第二次是 rollback 删除 testIncID2
		f.exec.On(executor.Match("restic", "forget"), executor.Step{Block: true}, executor.Step{ExitCode: 0})

		mr := &manifestWritingRunner{
			Fake:      f.exec,
			manifests: [][]byte{makeTestManifest(testPGSysID, 1, "0/2500028", "0/2500100")},
		}
		f.withPGPhysical(func() time.Time { return baseTime.Add(time.Hour) }, mr, func(context.Context, cmdbuild.DBConn) (PGPhysicalInfo, error) {
			return healthyInfo, nil
		})

		runID, err := f.svc.Trigger(f.ctx, j.ID, run_entity.TriggerManual)
		require.NoError(t, err)
		require.Eventually(t, func() bool { return len(calls(f.exec, "restic", "forget")) == 1 }, 10*time.Second, 10*time.Millisecond)

		// 在 StepForget 进行中，新清单处于未提交态，已提交清单仍是 testFullID1
		midSaved := f.savedStateOf(t, j.ID)
		require.NotNil(t, midSaved)
		assert.Equal(t, testFullID1, midSaved.SnapshotID, "StepForget 完成前不得覆盖上一份已保存的状态")

		_, err = f.svc.Stop(f.ctx, &runapi.StopRequest{ID: runID, Confirm: true})
		require.NoError(t, err)
		r := f.finish(t, runID)
		assert.Equal(t, run_entity.StatusFailed, r.Status)
		assert.Contains(t, r.Reason, "手动停止")

		// 回滚后上一份已提交清单仍然完整，暂存清单已被清理
		afterSaved := f.savedStateOf(t, j.ID)
		require.NotNil(t, afterSaved)
		assert.Equal(t, testFullID1, afterSaved.SnapshotID, "回滚后上一份已保存的状态仍然完整")
	})

	t.Run("截获的 backup_manifest 缺失或无效：回滚本次快照并保留上一份已提交清单", func(t *testing.T) {
		f := setupRunTest(t)
		j := f.pgPhysicalJob(t, 7)
		f.seedSavedState(t, j.ID, testFullID1, "chain-atom2", 1, "", testPGSysID, 18, makeTestManifest(testPGSysID, 1, "0/2000028", "0/2000100"))
		fullTags := append([]string{jobTag(j.ID)}, chain.FormatTags(chain.Node{Engine: "pg-physical",
			Kind: chain.KindFull, ChainID: "chain-atom2", Seq: 1, Identity: testPGSysID + "/18"})...)
		f.exec.On(func(c cmdbuild.Cmd) bool {
			return c.Name == "restic" && len(c.Args) > 0 && c.Args[0] == "snapshots" && strings.Contains(strings.Join(c.Args, " "), "run:")
		}, executor.Step{Output: "[]"})
		f.exec.On(executor.Match("restic", "snapshots"), executor.Step{
			Output: "[" + makeSnapJSON(testFullID1, baseTime, nil, []string{"/" + pgphysical.SnapshotPath}, fullTags) + "]",
		})
		f.exec.On(executor.Match("restic", "backup"), executor.Step{Output: summary(testIncID2, 1024, 512)})
		// 不写任何 manifest 到 --manifest-out
		f.withPGPhysical(func() time.Time { return baseTime.Add(time.Hour) }, f.exec, func(context.Context, cmdbuild.DBConn) (PGPhysicalInfo, error) {
			return healthyInfo, nil
		})

		r := f.run(t, j.ID, run_entity.TriggerManual)
		assert.Equal(t, run_entity.StatusFailed, r.Status)
		assert.Empty(t, r.SnapshotIDs)
		forgets := calls(f.exec, "restic", "forget")
		require.Len(t, forgets, 1)
		assert.Contains(t, forgets[0].Args, testIncID2, "清单无效必须回滚已生成的快照")
		saved := f.savedStateOf(t, j.ID)
		require.NotNil(t, saved)
		assert.Equal(t, testFullID1, saved.SnapshotID)
	})

	t.Run("StepForget 撞锁延后：运行成功且新清单原子提交替换旧清单", func(t *testing.T) {
		f := setupRunTest(t)
		j := f.pgPhysicalJob(t, 7)
		f.seedSavedState(t, j.ID, testFullID1, "chain-lock", 1, "", testPGSysID, 18, makeTestManifest(testPGSysID, 1, "0/2000028", "0/2000100"))
		fullTags := append([]string{jobTag(j.ID)}, chain.FormatTags(chain.Node{Engine: "pg-physical",
			Kind: chain.KindFull, ChainID: "chain-lock", Seq: 1, Identity: testPGSysID + "/18"})...)
		expiredSnap := makeSnapJSON(testExpiredID, baseTime.Add(-40*24*time.Hour), nil, []string{"/postgres/old.dump"}, []string{jobTag(j.ID)})
		currentFull := makeSnapJSON(testFullID1, baseTime, nil, []string{"/" + pgphysical.SnapshotPath}, fullTags)
		f.exec.On(executor.Match("restic", "snapshots"),
			executor.Step{Output: "[" + currentFull + "]"},
			executor.Step{Output: "[" + currentFull + "]"},
			executor.Step{Output: "[" + currentFull + "," + expiredSnap + "]"},
		)
		f.exec.On(executor.Match("restic", "backup"), executor.Step{Output: summary(testIncID2, 1024, 512)})
		f.exec.On(executor.Match("restic", "forget"), executor.Step{ExitCode: 11, Output: lockedOutput})

		mr := &manifestWritingRunner{
			Fake:      f.exec,
			manifests: [][]byte{makeTestManifest(testPGSysID, 1, "0/2500028", "0/2500100")},
		}
		f.withPGPhysical(func() time.Time { return baseTime.Add(time.Hour) }, mr, func(context.Context, cmdbuild.DBConn) (PGPhysicalInfo, error) {
			return healthyInfo, nil
		})

		r := f.run(t, j.ID, run_entity.TriggerManual)
		require.Equal(t, run_entity.StatusSuccess, r.Status, logText(r))
		assert.Equal(t, run_entity.StepSkipped, stepStatuses(r)["forget"])

		saved := f.savedStateOf(t, j.ID)
		require.NotNil(t, saved)
		assert.Equal(t, testIncID2, saved.SnapshotID)
	})
}

func TestRetentionChainForgetAndPending(t *testing.T) {
	baseTime := time.Date(2026, 12, 15, 3, 0, 0, 0, time.UTC)

	t.Run("StepForget 保护被保留增量依赖的过期祖先全量，同时删除无依赖的过期快照", func(t *testing.T) {
		f := setupRunTest(t)
		j := f.addJob(t, &job_entity.Job{
			Name: "mixed-pg", SourceType: job_entity.SourcePostgres, BackupMode: job_entity.BackupModeLogical,
			ConnMode: job_entity.ConnDirect, DBHost: "10.0.0.8", DBPort: 5432, DBUser: "u",
			Databases: []string{"app"}, RetentionPreset: "7d",
		})
		jt := jobTag(j.ID)
		// 10 天前的物理全量（按 7d 已过期，但被 1 天前的增量依赖 -> 必须保护）
		oldFullTags := append([]string{jt}, chain.FormatTags(chain.Node{Engine: "pg-physical",
			Kind: chain.KindFull, ChainID: "c1", Seq: 1, Identity: testPGSysID + "/18"})...)
		recentIncTags := append([]string{jt}, chain.FormatTags(chain.Node{Engine: "pg-physical",
			Kind: chain.KindInc, ChainID: "c1", Seq: 2, ParentID: testFullID1, Identity: testPGSysID + "/18"})...)
		// 10 天前的旧逻辑快照（无依赖 -> 应删除）
		snapsJSON := "[" + strings.Join([]string{
			makeSnapJSON(testFullID1, baseTime.Add(-10*24*time.Hour), nil, []string{"/" + pgphysical.SnapshotPath}, oldFullTags),
			makeSnapJSON(testIncID2, baseTime.Add(-24*time.Hour), nil, []string{"/" + pgphysical.SnapshotPath}, recentIncTags),
			makeSnapJSON(testExpiredID, baseTime.Add(-10*24*time.Hour), nil, []string{"/postgres/app.dump"}, []string{jt}),
			makeSnapJSON(testFullID4, baseTime, nil, []string{"/postgres/app.dump"}, []string{jt}),
		}, ",") + "]"
		f.exec.On(executor.Match("restic", "snapshots"), executor.Step{Output: snapsJSON})
		f.exec.On(executor.Match("restic", "backup"), executor.Step{Output: summary(testFullID4, 100, 50)})

		r := f.run(t, j.ID, run_entity.TriggerManual)
		require.Equal(t, run_entity.StatusSuccess, r.Status, logText(r))
		forgets := calls(f.exec, "restic", "forget")
		require.Len(t, forgets, 1)
		assert.Equal(t, []string{"--", testExpiredID}, forgets[0].Args[len(forgets[0].Args)-2:], "只删过期的无依赖快照，保护物理祖先")
		assert.NotContains(t, forgets[0].Args, testFullID1)
	})

	t.Run("StepForget 遇到不可判定物理元数据：跳过对应物理快照并记运行警告", func(t *testing.T) {
		f := setupRunTest(t)
		j := f.addJob(t, &job_entity.Job{
			Name: "corrupt-pg", SourceType: job_entity.SourceRedis,
			ConnMode: job_entity.ConnDirect, DBHost: "h", DBPort: 1, RetentionPreset: "7d",
		})
		jt := jobTag(j.ID)
		// 损坏的增量快照（缺少 chain 与 kind 等链标签）
		snapsJSON := "[" + strings.Join([]string{
			makeSnapJSON(testFullID1, baseTime.Add(-10*24*time.Hour), nil, []string{"/" + pgphysical.SnapshotPath}, []string{jt, "mode:pg-physical", "kind:inc"}),
			makeSnapJSON(testFullID4, baseTime, nil, []string{"/redis/dump.rdb"}, []string{jt}),
		}, ",") + "]"
		f.exec.On(executor.Match("restic", "snapshots"), executor.Step{Output: snapsJSON})
		f.exec.On(executor.Match("restic", "backup"), executor.Step{Output: summary(testFullID4, 100, 50)})

		r := f.run(t, j.ID, run_entity.TriggerManual)
		assert.Equal(t, run_entity.StatusWarning, r.Status, logText(r))
		assert.Equal(t, run_entity.StepWarning, stepStatuses(r)["forget"])
		assert.Empty(t, calls(f.exec, "restic", "forget"), "不可判定物理快照绝不删除")
	})

	t.Run("CleanupForgetPending 执行链保护，元数据不可判定时保留待清理标记并写原因", func(t *testing.T) {
		f := setupRunTest(t)
		j := f.pendingJob(t, f.repoID, "待清理物理", 1000)
		require.NoError(t, f.db.Model(&job_entity.Job{}).Where("id = ?", j.ID).Update("retention_preset", "7d").Error)
		jt := jobTag(j.ID)
		snapsJSON := "[" + strings.Join([]string{
			makeSnapJSON(testFullID1, baseTime.Add(-10*24*time.Hour), nil, []string{"/" + pgphysical.SnapshotPath}, []string{jt, "mode:pg-physical", "kind:inc"}),
			makeSnapJSON(testExpiredID, baseTime.Add(-10*24*time.Hour), nil, []string{"/redis/dump.rdb"}, []string{jt}),
			makeSnapJSON(testFullID4, baseTime, nil, []string{"/redis/dump.rdb"}, []string{jt}),
		}, ",") + "]"
		f.exec.On(executor.Match("restic", "snapshots"), executor.Step{Output: snapsJSON})

		rec := captureLog(t)
		require.NoError(t, f.svc.CleanupForgetPending(f.ctx))

		forgets := calls(f.exec, "restic", "forget")
		require.Len(t, forgets, 1)
		assert.Equal(t, []string{"--", testExpiredID}, forgets[0].Args[len(forgets[0].Args)-2:], "可确认的过期非物理快照仍删除，损坏物理快照被跳过")
		got, err := job_repo.Job().Find(f.ctx, j.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(1000), got.ForgetPendingAt, "存在不可判定元数据时保留待清理标记")
		assert.NotEmpty(t, got.ForgetPendingError, "写入具体不可判定原因")
		assert.True(t, rec.contains("补做清理旧快照失败"), strings.Join(rec.lines, ""))
	})

	t.Run("CleanupForgetPending 保护被保留增量依赖的过期物理全量并清理无依赖过期链", func(t *testing.T) {
		f := setupRunTest(t)
		j := f.pendingJob(t, f.repoID, "待清理物理链", 1000)
		require.NoError(t, f.db.Model(&job_entity.Job{}).Where("id = ?", j.ID).Update("retention_preset", "7d").Error)
		jt := jobTag(j.ID)
		keptFullTags := append([]string{jt}, chain.FormatTags(chain.Node{Engine: "pg-physical",
			Kind: chain.KindFull, ChainID: "c-keep", Seq: 1, Identity: testPGSysID + "/18"})...)
		keptIncTags := append([]string{jt}, chain.FormatTags(chain.Node{Engine: "pg-physical",
			Kind: chain.KindInc, ChainID: "c-keep", Seq: 2, ParentID: testFullID1, Identity: testPGSysID + "/18"})...)
		expiredFullTags := append([]string{jt}, chain.FormatTags(chain.Node{Engine: "pg-physical",
			Kind: chain.KindFull, ChainID: "c-old", Seq: 1, Identity: testPGSysID + "/18"})...)
		snapsJSON := "[" + strings.Join([]string{
			makeSnapJSON(testFullID1, baseTime.Add(-10*24*time.Hour), nil, []string{"/" + pgphysical.SnapshotPath}, keptFullTags),
			makeSnapJSON(testIncID2, baseTime, nil, []string{"/" + pgphysical.SnapshotPath}, keptIncTags),
			makeSnapJSON(testExpiredID, baseTime.Add(-20*24*time.Hour), nil, []string{"/" + pgphysical.SnapshotPath}, expiredFullTags),
		}, ",") + "]"
		f.exec.On(executor.Match("restic", "snapshots"), executor.Step{Output: snapsJSON})

		require.NoError(t, f.svc.CleanupForgetPending(f.ctx))

		forgets := calls(f.exec, "restic", "forget")
		require.Len(t, forgets, 1)
		assert.Equal(t, []string{"--", testExpiredID}, forgets[0].Args[len(forgets[0].Args)-2:])
		assert.NotContains(t, forgets[0].Args, testFullID1, "被保留增量依赖的祖先全量不得被补做清理删除")
		got, err := job_repo.Job().Find(f.ctx, j.ID)
		require.NoError(t, err)
		assert.Zero(t, got.ForgetPendingAt)
	})
}

func TestWALSummaryCovers(t *testing.T) {
	manifest := &pgphysical.ManifestInfo{
		Version:  2,
		SystemID: testPGSysID,
		WALRanges: []pgphysical.WALRange{
			{Timeline: 1, StartLSN: "0/2000028", EndLSN: "0/2000100"},
		},
	}

	t.Run("多段相邻摘要合并后连续覆盖", func(t *testing.T) {
		ok, reason := walSummaryCovers(PGPhysicalInfo{
			WALSummaries: []PGWALSummary{
				{Timeline: 1, StartLSN: "0/2000000", EndLSN: "0/2000080"},
				{Timeline: 1, StartLSN: "0/2000080", EndLSN: "0/3000000"},
			},
			SummarizedTLI: 1,
			SummarizedLSN: "0/3000000",
		}, manifest)
		assert.True(t, ok, reason)
	})

	t.Run("时间线切换后新旧时间线均需覆盖", func(t *testing.T) {
		ok, _ := walSummaryCovers(PGPhysicalInfo{
			WALSummaries: []PGWALSummary{
				{Timeline: 1, StartLSN: "0/2000000", EndLSN: "0/2000200"},
			},
			SummarizedTLI: 2,
			SummarizedLSN: "0/3000000",
		}, manifest)
		assert.False(t, ok, "新时间线 2 缺少摘要时应判定未覆盖")

		ok, reason := walSummaryCovers(PGPhysicalInfo{
			WALSummaries: []PGWALSummary{
				{Timeline: 1, StartLSN: "0/2000000", EndLSN: "0/2000200"},
				{Timeline: 2, StartLSN: "0/2000200", EndLSN: "0/3000000"},
			},
			SummarizedTLI: 2,
			SummarizedLSN: "0/3000000",
		}, manifest)
		assert.True(t, ok, reason)

		// 新时间线存在中间空洞时应判定未覆盖
		ok, _ = walSummaryCovers(PGPhysicalInfo{
			WALSummaries: []PGWALSummary{
				{Timeline: 1, StartLSN: "0/2000000", EndLSN: "0/2000200"},
				{Timeline: 2, StartLSN: "0/2000200", EndLSN: "0/2500000"},
				{Timeline: 2, StartLSN: "0/2600000", EndLSN: "0/3000000"},
			},
			SummarizedTLI: 2,
			SummarizedLSN: "0/3000000",
		}, manifest)
		assert.False(t, ok, "新时间线 2 存在中间空洞时应判定未覆盖")

		// 新时间线起始点晚于旧时间线末尾（跨切换点缺失）时应判定未覆盖
		ok, _ = walSummaryCovers(PGPhysicalInfo{
			WALSummaries: []PGWALSummary{
				{Timeline: 1, StartLSN: "0/2000000", EndLSN: "0/2000200"},
				{Timeline: 2, StartLSN: "0/2500000", EndLSN: "0/3000000"},
			},
			SummarizedTLI: 2,
			SummarizedLSN: "0/3000000",
		}, manifest)
		assert.False(t, ok, "新时间线 2 与旧时间线切换点之间存在空洞时应判定未覆盖")
	})

	t.Run("参考备份刚结束无中间检查点时允许直接增量", func(t *testing.T) {
		// PG 17/18 刚完成参考备份且无新检查点时，summarized_lsn 停在 Start-LSN（< End-LSN），已有摘要末尾 <= Start-LSN
		ok, reason := walSummaryCovers(PGPhysicalInfo{
			WALSummaries: []PGWALSummary{
				{Timeline: 1, StartLSN: "0/1000028", EndLSN: "0/2000028"},
			},
			SummarizedTLI: 1,
			SummarizedLSN: "0/2000028",
			SummarizerPID: 101,
		}, manifest)
		assert.True(t, ok, reason)

		// 新建集群尚未产生过前序检查点摘要时，pg_available_wal_summaries() 可为空
		ok, reason = walSummaryCovers(PGPhysicalInfo{
			SummarizedTLI: 1,
			SummarizedLSN: "0/2000028",
			SummarizerPID: 101,
		}, manifest)
		assert.True(t, ok, reason)

		// 多时间线清单：早期时间线已连续覆盖且最后一段无中间检查点时允许直接增量
		multiTLIManifest := &pgphysical.ManifestInfo{
			Version:  2,
			SystemID: testPGSysID,
			WALRanges: []pgphysical.WALRange{
				{Timeline: 1, StartLSN: "0/1000028", EndLSN: "0/2000000"},
				{Timeline: 2, StartLSN: "0/2000000", EndLSN: "0/2000100"},
			},
		}
		ok, reason = walSummaryCovers(PGPhysicalInfo{
			WALSummaries: []PGWALSummary{
				{Timeline: 1, StartLSN: "0/1000000", EndLSN: "0/2000000"},
			},
			SummarizedTLI: 2,
			SummarizedLSN: "0/2000000",
			SummarizerPID: 101,
		}, multiTLIManifest)
		assert.True(t, ok, reason)

		// 参考备份期间发生过检查点（Start-LSN < summarized_lsn < End-LSN）且 [Start-LSN, summarized_lsn] 已连续覆盖
		ok, reason = walSummaryCovers(PGPhysicalInfo{
			WALSummaries: []PGWALSummary{
				{Timeline: 1, StartLSN: "0/2000028", EndLSN: "0/2000060"},
			},
			SummarizedTLI: 1,
			SummarizedLSN: "0/2000060",
			SummarizerPID: 101,
		}, manifest)
		assert.True(t, ok, reason)
	})

	t.Run("无中间检查点快速路径的反向校验：不可误放行缺失、过期、空洞或异常状态", func(t *testing.T) {
		// summarizer_pid == 0 时不可放行
		ok, _ := walSummaryCovers(PGPhysicalInfo{
			WALSummaries: []PGWALSummary{
				{Timeline: 1, StartLSN: "0/1000028", EndLSN: "0/2000028"},
			},
			SummarizedTLI: 1,
			SummarizedLSN: "0/2000028",
			SummarizerPID: 0,
		}, manifest)
		assert.False(t, ok, "summarizer_pid == 0 时应判定未覆盖")

		ok, _ = walSummaryCovers(PGPhysicalInfo{
			SummarizedTLI: 1,
			SummarizedLSN: "0/2000028",
			SummarizerPID: 0,
		}, manifest)
		assert.False(t, ok, "无摘要且 summarizer_pid == 0 时应判定未覆盖")

		// summarized_lsn == 0/0 时不可放行（即使清单 Start-LSN 为 0/0）
		ok, _ = walSummaryCovers(PGPhysicalInfo{
			SummarizedTLI: 1,
			SummarizedLSN: "0/0",
			SummarizerPID: 101,
		}, manifest)
		assert.False(t, ok, "summarized_lsn == 0/0 时应判定未覆盖")

		zeroManifest := &pgphysical.ManifestInfo{
			Version:  2,
			SystemID: testPGSysID,
			WALRanges: []pgphysical.WALRange{
				{Timeline: 1, StartLSN: "0/0", EndLSN: "0/100"},
			},
		}
		ok, _ = walSummaryCovers(PGPhysicalInfo{
			SummarizedTLI: 1,
			SummarizedLSN: "0/0",
			SummarizerPID: 101,
		}, zeroManifest)
		assert.False(t, ok, "summarized_lsn == 0/0 不得匹配 Start-LSN == 0/0")

		// summarized_lsn > Start-LSN 但缺少或过期了覆盖 Start-LSN 的摘要时应判定未覆盖
		ok, _ = walSummaryCovers(PGPhysicalInfo{
			WALSummaries: []PGWALSummary{
				{Timeline: 1, StartLSN: "0/1000028", EndLSN: "0/2000028"},
			},
			SummarizedTLI: 1,
			SummarizedLSN: "0/3000000",
			SummarizerPID: 101,
		}, manifest)
		assert.False(t, ok, "summarized_lsn > Start-LSN 但缺少后续摘要时应判定未覆盖")

		ok, _ = walSummaryCovers(PGPhysicalInfo{
			WALSummaries: []PGWALSummary{
				{Timeline: 1, StartLSN: "0/2000050", EndLSN: "0/3000000"},
			},
			SummarizedTLI: 1,
			SummarizedLSN: "0/3000000",
			SummarizerPID: 101,
		}, manifest)
		assert.False(t, ok, "覆盖 Start-LSN 的摘要已过期时应判定未覆盖")

		ok, _ = walSummaryCovers(PGPhysicalInfo{
			WALSummaries: []PGWALSummary{
				{Timeline: 1, StartLSN: "0/1000028", EndLSN: "0/2000028"},
			},
			SummarizedTLI: 1,
			SummarizedLSN: "0/2000060",
			SummarizerPID: 101,
		}, manifest)
		assert.False(t, ok, "summarized_lsn 落在 (Start-LSN, End-LSN) 但缺少对应摘要时应判定未覆盖")

		// Start-LSN 之后已有更晚摘要但存在空洞时不可放行
		ok, _ = walSummaryCovers(PGPhysicalInfo{
			WALSummaries: []PGWALSummary{
				{Timeline: 1, StartLSN: "0/1000028", EndLSN: "0/2000028"},
				{Timeline: 1, StartLSN: "0/2000080", EndLSN: "0/3000000"},
			},
			SummarizedTLI: 1,
			SummarizedLSN: "0/2000028",
			SummarizerPID: 101,
		}, manifest)
		assert.False(t, ok, "Start-LSN 之后存在更晚摘要且有空洞时应判定未覆盖")

		ok, _ = walSummaryCovers(PGPhysicalInfo{
			WALSummaries: []PGWALSummary{
				{Timeline: 1, StartLSN: "0/2000000", EndLSN: "0/2000080"},
				{Timeline: 1, StartLSN: "0/2000090", EndLSN: "0/3000000"},
			},
			SummarizedTLI: 1,
			SummarizedLSN: "0/3000000",
			SummarizerPID: 101,
		}, manifest)
		assert.False(t, ok, "Start-LSN 之后摘要存在中间空洞时应判定未覆盖")

		// 多时间线清单：早期时间线缺失摘要时不可因最后一段满足快速路径而放行
		multiTLIManifest := &pgphysical.ManifestInfo{
			Version:  2,
			SystemID: testPGSysID,
			WALRanges: []pgphysical.WALRange{
				{Timeline: 1, StartLSN: "0/1000028", EndLSN: "0/2000000"},
				{Timeline: 2, StartLSN: "0/2000000", EndLSN: "0/2000100"},
			},
		}
		ok, _ = walSummaryCovers(PGPhysicalInfo{
			SummarizedTLI: 2,
			SummarizedLSN: "0/2000000",
			SummarizerPID: 101,
		}, multiTLIManifest)
		assert.False(t, ok, "早期时间线缺少摘要时应判定未覆盖")

		// summarized_tli 与参考时间线不一致时不可走快速路径
		ok, _ = walSummaryCovers(PGPhysicalInfo{
			WALSummaries: []PGWALSummary{
				{Timeline: 1, StartLSN: "0/1000028", EndLSN: "0/2000028"},
			},
			SummarizedTLI: 2,
			SummarizedLSN: "0/2000028",
			SummarizerPID: 101,
		}, manifest)
		assert.False(t, ok, "summarized_tli 与参考时间线不一致时应判定未覆盖")
	})
}

func TestPGPhysicalManifestRespectsMasterKeyRotationLock(t *testing.T) {
	f := setupRunTest(t)
	j := f.pgPhysicalJob(t, 7)

	// 模拟主密钥轮换正在进行：持有 secret.BeginRotate() 排他锁
	endRotate := secret.BeginRotate()

	stageDone := make(chan error, 1)
	go func() {
		st := &SavedState{
			Node:       pgphysical.NewNode(chain.KindFull, "ch-rotate", 1, "", testPGSysID, 18),
			SnapshotID: testFullID1, RunID: 100,
			Payload: makeTestManifest(testPGSysID, 1, "0/2000028", "0/2000100"),
		}
		stageDone <- saveState(f.ctx, pgPhysicalEngine{}, j.ID, 100, st)
	}()

	select {
	case err := <-stageDone:
		endRotate()
		t.Fatalf("主密钥轮换期间不应提前加密并暂存清单（err=%v）", err)
	case <-time.After(80 * time.Millisecond):
	}

	// 轮换切换为新主密钥并释放锁后，暂存清单应使用新主密钥加密落库
	newSec, err := secret.New("rotated-master-key-for-pg-manifest")
	require.NoError(t, err)
	oldSec := secret.Default()
	secret.SetDefault(newSec)
	t.Cleanup(func() { secret.SetDefault(oldSec) })
	endRotate()

	require.NoError(t, <-stageDone)

	got := f.savedStateOf(t, j.ID)
	require.NotNil(t, got)
	require.NoError(t, err, "轮换结束后落库的状态应可由新主密钥解密")
	assert.Contains(t, string(got.Payload), testPGSysID)

	// 验证读取并解密已提交清单也受主密钥轮换锁保护
	endRotate2 := secret.BeginRotate()
	loadDone := make(chan *SavedState, 1)
	loadErr := make(chan error, 1)
	go func() {
		loaded, lerr := loadSavedState(f.ctx, pgPhysicalEngine{}, j.ID)
		loadErr <- lerr
		loadDone <- loaded
	}()
	select {
	case lerr := <-loadErr:
		endRotate2()
		t.Fatalf("主密钥轮换期间不应提前读取并解密已提交清单（err=%v）", lerr)
	case <-time.After(80 * time.Millisecond):
	}
	endRotate2()

	require.NoError(t, <-loadErr)
	loaded := <-loadDone
	require.NotNil(t, loaded)
	assert.Contains(t, string(loaded.Payload), testPGSysID)
}
