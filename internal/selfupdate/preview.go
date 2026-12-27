package selfupdate

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/XManCodeing/XMall/internal/version"
)

const (
	previewTimeout    = 2 * time.Minute
	maxPreviewOutput  = 256 << 10
	previewMarkerName = "xmall-preview.json"
)

var (
	errPreviewUnsupported  = errors.New("missing or incompatible migration preview declaration")
	errPreviewTimeout      = errors.New("migration preview timed out or was canceled")
	errPreviewExecution    = errors.New("candidate migration preview failed")
	errPreviewContext      = errors.New("cannot reproduce migration preview launch context")
	errPreviewConfirmation = errors.New("automatic update cannot reuse a manual migration confirmation; use the verified manual upgrade process")
)

// 严格限制内存；截断不能被当成一个恰好完整的 JSON。stderr 由 os/exec
// 丢弃，不回显子进程日志、参数、路径或连接错误。
type previewOutput struct {
	buf      bytes.Buffer
	overflow bool
}

func (w *previewOutput) Write(p []byte) (int, error) {
	if len(p) > maxPreviewOutput-w.buf.Len() {
		w.overflow = true
		return 0, version.ErrPreviewInvalid
	}
	return w.buf.Write(p)
}

// 仅在持有更新锁、校验过归档和声明后调用。候选程序必须在 StartupGuard
// 之前分派此子命令；不复制正式 argv（尤其不能把 mode 或外部路径带进去）。
func previewCandidate(ctx context.Context, path string, release *version.Release) error {
	if launchCWDErr != nil || launchCWDStatErr != nil || launchEnv == nil || len(launchArgs) == 0 {
		return errPreviewContext
	}
	cwd, err := os.Stat(launchCWD)
	if err != nil || !cwd.IsDir() || !os.SameFile(cwd, launchCWDInfo) {
		return errPreviewContext
	}
	// v51 不生成商户确认清单。禁止静默漏用、复用或转发人工启动指定的清单。
	for _, arg := range launchArgs[1:] {
		flag, _, _ := strings.Cut(arg, "=")
		if flag == "--confirm-file" || flag == "-confirm-file" {
			return errPreviewConfirmation
		}
	}
	ctx, cancel := context.WithTimeout(ctx, previewTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "migrate", "preview", "--format=json")
	cmd.Dir, cmd.Env = launchCWD, launchEnv
	cmd.WaitDelay = time.Second
	var stdout previewOutput
	cmd.Stdout = &stdout
	err = cmd.Run()
	if ctx.Err() != nil {
		return errPreviewTimeout
	}
	if stdout.overflow {
		return version.ErrPreviewInvalid
	}
	reportErr := release.CheckPreviewReport(stdout.buf.Bytes())
	if err != nil {
		var block *version.PreviewBlock
		if errors.As(reportErr, &block) {
			return block
		}
		if cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 2 {
			return version.ErrPreviewBlocked
		}
		return errPreviewExecution
	}
	return reportErr
}
