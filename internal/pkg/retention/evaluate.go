package retention

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/opskat/opsnap/internal/pkg/pgphysical"
)

// 保留原因常量；顺序与快照页展示一致。
const (
	// ReasonLast 按时间窗口（7d/30d）或最近策略保留
	ReasonLast = "last"
	// ReasonDaily 按天保留
	ReasonDaily = "daily"
	// ReasonWeekly 按 ISO 周保留
	ReasonWeekly = "weekly"
	// ReasonMonthly 按月保留
	ReasonMonthly = "monthly"
	// ReasonDependency 仅因被后续保留的物理增量快照依赖而保留
	ReasonDependency = "dependency"
)

// SnapshotInput 参与保留演算的单个快照输入。
type SnapshotInput struct {
	ID    string
	Time  time.Time
	Paths []string
	Tags  []string
	RunID int64
}

// Decision 保留规则演算结果。
type Decision struct {
	// Keep 被保留的快照集合：快照完整 ID -> 固定顺序的保留原因列表
	Keep map[string][]string
	// Remove 确认可以删除的快照完整 ID 列表
	Remove []string
	// Undecidable 因物理链元数据不可判定而被保守保护或元数据异常的快照 ID 列表
	Undecidable []string
	// Warnings 演算过程中产生的告警原因（元数据损坏或链关系不一致等）
	Warnings []string
}

type parsedSnap struct {
	input  SnapshotInput
	runID  int64
	isPhys bool
	meta   pgphysical.Meta
}

type evalSlot struct {
	key   string
	at    time.Time
	seq   int
	snaps []*parsedSnap
}

type dayKey struct {
	year  int
	month time.Month
	day   int
}

type weekKey struct {
	year int
	week int
}

type monthKey struct {
	year  int
	month time.Month
}

// Evaluate 按任务保留规则对快照集合进行链感知客户端演算。
//
// 演算规则：
//   - 锚点统一取 snaps 中全部快照的最大 Time（而非墙上时间），任务暂停不会删空历史；
//   - 日 / ISO 周 / 月切分与 7d/30d 窗口均按 loc 计算，loc 为 nil 时按 UTC；
//   - 纯逻辑 / 非 PostgreSQL 任务在 long/custom 下按规范路径分组计数，保持与既有 restic forget 行为一致；
//   - 包含物理快照的任务在 long/custom 下将同 RunID 的逻辑多库快照视为同一运行槽位，与物理快照共享保留名额；
//   - 对被保留的物理快照做祖先闭包，仅因依赖而保留的祖先标记 ReasonDependency；
//   - 物理链元数据不可判定时保守保护并写入 Undecidable 与 Warnings，绝不将受保护快照放入 Remove。
func Evaluate(policy Policy, snaps []SnapshotInput, loc *time.Location) (Decision, error) {
	r, err := policy.normalize()
	if err != nil {
		return Decision{}, err
	}
	if loc == nil {
		loc = time.UTC
	}
	dec := Decision{Keep: make(map[string][]string)}
	if len(snaps) == 0 {
		return dec, nil
	}

	items, byID, hasPhysical, err := parseSnapshots(snaps)
	if err != nil {
		return Decision{}, err
	}

	selectByPolicy(r, items, hasPhysical, loc, dec.Keep)
	applyPhysicalProtection(items, byID, &dec)
	return dec, nil
}

func parseSnapshots(snaps []SnapshotInput) ([]*parsedSnap, map[string]*parsedSnap, bool, error) {
	items := make([]*parsedSnap, 0, len(snaps))
	byID := make(map[string]*parsedSnap, len(snaps))
	hasPhysical := false

	for _, s := range snaps {
		if s.ID == "" {
			return nil, nil, false, errors.New("快照 ID 不能为空")
		}
		if _, dup := byID[s.ID]; dup {
			return nil, nil, false, fmt.Errorf("重复的快照 ID：%s", s.ID)
		}
		meta, isPhys, _ := pgphysical.ParseTags(s.Tags)
		if isPhys {
			hasPhysical = true
		}
		ps := &parsedSnap{
			input:  s,
			runID:  effectiveRunID(s),
			isPhys: isPhys,
			meta:   meta,
		}
		items = append(items, ps)
		byID[s.ID] = ps
	}

	// 按时间倒序排列；同一时刻下链序号大的在前，其余按 ID 倒序以保证确定性
	slices.SortFunc(items, compareParsedSnapDesc)
	return items, byID, hasPhysical, nil
}

func compareParsedSnapDesc(a, b *parsedSnap) int {
	if c := b.input.Time.Compare(a.input.Time); c != 0 {
		return c
	}
	if c := cmp.Compare(b.meta.Seq, a.meta.Seq); c != 0 {
		return c
	}
	return cmp.Compare(b.input.ID, a.input.ID)
}

func effectiveRunID(s SnapshotInput) int64 {
	if s.RunID > 0 {
		return s.RunID
	}
	for _, t := range s.Tags {
		if v, ok := strings.CutPrefix(t, "run:"); ok {
			if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
				return n
			}
		}
	}
	return 0
}

func selectByPolicy(r rule, items []*parsedSnap, hasPhysical bool, loc *time.Location, keep map[string][]string) {
	if r.withinDays > 0 {
		// items 已按时间倒序，首项时间即任务全部有效快照的最新时间
		anchor := items[0].input.Time
		cutoff := anchor.In(loc).AddDate(0, 0, -r.withinDays)
		for _, item := range items {
			if item.input.Time.After(cutoff) || item.input.Time.Equal(anchor) {
				keep[item.input.ID] = []string{ReasonLast}
			}
		}
		return
	}

	if !hasPhysical {
		// 纯逻辑 / 非 PostgreSQL 任务：按规范化路径分组，各自执行日/周/月桶计数
		groups := make(map[string][]*parsedSnap)
		var groupKeys []string
		for _, item := range items {
			key := canonicalPathsKey(item.input.Paths)
			if _, ok := groups[key]; !ok {
				groupKeys = append(groupKeys, key)
			}
			groups[key] = append(groups[key], item)
		}
		for _, key := range groupKeys {
			g := groups[key]
			slots := make([]*evalSlot, 0, len(g))
			for _, item := range g {
				slots = append(slots, &evalSlot{
					key:   item.input.ID,
					at:    item.input.Time,
					snaps: []*parsedSnap{item},
				})
			}
			selectSlots(slots, r, loc, keep)
		}
		return
	}

	// 包含物理快照的混合或纯物理任务：物理快照各自占一个槽位，同 RunID 的逻辑多库快照共享一个运行槽位
	slots := make([]*evalSlot, 0, len(items))
	logicalRunSlots := make(map[int64]*evalSlot)
	for _, item := range items {
		if !item.isPhys && item.runID > 0 {
			if slot, ok := logicalRunSlots[item.runID]; ok {
				slot.snaps = append(slot.snaps, item)
				if item.input.Time.After(slot.at) {
					slot.at = item.input.Time
				}
				continue
			}
			slot := &evalSlot{
				key:   "run:" + strconv.FormatInt(item.runID, 10),
				at:    item.input.Time,
				snaps: []*parsedSnap{item},
			}
			logicalRunSlots[item.runID] = slot
			slots = append(slots, slot)
			continue
		}
		slots = append(slots, &evalSlot{
			key:   item.input.ID,
			at:    item.input.Time,
			seq:   item.meta.Seq,
			snaps: []*parsedSnap{item},
		})
	}
	slices.SortFunc(slots, func(a, b *evalSlot) int {
		if c := b.at.Compare(a.at); c != 0 {
			return c
		}
		if c := cmp.Compare(b.seq, a.seq); c != 0 {
			return c
		}
		return cmp.Compare(b.key, a.key)
	})
	selectSlots(slots, r, loc, keep)
}

func selectSlots(slots []*evalSlot, r rule, loc *time.Location, keep map[string][]string) {
	daysLeft, weeksLeft, monthsLeft := r.days, r.weeks, r.months
	seenDays := make(map[dayKey]bool)
	seenWeeks := make(map[weekKey]bool)
	seenMonths := make(map[monthKey]bool)

	for _, slot := range slots {
		if daysLeft == 0 && weeksLeft == 0 && monthsLeft == 0 {
			break
		}
		t := slot.at.In(loc)
		var reasons []string
		if daysLeft > 0 {
			dk := dayKey{year: t.Year(), month: t.Month(), day: t.Day()}
			if !seenDays[dk] {
				seenDays[dk] = true
				daysLeft--
				reasons = append(reasons, ReasonDaily)
			}
		}
		if weeksLeft > 0 {
			wy, ww := t.ISOWeek()
			wk := weekKey{year: wy, week: ww}
			if !seenWeeks[wk] {
				seenWeeks[wk] = true
				weeksLeft--
				reasons = append(reasons, ReasonWeekly)
			}
		}
		if monthsLeft > 0 {
			mk := monthKey{year: t.Year(), month: t.Month()}
			if !seenMonths[mk] {
				seenMonths[mk] = true
				monthsLeft--
				reasons = append(reasons, ReasonMonthly)
			}
		}
		if len(reasons) == 0 {
			continue
		}
		for _, sn := range slot.snaps {
			keep[sn.input.ID] = slices.Clone(reasons)
		}
	}
}

func canonicalPathsKey(paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	if len(paths) == 1 {
		return paths[0]
	}
	cp := slices.Clone(paths)
	slices.Sort(cp)
	return strings.Join(cp, "\x00")
}

func applyPhysicalProtection(items []*parsedSnap, byID map[string]*parsedSnap, dec *Decision) {
	protected := make(map[string]bool)
	undecidable := make(map[string]bool)
	protectAllPhysical := false

	protectEarlierInChain := func(chainID string, ref *parsedSnap) {
		for _, other := range items {
			if !other.isPhys || other.input.ID == ref.input.ID {
				continue
			}
			if other.meta.ChainID != chainID {
				continue
			}
			if isEarlierInChain(other, ref) {
				protected[other.input.ID] = true
			}
		}
	}

	// 1. 先检查所有元数据损坏的物理快照，按最保守策略保护
	for _, item := range items {
		if !item.isPhys || item.meta.Valid {
			continue
		}
		protected[item.input.ID] = true
		undecidable[item.input.ID] = true
		if item.meta.ChainID == "" {
			protectAllPhysical = true
			dec.Warnings = append(dec.Warnings, fmt.Sprintf("物理快照 %s 链标识无法判定（%v），已跳过全部物理快照删除", item.input.ID, item.meta.Err))
		} else {
			protectEarlierInChain(item.meta.ChainID, item)
			dec.Warnings = append(dec.Warnings, fmt.Sprintf("物理快照 %s（链 %s）元数据无法判定（%v），已保护同链更早物理快照", item.input.ID, item.meta.ChainID, item.meta.Err))
		}
	}

	// 2. 对被保留规则选中的有效物理快照递归计算祖先闭包
	walked := make(map[string]bool)
	for _, item := range items {
		if !item.isPhys || !item.meta.Valid || len(dec.Keep[item.input.ID]) == 0 {
			continue
		}
		if walked[item.input.ID] {
			continue
		}
		visited := map[string]bool{item.input.ID: true}
		cur := item
		for cur.meta.Kind == pgphysical.KindInc {
			parentID := cur.meta.ParentID
			if visited[parentID] {
				protected[cur.input.ID] = true
				undecidable[cur.input.ID] = true
				protectEarlierInChain(cur.meta.ChainID, cur)
				dec.Warnings = append(dec.Warnings, fmt.Sprintf("物理快照 %s（链 %s）父指针存在循环引用 %s，已保护同链更早物理快照", cur.input.ID, cur.meta.ChainID, parentID))
				break
			}
			parent, ok := byID[parentID]
			if !ok {
				// 祖先已被外部删除（断链），沿此指针停止追溯
				break
			}
			visited[parentID] = true
			if !parent.isPhys {
				protected[cur.input.ID] = true
				protected[parentID] = true
				undecidable[cur.input.ID] = true
				protectEarlierInChain(cur.meta.ChainID, cur)
				dec.Warnings = append(dec.Warnings, fmt.Sprintf("物理快照 %s（链 %s）父快照 %s 不是物理快照，已保护相关快照", cur.input.ID, cur.meta.ChainID, parentID))
				break
			}
			if !parent.meta.Valid {
				// 已在步骤 1 中登记告警并保护该损坏节点及其同链更早 / 全部物理快照
				break
			}
			if parent.meta.ChainID != cur.meta.ChainID ||
				parent.meta.SystemID != cur.meta.SystemID ||
				parent.meta.PGMajor != cur.meta.PGMajor ||
				parent.meta.Seq != cur.meta.Seq-1 {
				protected[cur.input.ID] = true
				protected[parentID] = true
				undecidable[cur.input.ID] = true
				protectEarlierInChain(cur.meta.ChainID, cur)
				dec.Warnings = append(dec.Warnings, fmt.Sprintf("物理快照 %s（链 %s）与父快照 %s 链元数据不一致，已保护相关快照", cur.input.ID, cur.meta.ChainID, parentID))
				break
			}
			if len(dec.Keep[parentID]) == 0 {
				dec.Keep[parentID] = []string{ReasonDependency}
			}
			if walked[parentID] {
				break
			}
			cur = parent
		}
		for id := range visited {
			walked[id] = true
		}
	}

	if protectAllPhysical {
		for _, item := range items {
			if item.isPhys {
				protected[item.input.ID] = true
			}
		}
	}

	// 3. 汇总确认可删除集合与不可判定集合
	for _, item := range items {
		id := item.input.ID
		if len(dec.Keep[id]) > 0 {
			continue
		}
		if protected[id] {
			undecidable[id] = true
			continue
		}
		dec.Remove = append(dec.Remove, id)
	}
	if len(undecidable) > 0 {
		dec.Undecidable = make([]string, 0, len(undecidable))
		for id := range undecidable {
			dec.Undecidable = append(dec.Undecidable, id)
		}
		slices.Sort(dec.Undecidable)
	}
	slices.Sort(dec.Remove)
}

func isEarlierInChain(other, ref *parsedSnap) bool {
	if other.input.Time.Before(ref.input.Time) {
		return true
	}
	if ref.meta.Seq > 0 && other.meta.Seq > 0 {
		if other.meta.Seq < ref.meta.Seq {
			return true
		}
		if other.meta.Seq > ref.meta.Seq {
			return false
		}
	}
	return other.input.Time.Equal(ref.input.Time)
}
