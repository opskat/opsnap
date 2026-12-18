package repo_svc

import (
	"fmt"
	"strings"
	"time"

	"github.com/opskat/opsnap/internal/model/entity/repo_entity"
)

// shQuote 单引号引用，供命令示例直接复制
func shQuote(v string) string {
	return "'" + strings.ReplaceAll(v, "'", `'\''`) + "'"
}

func bundleContent(r *repo_entity.Repo, now time.Time) string {
	var b strings.Builder
	w := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	p := r.Params

	w("opsnap 恢复包：%s", r.Name)
	w("生成时间：%s", now.Format(time.RFC3339))
	w("")
	w("本文件不包含任何密钥或密码。恢复时需要你自己保管的恢复密钥，以及访问 NAS 的账号。")
	if !r.HasRecoveryKey() {
		w("注意：这个存储位置目前没有恢复密钥。opsnap 所在机器损坏后将无法解密备份，请尽快在 opsnap 的「密钥」对话框里生成一把并妥善保管。")
	}
	w("")
	w("仓库类型：%s", typeLabel(r.Type))
	w("仓库地址：%s", r.Address())
	w("加密方式：AES-256（restic）")
	w("")
	w("一、准备")
	w("1. 在任意一台能访问 NAS 的机器上安装 restic 0.17 或更高版本：https://restic.net")
	w("2. 设置仓库地址与访问凭据（尖括号里的内容换成你自己的）：")
	w("")
	switch r.Type {
	case repo_entity.TypeLocal:
		w("   # 先把 NAS 上的共享目录挂载到本机，再把下面的路径换成实际的挂载位置")
		w("   export RESTIC_REPOSITORY=%s", shQuote(r.Address()))
	case repo_entity.TypeSFTP:
		w("   # restic 会调用本机的 ssh 连接 NAS，按提示输入 NAS 用户 %s 的密码或配置好私钥", p.Username)
		w("   export RESTIC_REPOSITORY=%s", shQuote(r.Address()))
	case repo_entity.TypeS3:
		w("   export RESTIC_REPOSITORY=%s", shQuote(r.Address()))
		w("   export AWS_ACCESS_KEY_ID='<Access Key ID>'")
		w("   export AWS_SECRET_ACCESS_KEY='<Secret Access Key>'")
		if p.Region != "" {
			w("   export AWS_DEFAULT_REGION=%s", shQuote(p.Region))
		}
	case repo_entity.TypeREST:
		w("   export RESTIC_REPOSITORY=%s", shQuote(r.Address()))
		if p.Username != "" {
			w("   export RESTIC_REST_USERNAME=%s", shQuote(p.Username))
			w("   export RESTIC_REST_PASSWORD='<REST 密码>'")
		}
	case repo_entity.TypeWebDAV:
		vendor := p.Vendor
		if vendor == "" {
			vendor = "other"
		}
		w("   # WebDAV 经 rclone 访问，先安装 rclone（https://rclone.org）并创建名为 opsnap 的远端：")
		w("   rclone config create opsnap webdav url=%s vendor=%s user=%s pass='<WebDAV 密码>' --obscure",
			shQuote(p.URL), shQuote(vendor), shQuote(p.Username))
		w("   export RESTIC_REPOSITORY=%s", shQuote(r.Address()))
	}
	w("")
	opt := ""
	if r.Type == repo_entity.TypeS3 && p.PathStyle {
		opt = " -o s3.bucket-lookup=path"
	}
	w("3. 不要把恢复密钥写进命令行或脚本。执行下面的命令时 restic 会提示输入密码，粘贴恢复密钥即可。")
	w("")
	w("二、查看快照")
	w("   restic snapshots%s", opt)
	w("")
	w("三、恢复")
	w("   # 恢复最新快照的全部内容")
	w("   restic restore latest --target ./restore%s", opt)
	w("   # 只恢复某个快照里的某个文件或目录")
	w("   restic restore <快照 ID> --target ./restore --include <快照内路径>%s", opt)
	w("   # 把数据库导出文件直接输出到本地文件")
	w("   restic dump <快照 ID> <快照内路径>%s > <本地文件>", opt)
	w("")
	w("四、PostgreSQL 物理增量快照独立恢复")
	w("   物理快照不依赖 opsnap 服务或本地数据库，全部链关系都保存在快照标签中。")
	w("   注意：恢复必须在与备份时相同主版本的 PostgreSQL（identity 标签斜杠后的数字）及兼容 libc/架构的环境中执行，")
	w("   仅能恢复到所选快照的备份完成时间点（不能恢复到两次备份之间任意时刻），且切勿直接覆盖线上库。")
	w("")
	w("   1. 通过标签识别物理链与先后顺序：")
	w("      restic snapshots --tag mode:pg-physical%s", opt)
	w("      标签含义：mode:pg-physical（PostgreSQL 物理增量）、kind:full|inc（全量/增量）、")
	w("      chain:<链ID>（所属链）、seq:<序号>（1 为全量，依次递增）、")
	w("      parent:<父快照ID>（父快照；全量没有）、identity:<集群ID>/<PG主版本>（同一链上必须一致）。")
	w("      按同一 chain 从 seq:1（full）沿 parent 依次取到目标快照为止（不含之后的增量）。")
	w("")
	w("   2. 逐个导出并解压到各自目录（合并前不要修改解压目录）：")
	w("      mkdir -p ./pg-restore/step-1 ./pg-restore/step-2")
	w("      restic dump <全量快照 ID> /postgres/physical.tar%s > step-1.tar", opt)
	w("      tar -xf step-1.tar -C ./pg-restore/step-1")
	w("      # 若目标为增量，按链顺序继续导出并解压后续增量（step-2、step-3 ...）：")
	w("      restic dump <增量快照 ID> /postgres/physical.tar%s > step-2.tar", opt)
	w("      tar -xf step-2.tar -C ./pg-restore/step-2")
	w("")
	w("   3. 合并数据目录（若目标就是全量快照，可跳过此步，直接使用 ./pg-restore/step-1 作为数据目录）：")
	w("      # 提示：合并通常需要约 2 倍集群大小的临时空间，同文件系统下可加 -k（--link）或 --clone 减少拷贝")
	w("      pg_combinebackup -o ./pg-restore/data ./pg-restore/step-1 ./pg-restore/step-2")
	w("")
	w("   4. 清理生产信号、调整权限并启动隔离临时实例（不要直接覆盖线上数据库）：")
	w("      rm -f ./pg-restore/data/standby.signal ./pg-restore/data/recovery.signal")
	w("      chmod 0700 ./pg-restore/data")
	w("      chown -R postgres:postgres ./pg-restore/data")
	w("      # 切换到 postgres 用户后启动（<临时端口> 如 54329）：")
	w(`      pg_ctl -D ./pg-restore/data -l ./pg-restore/pg.log -o "-c listen_addresses=127.0.0.1 -c port=<临时端口> -c archive_mode=off -c archive_command='' -c restore_command='' -c ssl=off" start`)
	w("")
	w("五、检查仓库完整性（可选）")
	w("   restic check%s", opt)
	return b.String()
}

func typeLabel(t string) string {
	switch t {
	case repo_entity.TypeLocal:
		return "本地目录"
	case repo_entity.TypeSFTP:
		return "SFTP"
	case repo_entity.TypeS3:
		return "S3 兼容"
	case repo_entity.TypeREST:
		return "REST Server"
	case repo_entity.TypeWebDAV:
		return "WebDAV"
	}
	return t
}
