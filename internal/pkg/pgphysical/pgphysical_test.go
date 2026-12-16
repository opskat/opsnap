package pgphysical

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/opskat/opsnap/internal/pkg/cmdbuild"
)

const (
	testFullID = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	testInc2ID = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	testInc3ID = "1111222233334444555566667777888899990000aaaabbbbccccddddeeeeffff"
)

func sampleValidManifest() []byte {
	return []byte(`{
  "PostgreSQL-Backup-Manifest-Version": 2,
  "System-Identifier": 7428192837461928374,
  "Files": [
    {"Path": "PG_VERSION", "Size": 3, "Last-Modified": "2026-12-16 05:00:00 GMT", "Checksum-Algorithm": "CRC32C", "Checksum": "a1b2c3d4"}
  ],
  "WAL-Ranges": [
    {"Timeline": 1, "Start-LSN": "0/2000028", "End-LSN": "0/2000120"}
  ],
  "Manifest-Checksum": "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
}
`)
}

type tarEntry struct {
	name     string
	body     []byte
	typeflag byte
	linkname string
}

func buildTarBytes(t *testing.T, entries []tarEntry, extraZeroBlocks int) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		tf := e.typeflag
		if tf == 0 {
			tf = tar.TypeReg
		}
		hdr := &tar.Header{
			Name:     e.name,
			Mode:     0o600,
			Size:     int64(len(e.body)),
			Typeflag: tf,
			Linkname: e.linkname,
		}
		if tf == tar.TypeDir {
			hdr.Mode = 0o700
			hdr.Size = 0
		}
		require.NoError(t, tw.WriteHeader(hdr))
		if len(e.body) > 0 {
			_, err := tw.Write(e.body)
			require.NoError(t, err)
		}
	}
	require.NoError(t, tw.Close())
	if extraZeroBlocks > 0 {
		buf.Write(make([]byte, extraZeroBlocks*512))
	}
	return buf.Bytes()
}

func TestConstants(t *testing.T) {
	assert.Equal(t, "postgres/physical.tar", SnapshotPath)
	assert.NotEmpty(t, Subcommand)
	assert.NotEqual(t, "rsh", Subcommand)
	assert.False(t, strings.HasPrefix(Subcommand, "-"))
}

func TestFormatAndParseTags(t *testing.T) {
	t.Run("非物理快照返回 isPhysical=false, err=nil", func(t *testing.T) {
		for _, tags := range [][]string{nil, {}, {"job:1", "run:2"}} {
			meta, isPhys, err := ParseTags(tags)
			assert.False(t, isPhys)
			assert.NoError(t, err)
			assert.False(t, meta.Valid)
		}
	})

	t.Run("合法全量物理快照标签往返", func(t *testing.T) {
		want := Meta{
			Kind:     KindFull,
			ChainID:  "chain-20261216-a1",
			Seq:      1,
			SystemID: "7428192837461928374",
			PGMajor:  18,
		}
		tags := FormatTags(want)
		assert.Contains(t, tags, TagMode)
		for _, tag := range tags {
			assert.False(t, strings.HasPrefix(tag, "pg-parent:"), "全量快照不应带父快照标签")
		}
		got, isPhys, err := ParseTags(append([]string{"job:7", "run:42"}, tags...))
		require.NoError(t, err)
		assert.True(t, isPhys)
		assert.True(t, got.Valid)
		assert.NoError(t, got.Err)
		assert.Equal(t, want.Kind, got.Kind)
		assert.Equal(t, want.ChainID, got.ChainID)
		assert.Equal(t, want.Seq, got.Seq)
		assert.Equal(t, "", got.ParentID)
		assert.Equal(t, want.SystemID, got.SystemID)
		assert.Equal(t, want.PGMajor, got.PGMajor)
	})

	t.Run("合法增量物理快照标签往返", func(t *testing.T) {
		want := Meta{
			Kind:     KindInc,
			ChainID:  "chain-20261216-a1",
			Seq:      2,
			ParentID: testFullID,
			SystemID: "7428192837461928374",
			PGMajor:  17,
		}
		tags := FormatTags(want)
		got, isPhys, err := ParseTags(append([]string{"job:7", "run:43"}, tags...))
		require.NoError(t, err)
		assert.True(t, isPhys)
		assert.True(t, got.Valid)
		assert.NoError(t, got.Err)
		assert.Equal(t, want.Kind, got.Kind)
		assert.Equal(t, want.ChainID, got.ChainID)
		assert.Equal(t, want.Seq, got.Seq)
		assert.Equal(t, want.ParentID, got.ParentID)
		assert.Equal(t, want.SystemID, got.SystemID)
		assert.Equal(t, want.PGMajor, got.PGMajor)
	})

	t.Run("损坏物理元数据：识别为物理快照并报错，同时保留已解析出的合法链标识", func(t *testing.T) {
		cases := []struct {
			name        string
			tags        []string
			wantChainID string
		}{
			{
				name: "仅有模式标签缺少字段",
				tags: []string{"job:1", TagMode},
			},
			{
				name:        "有物理字段但缺少模式标签",
				tags:        []string{"pg-kind:full", "pg-chain:c1", "pg-seq:1", "pg-sysid:123", "pg-major:18"},
				wantChainID: "c1",
			},
			{
				name:        "增量缺少父指针但保留链标识",
				tags:        []string{TagMode, "pg-kind:inc", "pg-chain:c1", "pg-seq:2", "pg-sysid:123", "pg-major:18"},
				wantChainID: "c1",
			},
			{
				name:        "增量父指针格式非法但保留链标识",
				tags:        []string{TagMode, "pg-kind:inc", "pg-chain:c1", "pg-seq:2", "pg-parent:not-hex", "pg-sysid:123", "pg-major:18"},
				wantChainID: "c1",
			},
			{
				name:        "全量带父指针非法",
				tags:        []string{TagMode, "pg-kind:full", "pg-chain:c1", "pg-seq:1", "pg-parent:" + testFullID, "pg-sysid:123", "pg-major:18"},
				wantChainID: "c1",
			},
			{
				name:        "全量序号不为 1",
				tags:        []string{TagMode, "pg-kind:full", "pg-chain:c1", "pg-seq:2", "pg-sysid:123", "pg-major:18"},
				wantChainID: "c1",
			},
			{
				name:        "增量序号小于 2",
				tags:        []string{TagMode, "pg-kind:inc", "pg-chain:c1", "pg-seq:1", "pg-parent:" + testFullID, "pg-sysid:123", "pg-major:18"},
				wantChainID: "c1",
			},
			{
				name: "链标识包含非法字符",
				tags: []string{TagMode, "pg-kind:full", "pg-chain:../escape", "pg-seq:1", "pg-sysid:123", "pg-major:18"},
			},
			{
				name: "重复的链标识标签清空 ChainID",
				tags: []string{TagMode, "pg-kind:full", "pg-chain:c1", "pg-chain:c2", "pg-seq:1", "pg-sysid:123", "pg-major:18"},
			},
			{
				name:        "PG 主版本小于 17",
				tags:        []string{TagMode, "pg-kind:full", "pg-chain:c1", "pg-seq:1", "pg-sysid:123", "pg-major:16"},
				wantChainID: "c1",
			},
			{
				name:        "系统标识非纯数字",
				tags:        []string{TagMode, "pg-kind:full", "pg-chain:c1", "pg-seq:1", "pg-sysid:abc", "pg-major:18"},
				wantChainID: "c1",
			},
			{
				name:        "非法的 pg-kind 不写入 Meta.Kind",
				tags:        []string{TagMode, "pg-kind:corrupt", "pg-chain:c1", "pg-seq:1", "pg-sysid:123", "pg-major:18"},
				wantChainID: "c1",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got, isPhys, err := ParseTags(tc.tags)
				assert.True(t, isPhys)
				assert.Error(t, err)
				assert.False(t, got.Valid)
				assert.Error(t, got.Err)
				assert.Equal(t, tc.wantChainID, got.ChainID)
				if got.Kind != "" {
					assert.Contains(t, []string{KindFull, KindInc}, got.Kind, "非法 pg-kind 不得保留在 Meta.Kind 中")
				}
			})
		}
	})
}

func TestResolveChain(t *testing.T) {
	full := Meta{Kind: KindFull, ChainID: "c1", Seq: 1, SystemID: "100", PGMajor: 18, Valid: true}
	inc2 := Meta{Kind: KindInc, ChainID: "c1", Seq: 2, ParentID: testFullID, SystemID: "100", PGMajor: 18, Valid: true}
	inc3 := Meta{Kind: KindInc, ChainID: "c1", Seq: 3, ParentID: testInc2ID, SystemID: "100", PGMajor: 18, Valid: true}

	t.Run("单个全量节点完整", func(t *testing.T) {
		res := ResolveChain(testFullID, map[string]Meta{testFullID: full})
		assert.True(t, res.Complete)
		assert.NoError(t, res.Err)
		assert.Equal(t, []string{testFullID}, res.Order)
	})

	t.Run("多节点增量链按全量到目标有序返回", func(t *testing.T) {
		res := ResolveChain(testInc3ID, map[string]Meta{
			testFullID: full,
			testInc2ID: inc2,
			testInc3ID: inc3,
		})
		assert.True(t, res.Complete)
		assert.NoError(t, res.Err)
		assert.Equal(t, []string{testFullID, testInc2ID, testInc3ID}, res.Order)
	})

	t.Run("缺失祖先节点标记不可恢复并指出缺失 ID", func(t *testing.T) {
		res := ResolveChain(testInc3ID, map[string]Meta{
			testInc2ID: inc2,
			testInc3ID: inc3,
		})
		assert.False(t, res.Complete)
		assert.Equal(t, testFullID, res.MissingID)
		assert.Error(t, res.Err)
		assert.Equal(t, []string{testInc2ID, testInc3ID}, res.Order)
	})

	t.Run("循环引用标记不可恢复", func(t *testing.T) {
		a := Meta{Kind: KindInc, ChainID: "c1", Seq: 2, ParentID: testInc2ID, SystemID: "100", PGMajor: 18, Valid: true}
		b := Meta{Kind: KindInc, ChainID: "c1", Seq: 3, ParentID: testFullID, SystemID: "100", PGMajor: 18, Valid: true}
		res := ResolveChain(testInc2ID, map[string]Meta{testFullID: a, testInc2ID: b})
		assert.False(t, res.Complete)
		assert.Error(t, res.Err)
	})

	t.Run("父子链标识或序号不连续标记不可恢复", func(t *testing.T) {
		badInc := inc2
		badInc.ChainID = "other"
		res := ResolveChain(testInc2ID, map[string]Meta{testFullID: full, testInc2ID: badInc})
		assert.False(t, res.Complete)
		assert.Error(t, res.Err)

		skipSeq := inc2
		skipSeq.Seq = 4
		res = ResolveChain(testInc2ID, map[string]Meta{testFullID: full, testInc2ID: skipSeq})
		assert.False(t, res.Complete)
		assert.Error(t, res.Err)
	})
}

func TestParseManifest(t *testing.T) {
	t.Run("解析合法 PG 17/18 v2 清单并精确保留 uint64 SystemID（含超过 int64 上限的值）", func(t *testing.T) {
		info, err := ParseManifest(sampleValidManifest())
		require.NoError(t, err)
		assert.Equal(t, 2, info.Version)
		assert.Equal(t, "7428192837461928374", info.SystemID)
		require.Len(t, info.WALRanges, 1)
		assert.Equal(t, WALRange{Timeline: 1, StartLSN: "0/2000028", EndLSN: "0/2000120"}, info.WALRanges[0])
		assert.Equal(t, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", info.ManifestChecksum)

		hiRaw := []byte(`{"PostgreSQL-Backup-Manifest-Version":2,"System-Identifier":18446744073709551615,"WAL-Ranges":[{"Timeline":1,"Start-LSN":"0/1","End-LSN":"0/1"}],"Manifest-Checksum":"deadbeef"}`)
		hiInfo, err := ParseManifest(hiRaw)
		require.NoError(t, err)
		assert.Equal(t, "18446744073709551615", hiInfo.SystemID)
	})

	t.Run("解析 LSN 边界", func(t *testing.T) {
		v, err := ParseLSN("1A/FF000028")
		require.NoError(t, err)
		assert.Equal(t, uint64(0x1A)<<32|0xFF000028, v)

		for _, bad := range []string{"", "0", "0/", "/1", "ZZ/1", "123456789/0", "-1/0", "0/+1"} {
			_, err := ParseLSN(bad)
			assert.Error(t, err, bad)
		}
	})

	t.Run("拒绝缺失关键字段、版本过低、LSN 非法或缺少校验和的清单", func(t *testing.T) {
		cases := []struct {
			name string
			raw  string
		}{
			{"空内容", ""},
			{"非 JSON", "{broken"},
			{"版本为 1", `{"PostgreSQL-Backup-Manifest-Version":1,"System-Identifier":1,"WAL-Ranges":[{"Timeline":1,"Start-LSN":"0/1","End-LSN":"0/2"}],"Manifest-Checksum":"abcd"}`},
			{"缺少系统标识", `{"PostgreSQL-Backup-Manifest-Version":2,"WAL-Ranges":[{"Timeline":1,"Start-LSN":"0/1","End-LSN":"0/2"}],"Manifest-Checksum":"abcd"}`},
			{"缺少 WAL-Ranges", `{"PostgreSQL-Backup-Manifest-Version":2,"System-Identifier":1,"WAL-Ranges":[],"Manifest-Checksum":"abcd"}`},
			{"Timeline 为 0", `{"PostgreSQL-Backup-Manifest-Version":2,"System-Identifier":1,"WAL-Ranges":[{"Timeline":0,"Start-LSN":"0/1","End-LSN":"0/2"}],"Manifest-Checksum":"abcd"}`},
			{"StartLSN 大于 EndLSN", `{"PostgreSQL-Backup-Manifest-Version":2,"System-Identifier":1,"WAL-Ranges":[{"Timeline":1,"Start-LSN":"0/300","End-LSN":"0/200"}],"Manifest-Checksum":"abcd"}`},
			{"缺少 Manifest-Checksum", `{"PostgreSQL-Backup-Manifest-Version":2,"System-Identifier":1,"WAL-Ranges":[{"Timeline":1,"Start-LSN":"0/1","End-LSN":"0/2"}]}`},
			{"非十六进制 Manifest-Checksum", `{"PostgreSQL-Backup-Manifest-Version":2,"System-Identifier":1,"WAL-Ranges":[{"Timeline":1,"Start-LSN":"0/1","End-LSN":"0/2"}],"Manifest-Checksum":"not-hex!"}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := ParseManifest([]byte(tc.raw))
				assert.Error(t, err)
			})
		}
	})
}

func TestCopyAndCaptureManifest(t *testing.T) {
	manifest := sampleValidManifest()

	t.Run("流式转发完整 tar 字节（含 PAX 长路径、子目录同名干扰文件与额外零块）并截获根 backup_manifest", func(t *testing.T) {
		longName := "base/16384/" + strings.Repeat("a", 120) + ".dat"
		tarData := buildTarBytes(t, []tarEntry{
			{name: "base/", typeflag: tar.TypeDir},
			{name: "PG_VERSION", body: []byte("18\n")},
			{name: longName, body: bytes.Repeat([]byte{0x5a, 0xa5, 0x11}, 777)},
			{name: "pg_wal/backup_manifest", body: []byte("not the root manifest")},
			{name: "empty.dat", body: nil},
			{name: "backup_manifest", body: manifest},
		}, 18)

		var dst bytes.Buffer
		got, err := CopyAndCaptureManifest(bytes.NewReader(tarData), &dst)
		require.NoError(t, err)
		assert.Equal(t, manifest, got)
		assert.Equal(t, len(tarData), dst.Len(), "输出字节数必须与输入完全一致")
		assert.Equal(t, sha256.Sum256(tarData), sha256.Sum256(dst.Bytes()), "输出 tar 流必须逐字节一致")
	})

	t.Run("支持 ./backup_manifest 路径写法", func(t *testing.T) {
		tarData := buildTarBytes(t, []tarEntry{
			{name: "./PG_VERSION", body: []byte("18\n")},
			{name: "./backup_manifest", body: manifest},
		}, 0)
		var dst bytes.Buffer
		got, err := CopyAndCaptureManifest(bytes.NewReader(tarData), &dst)
		require.NoError(t, err)
		assert.Equal(t, manifest, got)
		assert.Equal(t, tarData, dst.Bytes())
	})

	t.Run("tar 中缺少 backup_manifest 时返回 ErrManifestNotFound", func(t *testing.T) {
		tarData := buildTarBytes(t, []tarEntry{
			{name: "PG_VERSION", body: []byte("18\n")},
		}, 0)
		var dst bytes.Buffer
		_, err := CopyAndCaptureManifest(bytes.NewReader(tarData), &dst)
		assert.ErrorIs(t, err, ErrManifestNotFound)
		assert.Equal(t, tarData, dst.Bytes())
	})

	t.Run("截断的 tar 流报错", func(t *testing.T) {
		tarData := buildTarBytes(t, []tarEntry{
			{name: "data.bin", body: bytes.Repeat([]byte("x"), 4096)},
			{name: "backup_manifest", body: manifest},
		}, 0)
		var dst bytes.Buffer
		_, err := CopyAndCaptureManifest(bytes.NewReader(tarData[:1500]), &dst)
		assert.Error(t, err)
	})

	t.Run("下游写入失败时立即返回写错误", func(t *testing.T) {
		tarData := buildTarBytes(t, []tarEntry{
			{name: "data.bin", body: bytes.Repeat([]byte("x"), 4096)},
			{name: "backup_manifest", body: manifest},
		}, 0)
		writeErr := errors.New("broken pipe")
		_, err := CopyAndCaptureManifest(bytes.NewReader(tarData), &failAfterWriter{limit: 600, err: writeErr})
		assert.ErrorIs(t, err, writeErr)
	})
}

type failAfterWriter struct {
	written int
	limit   int
	err     error
}

func (w *failAfterWriter) Write(p []byte) (int, error) {
	if w.written+len(p) > w.limit {
		return 0, w.err
	}
	w.written += len(p)
	return len(p), nil
}

func TestWrapCommand(t *testing.T) {
	bb, err := cmdbuild.PgBasebackup(cmdbuild.PgBasebackupSpec{
		Conn: cmdbuild.DBConn{Host: "127.0.0.1", Port: 5432, User: "rep", Password: "SECRET-pg-pass"},
	})
	require.NoError(t, err)

	wrapped := WrapCommand("/usr/local/bin/opsnap", "/tmp/opsnap/out.manifest", bb)
	assert.Equal(t, "/usr/local/bin/opsnap", wrapped.Name)
	assert.Equal(t, []string{Subcommand, "--manifest-out", "/tmp/opsnap/out.manifest", "--", "pg_basebackup"}, wrapped.Args[:5])
	assert.Equal(t, bb.Args, wrapped.Args[5:])
	assert.Equal(t, bb.Env, wrapped.Env)
	assert.NotContains(t, wrapped.String(), "SECRET-pg-pass")

	repo := cmdbuild.Repo{Backend: cmdbuild.LocalBackend{Path: "/nas/repo"}, Password: "SECRET-repo-pass"}
	resticCmd, err := cmdbuild.ResticBackupStdin(repo, cmdbuild.StdinBackup{
		Filename: SnapshotPath,
		Tags:     []string{"job:1", "run:2"},
		Command:  wrapped,
	})
	require.NoError(t, err)
	assert.NotContains(t, resticCmd.String(), "SECRET-pg-pass")
	assert.NotContains(t, resticCmd.String(), "SECRET-repo-pass")
	assert.Contains(t, resticCmd.Env, "PGPASSWORD=SECRET-pg-pass")
	assert.Contains(t, resticCmd.Env, "LC_ALL=C")
}

// TestHelperProcess 作为 Main 子命令测试的子进程替身，模拟 pg_basebackup 的各种退出行为
func TestHelperProcess(t *testing.T) {
	mode := os.Getenv("OPSNAP_PGPHYSICAL_TEST_HELPER")
	if mode == "" {
		return
	}
	manifest := sampleValidManifest()
	switch mode {
	case "ok":
		tarData := buildTarBytes(t, []tarEntry{
			{name: "PG_VERSION", body: []byte("18\n")},
			{name: "base/1/1259", body: bytes.Repeat([]byte("pg"), 1024)},
			{name: "backup_manifest", body: manifest},
		}, 2)
		_, _ = os.Stdout.Write(tarData)
		_, _ = fmt.Fprintln(os.Stderr, "fake pg_basebackup done")
		os.Exit(0)
	case "check-env":
		// 验证不应透传 RESTIC/AWS/OPSNAP_SECRET_KEY，但保留 PGPASSWORD 与 LC_ALL
		if os.Getenv("RESTIC_PASSWORD") != "" || os.Getenv("AWS_SECRET_ACCESS_KEY") != "" || os.Getenv("OPSNAP_SECRET_KEY") != "" {
			_, _ = fmt.Fprintln(os.Stderr, "leaked secret env")
			os.Exit(9)
		}
		if os.Getenv("PGPASSWORD") != "pg-secret" || os.Getenv("LC_ALL") != "C" {
			_, _ = fmt.Fprintf(os.Stderr, "missing expected env: pg=%q lc=%q\n", os.Getenv("PGPASSWORD"), os.Getenv("LC_ALL"))
			os.Exit(10)
		}
		tarData := buildTarBytes(t, []tarEntry{
			{name: "backup_manifest", body: manifest},
		}, 0)
		_, _ = os.Stdout.Write(tarData)
		os.Exit(0)
	case "fail-after-full":
		tarData := buildTarBytes(t, []tarEntry{
			{name: "PG_VERSION", body: []byte("18\n")},
			{name: "backup_manifest", body: manifest},
		}, 0)
		_, _ = os.Stdout.Write(tarData)
		_, _ = fmt.Fprintln(os.Stderr, "pg_basebackup: error: simulated failure")
		os.Exit(7)
	case "fail-truncated":
		tarData := buildTarBytes(t, []tarEntry{
			{name: "data.bin", body: bytes.Repeat([]byte("x"), 4096)},
		}, 0)
		_, _ = os.Stdout.Write(tarData[:1000])
		os.Exit(3)
	case "killed":
		_, _ = os.Stdout.Write(make([]byte, 512))
		_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
		os.Exit(0)
	case "no-manifest":
		tarData := buildTarBytes(t, []tarEntry{
			{name: "PG_VERSION", body: []byte("18\n")},
		}, 0)
		_, _ = os.Stdout.Write(tarData)
		os.Exit(0)
	case "bad-manifest":
		tarData := buildTarBytes(t, []tarEntry{
			{name: "backup_manifest", body: []byte(`{"broken":true}`)},
		}, 0)
		_, _ = os.Stdout.Write(tarData)
		os.Exit(0)
	case "big-stream":
		tarData := buildTarBytes(t, []tarEntry{
			{name: "big.bin", body: bytes.Repeat([]byte("a"), 2<<20)},
			{name: "backup_manifest", body: manifest},
		}, 0)
		_, _ = os.Stdout.Write(tarData)
		os.Exit(0)
	default:
		os.Exit(99)
	}
}

func TestMainSubcommand(t *testing.T) {
	self, err := os.Executable()
	require.NoError(t, err)

	helperArgs := func(manifestOut string) []string {
		return []string{"--manifest-out", manifestOut, "--", self, "-test.run=^TestHelperProcess$"}
	}

	t.Run("正常执行：透传 tar 流、0600 写入 backup_manifest 并返回 0", func(t *testing.T) {
		t.Setenv("OPSNAP_PGPHYSICAL_TEST_HELPER", "ok")
		manifestOut := filepath.Join(t.TempDir(), "captured.manifest")
		var stdout, stderr bytes.Buffer

		code := Main(os.Getenv, helperArgs(manifestOut), nil, &stdout, &stderr)
		assert.Equal(t, 0, code)
		assert.Contains(t, stderr.String(), "fake pg_basebackup done")

		wantTar := buildTarBytes(t, []tarEntry{
			{name: "PG_VERSION", body: []byte("18\n")},
			{name: "base/1/1259", body: bytes.Repeat([]byte("pg"), 1024)},
			{name: "backup_manifest", body: sampleValidManifest()},
		}, 2)
		assert.Equal(t, wantTar, stdout.Bytes())

		fi, err := os.Stat(manifestOut)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())
		gotManifest, err := os.ReadFile(manifestOut) //nolint:gosec // 测试读取临时目录内刚写入的清单文件
		require.NoError(t, err)
		assert.Equal(t, sampleValidManifest(), gotManifest)
	})

	t.Run("环境变量隔离：剥离 restic/aws/主密钥，保留 PGPASSWORD 与 LC_ALL", func(t *testing.T) {
		t.Setenv("OPSNAP_PGPHYSICAL_TEST_HELPER", "check-env")
		t.Setenv("RESTIC_PASSWORD", "should-not-leak")
		t.Setenv("AWS_SECRET_ACCESS_KEY", "should-not-leak")
		t.Setenv("OPSNAP_SECRET_KEY", "should-not-leak")
		t.Setenv("PGPASSWORD", "pg-secret")
		t.Setenv("LC_ALL", "C")
		manifestOut := filepath.Join(t.TempDir(), "captured.manifest")
		var stdout, stderr bytes.Buffer

		code := Main(os.Getenv, helperArgs(manifestOut), nil, &stdout, &stderr)
		assert.Equal(t, 0, code, stderr.String())
	})

	t.Run("pg_basebackup 非零退出时透传退出码且不写 manifest 文件", func(t *testing.T) {
		t.Setenv("OPSNAP_PGPHYSICAL_TEST_HELPER", "fail-after-full")
		manifestOut := filepath.Join(t.TempDir(), "captured.manifest")
		var stdout, stderr bytes.Buffer

		code := Main(os.Getenv, helperArgs(manifestOut), nil, &stdout, &stderr)
		assert.Equal(t, 7, code)
		assert.Contains(t, stderr.String(), "simulated failure")
		_, err := os.Stat(manifestOut)
		assert.True(t, os.IsNotExist(err))
	})

	t.Run("pg_basebackup 中途截断并非零退出时透传退出码且不写 manifest 文件", func(t *testing.T) {
		t.Setenv("OPSNAP_PGPHYSICAL_TEST_HELPER", "fail-truncated")
		manifestOut := filepath.Join(t.TempDir(), "captured.manifest")
		var stdout, stderr bytes.Buffer

		code := Main(os.Getenv, helperArgs(manifestOut), nil, &stdout, &stderr)
		assert.Equal(t, 3, code)
		_, err := os.Stat(manifestOut)
		assert.True(t, os.IsNotExist(err))
	})

	t.Run("pg_basebackup 被信号杀死时返回非零退出码且不写 manifest 文件", func(t *testing.T) {
		t.Setenv("OPSNAP_PGPHYSICAL_TEST_HELPER", "killed")
		manifestOut := filepath.Join(t.TempDir(), "captured.manifest")
		var stdout, stderr bytes.Buffer

		code := Main(os.Getenv, helperArgs(manifestOut), nil, &stdout, &stderr)
		assert.NotEqual(t, 0, code)
		_, err := os.Stat(manifestOut)
		assert.True(t, os.IsNotExist(err))
	})

	t.Run("tar 缺少或损坏 backup_manifest 时返回非零且不写 manifest 文件", func(t *testing.T) {
		for _, mode := range []string{"no-manifest", "bad-manifest"} {
			t.Run(mode, func(t *testing.T) {
				t.Setenv("OPSNAP_PGPHYSICAL_TEST_HELPER", mode)
				manifestOut := filepath.Join(t.TempDir(), "captured.manifest")
				var stdout, stderr bytes.Buffer

				code := Main(os.Getenv, helperArgs(manifestOut), nil, &stdout, &stderr)
				assert.NotEqual(t, 0, code)
				_, err := os.Stat(manifestOut)
				assert.True(t, os.IsNotExist(err))
			})
		}
	})

	t.Run("下游 stdout 断开时迅速终止子进程、返回非零、输出错误原因且不写 manifest 文件", func(t *testing.T) {
		t.Setenv("OPSNAP_PGPHYSICAL_TEST_HELPER", "big-stream")
		manifestOut := filepath.Join(t.TempDir(), "captured.manifest")
		var stderr bytes.Buffer

		code := Main(os.Getenv, helperArgs(manifestOut), nil, &failAfterWriter{limit: 1024, err: errors.New("broken pipe")}, &stderr)
		assert.NotEqual(t, 0, code)
		assert.Contains(t, stderr.String(), "broken pipe", "流转发失败终止子进程时必须把错误原因输出到 stderr")
		_, err := os.Stat(manifestOut)
		assert.True(t, os.IsNotExist(err))
	})

	t.Run("参数缺失或非绝对路径返回非零", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		assert.NotEqual(t, 0, Main(os.Getenv, nil, nil, &stdout, &stderr))
		assert.NotEqual(t, 0, Main(os.Getenv, []string{"--manifest-out", "rel.manifest", "--", "true"}, nil, &stdout, &stderr))
		assert.NotEqual(t, 0, Main(os.Getenv, []string{"--manifest-out", "/tmp/x.manifest", "--"}, nil, &stdout, &stderr))
	})
}
