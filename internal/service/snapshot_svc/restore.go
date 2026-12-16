package snapshot_svc

import (
	"fmt"
	"strings"

	"github.com/opskat/opsnap/internal/api/snapshot"
	"github.com/opskat/opsnap/internal/model/entity/job_entity"
	"github.com/opskat/opsnap/internal/pkg/pgphysical"
)

// restoreCommand 恢复命令示例。file 是下载得到的文件名（不含 .gz），gz 表示下载时压缩过。
// 地址、账号、库名需要按目标环境替换；示例里不放任何凭据，密码由工具交互式询问或读环境变量。
// opsnap 自己不会写回任何线上数据库。
func restoreCommand(source, file string, gz bool) string {
	downloaded := file
	if gz {
		downloaded += ".gz"
	}
	// feed 把下载文件接到恢复工具的标准输入：压缩过的先解压
	feed := func(tool string) string {
		if gz {
			return "gunzip < " + downloaded + " | " + tool
		}
		return tool + " < " + file
	}
	switch source {
	case job_entity.SourceMySQL:
		// 导出时用了 --databases，文件里自带 CREATE DATABASE 与 USE，不需要指定库
		const opts = " -h 127.0.0.1 -u root -p"
		if gz {
			return "gunzip < " + downloaded + " | mysql" + opts
		}
		return "mysql" + opts + " < " + file
	case job_entity.SourcePostgres:
		const opts = "-h 127.0.0.1 -U postgres --clean --if-exists --dbname=目标库名"
		if gz {
			return feed("pg_restore " + opts)
		}
		return "pg_restore " + opts + " " + file
	case job_entity.SourceMongoDB:
		if gz {
			return feed("mongorestore --uri=\"mongodb://127.0.0.1:27017\" --archive")
		}
		return "mongorestore --uri=\"mongodb://127.0.0.1:27017\" --archive=" + file
	case job_entity.SourceRedis:
		return strings.Join([]string{
			"# 1. 停止目标 Redis；开启了 AOF 的先在配置里设 appendonly no",
			"redis-cli CONFIG GET dir      # 在停止前记下数据目录",
			"# 2. 用 " + file + " 替换数据目录里的 dump.rdb（文件属主与原文件一致）",
			"cp " + file + " /var/lib/redis/dump.rdb",
			"# 3. 启动 redis-server，数据即恢复",
		}, "\n")
	}
	return ""
}

// shQuote 单引号引用文件名，避免空格或特殊字符破坏可复制命令
func shQuote(v string) string {
	return "'" + strings.ReplaceAll(v, "'", `'\''`) + "'"
}

// physicalRestoreCommand 生成 PostgreSQL 物理备份链的可复制安全恢复步骤。
//   - 全量且无祖先节点时直接使用解压目录，省略 pg_combinebackup；
//   - 含增量节点时先按链顺序解压到各自目录、用 pg_combinebackup 合并，再调整最终数据目录权限并启动隔离临时实例；
//   - 示例中不含任何凭据，并显式提醒不可覆盖线上库、仅能恢复到所选备份完成时间点。
func physicalRestoreCommand(pgMajor int, chain []*snapshot.PhysicalChainNode) string {
	if len(chain) == 0 {
		return ""
	}
	verHint := "相同主版本"
	if pgMajor > 0 {
		verHint = fmt.Sprintf("PostgreSQL %d 主版本", pgMajor)
	}

	var lines []string
	lines = append(lines,
		"# 注意：以下步骤仅恢复到所选快照的备份完成时间点，不能恢复到两次备份之间的任意时刻。",
		fmt.Sprintf("# 请在与备份时相同的 %s 及兼容 libc/架构的环境中执行，切勿直接覆盖线上数据库目录。", verHint),
		"",
	)

	step := 1
	if len(chain) == 1 && chain[0].Kind == pgphysical.KindFull {
		lines = append(lines,
			fmt.Sprintf("# %d. 解压全量物理备份归档到独立数据目录（文件名与上方下载入口一致）", step),
			"mkdir -p ./pg-restore/data",
			fmt.Sprintf("tar -xf %s -C ./pg-restore/data", shQuote(chain[0].Filename)),
			"",
		)
		step++
	} else {
		dirs := make([]string, len(chain))
		for i := range chain {
			dirs[i] = fmt.Sprintf("./pg-restore/step-%d", i+1)
		}
		lines = append(lines,
			fmt.Sprintf("# %d. 按链顺序将各快照归档解压到各自目录（文件名与上方下载入口一致；合并前不要修改解压源目录）", step),
			"mkdir -p "+strings.Join(dirs, " "),
		)
		for i, node := range chain {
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
