// Package chain 定义增量备份链的通用模型：任何增量引擎（PostgreSQL 物理增量、将来的 MySQL 等）
// 都把链元数据以固定格式写在 restic 快照标签里，使保留规则、快照页与独立恢复不必解开引擎私有的状态
// 就能判断全量/增量、所属链与祖先顺序。本包只认识「链节点」，不认识任何具体数据库。
package chain

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	// KindFull 全量备份（链的起点，Seq=1，无父快照）
	KindFull = "full"
	// KindInc 增量备份（Seq>=2，必须指向同一链中的父快照）
	KindInc = "inc"

	// tagModePrefix 模式标签前缀，完整形如 mode:pg-physical
	tagModePrefix = "mode:"
	// tagPrefixKind 备份类型标签前缀
	tagPrefixKind = "kind:"
	// tagPrefixChain 链标识标签前缀
	tagPrefixChain = "chain:"
	// tagPrefixSeq 链内序号标签前缀
	tagPrefixSeq = "seq:"
	// tagPrefixParent 父快照标签前缀
	tagPrefixParent = "parent:"
	// tagPrefixIdentity 集群身份标签前缀
	tagPrefixIdentity = "identity:"
)

var (
	chainIDPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	snapshotIDPattern = regexp.MustCompile(`^[0-9a-f]{8,64}$`)
	enginePattern     = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	identityPattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:/-]{0,127}$`)
)

// ModeTag 返回引擎的模式标签，例如 mode:pg-physical
func ModeTag(engine string) string { return tagModePrefix + engine }

// Node 描述单个增量快照自携带的链元数据，与引擎无关。
type Node struct {
	// Engine 增量引擎名，例如 pg-physical；由 mode: 标签决定
	Engine string
	// Kind 备份类型：KindFull 或 KindInc
	Kind string
	// ChainID 所属备份链标识
	ChainID string
	// Seq 链内序号：全量为 1，增量为 2, 3, ...
	Seq int
	// ParentID 父快照完整 ID；全量为空，增量必填
	ParentID string
	// Identity 由引擎定义的「同一集群」身份（例如 PostgreSQL 的 system_identifier/主版本），
	// 通用层只做相等比较，不解释含义
	Identity string
	// Valid ParseTags 解析并校验全部字段通过时为 true
	Valid bool
	// Err ParseTags 解析或校验失败时的错误原因
	Err error
}

// Validate 校验链节点各字段的合法性与自洽性。
func (n Node) Validate() error {
	var errs []error
	switch n.Kind {
	case KindFull:
		if n.Seq != 1 {
			errs = append(errs, fmt.Errorf("全量快照序号必须为 1，实际为 %d", n.Seq))
		}
		if n.ParentID != "" {
			errs = append(errs, fmt.Errorf("全量快照不应包含父快照 ID：%q", n.ParentID))
		}
	case KindInc:
		if n.Seq < 2 {
			errs = append(errs, fmt.Errorf("增量快照序号必须 >= 2，实际为 %d", n.Seq))
		}
		if !snapshotIDPattern.MatchString(n.ParentID) {
			errs = append(errs, fmt.Errorf("增量快照父快照 ID 无效：%q", n.ParentID))
		}
	default:
		errs = append(errs, fmt.Errorf("无效的增量备份类型：%q", n.Kind))
	}
	if !enginePattern.MatchString(n.Engine) {
		errs = append(errs, fmt.Errorf("无效的增量引擎名：%q", n.Engine))
	}
	if !chainIDPattern.MatchString(n.ChainID) {
		errs = append(errs, fmt.Errorf("无效的链标识：%q", n.ChainID))
	}
	if !identityPattern.MatchString(n.Identity) {
		errs = append(errs, fmt.Errorf("无效的集群身份：%q", n.Identity))
	}
	return errors.Join(errs...)
}

// FormatTags 把链节点编码为固定的 restic 标签列表（按确定顺序输出）。
func FormatTags(n Node) []string {
	tags := make([]string, 0, 6)
	tags = append(tags, ModeTag(n.Engine))
	if n.Kind != "" {
		tags = append(tags, tagPrefixKind+n.Kind)
	}
	if n.ChainID != "" {
		tags = append(tags, tagPrefixChain+n.ChainID)
	}
	if n.Seq > 0 {
		tags = append(tags, tagPrefixSeq+strconv.Itoa(n.Seq))
	}
	if n.ParentID != "" {
		tags = append(tags, tagPrefixParent+n.ParentID)
	}
	if n.Identity != "" {
		tags = append(tags, tagPrefixIdentity+n.Identity)
	}
	return tags
}

// ParseTags 从快照标签中解析增量链节点。
// 返回值区分三种情况：
//   - 非增量快照：(Node{}, false, nil)
//   - 合法增量快照：(node{Valid: true}, true, nil)
//   - 损坏的链元数据：(node{Valid: false, Err: err, ...已解析出的合法部分字段}, true, err)
func ParseTags(tags []string) (Node, bool, error) {
	var (
		node    Node
		isChain bool
		seen    = map[string]int{}
		errs    []error
		setOnce = func(key string, assign func(), reset func(), dupErr string) {
			seen[key]++
			if seen[key] > 1 {
				reset()
				errs = append(errs, errors.New(dupErr))
			} else {
				assign()
			}
		}
	)

	for _, t := range tags {
		switch {
		case strings.HasPrefix(t, tagModePrefix):
			// 带 mode: 标签就是增量快照；缺链字段按元数据损坏处理（标不可恢复、保留演算保守保护），不能当成逻辑快照
			isChain = true
			v := strings.TrimPrefix(t, tagModePrefix)
			setOnce(tagModePrefix, func() { node.Engine = v }, func() { node.Engine = "" }, "重复的 mode 标签")
		case strings.HasPrefix(t, tagPrefixKind):
			isChain = true
			v := strings.TrimPrefix(t, tagPrefixKind)
			setOnce(tagPrefixKind, func() {
				if v == KindFull || v == KindInc {
					node.Kind = v
				} else {
					errs = append(errs, fmt.Errorf("无效的增量备份类型：%q", v))
				}
			}, func() { node.Kind = "" }, "重复的 kind 标签")
		case strings.HasPrefix(t, tagPrefixChain):
			isChain = true
			v := strings.TrimPrefix(t, tagPrefixChain)
			setOnce(tagPrefixChain, func() {
				if chainIDPattern.MatchString(v) {
					node.ChainID = v
				} else {
					errs = append(errs, fmt.Errorf("无效的链标识：%q", v))
				}
			}, func() { node.ChainID = "" }, "重复的 chain 标签")
		case strings.HasPrefix(t, tagPrefixSeq):
			isChain = true
			v := strings.TrimPrefix(t, tagPrefixSeq)
			setOnce(tagPrefixSeq, func() {
				if n, err := strconv.Atoi(v); err == nil && n > 0 {
					node.Seq = n
				} else {
					errs = append(errs, fmt.Errorf("无效的链内序号：%q", v))
				}
			}, func() { node.Seq = 0 }, "重复的 seq 标签")
		case strings.HasPrefix(t, tagPrefixParent):
			isChain = true
			v := strings.TrimPrefix(t, tagPrefixParent)
			setOnce(tagPrefixParent, func() { node.ParentID = v }, func() { node.ParentID = "" }, "重复的 parent 标签")
		case strings.HasPrefix(t, tagPrefixIdentity):
			isChain = true
			v := strings.TrimPrefix(t, tagPrefixIdentity)
			setOnce(tagPrefixIdentity, func() { node.Identity = v }, func() { node.Identity = "" }, "重复的 identity 标签")
		}
	}

	if !isChain {
		return Node{}, false, nil
	}
	if node.Engine == "" {
		errs = append(errs, errors.New("缺少增量备份方式标签 mode:<engine>"))
	}
	if vErr := node.Validate(); vErr != nil {
		errs = append(errs, vErr)
	}
	if len(errs) > 0 {
		err := errors.Join(errs...)
		node.Valid = false
		node.Err = err
		return node, true, err
	}
	node.Valid = true
	return node, true, nil
}

// Result 单个增量快照的祖先链追溯与校验结果。
type Result struct {
	// Order 从起点全量到目标快照的有序快照 ID；链不完整时包含从断点后到目标快照的有序片段
	Order []string
	// Complete 祖先链是否完整且连续自洽（起点为全量 seq=1，逐级递增至目标节点）
	Complete bool
	// MissingID 断链时缺失的快照 ID（若可定位）
	MissingID string
	// Err 链不完整或元数据异常的具体原因
	Err error
}

// Resolve 从 targetID 沿父指针向上追溯并校验增量备份链。
func Resolve(targetID string, nodes map[string]Node) Result {
	var rev []string
	visited := make(map[string]bool)
	curID := targetID
	var child *Node

	for {
		if visited[curID] {
			slices.Reverse(rev)
			return Result{Order: rev, Err: fmt.Errorf("增量备份链存在循环引用：%s", curID)}
		}
		node, ok := nodes[curID]
		if !ok {
			slices.Reverse(rev)
			return Result{Order: rev, MissingID: curID, Err: fmt.Errorf("缺少增量备份链节点：%s", curID)}
		}
		visited[curID] = true
		rev = append(rev, curID)

		if node.Err != nil {
			slices.Reverse(rev)
			return Result{Order: rev, Err: fmt.Errorf("节点 %s 元数据损坏：%w", curID, node.Err)}
		}
		if err := node.Validate(); err != nil {
			slices.Reverse(rev)
			return Result{Order: rev, Err: fmt.Errorf("节点 %s 元数据无效：%w", curID, err)}
		}
		if child != nil {
			if node.ChainID != child.ChainID || node.Identity != child.Identity || node.Engine != child.Engine {
				slices.Reverse(rev)
				return Result{Order: rev, Err: fmt.Errorf("节点 %s 与子节点链元数据不一致", curID)}
			}
			if node.Seq != child.Seq-1 {
				slices.Reverse(rev)
				return Result{Order: rev, Err: fmt.Errorf("节点 %s 序号为 %d，预期为 %d", curID, node.Seq, child.Seq-1)}
			}
		}
		if node.Kind == KindFull {
			slices.Reverse(rev)
			return Result{Order: rev, Complete: true}
		}
		nodeCopy := node
		child = &nodeCopy
		curID = node.ParentID
	}
}
