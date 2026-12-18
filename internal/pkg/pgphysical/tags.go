package pgphysical

import (
	"strconv"
	"strings"

	"github.com/opskat/opsnap/internal/pkg/chain"
)

const (
	// Engine 增量引擎名，写入快照 mode: 标签与 chain.Node.Engine
	Engine = "pg-physical"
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

// MajorOf 从链节点身份里取出 PostgreSQL 主版本；格式不对时返回 0
func MajorOf(identity string) int {
	_, major, ok := strings.Cut(identity, identitySeparator)
	if !ok {
		return 0
	}
	n, err := strconv.Atoi(major)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}
