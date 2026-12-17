package pgphysical

import (
	"fmt"
	"strconv"

	"github.com/opskat/opsnap/internal/pkg/chain"
)

const (
	// Engine 增量引擎名，写入快照 mode: 标签与 chain.Node.Engine
	Engine = "pg-physical"
	// KindFull 全量物理备份（链的起点，Seq=1，无父快照）
	KindFull = chain.KindFull
	// KindInc 增量物理备份（Seq>=2，必须指向同一链中的父快照）
	KindInc = chain.KindInc
	// TagMode 标识快照为 PostgreSQL 物理备份的模式标签
	TagMode = "mode:" + Engine
	// MinPGMajor 物理增量备份要求的最低 PostgreSQL 主版本
	MinPGMajor = 17
	// SnapshotPath 所有 PostgreSQL 物理快照在 restic 中使用的固定路径（不含前导斜杠，供 --stdin-filename 使用）
	SnapshotPath = "postgres/physical.tar"
)

// identitySeparator 把集群标识与主版本拼成通用链节点的 Identity
const identitySeparator = "/"

// NewNode 构造 PostgreSQL 物理快照的链节点：集群标识与主版本拼成引擎无关的 Identity。
func NewNode(kind, chainID string, seq int, parentID, systemID string, pgMajor int) chain.Node {
	return chain.Node{
		Engine:   Engine,
		Kind:     kind,
		ChainID:  chainID,
		Seq:      seq,
		ParentID: parentID,
		Identity: Identity(systemID, pgMajor),
	}
}

// Identity 把 PostgreSQL 集群标识与主版本编码为链节点的身份字符串
func Identity(systemID string, pgMajor int) string {
	return systemID + identitySeparator + strconv.Itoa(pgMajor)
}

// SplitIdentity 从链节点身份里还原集群标识与主版本
func SplitIdentity(identity string) (systemID string, pgMajor int, err error) {
	for i := len(identity) - 1; i >= 0; i-- {
		if identity[i] == identitySeparator[0] {
			major, perr := strconv.Atoi(identity[i+1:])
			if perr != nil {
				return "", 0, fmt.Errorf("无效的 PostgreSQL 集群身份：%q", identity)
			}
			return identity[:i], major, nil
		}
	}
	return "", 0, fmt.Errorf("无效的 PostgreSQL 集群身份：%q", identity)
}
