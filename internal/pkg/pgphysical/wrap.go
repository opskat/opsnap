package pgphysical

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/opskat/opsnap/internal/pkg/cmdbuild"
)

// Subcommand opsnap 的隐藏包装子命令名，由 restic --stdin-from-command 调用
const Subcommand = "pg-basebackup-wrap"

// WrapCommand 生成经 restic --stdin-from-command 调用的 opsnap 包装子命令。
// 子命令启动 basebackup，将其标准输出流式原样转发给 restic，同时截获末尾 backup_manifest 并以 0600 写入 manifestOutPath。
// basebackup 的环境变量会原样保留在返回命令的 Env 中，凭据不会进入命令行参数。
func WrapCommand(selfPath, manifestOutPath string, basebackup cmdbuild.Cmd) cmdbuild.Cmd {
	args := make([]string, 0, 5+len(basebackup.Args))
	args = append(args, Subcommand, "--manifest-out", manifestOutPath, "--", basebackup.Name)
	args = append(args, basebackup.Args...)
	return cmdbuild.Cmd{
		Name:  selfPath,
		Args:  args,
		Env:   append([]string(nil), basebackup.Env...),
		Stdin: basebackup.Stdin,
	}
}

// Main 是 `opsnap pg-basebackup-wrap` 隐藏子命令的入口。
// 返回值作为进程退出码：子进程非零退出或被信号中断时透传非零退出码且不写入 manifest 文件，
// 从而确保 restic --stdin-from-command 不会生成残缺快照。
func Main(getenv func(string) string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	manifestOut, childName, childArgs, err := parseWrapArgs(args, stderr)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "opsnap %s：%v\n", Subcommand, err)
		return 2
	}

	sigCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	ctx, cancel := context.WithCancel(sigCtx)
	defer cancel()

	//nolint:gosec // 包装子命令按参数执行由运行引擎构造的 pg_basebackup 命令
	cmd := exec.CommandContext(ctx, childName, childArgs...)
	cmd.Stdin = stdin
	cmd.Stderr = stderr
	cmd.Env = childEnv(os.Environ(), getenv)
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return cmd.Process.Signal(syscall.SIGTERM)
	}
	cmd.WaitDelay = 3 * time.Second

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "opsnap %s：创建输出管道失败：%v\n", Subcommand, err)
		return 1
	}
	if err := cmd.Start(); err != nil {
		_, _ = fmt.Fprintf(stderr, "opsnap %s：启动 %s 失败：%v\n", Subcommand, childName, err)
		if errors.Is(err, exec.ErrNotFound) {
			return 127
		}
		return 1
	}

	manifest, copyErr := CopyAndCaptureManifest(stdoutPipe, stdout)
	if copyErr != nil {
		cancel()
		_ = stdoutPipe.Close()
	}

	waitErr := cmd.Wait()
	if waitErr != nil {
		// 下游写入失败、tar 头损坏或清单超限等包装器自身中止原因必须输出到 stderr，
		// 避免子进程被 cancel() 终止后丢失真实报错（子进程自行异常退出导致的截断/缺清单不重复刷屏）。
		if copyErr != nil && !errors.Is(copyErr, ErrManifestNotFound) && !errors.Is(copyErr, io.ErrUnexpectedEOF) {
			_, _ = fmt.Fprintf(stderr, "opsnap %s：%v\n", Subcommand, copyErr)
		}
		return exitCodeOf(waitErr)
	}
	if copyErr != nil {
		_, _ = fmt.Fprintf(stderr, "opsnap %s：%v\n", Subcommand, copyErr)
		return 1
	}
	if _, err := ParseManifest(manifest); err != nil {
		_, _ = fmt.Fprintf(stderr, "opsnap %s：截获的 backup_manifest 无效：%v\n", Subcommand, err)
		return 1
	}
	if err := writeFileAtomic0600(manifestOut, manifest); err != nil {
		_, _ = fmt.Fprintf(stderr, "opsnap %s：保存 backup_manifest 失败：%v\n", Subcommand, err)
		return 1
	}
	return 0
}

// parseWrapArgs 解析 `--manifest-out <path> -- <cmd> [args...]`
func parseWrapArgs(args []string, stderr io.Writer) (manifestOut, childName string, childArgs []string, err error) {
	fs := flag.NewFlagSet(Subcommand, flag.ContinueOnError)
	fs.SetOutput(stderr)
	out := fs.String("manifest-out", "", "截获的 backup_manifest 输出路径")
	if err := fs.Parse(args); err != nil {
		return "", "", nil, err
	}
	if *out == "" || !filepath.IsAbs(*out) {
		return "", "", nil, fmt.Errorf("--manifest-out 必须是绝对路径：%q", *out)
	}
	rest := fs.Args()
	if len(rest) == 0 || rest[0] == "" {
		return "", "", nil, errors.New("缺少要执行的备份命令")
	}
	return *out, rest[0], rest[1:], nil
}

// childEnv 构造子进程环境变量：剥离 restic/rclone/AWS/主密钥等无关凭据，保留 PGPASSWORD 与 LC_ALL
func childEnv(environ []string, getenv func(string) string) []string {
	out := make([]string, 0, len(environ)+2)
	index := make(map[string]int, len(environ))
	for _, kv := range environ {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || stripChildEnv(k) {
			continue
		}
		index[k] = len(out)
		out = append(out, kv)
	}
	if getenv != nil {
		for _, k := range []string{"LC_ALL", "PGPASSWORD"} {
			if v := getenv(k); v != "" {
				if idx, ok := index[k]; ok {
					out[idx] = k + "=" + v
				} else {
					index[k] = len(out)
					out = append(out, k+"="+v)
				}
			}
		}
	}
	return out
}

// stripChildEnv 判断环境变量是否应从 pg_basebackup 子进程中剥离
func stripChildEnv(key string) bool {
	upper := strings.ToUpper(key)
	if upper == "OPSNAP_SECRET_KEY" {
		return true
	}
	for _, prefix := range []string{"RESTIC_", "RCLONE_", "AWS_"} {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	return false
}

// exitCodeOf 从 exec.Cmd.Wait 的错误中提取非零退出码（信号终止映射为 128+signal）
func exitCodeOf(err error) int {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if code := exitErr.ExitCode(); code > 0 {
			return code
		}
		if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal())
		}
	}
	return 1
}

// writeFileAtomic0600 以 0600 权限原子写入文件，避免半成品清单留在目标路径
func writeFileAtomic0600(target string, data []byte) error {
	dir := filepath.Dir(target)
	tmp, err := os.CreateTemp(dir, ".pg-manifest-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, target); err != nil {
		return err
	}
	cleanup = false
	return nil
}
