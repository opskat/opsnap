package chain

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testFullID = "1111111111111111111111111111111111111111111111111111111111111111"
	testInc2ID = "2222222222222222222222222222222222222222222222222222222222222222"
	testInc3ID = "3333333333333333333333333333333333333333333333333333333333333333"
	engine     = "pg-physical"
)

func fullNode() Node {
	return Node{Engine: engine, Kind: KindFull, ChainID: "chain-20261216-a1", Seq: 1, Identity: "7428192837461928374/18"}
}

func TestFormatAndParseTags(t *testing.T) {
	t.Run("非增量快照返回 isChain=false, err=nil", func(t *testing.T) {
		for _, tags := range [][]string{{}, {"job:1", "run:2"}} {
			node, isChain, err := ParseTags(tags)
			assert.False(t, isChain)
			assert.NoError(t, err)
			assert.False(t, node.Valid)
		}
	})

	t.Run("只有 mode 标签、没有链字段：算增量快照但元数据损坏", func(t *testing.T) {
		for _, mode := range []string{"pg-physical", "mysql-xtrabackup"} {
			node, isChain, err := ParseTags([]string{"job:1", "mode:" + mode})
			assert.True(t, isChain, mode, "带 mode 标签的快照不能被当成逻辑快照")
			assert.False(t, node.Valid, mode)
			assert.Error(t, err, mode)
			assert.Equal(t, mode, node.Engine)
		}
	})

	t.Run("合法全量快照标签往返", func(t *testing.T) {
		want := fullNode()
		tags := FormatTags(want)
		assert.Contains(t, tags, "mode:pg-physical")
		for _, tag := range tags {
			assert.False(t, strings.HasPrefix(tag, "parent:"), "全量快照不应带父快照标签")
		}
		got, isChain, err := ParseTags(append([]string{"job:7", "run:42"}, tags...))
		require.NoError(t, err)
		assert.True(t, isChain)
		assert.True(t, got.Valid)
		want.Valid = true
		assert.Equal(t, want, got)
	})

	t.Run("合法增量快照标签往返", func(t *testing.T) {
		want := Node{Engine: engine, Kind: KindInc, ChainID: "chain-20261216-a1", Seq: 2, ParentID: testFullID, Identity: "7428192837461928374/17"}
		got, isChain, err := ParseTags(append([]string{"job:7", "run:43"}, FormatTags(want)...))
		require.NoError(t, err)
		assert.True(t, isChain)
		assert.True(t, got.Valid)
		want.Valid = true
		assert.Equal(t, want, got)
	})

	t.Run("损坏的链元数据：识别为增量快照并报错，同时保留已解析出的合法链标识", func(t *testing.T) {
		cases := []struct {
			name        string
			tags        []string
			wantChainID string
		}{
			{"有链字段但缺少模式标签", []string{"kind:full", "chain:c1", "seq:1", "identity:123/18"}, "c1"},
			{"增量缺少父指针但保留链标识", []string{"mode:pg-physical", "kind:inc", "chain:c1", "seq:2", "identity:123/18"}, "c1"},
			{"增量父指针格式非法但保留链标识", []string{"mode:pg-physical", "kind:inc", "chain:c1", "seq:2", "parent:not-hex", "identity:123/18"}, "c1"},
			{"全量带父指针非法", []string{"mode:pg-physical", "kind:full", "chain:c1", "seq:1", "parent:" + testFullID, "identity:123/18"}, "c1"},
			{"全量序号不为 1", []string{"mode:pg-physical", "kind:full", "chain:c1", "seq:2", "identity:123/18"}, "c1"},
			{"增量序号小于 2", []string{"mode:pg-physical", "kind:inc", "chain:c1", "seq:1", "parent:" + testFullID, "identity:123/18"}, "c1"},
			{"链标识包含非法字符", []string{"mode:pg-physical", "kind:full", "chain:../escape", "seq:1", "identity:123/18"}, ""},
			{"重复的链标识标签清空 ChainID", []string{"mode:pg-physical", "kind:full", "chain:c1", "chain:c2", "seq:1", "identity:123/18"}, ""},
			{"非法的 kind 不写入 Node.Kind", []string{"mode:pg-physical", "kind:corrupt", "chain:c1", "seq:1", "identity:123/18"}, "c1"},
			{"身份含非法字符", []string{"mode:pg-physical", "kind:full", "chain:c1", "seq:1", "identity:" + strings.Repeat("x", 200)}, "c1"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got, isChain, err := ParseTags(tc.tags)
				assert.True(t, isChain)
				assert.Error(t, err)
				assert.False(t, got.Valid)
				assert.Error(t, got.Err)
				assert.Equal(t, tc.wantChainID, got.ChainID)
				if got.Kind != "" {
					assert.Contains(t, []string{KindFull, KindInc}, got.Kind, "非法 kind 不得保留在 Node.Kind 中")
				}
			})
		}
	})
}

func TestResolve(t *testing.T) {
	full := fullNode()
	inc2 := Node{Engine: engine, Kind: KindInc, ChainID: full.ChainID, Seq: 2, ParentID: testFullID, Identity: full.Identity}
	inc3 := Node{Engine: engine, Kind: KindInc, ChainID: full.ChainID, Seq: 3, ParentID: testInc2ID, Identity: full.Identity}

	t.Run("单个全量节点完整", func(t *testing.T) {
		res := Resolve(testFullID, map[string]Node{testFullID: full})
		assert.True(t, res.Complete)
		assert.NoError(t, res.Err)
		assert.Equal(t, []string{testFullID}, res.Order)
	})

	t.Run("多节点增量链按全量到目标有序返回", func(t *testing.T) {
		res := Resolve(testInc3ID, map[string]Node{testFullID: full, testInc2ID: inc2, testInc3ID: inc3})
		assert.True(t, res.Complete)
		assert.NoError(t, res.Err)
		assert.Equal(t, []string{testFullID, testInc2ID, testInc3ID}, res.Order)
	})

	t.Run("缺失祖先节点标记不可恢复并指出缺失 ID", func(t *testing.T) {
		res := Resolve(testInc3ID, map[string]Node{testInc2ID: inc2, testInc3ID: inc3})
		assert.False(t, res.Complete)
		assert.Equal(t, testFullID, res.MissingID)
		assert.Error(t, res.Err)
		assert.Equal(t, []string{testInc2ID, testInc3ID}, res.Order)
	})

	t.Run("循环引用标记不可恢复", func(t *testing.T) {
		a := Node{Engine: engine, Kind: KindInc, ChainID: full.ChainID, Seq: 2, ParentID: testInc2ID, Identity: full.Identity}
		b := Node{Engine: engine, Kind: KindInc, ChainID: full.ChainID, Seq: 3, ParentID: testFullID, Identity: full.Identity}
		res := Resolve(testInc2ID, map[string]Node{testFullID: a, testInc2ID: b})
		assert.False(t, res.Complete)
		assert.Error(t, res.Err)
	})

	t.Run("父子链标识、身份、引擎或序号不一致均标记不可恢复", func(t *testing.T) {
		for _, mutate := range []func(*Node){
			func(n *Node) { n.ChainID = "other" },
			func(n *Node) { n.Identity = "999/18" },
			func(n *Node) { n.Engine = "mysql-xtrabackup" },
			func(n *Node) { n.Seq = 4 },
		} {
			bad := inc2
			mutate(&bad)
			res := Resolve(testInc2ID, map[string]Node{testFullID: full, testInc2ID: bad})
			assert.False(t, res.Complete)
			assert.Error(t, res.Err)
		}
	})
}
