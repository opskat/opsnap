package job_entity

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"

	"github.com/opskat/opsnap/internal/pkg/secret"
)

// JobPGManifest PostgreSQL 物理备份的本地加密压缩备份清单。
// StepExport 先按 (job_id, snapshot_id) 暂存（Committed=false），
// 待整次运行通过所有可回滚步骤（含 StepForget）后再提交并清理该任务的其他旧清单。
// ManifestEnc 是 gzip 压缩后经主密钥加密并 base64 编码的密文，轮换主密钥时会一并重加密。
type JobPGManifest struct {
	ID          int64  `gorm:"column:id;primaryKey;autoIncrement"`
	JobID       int64  `gorm:"column:job_id;not null"`
	SnapshotID  string `gorm:"column:snapshot_id;not null"`
	ChainID     string `gorm:"column:chain_id;not null"`
	Seq         int    `gorm:"column:seq;not null"`
	SystemID    string `gorm:"column:system_id;not null"`
	PGMajor     int    `gorm:"column:pg_major;not null"`
	ManifestEnc string `gorm:"column:manifest_enc;not null"`
	Committed   bool   `gorm:"column:committed;not null"`
	Createtime  int64  `gorm:"column:createtime"`
	Updatetime  int64  `gorm:"column:updatetime"`
}

func (JobPGManifest) TableName() string { return "job_pg_manifests" }

var errManifestNoSecret = errors.New("主密钥未加载，无法处理 PostgreSQL 备份清单")

// maxDecodedManifestBytes 解压后的清单上限（256 MiB），防止异常数据耗尽内存
const maxDecodedManifestBytes = 256 << 20

// EncodePGManifest 把原始 backup_manifest 字节流 gzip 压缩并用当前主密钥加密。
func EncodePGManifest(raw []byte) (string, error) {
	sec := secret.Default()
	if sec == nil {
		return "", errManifestNoSecret
	}
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if _, err := gw.Write(raw); err != nil {
		_ = gw.Close()
		return "", fmt.Errorf("压缩备份清单失败: %w", err)
	}
	if err := gw.Close(); err != nil {
		return "", fmt.Errorf("完成压缩备份清单失败: %w", err)
	}
	return sec.Encrypt(buf.String())
}

// DecodePGManifest 用当前主密钥解密并 gzip 解压备份清单。
func DecodePGManifest(enc string) ([]byte, error) {
	sec := secret.Default()
	if sec == nil {
		return nil, errManifestNoSecret
	}
	plain, err := sec.Decrypt(enc)
	if err != nil {
		return nil, err
	}
	gr, err := gzip.NewReader(bytes.NewReader([]byte(plain)))
	if err != nil {
		return nil, fmt.Errorf("解压备份清单失败: %w", err)
	}
	defer func() { _ = gr.Close() }()
	lr := io.LimitReader(gr, maxDecodedManifestBytes+1)
	out, err := io.ReadAll(lr)
	if err != nil {
		return nil, fmt.Errorf("读取解压备份清单失败: %w", err)
	}
	if len(out) > maxDecodedManifestBytes {
		return nil, errors.New("备份清单解压后超过大小上限")
	}
	return out, nil
}

// SetManifest 压缩并加密原始清单内容到 ManifestEnc。
func (m *JobPGManifest) SetManifest(raw []byte) error {
	enc, err := EncodePGManifest(raw)
	if err != nil {
		return err
	}
	m.ManifestEnc = enc
	return nil
}

// DecodeManifest 解密并解压 ManifestEnc。
func (m *JobPGManifest) DecodeManifest() ([]byte, error) {
	return DecodePGManifest(m.ManifestEnc)
}
