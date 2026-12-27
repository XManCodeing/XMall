package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/XManCodeing/XMall/internal/app"
	"github.com/XManCodeing/XMall/internal/bootstrap/database/preview"
	"github.com/XManCodeing/XMall/internal/config"
	"github.com/XManCodeing/XMall/internal/selfupdate"
)

// Parse on a private FlagSet before taking the startup lock. Never echo an
// invalid value (it could be a confirmation path or another sensitive argument).
type serverArgs struct {
	mode        string
	confirmFile string
	json        bool
	preview     bool
}

func parseServerArgs(args []string) (serverArgs, error) {
	var opts serverArgs
	invalid := errors.New("参数无效：xmall [-mode all|api|worker] [--confirm-file=PATH] 或 xmall migrate preview [--format=json] [--confirm-file=PATH]")
	fs := flag.NewFlagSet("xmall", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Func("confirm-file", "确认清单", func(s string) error {
		if opts.confirmFile != "" || strings.TrimSpace(s) == "" || strings.HasPrefix(s, "-") {
			return invalid
		}
		opts.confirmFile = s
		return nil
	})
	if len(args) != 0 && args[0] == "migrate" {
		if len(args) < 2 || args[1] != "preview" {
			return opts, invalid
		}
		opts.preview = true
		args = args[2:]
		fs.Func("format", "输出格式", func(s string) error {
			if opts.json || s != "json" {
				return invalid
			}
			opts.json = true
			return nil
		})
	} else {
		fs.StringVar(&opts.mode, "mode", app.ModeAll, "启动模式")
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return opts, flag.ErrHelp
		}
		return opts, invalid
	}
	if fs.NArg() != 0 || (!opts.preview && opts.mode != app.ModeAll && opts.mode != app.ModeAPI && opts.mode != app.ModeWorker) {
		return opts, invalid
	}
	return opts, nil
}

// dispatchServer returns non-nil options for ordinary startup only. Neither
// unknown subcommands nor a broken preview can fall back to the API or worker.
func dispatchServer(args []string, stdout, stderr io.Writer, load func() (*config.Config, error)) (*serverArgs, int) {
	opts, err := parseServerArgs(args)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(stdout, "xmall [-mode all|api|worker] [--confirm-file=PATH]\nxmall migrate preview [--format=json] [--confirm-file=PATH]")
		return nil, 0
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return nil, 1
	}
	if !opts.preview {
		return &opts, 0
	}
	cfg, err := load()
	r := preview.InvalidConfig()
	if err == nil {
		r, err = preview.Check(context.Background(), cfg.Database.Driver, cfg.Database.DSN, preview.Options{ConfirmFile: opts.confirmFile})
	}
	if opts.json {
		if writeErr := json.NewEncoder(stdout).Encode(r); writeErr != nil {
			fmt.Fprintln(stderr, "预演失败：无法输出报告")
			return nil, 1
		}
	} else {
		if _, writeErr := fmt.Fprintf(stdout, "换机修复版 %s：源库版本 %d → 目标版本 %d；可继续：%t；%s\n", r.TargetVersion, r.SourceSchema, r.TargetSchema, r.Ready, r.Plan); writeErr != nil {
			return nil, 1
		}
	}
	if !r.Ready {
		fmt.Fprintln(stderr, "预演未通过：", strings.Join(r.Blockers, ", "))
	}
	if err != nil {
		return nil, 1
	}
	if !r.Ready {
		return nil, 2
	}
	return nil, 0
}

// Only ordinary startup without upgrade artifacts is an installation path.
// In particular a lost volume during binary replacement must not seed a new DB.
func allowFirstInstall() bool {
	exec, err := selfupdate.ExecutablePath()
	return err == nil && noUpgradeArtifacts(exec)
}

func noUpgradeArtifacts(exec string) bool {
	for _, suffix := range []string{".backup", ".backup.json"} {
		if _, err := os.Lstat(exec + suffix); !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
	return true
}
