package job_entity

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"

	"github.com/opskat/opsnap/internal/pkg/secret"
)

// JobBackupState 增量引擎在两次备份之间需要记住的「不透明状态」：每个任务只保留一行，
// 即最近一次成功增量链节点的状态（PostgreSQL 为 backup_manifest，将来的其他引擎由其自定义 JSON）。
// 运行引擎在 StepExport 暂存，待整次运行通过所有可回滚步骤（含 StepForget）后才写入，因此表里的行都是已确认的。
// StateEnc 是 gzip 压缩后经主密钥加密的密文，轮换主密钥时会一并重加密。
type JobBackupState struct {
	ID         int64  `gorm:"column:id;primaryKey;autoIncrement"`
	JobID      int64  `gorm:"column:job_id;not null;uniqueIndex:uk_job_backup_state_job"`
	Engine     string `gorm:"column:engine;not null"`
	RunID      int64  `gorm:"column:run_id;not null"`
	StateEnc   string `gorm:"column:state_enc;not null"`
	Createtime int64  `gorm:"column:createtime"`
	Updatetime int64  `gorm:"column:updatetime"`
}

func (JobBackupState) TableName() string { return "job_backup_states" }

var errBackupStateNoSecret = errors.New("主密钥未加载，无法处理增量备份状态")

// maxDecodedBackupState 解压后的状态上限（256 MiB），防止异常数据耗尽内存
const maxDecodedBackupState = 256 << 20

// SetState 压缩并加密原始状态到 StateEnc。
func (s *JobBackupState) SetState(raw []byte) error {
	sec := secret.Default()
	if sec == nil {
		return errBackupStateNoSecret
	}
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if _, err := gw.Write(raw); err != nil {
		_ = gw.Close()
		return fmt.Errorf("压缩增量备份状态失败: %w", err)
	}
	if err := gw.Close(); err != nil {
		return fmt.Errorf("完成压缩增量备份状态失败: %w", err)
	}
	enc, err := sec.Encrypt(buf.String())
	if err != nil {
		return err
	}
	s.StateEnc = enc
	return nil
}

// DecodeState 解密并解压 StateEnc。
func (s *JobBackupState) DecodeState() ([]byte, error) {
	sec := secret.Default()
	if sec == nil {
		return nil, errBackupStateNoSecret
	}
	plain, err := sec.Decrypt(s.StateEnc)
	if err != nil {
		return nil, err
	}
	gr, err := gzip.NewReader(bytes.NewReader([]byte(plain)))
	if err != nil {
		return nil, fmt.Errorf("解压增量备份状态失败: %w", err)
	}
	defer func() { _ = gr.Close() }()
	lr := io.LimitReader(gr, maxDecodedBackupState+1)
	out, err := io.ReadAll(lr)
	if err != nil {
		return nil, fmt.Errorf("读取解压增量备份状态失败: %w", err)
	}
	if len(out) > maxDecodedBackupState {
		return nil, errors.New("增量备份状态解压后超过大小上限")
	}
	return out, nil
}
