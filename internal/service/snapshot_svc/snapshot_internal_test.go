package snapshot_svc

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/opskat/opsnap/internal/api/snapshot"
	"github.com/opskat/opsnap/internal/pkg/chain"
	"github.com/opskat/opsnap/internal/pkg/cmdbuild"
)

func TestRestoreCommand(t *testing.T) {
	cases := []struct {
		name, source, file string
		gz                 bool
		want               []string
		notWant            []string
	}{
		{"mysql 压缩", "mysql", "shop.sql", true, []string{"gunzip < shop.sql.gz | mysql", "-p"}, nil},
		{"mysql 原样", "mysql", "shop.sql", false, []string{"mysql", "< shop.sql"}, []string{"gunzip"}},
		{"postgres", "postgres", "app.dump", false, []string{"pg_restore", "--dbname=", "app.dump"}, []string{"gunzip"}},
		{"postgres 压缩", "postgres", "app.dump", true, []string{"gunzip < app.dump.gz | pg_restore", "--dbname="}, nil},
		{"mongodb", "mongodb", "all.archive", false, []string{"mongorestore", "--archive=all.archive"}, []string{"--gzip"}},
		{"mongodb 压缩", "mongodb", "all.archive", true, []string{"gunzip < all.archive.gz | mongorestore"}, nil},
		{"redis", "redis", "dump.rdb", false, []string{"dump.rdb", "appendonly", "redis-server"}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := restoreCommand(c.source, c.file, c.gz)
			for _, w := range c.want {
				assert.Contains(t, got, w)
			}
			for _, w := range c.notWant {
				assert.NotContains(t, got, w)
			}
			assert.NotContains(t, got, "PASSWORD", "示例里不放任何凭据")
		})
	}
}

func TestFailureMasksOnlySecrets(t *testing.T) {
	cmd := cmdbuild.Cmd{Name: "restic", Env: []string{"RESTIC_REPOSITORY=/volume1/opsnap", "RESTIC_PASSWORD=SECRET-repo-key", "RCLONE_CONFIG_OPSNAP_PORT=22"}}
	err := failure(context.Background(), cmd, 1, nil, "Fatal: open /volume1/opsnap/config at 2026-10-22: wrong key SECRET-repo-key\n")
	msg := err.Error()
	assert.NotContains(t, msg, "SECRET-repo-key")
	assert.Contains(t, msg, "/volume1/opsnap/config", "仓库地址不是凭据，错误信息要保持可读")
	assert.Contains(t, msg, "2026-10-22")
}

func TestArchiveFilename(t *testing.T) {
	sn := &resticSnapshot{ID: "abcdef1200001111222233334444555566667777888899990000111122223333", ShortID: "abcdef12"}
	fullMeta := chain.Node{Engine: "pg-physical",
		Kind: chain.KindFull, ChainID: "c1", Seq: 1, Identity: "1234567890/18", Valid: true,
	}
	incMeta := chain.Node{Engine: "pg-physical",
		Kind: chain.KindInc, ChainID: "c1", Seq: 3, ParentID: sn.ID, Identity: "1234567890/18", Valid: true,
	}
	damagedMeta := chain.Node{Engine: "pg-physical", Kind: chain.KindInc, Valid: false}

	assert.Equal(t, "报表库-full-1-abcdef12.tar", archiveFilename("报表库", sn, fullMeta))
	assert.Equal(t, "报表库-inc-3-abcdef12.tar", archiveFilename("报表库", sn, incMeta))
	assert.Equal(t, "报表库-archive-abcdef12.tar", archiveFilename("报表库", sn, damagedMeta))
	assert.Equal(t, "prod_db-full-1-abcdef12.tar", archiveFilename("prod/db", sn, fullMeta))
}

func TestRestoreCommandForChain(t *testing.T) {
	t.Run("全量节点无需 pg_combinebackup", func(t *testing.T) {
		nodes := []*snapshot.ChainNode{
			{ID: "aaaa", ShortID: "aaaaaaaa", Kind: chain.KindFull, Seq: 1, Filename: "pg-main-full-1-aaaaaaaa.tar"},
		}
		got := restoreCommandForChain("pg-physical", "7000000000000000000/18", nodes)
		assert.Contains(t, got, "pg-main-full-1-aaaaaaaa.tar")
		assert.NotContains(t, got, "pg_combinebackup", "单全量节点不需要合并")
		assert.Contains(t, got, "chmod 0700")
		assert.Contains(t, got, "standby.signal")
		assert.Contains(t, got, "recovery.signal")
		assert.Contains(t, got, "-c listen_addresses=127.0.0.1 -c port=<临时端口> -c archive_mode=off -c archive_command='' -c restore_command='' -c ssl=off")
		assert.Contains(t, got, "请在与备份时相同的 PostgreSQL 18 主版本及兼容 libc/架构的环境中执行")
		assert.NotContains(t, got, "PASSWORD")
	})

	t.Run("增量链先 pg_combinebackup 再调整权限与启动临时实例", func(t *testing.T) {
		nodes := []*snapshot.ChainNode{
			{ID: "aaaa", ShortID: "aaaaaaaa", Kind: chain.KindFull, Seq: 1, Filename: "pg-main-full-1-aaaaaaaa.tar"},
			{ID: "bbbb", ShortID: "bbbbbbbb", Kind: chain.KindInc, Seq: 2, Filename: "pg-main-inc-2-bbbbbbbb.tar"},
			{ID: "cccc", ShortID: "cccccccc", Kind: chain.KindInc, Seq: 3, Filename: "pg-main-inc-3-cccccccc.tar"},
		}
		got := restoreCommandForChain("pg-physical", "7000000000000000000/18", nodes)
		assert.Contains(t, got, "pg-main-full-1-aaaaaaaa.tar")
		assert.Contains(t, got, "pg-main-inc-2-bbbbbbbb.tar")
		assert.Contains(t, got, "pg-main-inc-3-cccccccc.tar")
		assert.Contains(t, got, "pg_combinebackup")
		assert.Contains(t, got, "-k")
		assert.Contains(t, got, "--clone")
		assert.Contains(t, got, "2 倍")
		assert.Contains(t, got, "chmod 0700")
		assert.Contains(t, got, "standby.signal")
		assert.Contains(t, got, "recovery.signal")
		assert.Contains(t, got, "-c listen_addresses=127.0.0.1 -c port=<临时端口> -c archive_mode=off -c archive_command='' -c restore_command='' -c ssl=off")
		// 顺序检查：先解压，再 pg_combinebackup，再清理信号/调权限，再 pg_ctl 启动
		idxCombine := strings.Index(got, "pg_combinebackup")
		idxChmod := strings.Index(got, "chmod 0700")
		idxSignal := strings.Index(got, "standby.signal")
		idxStart := strings.Index(got, "pg_ctl")
		assert.Less(t, idxCombine, idxChmod, "必须在合并后再调整最终数据目录权限")
		assert.Less(t, idxCombine, idxSignal, "必须在合并后再清理生产信号文件")
		assert.Less(t, idxChmod, idxStart, "必须在调整权限后再启动临时实例")
		assert.NotContains(t, got, "PASSWORD")
	})

	t.Run("身份里取不到主版本时仍提醒使用相同主版本", func(t *testing.T) {
		nodes := []*snapshot.ChainNode{
			{ID: "aaaa", ShortID: "aaaaaaaa", Kind: chain.KindFull, Seq: 1, Filename: "pg-main-full-1-aaaaaaaa.tar"},
		}
		got := restoreCommandForChain("pg-physical", "", nodes)
		assert.Contains(t, got, "请在与备份时相同主版本的 PostgreSQL 及兼容 libc/架构的环境中执行")
	})

	t.Run("空链返回空字符串", func(t *testing.T) {
		assert.Empty(t, restoreCommandForChain("pg-physical", "7000000000000000000/18", nil))
	})
}
