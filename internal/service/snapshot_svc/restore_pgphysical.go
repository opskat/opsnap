package snapshot_svc

import (
	"fmt"
	"strings"

	"github.com/opskat/opsnap/internal/api/snapshot"
	"github.com/opskat/opsnap/internal/pkg/chain"
	"github.com/opskat/opsnap/internal/pkg/pgphysical"
)

func init() {
	registerArchivePath(pgphysical.Engine, pgphysical.SnapshotPath)
	registerChainRestore(pgphysical.Engine, pgphysicalRestoreCommand)
}

// pgphysicalRestoreCommand 生成 PostgreSQL 物理备份链的可复制安全恢复步骤。
//   - 全量且无祖先节点时直接使用解压目录，省略 pg_combinebackup；
//   - 含增量节点时先按链顺序解压到各自目录、用 pg_combinebackup 合并，再调整最终数据目录权限并启动隔离临时实例；
//   - 示例中不含任何凭据，并显式提醒不可覆盖线上库、仅能恢复到所选备份完成时间点；
//   - 从链的集群身份里取出主版本写进提醒，取不到时只提醒使用相同主版本。
func pgphysicalRestoreCommand(identity string, nodes []*snapshot.ChainNode) string {
	if len(nodes) == 0 {
		return ""
	}
	verHint := "与备份时相同主版本的 PostgreSQL "
	if major := pgphysical.MajorOf(identity); major > 0 {
		verHint = fmt.Sprintf("与备份时相同的 PostgreSQL %d 主版本", major)
	}

	var lines []string
	lines = append(lines,
		"# 注意：以下步骤仅恢复到所选快照的备份完成时间点，不能恢复到两次备份之间的任意时刻。",
		fmt.Sprintf("# 请在%s及兼容 libc/架构的环境中执行，切勿直接覆盖线上数据库目录。", verHint),
		"",
	)

	step := 1
	if len(nodes) == 1 && nodes[0].Kind == chain.KindFull {
		lines = append(lines,
			fmt.Sprintf("# %d. 解压全量物理备份归档到独立数据目录（文件名与上方下载入口一致）", step),
			"mkdir -p ./pg-restore/data",
			fmt.Sprintf("tar -xf %s -C ./pg-restore/data", shQuote(nodes[0].Filename)),
			"",
		)
		step++
	} else {
		dirs := make([]string, len(nodes))
		for i := range nodes {
			dirs[i] = fmt.Sprintf("./pg-restore/step-%d", i+1)
		}
		lines = append(lines,
			fmt.Sprintf("# %d. 按链顺序将各快照归档解压到各自目录（文件名与上方下载入口一致；合并前不要修改解压源目录）", step),
			"mkdir -p "+strings.Join(dirs, " "),
		)
		for i, node := range nodes {
			lines = append(lines, fmt.Sprintf("tar -xf %s -C %s", shQuote(node.Filename), dirs[i]))
		}
		lines = append(lines, "")
		step++

		lines = append(lines,
			fmt.Sprintf("# %d. 使用与备份主版本一致的 pg_combinebackup 合并「全量 + 增量」为完整数据目录", step),
			"#    提示：合并过程通常需要约 2 倍集群大小的临时空间；同文件系统下可加 -k（--link）或 --clone 减少拷贝",
			"pg_combinebackup -o ./pg-restore/data \\",
		)
		for i, d := range dirs {
			suffix := " \\"
			if i == len(dirs)-1 {
				suffix = ""
			}
			lines = append(lines, "  "+d+suffix)
		}
		lines = append(lines, "")
		step++
	}

	lines = append(lines,
		fmt.Sprintf("# %d. 清理生产信号文件并调整最终数据目录属主与权限（必须 0700，不可被其他用户访问）", step),
		"rm -f ./pg-restore/data/standby.signal ./pg-restore/data/recovery.signal",
		"chmod 0700 ./pg-restore/data",
		"chown -R postgres:postgres ./pg-restore/data",
		"",
	)
	step++

	lines = append(lines,
		fmt.Sprintf("# %d. 切换到 postgres 用户并以隔离参数启动临时实例（<临时端口> 如 54329；切勿覆盖线上数据库）", step),
		"pg_ctl -D ./pg-restore/data -l ./pg-restore/pg.log \\",
		`  -o "-c listen_addresses=127.0.0.1 -c port=<临时端口> -c archive_mode=off -c archive_command='' -c restore_command='' -c ssl=off" \`,
		"  start",
	)
	return strings.Join(lines, "\n")
}
