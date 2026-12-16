package run_svc

import (
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFmtBytes(t *testing.T) {
	cases := []struct {
		in   int64
		want string
	}{
		{0, "0 B"},
		{1023, "1023 B"},
		{1024, "1.0 KB"},
		{1536, "1.5 KB"},
		{150 * 1024, "150 KB"},
		{512 * 1024 * 1024, "512 MB"},
		{9 * 1024 * 1024 * 1024, "9.0 GB"},
		{2 * 1024 * 1024 * 1024 * 1024, "2.0 TB"},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, fmtBytes(c.in), "%d", c.in)
	}
}

// stdin 备份（数据库导出）restic 不知道总量，status 里的 percent_done 恒为 0：
// 日志要报已处理的字节数，不能一直刷「进度 0.0%」；已知总量时才报百分比
func TestResticWriterProgressLog(t *testing.T) {
	l := newLiveLog(time.Now)
	w := l.resticWriter(&resticResult{}, nil)
	_, _ = io.WriteString(w, `{"message_type":"status","percent_done":0,"bytes_done":9663676416,"total_bytes":0}`+"\n"+
		`{"message_type":"status","percent_done":0,"bytes_done":1610612736}`+"\n"+
		`{"message_type":"status","percent_done":0.5,"bytes_done":536870912,"total_bytes":1073741824}`+"\n"+
		`{"message_type":"summary","total_bytes_processed":9663676416,"data_added":153600,"snapshot_id":"abc"}`+"\n")
	w.Flush()

	lines := l.snapshot()
	require.Len(t, lines, 4)
	assert.Equal(t, "已处理 9.0 GB", lines[0].Text)
	assert.Equal(t, "已处理 1.5 GB", lines[1].Text, "没有 total_bytes 字段时也按已处理量写")
	assert.Equal(t, "进度 50.0%（已处理 512 MB）", lines[2].Text)
	assert.Equal(t, "restic 完成：处理 9.0 GB，新增 150 KB，快照 abc", lines[3].Text)
}
