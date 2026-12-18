package pgphysical

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
)

// ErrManifestNotFound 表示完整的 tar 流中未找到根目录的 backup_manifest 文件
var ErrManifestNotFound = errors.New("tar 流中未找到 backup_manifest")

// maxManifestBytes 截获 backup_manifest 的体积上限，防止异常流导致内存耗尽
const maxManifestBytes = 256 << 20

// CopyAndCaptureManifest 将 src 中的 tar 流逐字节原样流式转发到 dst，
// 同时在线解析 tar 头并截获根目录的 backup_manifest 文件内容。
// 不把完整 tar 数据缓冲在内存或落盘。
func CopyAndCaptureManifest(src io.Reader, dst io.Writer) ([]byte, error) {
	tee := io.TeeReader(src, dst)
	tr := tar.NewReader(tee)

	var (
		manifest []byte
		found    bool
	)

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("读取 tar 流失败：%w", err)
		}
		if !isRootManifest(hdr.Name) {
			continue
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		if hdr.Size > maxManifestBytes {
			return nil, fmt.Errorf("backup_manifest 体积超过上限（%d 字节）", maxManifestBytes)
		}
		var buf bytes.Buffer
		n, err := io.Copy(&buf, io.LimitReader(tr, maxManifestBytes+1))
		if err != nil {
			return nil, fmt.Errorf("读取 backup_manifest 失败：%w", err)
		}
		if n > maxManifestBytes {
			return nil, fmt.Errorf("backup_manifest 体积超过上限（%d 字节）", maxManifestBytes)
		}
		manifest = buf.Bytes()
		found = true
	}

	// tar.Reader 读到第一个全零块即返回 EOF，必须把剩余的尾部零块继续转发给下游，
	// 既保证输出流与原始 tar 逐字节一致，也避免上游进程在写尾部填充时触发 SIGPIPE。
	if _, err := io.Copy(dst, src); err != nil {
		return nil, fmt.Errorf("转发 tar 尾部数据失败：%w", err)
	}
	if !found {
		return nil, ErrManifestNotFound
	}
	return manifest, nil
}

// isRootManifest 判断 tar 条目名是否为根目录的 backup_manifest（兼容 ./backup_manifest）
func isRootManifest(name string) bool {
	cleaned := strings.TrimPrefix(path.Clean(name), "./")
	return cleaned == "backup_manifest"
}
