// Package pgphysical 提供 PostgreSQL 物理增量备份的标签编解码、链校验、backup_manifest 解析，
// 以及经 restic --stdin-from-command 调用的流式 tar 转发与清单截获子命令。
package pgphysical

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	// SnapshotPath 所有 PostgreSQL 物理快照在 restic 中使用的固定路径（不含前导斜杠，供 --stdin-filename 使用）
	SnapshotPath = "postgres/physical.tar"

	// KindFull 全量物理备份（链的起点，Seq=1，无父快照）
	KindFull = "full"
	// KindInc 增量物理备份（Seq>=2，必须指向同一链中的父快照）
	KindInc = "inc"

	// TagMode 标识快照为 PostgreSQL 物理备份的模式标签
	TagMode = "mode:pg-physical"

	// MinPGMajor 物理增量备份要求的最低 PostgreSQL 主版本
	MinPGMajor = 17

	tagPrefixKind   = "pg-kind:"
	tagPrefixChain  = "pg-chain:"
	tagPrefixSeq    = "pg-seq:"
	tagPrefixParent = "pg-parent:"
	tagPrefixSysID  = "pg-sysid:"
	tagPrefixMajor  = "pg-major:"
)

var (
	chainIDPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	snapshotIDPattern = regexp.MustCompile(`^[0-9a-f]{8,64}$`)
	systemIDPattern   = regexp.MustCompile(`^[0-9]{1,32}$`)
)

// Meta 描述单个 PostgreSQL 物理快照自携带的链元数据。
type Meta struct {
	// Kind 备份类型：KindFull（"full"）或 KindInc（"inc"）
	Kind string
	// ChainID 所属备份链标识
	ChainID string
	// Seq 链内序号：全量为 1，增量为 2, 3, ...
	Seq int
	// ParentID 父快照完整 ID；全量为空，增量必填
	ParentID string
	// SystemID PostgreSQL 集群系统标识（system_identifier）
	SystemID string
	// PGMajor PostgreSQL 主版本号（>= 17）
	PGMajor int
	// Valid ParseTags 解析并校验全部字段通过时为 true
	Valid bool
	// Err ParseTags 解析或校验失败时的错误原因
	Err error
}

// Validate 校验物理快照元数据各字段的合法性与自洽性。
func (m Meta) Validate() error {
	var errs []error
	switch m.Kind {
	case KindFull:
		if m.Seq != 1 {
			errs = append(errs, fmt.Errorf("全量物理快照序号必须为 1，实际为 %d", m.Seq))
		}
		if m.ParentID != "" {
			errs = append(errs, fmt.Errorf("全量物理快照不应包含父快照 ID：%q", m.ParentID))
		}
	case KindInc:
		if m.Seq < 2 {
			errs = append(errs, fmt.Errorf("增量物理快照序号必须 >= 2，实际为 %d", m.Seq))
		}
		if !snapshotIDPattern.MatchString(m.ParentID) {
			errs = append(errs, fmt.Errorf("增量物理快照父快照 ID 无效：%q", m.ParentID))
		}
	default:
		errs = append(errs, fmt.Errorf("无效的物理备份类型：%q", m.Kind))
	}
	if !chainIDPattern.MatchString(m.ChainID) {
		errs = append(errs, fmt.Errorf("无效的链标识：%q", m.ChainID))
	}
	if !systemIDPattern.MatchString(m.SystemID) {
		errs = append(errs, fmt.Errorf("无效的集群系统标识：%q", m.SystemID))
	}
	if m.PGMajor < MinPGMajor {
		errs = append(errs, fmt.Errorf("PostgreSQL 主版本必须 >= %d，实际为 %d", MinPGMajor, m.PGMajor))
	}
	return errors.Join(errs...)
}

// FormatTags 把物理快照元数据编码为固定的 restic 标签列表（按确定顺序输出）。
func FormatTags(m Meta) []string {
	tags := make([]string, 0, 7)
	tags = append(tags, TagMode)
	if m.Kind != "" {
		tags = append(tags, tagPrefixKind+m.Kind)
	}
	if m.ChainID != "" {
		tags = append(tags, tagPrefixChain+m.ChainID)
	}
	if m.Seq > 0 {
		tags = append(tags, tagPrefixSeq+strconv.Itoa(m.Seq))
	}
	if m.ParentID != "" {
		tags = append(tags, tagPrefixParent+m.ParentID)
	}
	if m.SystemID != "" {
		tags = append(tags, tagPrefixSysID+m.SystemID)
	}
	if m.PGMajor > 0 {
		tags = append(tags, tagPrefixMajor+strconv.Itoa(m.PGMajor))
	}
	return tags
}

// ParseTags 从快照标签中解析 PostgreSQL 物理备份元数据。
// 返回值区分三种情况：
//   - 非物理快照：(Meta{}, false, nil)
//   - 合法物理快照：(meta{Valid: true}, true, nil)
//   - 损坏的物理元数据：(meta{Valid: false, Err: err, ...已解析出的合法部分字段}, true, err)
func ParseTags(tags []string) (Meta, bool, error) {
	var (
		meta       Meta
		isPhysical bool
		hasMode    bool
		seen       = map[string]int{}
		errs       []error
	)

	for _, t := range tags {
		switch {
		case t == TagMode:
			isPhysical = true
			hasMode = true
		case strings.HasPrefix(t, tagPrefixKind):
			isPhysical = true
			v := strings.TrimPrefix(t, tagPrefixKind)
			seen[tagPrefixKind]++
			if seen[tagPrefixKind] > 1 {
				meta.Kind = ""
				errs = append(errs, errors.New("重复的 pg-kind 标签"))
			} else if v == KindFull || v == KindInc {
				meta.Kind = v
			} else {
				errs = append(errs, fmt.Errorf("无效的物理备份类型：%q", v))
			}
		case strings.HasPrefix(t, tagPrefixChain):
			isPhysical = true
			v := strings.TrimPrefix(t, tagPrefixChain)
			seen[tagPrefixChain]++
			if seen[tagPrefixChain] > 1 {
				meta.ChainID = ""
				errs = append(errs, errors.New("重复的 pg-chain 标签"))
			} else if chainIDPattern.MatchString(v) {
				meta.ChainID = v
			} else {
				errs = append(errs, fmt.Errorf("无效的链标识：%q", v))
			}
		case strings.HasPrefix(t, tagPrefixSeq):
			isPhysical = true
			v := strings.TrimPrefix(t, tagPrefixSeq)
			seen[tagPrefixSeq]++
			if seen[tagPrefixSeq] > 1 {
				meta.Seq = 0
				errs = append(errs, errors.New("重复的 pg-seq 标签"))
			} else if n, err := strconv.Atoi(v); err != nil || n <= 0 {
				errs = append(errs, fmt.Errorf("无效的链内序号：%q", v))
			} else {
				meta.Seq = n
			}
		case strings.HasPrefix(t, tagPrefixParent):
			isPhysical = true
			v := strings.TrimPrefix(t, tagPrefixParent)
			seen[tagPrefixParent]++
			if seen[tagPrefixParent] > 1 {
				meta.ParentID = ""
				errs = append(errs, errors.New("重复的 pg-parent 标签"))
			} else if snapshotIDPattern.MatchString(v) {
				meta.ParentID = v
			} else {
				errs = append(errs, fmt.Errorf("无效的父快照 ID：%q", v))
			}
		case strings.HasPrefix(t, tagPrefixSysID):
			isPhysical = true
			v := strings.TrimPrefix(t, tagPrefixSysID)
			seen[tagPrefixSysID]++
			if seen[tagPrefixSysID] > 1 {
				meta.SystemID = ""
				errs = append(errs, errors.New("重复的 pg-sysid 标签"))
			} else if systemIDPattern.MatchString(v) {
				meta.SystemID = v
			} else {
				errs = append(errs, fmt.Errorf("无效的集群系统标识：%q", v))
			}
		case strings.HasPrefix(t, tagPrefixMajor):
			isPhysical = true
			v := strings.TrimPrefix(t, tagPrefixMajor)
			seen[tagPrefixMajor]++
			if seen[tagPrefixMajor] > 1 {
				meta.PGMajor = 0
				errs = append(errs, errors.New("重复的 pg-major 标签"))
			} else if n, err := strconv.Atoi(v); err != nil || n <= 0 {
				errs = append(errs, fmt.Errorf("无效的 PG 主版本：%q", v))
			} else {
				meta.PGMajor = n
			}
		}
	}

	if !isPhysical {
		return Meta{}, false, nil
	}
	if !hasMode {
		errs = append(errs, fmt.Errorf("缺少物理备份方式标签 %s", TagMode))
	}
	if vErr := meta.Validate(); vErr != nil {
		errs = append(errs, vErr)
	}
	if len(errs) > 0 {
		err := errors.Join(errs...)
		meta.Valid = false
		meta.Err = err
		return meta, true, err
	}
	meta.Valid = true
	return meta, true, nil
}

// ChainResult 单个物理快照的祖先链追溯与校验结果。
type ChainResult struct {
	// Order 从起点全量到目标快照的有序快照 ID；链不完整时包含从断点后到目标快照的有序片段
	Order []string
	// Complete 祖先链是否完整且连续自洽（起点为全量 seq=1，逐级递增至目标节点）
	Complete bool
	// MissingID 断链时缺失的快照 ID（若可定位）
	MissingID string
	// Err 链不完整或元数据异常的具体原因
	Err error
}

// ResolveChain 从 targetID 沿父指针向上追溯并校验物理备份链。
func ResolveChain(targetID string, nodes map[string]Meta) ChainResult {
	var rev []string
	visited := make(map[string]bool)
	curID := targetID
	var child *Meta

	for {
		if visited[curID] {
			slices.Reverse(rev)
			return ChainResult{
				Order: rev,
				Err:   fmt.Errorf("物理备份链存在循环引用：%s", curID),
			}
		}
		node, ok := nodes[curID]
		if !ok {
			slices.Reverse(rev)
			return ChainResult{
				Order:     rev,
				MissingID: curID,
				Err:       fmt.Errorf("缺少物理备份链节点：%s", curID),
			}
		}
		visited[curID] = true
		rev = append(rev, curID)

		if node.Err != nil {
			slices.Reverse(rev)
			return ChainResult{
				Order: rev,
				Err:   fmt.Errorf("节点 %s 元数据损坏：%w", curID, node.Err),
			}
		}
		if err := node.Validate(); err != nil {
			slices.Reverse(rev)
			return ChainResult{
				Order: rev,
				Err:   fmt.Errorf("节点 %s 元数据无效：%w", curID, err),
			}
		}
		if child != nil {
			if node.ChainID != child.ChainID || node.SystemID != child.SystemID || node.PGMajor != child.PGMajor {
				slices.Reverse(rev)
				return ChainResult{
					Order: rev,
					Err:   fmt.Errorf("节点 %s 与子节点链元数据不一致", curID),
				}
			}
			if node.Seq != child.Seq-1 {
				slices.Reverse(rev)
				return ChainResult{
					Order: rev,
					Err:   fmt.Errorf("节点 %s 序号为 %d，预期为 %d", curID, node.Seq, child.Seq-1),
				}
			}
		}
		if node.Kind == KindFull {
			slices.Reverse(rev)
			return ChainResult{
				Order:    rev,
				Complete: true,
			}
		}
		nodeCopy := node
		child = &nodeCopy
		curID = node.ParentID
	}
}
