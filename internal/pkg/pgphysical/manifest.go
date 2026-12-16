package pgphysical

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// manifestChecksumPattern backup_manifest 末尾 Manifest-Checksum 应为非空十六进制摘要
var manifestChecksumPattern = regexp.MustCompile(`^[0-9a-fA-F]+$`)

// WALRange 表示 PostgreSQL backup_manifest 中 WAL-Ranges 的一条时间线与 LSN 区间。
type WALRange struct {
	Timeline uint32 `json:"Timeline"`
	StartLSN string `json:"Start-LSN"`
	EndLSN   string `json:"End-LSN"`
}

// ManifestInfo 是从 PostgreSQL backup_manifest 提取的链校验与 WAL Summary 预检所需信息。
type ManifestInfo struct {
	Version          int
	SystemID         string
	WALRanges        []WALRange
	ManifestChecksum string
}

// rawManifest 只解码需要的字段，跳过大型 Files 列表以降低内存开销
type rawManifest struct {
	Version          int        `json:"PostgreSQL-Backup-Manifest-Version"`
	SystemIdentifier uint64     `json:"System-Identifier"`
	WALRanges        []WALRange `json:"WAL-Ranges"`
	ManifestChecksum string     `json:"Manifest-Checksum"`
}

// ParseLSN 解析 PostgreSQL X/Y 十六进制 LSN 字符串为 64 位无符号整数。
func ParseLSN(s string) (uint64, error) {
	hiStr, loStr, ok := strings.Cut(s, "/")
	if !ok || hiStr == "" || loStr == "" || len(hiStr) > 8 || len(loStr) > 8 {
		return 0, fmt.Errorf("无效的 LSN：%q", s)
	}
	hi, err := strconv.ParseUint(hiStr, 16, 32)
	if err != nil {
		return 0, fmt.Errorf("无效的 LSN：%q", s)
	}
	lo, err := strconv.ParseUint(loStr, 16, 32)
	if err != nil {
		return 0, fmt.Errorf("无效的 LSN：%q", s)
	}
	return (hi << 32) | lo, nil
}

// ParseManifest 解析并校验 PostgreSQL 17+ backup_manifest（版本 2）。
func ParseManifest(data []byte) (*ManifestInfo, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, errors.New("backup_manifest 内容为空")
	}
	var raw rawManifest
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("解析 backup_manifest 失败：%w", err)
	}
	if raw.Version < 2 {
		return nil, fmt.Errorf("不支持的 backup_manifest 版本：%d（需要 >= 2）", raw.Version)
	}
	if raw.SystemIdentifier == 0 {
		return nil, errors.New("backup_manifest 缺少有效的 System-Identifier")
	}
	if len(raw.WALRanges) == 0 {
		return nil, errors.New("backup_manifest 缺少 WAL-Ranges")
	}
	for i, r := range raw.WALRanges {
		if r.Timeline == 0 {
			return nil, fmt.Errorf("WAL-Ranges[%d] 的 Timeline 无效：0", i)
		}
		start, err := ParseLSN(r.StartLSN)
		if err != nil {
			return nil, fmt.Errorf("WAL-Ranges[%d] Start-LSN 无效：%w", i, err)
		}
		end, err := ParseLSN(r.EndLSN)
		if err != nil {
			return nil, fmt.Errorf("WAL-Ranges[%d] End-LSN 无效：%w", i, err)
		}
		if start > end {
			return nil, fmt.Errorf("WAL-Ranges[%d] 的 Start-LSN(%s) 大于 End-LSN(%s)", i, r.StartLSN, r.EndLSN)
		}
	}
	if !manifestChecksumPattern.MatchString(raw.ManifestChecksum) {
		return nil, errors.New("backup_manifest 缺少有效的 Manifest-Checksum")
	}
	return &ManifestInfo{
		Version:          raw.Version,
		SystemID:         strconv.FormatUint(raw.SystemIdentifier, 10),
		WALRanges:        raw.WALRanges,
		ManifestChecksum: raw.ManifestChecksum,
	}, nil
}
