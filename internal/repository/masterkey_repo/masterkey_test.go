package masterkey_repo

import (
	"context"
	"errors"
	"testing"

	"github.com/cago-frame/cago/database/db"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/opskat/opsnap/internal/model/entity/job_entity"
	"github.com/opskat/opsnap/internal/model/entity/masterkey_entity"
	"github.com/opskat/opsnap/internal/pkg/secret"
	"github.com/opskat/opsnap/migrations"
)

func setupRekeyDB(t *testing.T) (context.Context, *gorm.DB) {
	t.Helper()
	gdb, err := gorm.Open(sqlite.Open("file::memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := gdb.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, migrations.RunMigrations(gdb))
	return db.WithContextDB(context.Background(), gdb), gdb
}

// TestRekeyIncludesJobPGManifests 轮换主密钥时 job_pg_manifests.manifest_enc 必须一并重加密，失败整体回滚
func TestRekeyIncludesJobPGManifests(t *testing.T) {
	ctx, gdb := setupRekeyDB(t)
	oldSec, err := secret.New("old-master-key")
	require.NoError(t, err)
	newSec, err := secret.New("new-master-key")
	require.NoError(t, err)
	secret.SetDefault(oldSec)
	t.Cleanup(func() { secret.SetDefault(nil) })

	pwEnc, err := oldSec.Encrypt("pg-secret-pw")
	require.NoError(t, err)
	j := &job_entity.Job{
		Name: "pg", SourceType: job_entity.SourcePostgres, BackupMode: job_entity.BackupModePhysical,
		ConnMode: job_entity.ConnDirect, DBHost: "10.0.0.5", DBPort: 5432, DBUser: "bk", DBPassword: pwEnc,
		Databases: []string{}, Paths: []string{}, Excludes: []string{}, ExtraArgs: []string{},
		RepoID: 1, ScheduleKind: "daily", ScheduleTime: "03:00", RetentionPreset: "7d",
		TimeoutSec: job_entity.DefaultTimeoutSec, Compression: job_entity.CompressionAuto,
		FullIntervalDays: job_entity.DefaultFullIntervalDays,
	}
	require.NoError(t, gdb.Create(j).Error)

	rawManifest := []byte(`{"PostgreSQL-Backup-Manifest-Version":2,"System-Identifier":123456}`)
	mf := &job_entity.JobPGManifest{
		JobID: j.ID, SnapshotID: "snap-1", ChainID: "chain-1", Seq: 1,
		SystemID: "123456", PGMajor: 18, Committed: true,
	}
	require.NoError(t, mf.SetManifest(rawManifest))
	oldEnc := mf.ManifestEnc
	require.NoError(t, gdb.Create(mf).Error)

	repo := NewMasterKey()
	checkVal, err := newSec.Encrypt(masterkey_entity.CheckPlain)
	require.NoError(t, err)
	rekeyFn := func(cipher string) (string, error) {
		plain, err := oldSec.Decrypt(cipher)
		if err != nil {
			return "", err
		}
		return newSec.Encrypt(plain)
	}

	// 成功重加密
	require.NoError(t, repo.Rekey(ctx, rekeyFn, &masterkey_entity.MasterKey{CheckValue: checkVal, RotatedAt: 1000}))

	var gotMF job_entity.JobPGManifest
	require.NoError(t, gdb.First(&gotMF, mf.ID).Error)
	assert.NotEqual(t, oldEnc, gotMF.ManifestEnc, "manifest_enc 应换用新主密钥重新加密")

	// 旧主密钥解不开，新主密钥能解出原清单明文
	secret.SetDefault(oldSec)
	_, err = gotMF.DecodeManifest()
	assert.Error(t, err)

	secret.SetDefault(newSec)
	decoded, err := gotMF.DecodeManifest()
	require.NoError(t, err)
	assert.Equal(t, rawManifest, decoded)

	// 若清单解密失败，Rekey 事务必须整体回滚（包括 jobs.db_password）
	var beforeJob job_entity.Job
	require.NoError(t, gdb.First(&beforeJob, j.ID).Error)
	require.NoError(t, gdb.Model(&job_entity.JobPGManifest{}).Where("id = ?", mf.ID).Update("manifest_enc", "corrupt").Error)
	err = repo.Rekey(ctx, func(cipher string) (string, error) {
		if cipher == "corrupt" {
			return "", errors.New("decrypt failed")
		}
		return "rekeyed-" + cipher, nil
	}, &masterkey_entity.MasterKey{CheckValue: "new-check", RotatedAt: 2000})
	require.Error(t, err)

	var afterJob job_entity.Job
	require.NoError(t, gdb.First(&afterJob, j.ID).Error)
	assert.Equal(t, beforeJob.DBPassword, afterJob.DBPassword, "清单重加密失败时，已重加密的 jobs.db_password 必须回滚")
}
