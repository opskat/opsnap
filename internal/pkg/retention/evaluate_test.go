package retention

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/opskat/opsnap/internal/pkg/chain"
)

func mustLoc(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	require.NoError(t, err)
	return loc
}

func makeSnapID(n int) string {
	return fmt.Sprintf("%064x", n)
}

func physTags(node chain.Node, extra ...string) []string {
	tags := append([]string{"job:1"}, chain.FormatTags(node)...)
	return append(tags, extra...)
}

func physSnap(id string, at time.Time, runID int64, node chain.Node) SnapshotInput {
	return SnapshotInput{
		ID:    id,
		Time:  at,
		Paths: []string{"/postgres/physical.tar"},
		Tags:  physTags(node, fmt.Sprintf("run:%d", runID)),
		RunID: runID,
	}
}

func logicalSnap(id string, at time.Time, runID int64, path string, extraTags ...string) SnapshotInput {
	tags := []string{"job:1"}
	if runID > 0 {
		tags = append(tags, fmt.Sprintf("run:%d", runID))
	}
	tags = append(tags, extraTags...)
	return SnapshotInput{
		ID:    id,
		Time:  at,
		Paths: []string{path},
		Tags:  tags,
		RunID: runID,
	}
}

func TestEvaluateValidationAndEmpty(t *testing.T) {
	t.Run("无效策略返回错误", func(t *testing.T) {
		_, err := Evaluate(Policy{Preset: "bad"}, nil, time.UTC)
		assert.Error(t, err)
	})

	t.Run("空快照列表返回空结果且不报错", func(t *testing.T) {
		dec, err := Evaluate(Policy{Preset: Preset7Days}, nil, nil)
		require.NoError(t, err)
		assert.NotNil(t, dec.Keep)
		assert.Empty(t, dec.Keep)
		assert.Empty(t, dec.Remove)
		assert.Empty(t, dec.Undecidable)
		assert.Empty(t, dec.Warnings)
	})

	t.Run("空快照 ID 或重复 ID 报错", func(t *testing.T) {
		now := time.Date(2026, 12, 16, 2, 0, 0, 0, time.UTC)
		_, err := Evaluate(Policy{Preset: Preset7Days}, []SnapshotInput{{ID: "", Time: now}}, time.UTC)
		assert.Error(t, err)

		id := makeSnapID(1)
		_, err = Evaluate(Policy{Preset: Preset7Days}, []SnapshotInput{
			{ID: id, Time: now},
			{ID: id, Time: now.Add(-time.Hour)},
		}, time.UTC)
		assert.Error(t, err)
	})
}

func TestEvaluateWindowAnchorAndPause(t *testing.T) {
	t.Run("7d 以任务最新快照为锚点而非当前墙上时间，暂停很久不删空", func(t *testing.T) {
		// 所有快照都在 2025 年（远早于当前 2026 年），模拟任务暂停超过一年
		base := time.Date(2025, 1, 10, 3, 0, 0, 0, time.UTC)
		snaps := []SnapshotInput{
			logicalSnap(makeSnapID(1), base.AddDate(0, 0, -8), 1, "/postgres/app.dump"), // 8 天前，应删
			logicalSnap(makeSnapID(2), base.AddDate(0, 0, -7), 2, "/postgres/app.dump"), // 恰好 7 天前，应删（保留 7 份）
			logicalSnap(makeSnapID(3), base.AddDate(0, 0, -6), 3, "/postgres/app.dump"),
			logicalSnap(makeSnapID(4), base.AddDate(0, 0, -3), 4, "/postgres/app.dump"),
			logicalSnap(makeSnapID(5), base, 5, "/postgres/app.dump"),
		}

		dec, err := Evaluate(Policy{Preset: Preset7Days}, snaps, time.UTC)
		require.NoError(t, err)
		assert.Equal(t, map[string][]string{
			makeSnapID(3): {ReasonLast},
			makeSnapID(4): {ReasonLast},
			makeSnapID(5): {ReasonLast},
		}, dec.Keep)
		assert.ElementsMatch(t, []string{makeSnapID(1), makeSnapID(2)}, dec.Remove)
		assert.Empty(t, dec.Undecidable)
		assert.Empty(t, dec.Warnings)
	})

	t.Run("30d 窗口按任务最新快照切分并淘汰旧逻辑快照", func(t *testing.T) {
		base := time.Date(2026, 12, 16, 3, 0, 0, 0, time.UTC)
		oldLogical := logicalSnap(makeSnapID(1), base.AddDate(0, 0, -31), 1, "/postgres/app.dump")
		midLogical := logicalSnap(makeSnapID(2), base.AddDate(0, 0, -15), 2, "/postgres/app.dump")
		newPhys := physSnap(makeSnapID(3), base, 3, chain.Node{Engine: "pg-physical",
			Kind: chain.KindFull, ChainID: "c1", Seq: 1, Identity: "12345/18",
		})

		dec, err := Evaluate(Policy{Preset: Preset30Days}, []SnapshotInput{oldLogical, midLogical, newPhys}, time.UTC)
		require.NoError(t, err)
		assert.Equal(t, map[string][]string{
			midLogical.ID: {ReasonLast},
			newPhys.ID:    {ReasonLast},
		}, dec.Keep)
		assert.Equal(t, []string{oldLogical.ID}, dec.Remove)
	})
}

func TestEvaluateTimezoneBoundaries(t *testing.T) {
	shanghai := mustLoc(t, "Asia/Shanghai")

	t.Run("日切分受全局时区影响", func(t *testing.T) {
		// 15:30Z = 上海 23:30（12-15）；16:30Z = 上海 00:30（12-16）
		s1 := logicalSnap(makeSnapID(1), time.Date(2026, 12, 15, 15, 30, 0, 0, time.UTC), 1, "/data/mirror")
		s2 := logicalSnap(makeSnapID(2), time.Date(2026, 12, 15, 16, 30, 0, 0, time.UTC), 2, "/data/mirror")
		policy := Policy{Preset: PresetCustom, Days: 2}

		decUTC, err := Evaluate(policy, []SnapshotInput{s1, s2}, time.UTC)
		require.NoError(t, err)
		assert.Equal(t, map[string][]string{s2.ID: {ReasonDaily}}, decUTC.Keep)
		assert.Equal(t, []string{s1.ID}, decUTC.Remove)

		decSH, err := Evaluate(policy, []SnapshotInput{s1, s2}, shanghai)
		require.NoError(t, err)
		assert.Equal(t, map[string][]string{
			s1.ID: {ReasonDaily},
			s2.ID: {ReasonDaily},
		}, decSH.Keep)
		assert.Empty(t, decSH.Remove)
	})

	t.Run("ISO 周切分（周日到周一）受全局时区影响", func(t *testing.T) {
		// 2026-12-13 是周日（W50），2026-12-14 是周一（W51）
		s1 := logicalSnap(makeSnapID(1), time.Date(2026, 12, 13, 15, 30, 0, 0, time.UTC), 1, "/data/mirror")
		s2 := logicalSnap(makeSnapID(2), time.Date(2026, 12, 13, 16, 30, 0, 0, time.UTC), 2, "/data/mirror")
		policy := Policy{Preset: PresetCustom, Weeks: 2}

		decUTC, err := Evaluate(policy, []SnapshotInput{s1, s2}, time.UTC)
		require.NoError(t, err)
		assert.Equal(t, map[string][]string{s2.ID: {ReasonWeekly}}, decUTC.Keep)
		assert.Equal(t, []string{s1.ID}, decUTC.Remove)

		decSH, err := Evaluate(policy, []SnapshotInput{s1, s2}, shanghai)
		require.NoError(t, err)
		assert.Equal(t, map[string][]string{
			s1.ID: {ReasonWeekly},
			s2.ID: {ReasonWeekly},
		}, decSH.Keep)
		assert.Empty(t, decSH.Remove)
	})

	t.Run("月切分与跨年 ISO 周", func(t *testing.T) {
		// 2026-11-30 16:30Z = 上海 2026-12-01 00:30
		sNov := logicalSnap(makeSnapID(1), time.Date(2026, 11, 30, 15, 30, 0, 0, time.UTC), 1, "/data/mirror")
		sDec := logicalSnap(makeSnapID(2), time.Date(2026, 11, 30, 16, 30, 0, 0, time.UTC), 2, "/data/mirror")
		decSH, err := Evaluate(Policy{Preset: PresetCustom, Months: 2}, []SnapshotInput{sNov, sDec}, shanghai)
		require.NoError(t, err)
		assert.Len(t, decSH.Keep, 2)
		assert.Empty(t, decSH.Remove)

		// 2026-12-31（周四）与 2027-01-01（周五）同属 ISO 2026-W53；2027-01-04（周一）属 2027-W01
		sW53a := logicalSnap(makeSnapID(10), time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC), 10, "/data/mirror")
		sW53b := logicalSnap(makeSnapID(11), time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC), 11, "/data/mirror")
		sW01 := logicalSnap(makeSnapID(12), time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC), 12, "/data/mirror")
		decISO, err := Evaluate(Policy{Preset: PresetCustom, Weeks: 2}, []SnapshotInput{sW53a, sW53b, sW01}, time.UTC)
		require.NoError(t, err)
		assert.Equal(t, map[string][]string{
			sW01.ID:  {ReasonWeekly},
			sW53b.ID: {ReasonWeekly},
		}, decISO.Keep)
		assert.Equal(t, []string{sW53a.ID}, decISO.Remove)
	})
}

func TestEvaluateLongTermAndPureLogical(t *testing.T) {
	t.Run("long 预设每天一份连续 200 天保留 14 份且原因顺序固定", func(t *testing.T) {
		// 与 frontend/src/lib/retention.test.ts 相同基准日：2026-10-15（周四）
		base := time.Date(2026, 10, 15, 2, 0, 0, 0, time.UTC)
		snaps := make([]SnapshotInput, 0, 200)
		for i := range 200 {
			snaps = append(snaps, logicalSnap(makeSnapID(i+1), base.AddDate(0, 0, -i), int64(200-i), "/data/mirror"))
		}
		dec, err := Evaluate(Policy{Preset: PresetLongTerm}, snaps, time.UTC)
		require.NoError(t, err)
		assert.Len(t, dec.Keep, 14)
		assert.Len(t, dec.Remove, 186)
		// 最新一份同时命中日、周、月，原因顺序固定为 daily, weekly, monthly
		assert.Equal(t, []string{ReasonDaily, ReasonWeekly, ReasonMonthly}, dec.Keep[makeSnapID(1)])
	})

	t.Run("纯逻辑多库任务按路径分组各自计数，行为保持不变", func(t *testing.T) {
		base := time.Date(2026, 12, 16, 3, 0, 0, 0, time.UTC)
		var snaps []SnapshotInput
		// db1 跑了 5 天，db2 只在较早的 2 天跑过
		for d := range 5 {
			at := base.AddDate(0, 0, -d)
			snaps = append(snaps, logicalSnap(makeSnapID(100+d), at, int64(50-d), "/mysql/db1.sql"))
		}
		for d := 3; d < 5; d++ {
			at := base.AddDate(0, 0, -d).Add(5 * time.Second)
			snaps = append(snaps, logicalSnap(makeSnapID(200+d), at, int64(50-d), "/mysql/db2.sql"))
		}

		dec, err := Evaluate(Policy{Preset: PresetCustom, Days: 2}, snaps, time.UTC)
		require.NoError(t, err)
		// db1 留最近 2 天（d=0, 1）；db2 独立分组，保留自己的最近 2 天（d=3, 4）
		assert.Equal(t, map[string][]string{
			makeSnapID(100): {ReasonDaily},
			makeSnapID(101): {ReasonDaily},
			makeSnapID(203): {ReasonDaily},
			makeSnapID(204): {ReasonDaily},
		}, dec.Keep)
		assert.ElementsMatch(t, []string{makeSnapID(102), makeSnapID(103), makeSnapID(104)}, dec.Remove)
	})
}

func TestEvaluateMixedTaskSharedSlots(t *testing.T) {
	base := time.Date(2026, 12, 16, 3, 0, 0, 0, time.UTC)
	shanghai := mustLoc(t, "Asia/Shanghai")

	t.Run("混合任务在 custom/long 下同 RunID 逻辑多库共享槽位，且被新物理快照自然淘汰", func(t *testing.T) {
		// Day -3: 逻辑运行 1（db1 + db2）
		// Day -2: 逻辑运行 2（db1 + db2，故意通过 run:2 标签传入 RunID=0 验证标签回退）
		// Day -1: 物理全量 p1
		// Day  0: 物理增量 p2（依赖 p1）
		r1a := logicalSnap(makeSnapID(1), base.AddDate(0, 0, -3), 1, "/postgres/db1.dump")
		r1b := logicalSnap(makeSnapID(2), base.AddDate(0, 0, -3).Add(10*time.Second), 1, "/postgres/db2.dump")
		r2a := SnapshotInput{
			ID: makeSnapID(3), Time: base.AddDate(0, 0, -2),
			Paths: []string{"/postgres/db1.dump"}, Tags: []string{"job:1", "run:2"},
		}
		r2b := SnapshotInput{
			ID: makeSnapID(4), Time: base.AddDate(0, 0, -2).Add(10 * time.Second),
			Paths: []string{"/postgres/db2.dump"}, Tags: []string{"job:1", "run:2"},
		}
		p1 := physSnap(makeSnapID(5), base.AddDate(0, 0, -1), 3, chain.Node{Engine: "pg-physical",
			Kind: chain.KindFull, ChainID: "c1", Seq: 1, Identity: "123/18",
		})
		p2 := physSnap(makeSnapID(6), base, 4, chain.Node{Engine: "pg-physical",
			Kind: chain.KindInc, ChainID: "c1", Seq: 2, ParentID: makeSnapID(5), Identity: "123/18",
		})

		// 保留 3 天：p2(Day0)、p1(Day-1)、逻辑运行 2(Day-2 整组保留)，淘汰逻辑运行 1(Day-3 整组淘汰)
		dec3, err := Evaluate(Policy{Preset: PresetCustom, Days: 3}, []SnapshotInput{r1a, r1b, r2a, r2b, p1, p2}, shanghai)
		require.NoError(t, err)
		assert.Equal(t, map[string][]string{
			p2.ID:  {ReasonDaily},
			p1.ID:  {ReasonDaily},
			r2a.ID: {ReasonDaily},
			r2b.ID: {ReasonDaily},
		}, dec3.Keep)
		assert.ElementsMatch(t, []string{r1a.ID, r1b.ID}, dec3.Remove)

		// 保留 2 天：p2(Day0)、p1(Day-1) 占满全部名额，旧逻辑运行 1 与 2 全部淘汰
		dec2, err := Evaluate(Policy{Preset: PresetCustom, Days: 2}, []SnapshotInput{r1a, r1b, r2a, r2b, p1, p2}, shanghai)
		require.NoError(t, err)
		assert.Equal(t, map[string][]string{
			p2.ID: {ReasonDaily},
			p1.ID: {ReasonDaily},
		}, dec2.Keep)
		assert.ElementsMatch(t, []string{r1a.ID, r1b.ID, r2a.ID, r2b.ID}, dec2.Remove)
	})

	t.Run("跨午夜的同一次逻辑运行要么整组保留要么整组淘汰", func(t *testing.T) {
		// 逻辑运行 10 跨上海午夜：db1 在 12-14 23:59:50，db2 在 12-15 00:00:10
		r10a := logicalSnap(makeSnapID(10), time.Date(2026, 12, 14, 23, 59, 50, 0, shanghai), 10, "/postgres/db1.dump")
		r10b := logicalSnap(makeSnapID(11), time.Date(2026, 12, 15, 0, 0, 10, 0, shanghai), 10, "/postgres/db2.dump")
		p1 := physSnap(makeSnapID(12), time.Date(2026, 12, 16, 3, 0, 0, 0, shanghai), 11, chain.Node{Engine: "pg-physical",
			Kind: chain.KindFull, ChainID: "c1", Seq: 1, Identity: "123/18",
		})

		dec, err := Evaluate(Policy{Preset: PresetCustom, Days: 2}, []SnapshotInput{r10a, r10b, p1}, shanghai)
		require.NoError(t, err)
		assert.Equal(t, map[string][]string{
			p1.ID:   {ReasonDaily},
			r10a.ID: {ReasonDaily},
			r10b.ID: {ReasonDaily},
		}, dec.Keep)
		assert.Empty(t, dec.Remove)
	})

	t.Run("混合任务中缺少 RunID 的历史逻辑快照也能被自然淘汰", func(t *testing.T) {
		legacy := logicalSnap(makeSnapID(1), base.AddDate(0, 0, -10), 0, "/postgres/legacy.dump")
		p1 := physSnap(makeSnapID(2), base, 2, chain.Node{Engine: "pg-physical",
			Kind: chain.KindFull, ChainID: "c1", Seq: 1, Identity: "123/18",
		})

		dec, err := Evaluate(Policy{Preset: PresetCustom, Days: 1}, []SnapshotInput{legacy, p1}, time.UTC)
		require.NoError(t, err)
		assert.Equal(t, map[string][]string{p1.ID: {ReasonDaily}}, dec.Keep)
		assert.Equal(t, []string{legacy.ID}, dec.Remove)
	})
}

func TestEvaluatePhysicalAncestorClosure(t *testing.T) {
	base := time.Date(2026, 12, 20, 3, 0, 0, 0, time.UTC)

	t.Run("7d 仅选中最新增量时递归保留整条祖先链并标 dependency", func(t *testing.T) {
		fullID := makeSnapID(1)
		inc2ID := makeSnapID(2)
		inc3ID := makeSnapID(3)
		snaps := []SnapshotInput{
			physSnap(fullID, base.AddDate(0, 0, -20), 1, chain.Node{Engine: "pg-physical",
				Kind: chain.KindFull, ChainID: "c1", Seq: 1, Identity: "123/18",
			}),
			physSnap(inc2ID, base.AddDate(0, 0, -10), 2, chain.Node{Engine: "pg-physical",
				Kind: chain.KindInc, ChainID: "c1", Seq: 2, ParentID: fullID, Identity: "123/18",
			}),
			physSnap(inc3ID, base, 3, chain.Node{Engine: "pg-physical",
				Kind: chain.KindInc, ChainID: "c1", Seq: 3, ParentID: inc2ID, Identity: "123/18",
			}),
		}

		dec, err := Evaluate(Policy{Preset: Preset7Days}, snaps, time.UTC)
		require.NoError(t, err)
		assert.Equal(t, map[string][]string{
			inc3ID: {ReasonLast},
			inc2ID: {ReasonDependency},
			fullID: {ReasonDependency},
		}, dec.Keep)
		assert.Empty(t, dec.Remove)
	})

	t.Run("已被保留规则选中的祖先保留原有原因，不额外叠加 dependency", func(t *testing.T) {
		// full 在 10 月，inc2 在 11-10，inc3 在 12-20
		// custom{Days: 1, Months: 2} 会按规则保留 inc3(daily, monthly) 和 inc2(monthly)，
		// 若改为 full 在 11-01，inc2 在 11-05，inc3 在 12-20 且 custom{Days: 1, Months: 2}：
		// 按月选中 inc3(12月) 和 inc2(11月最新)，full(11-01) 仅因依赖保留；
		// 而若 full 在 10-15，inc2 在 12-01，inc3 在 12-20 且 custom{Days: 1, Months: 2}：
		// 按规则选中 inc3(12月 daily+monthly) 与 full(10月 monthly)，inc2(12-01) 仅因依赖保留！
		fullID := makeSnapID(1)
		inc2ID := makeSnapID(2)
		inc3ID := makeSnapID(3)
		snaps := []SnapshotInput{
			physSnap(fullID, time.Date(2026, 10, 15, 3, 0, 0, 0, time.UTC), 1, chain.Node{Engine: "pg-physical",
				Kind: chain.KindFull, ChainID: "c1", Seq: 1, Identity: "123/18",
			}),
			physSnap(inc2ID, time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC), 2, chain.Node{Engine: "pg-physical",
				Kind: chain.KindInc, ChainID: "c1", Seq: 2, ParentID: fullID, Identity: "123/18",
			}),
			physSnap(inc3ID, time.Date(2026, 12, 20, 3, 0, 0, 0, time.UTC), 3, chain.Node{Engine: "pg-physical",
				Kind: chain.KindInc, ChainID: "c1", Seq: 3, ParentID: inc2ID, Identity: "123/18",
			}),
		}

		dec, err := Evaluate(Policy{Preset: PresetCustom, Days: 1, Months: 2}, snaps, time.UTC)
		require.NoError(t, err)
		assert.Equal(t, map[string][]string{
			inc3ID: {ReasonDaily, ReasonMonthly},
			inc2ID: {ReasonDependency},
			fullID: {ReasonMonthly},
		}, dec.Keep)
		assert.Empty(t, dec.Remove)
	})

	t.Run("无任何保留快照依赖旧链时整条旧链可删除", func(t *testing.T) {
		c1Full := makeSnapID(1)
		c1Inc := makeSnapID(2)
		c2Full := makeSnapID(3)
		snaps := []SnapshotInput{
			physSnap(c1Full, base.AddDate(0, 0, -20), 1, chain.Node{Engine: "pg-physical",
				Kind: chain.KindFull, ChainID: "c1", Seq: 1, Identity: "123/18",
			}),
			physSnap(c1Inc, base.AddDate(0, 0, -15), 2, chain.Node{Engine: "pg-physical",
				Kind: chain.KindInc, ChainID: "c1", Seq: 2, ParentID: c1Full, Identity: "123/18",
			}),
			physSnap(c2Full, base, 3, chain.Node{Engine: "pg-physical",
				Kind: chain.KindFull, ChainID: "c2", Seq: 1, Identity: "123/18",
			}),
		}

		dec, err := Evaluate(Policy{Preset: Preset7Days}, snaps, time.UTC)
		require.NoError(t, err)
		assert.Equal(t, map[string][]string{c2Full: {ReasonLast}}, dec.Keep)
		assert.ElementsMatch(t, []string{c1Full, c1Inc}, dec.Remove)
	})

	t.Run("分叉链只保护被保留节点的祖先，不保护旁支过期增量", func(t *testing.T) {
		fullID := makeSnapID(1)
		branchOld := makeSnapID(2)
		branchKeep := makeSnapID(3)
		snaps := []SnapshotInput{
			physSnap(fullID, base.AddDate(0, 0, -20), 1, chain.Node{Engine: "pg-physical",
				Kind: chain.KindFull, ChainID: "c1", Seq: 1, Identity: "123/18",
			}),
			physSnap(branchOld, base.AddDate(0, 0, -15), 2, chain.Node{Engine: "pg-physical",
				Kind: chain.KindInc, ChainID: "c1", Seq: 2, ParentID: fullID, Identity: "123/18",
			}),
			physSnap(branchKeep, base, 3, chain.Node{Engine: "pg-physical",
				Kind: chain.KindInc, ChainID: "c1", Seq: 2, ParentID: fullID, Identity: "123/18",
			}),
		}

		dec, err := Evaluate(Policy{Preset: Preset7Days}, snaps, time.UTC)
		require.NoError(t, err)
		assert.Equal(t, map[string][]string{
			branchKeep: {ReasonLast},
			fullID:     {ReasonDependency},
		}, dec.Keep)
		assert.Equal(t, []string{branchOld}, dec.Remove)
	})

	t.Run("任务切回逻辑导出后，旧物理链仍持续受祖先保护", func(t *testing.T) {
		pFull := makeSnapID(1)
		pInc := makeSnapID(2)
		lNew := makeSnapID(3)
		snaps := []SnapshotInput{
			physSnap(pFull, base.AddDate(0, 0, -15), 1, chain.Node{Engine: "pg-physical",
				Kind: chain.KindFull, ChainID: "c1", Seq: 1, Identity: "123/18",
			}),
			physSnap(pInc, base.AddDate(0, 0, -3), 2, chain.Node{Engine: "pg-physical",
				Kind: chain.KindInc, ChainID: "c1", Seq: 2, ParentID: pFull, Identity: "123/18",
			}),
			logicalSnap(lNew, base, 3, "/postgres/app.dump"),
		}

		dec, err := Evaluate(Policy{Preset: Preset7Days}, snaps, time.UTC)
		require.NoError(t, err)
		assert.Equal(t, map[string][]string{
			lNew:  {ReasonLast},
			pInc:  {ReasonLast},
			pFull: {ReasonDependency},
		}, dec.Keep)
		assert.Empty(t, dec.Remove)
	})

	t.Run("外部删除祖先造成断链时不误判为元数据损坏，仍保留可见祖先", func(t *testing.T) {
		missingFull := makeSnapID(1)
		inc2 := makeSnapID(2)
		inc3 := makeSnapID(3)
		snaps := []SnapshotInput{
			physSnap(inc2, base.AddDate(0, 0, -10), 2, chain.Node{Engine: "pg-physical",
				Kind: chain.KindInc, ChainID: "c1", Seq: 2, ParentID: missingFull, Identity: "123/18",
			}),
			physSnap(inc3, base, 3, chain.Node{Engine: "pg-physical",
				Kind: chain.KindInc, ChainID: "c1", Seq: 3, ParentID: inc2, Identity: "123/18",
			}),
		}

		dec, err := Evaluate(Policy{Preset: Preset7Days}, snaps, time.UTC)
		require.NoError(t, err)
		assert.Equal(t, map[string][]string{
			inc3: {ReasonLast},
			inc2: {ReasonDependency},
		}, dec.Keep)
		assert.Empty(t, dec.Remove)
		assert.Empty(t, dec.Undecidable)
		assert.Empty(t, dec.Warnings)
	})
}

func TestEvaluateUndecidableMetadataProtection(t *testing.T) {
	base := time.Date(2026, 12, 20, 3, 0, 0, 0, time.UTC)

	t.Run("父指针不可解析时保护自身与同链更早物理快照，但允许删除同链更晚未保留快照、其他正常链及旧逻辑快照", func(t *testing.T) {
		c1Full := makeSnapID(1)
		c1Bad := makeSnapID(2)
		c1Later := makeSnapID(3)
		c2Old := makeSnapID(4)
		c3New := makeSnapID(5)
		oldLogical := makeSnapID(6)

		snaps := []SnapshotInput{
			physSnap(c1Full, base.AddDate(0, 0, -25), 1, chain.Node{Engine: "pg-physical",
				Kind: chain.KindFull, ChainID: "c1", Seq: 1, Identity: "123/18",
			}),
			{
				ID:    c1Bad,
				Time:  base.AddDate(0, 0, -20),
				Paths: []string{"/postgres/physical.tar"},
				// 合法链标识 c1，但缺少父快照指针
				Tags:  []string{"job:1", "run:2", "mode:pg-physical", "kind:inc", "chain:c1", "seq:2", "identity:123/18"},
				RunID: 2,
			},
			physSnap(c1Later, base.AddDate(0, 0, -15), 3, chain.Node{Engine: "pg-physical",
				Kind: chain.KindInc, ChainID: "c1", Seq: 3, ParentID: c1Bad, Identity: "123/18",
			}),
			physSnap(c2Old, base.AddDate(0, 0, -22), 4, chain.Node{Engine: "pg-physical",
				Kind: chain.KindFull, ChainID: "c2", Seq: 1, Identity: "123/18",
			}),
			physSnap(c3New, base, 5, chain.Node{Engine: "pg-physical",
				Kind: chain.KindFull, ChainID: "c3", Seq: 1, Identity: "123/18",
			}),
			logicalSnap(oldLogical, base.AddDate(0, 0, -30), 6, "/postgres/app.dump"),
		}

		dec, err := Evaluate(Policy{Preset: Preset7Days}, snaps, time.UTC)
		require.NoError(t, err)
		assert.Equal(t, map[string][]string{c3New: {ReasonLast}}, dec.Keep)
		// c1Bad 自身及同链更早的 c1Full 受保守保护；c1Later、c2Old、oldLogical 可正常删除
		assert.ElementsMatch(t, []string{c1Later, c2Old, oldLogical}, dec.Remove)
		assert.ElementsMatch(t, []string{c1Full, c1Bad}, dec.Undecidable)
		assert.NotEmpty(t, dec.Warnings)
	})

	t.Run("链标识不可解析时保护全部物理快照，但仍可删除过期逻辑快照", func(t *testing.T) {
		c1Old := makeSnapID(1)
		badNoChain := makeSnapID(2)
		c2New := makeSnapID(3)
		oldLogical := makeSnapID(4)

		snaps := []SnapshotInput{
			physSnap(c1Old, base.AddDate(0, 0, -25), 1, chain.Node{Engine: "pg-physical",
				Kind: chain.KindFull, ChainID: "c1", Seq: 1, Identity: "123/18",
			}),
			{
				ID:    badNoChain,
				Time:  base.AddDate(0, 0, -15),
				Paths: []string{"/postgres/physical.tar"},
				// 有 mode 与其他链字段，但链标识无法解析
				Tags:  []string{"job:1", "run:2", "mode:pg-physical", "kind:full", "chain:", "seq:1", "identity:123/18"},
				RunID: 2,
			},
			physSnap(c2New, base, 3, chain.Node{Engine: "pg-physical",
				Kind: chain.KindFull, ChainID: "c2", Seq: 1, Identity: "123/18",
			}),
			logicalSnap(oldLogical, base.AddDate(0, 0, -30), 4, "/postgres/app.dump"),
		}

		dec, err := Evaluate(Policy{Preset: Preset7Days}, snaps, time.UTC)
		require.NoError(t, err)
		assert.Equal(t, map[string][]string{c2New: {ReasonLast}}, dec.Keep)
		assert.Equal(t, []string{oldLogical}, dec.Remove)
		assert.ElementsMatch(t, []string{c1Old, badNoChain}, dec.Undecidable)
		assert.NotEmpty(t, dec.Warnings)
	})

	t.Run("损坏元数据快照本身在保留期内时也记入 Undecidable 和 Warnings", func(t *testing.T) {
		badNew := makeSnapID(1)
		snaps := []SnapshotInput{
			{
				ID:    badNew,
				Time:  base,
				Paths: []string{"/postgres/physical.tar"},
				// 链标识含非法字符
				Tags:  []string{"job:1", "run:1", "mode:pg-physical", "kind:full", "chain:../bad", "seq:1", "identity:123/18"},
				RunID: 1,
			},
		}

		dec, err := Evaluate(Policy{Preset: Preset7Days}, snaps, time.UTC)
		require.NoError(t, err)
		assert.Equal(t, map[string][]string{badNew: {ReasonLast}}, dec.Keep)
		assert.Empty(t, dec.Remove)
		assert.Equal(t, []string{badNew}, dec.Undecidable)
		assert.NotEmpty(t, dec.Warnings)
	})

	t.Run("物理父指针形成环或跨链不一致时不会死循环且保守保护", func(t *testing.T) {
		idA := makeSnapID(1)
		idB := makeSnapID(2)
		snaps := []SnapshotInput{
			physSnap(idA, base.AddDate(0, 0, -10), 1, chain.Node{Engine: "pg-physical",
				Kind: chain.KindInc, ChainID: "c1", Seq: 2, ParentID: idB, Identity: "123/18",
			}),
			physSnap(idB, base, 2, chain.Node{Engine: "pg-physical",
				Kind: chain.KindInc, ChainID: "c1", Seq: 3, ParentID: idA, Identity: "123/18",
			}),
		}

		dec, err := Evaluate(Policy{Preset: Preset7Days}, snaps, time.UTC)
		require.NoError(t, err)
		assert.Empty(t, dec.Remove)
		assert.NotEmpty(t, dec.Undecidable)
		assert.NotEmpty(t, dec.Warnings)
	})

	t.Run("父指针指向非物理快照或跨链元数据不一致时保守保护并告警", func(t *testing.T) {
		logID := makeSnapID(1)
		c1Full := makeSnapID(2)
		c2IncWrongChain := makeSnapID(3)
		c1IncPointsLogical := makeSnapID(4)

		snaps := []SnapshotInput{
			logicalSnap(logID, base.AddDate(0, 0, -20), 1, "/postgres/app.dump"),
			physSnap(c1Full, base.AddDate(0, 0, -20), 2, chain.Node{Engine: "pg-physical",
				Kind: chain.KindFull, ChainID: "c1", Seq: 1, Identity: "123/18",
			}),
			physSnap(c2IncWrongChain, base.AddDate(0, 0, -1), 3, chain.Node{Engine: "pg-physical",
				Kind: chain.KindInc, ChainID: "c2", Seq: 2, ParentID: c1Full, Identity: "123/18",
			}),
			physSnap(c1IncPointsLogical, base, 4, chain.Node{Engine: "pg-physical",
				Kind: chain.KindInc, ChainID: "c1", Seq: 2, ParentID: logID, Identity: "123/18",
			}),
		}

		dec, err := Evaluate(Policy{Preset: Preset7Days}, snaps, time.UTC)
		require.NoError(t, err)
		assert.Empty(t, dec.Remove)
		assert.ElementsMatch(t, []string{logID, c1Full, c2IncWrongChain, c1IncPointsLogical}, dec.Undecidable)
		assert.Len(t, dec.Warnings, 2)
	})

	t.Run("多增量共享祖先不重复追加 dependency 且不修改调用方切片", func(t *testing.T) {
		fullID := makeSnapID(1)
		inc2ID := makeSnapID(2)
		inc3ID := makeSnapID(3)
		inc4ID := makeSnapID(4)
		snaps := []SnapshotInput{
			physSnap(fullID, base.AddDate(0, 0, -20), 1, chain.Node{Engine: "pg-physical",
				Kind: chain.KindFull, ChainID: "c1", Seq: 1, Identity: "123/18",
			}),
			physSnap(inc4ID, base, 4, chain.Node{Engine: "pg-physical",
				Kind: chain.KindInc, ChainID: "c1", Seq: 4, ParentID: inc3ID, Identity: "123/18",
			}),
			physSnap(inc2ID, base.AddDate(0, 0, -10), 2, chain.Node{Engine: "pg-physical",
				Kind: chain.KindInc, ChainID: "c1", Seq: 2, ParentID: fullID, Identity: "123/18",
			}),
			physSnap(inc3ID, base.AddDate(0, 0, -2), 3, chain.Node{Engine: "pg-physical",
				Kind: chain.KindInc, ChainID: "c1", Seq: 3, ParentID: inc2ID, Identity: "123/18",
			}),
		}
		origOrder := []string{snaps[0].ID, snaps[1].ID, snaps[2].ID, snaps[3].ID}

		dec, err := Evaluate(Policy{Preset: Preset7Days}, snaps, time.UTC)
		require.NoError(t, err)
		assert.Equal(t, map[string][]string{
			inc4ID: {ReasonLast},
			inc3ID: {ReasonLast},
			inc2ID: {ReasonDependency},
			fullID: {ReasonDependency},
		}, dec.Keep)
		assert.Empty(t, dec.Remove)
		// 调用方切片顺序未被修改
		assert.Equal(t, origOrder, []string{snaps[0].ID, snaps[1].ID, snaps[2].ID, snaps[3].ID})
	})

	t.Run("纯逻辑多路径顺序无关，归入同一路径分组", func(t *testing.T) {
		s1 := SnapshotInput{ID: makeSnapID(1), Time: base.AddDate(0, 0, -2), Paths: []string{"/b", "/a"}}
		s2 := SnapshotInput{ID: makeSnapID(2), Time: base, Paths: []string{"/a", "/b"}}
		dec, err := Evaluate(Policy{Preset: PresetCustom, Days: 1}, []SnapshotInput{s1, s2}, time.UTC)
		require.NoError(t, err)
		assert.Equal(t, map[string][]string{s2.ID: {ReasonDaily}}, dec.Keep)
		assert.Equal(t, []string{s1.ID}, dec.Remove)
	})
}
